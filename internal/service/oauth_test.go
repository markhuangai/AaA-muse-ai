package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/markhuangai/AaA-muse-ai/internal/auth"
	"github.com/markhuangai/AaA-muse-ai/internal/config"
	"github.com/markhuangai/AaA-muse-ai/internal/sqlite"
)

const (
	connectorOrigin   = "https://broker.example"
	connectorCallback = "https://chatgpt.com/connector_platform_oauth_redirect"
	connectorKey      = "key-fixture"
)

type connectorKeys struct {
	current *config.Config
	failure error
}

func (k *connectorKeys) Current() *config.Config { return k.current }
func (k *connectorKeys) Refresh() error          { return k.failure }
func (k *connectorKeys) set(value string) {
	cfg := config.Defaults()
	cfg.ClientKeys = make(map[string]config.Secret)
	if value != "" {
		cfg.ClientKeys["owner"] = config.Secret(value)
	}
	cfg.Portal.Password = "portal-password"
	cfg.Management.Key = "management-password"
	k.current = &cfg
}

type connectorFixture struct {
	a, b   *OAuth
	path   string
	now    time.Time
	keys   connectorKeys
	client OAuthClient
	log    *slog.Logger
	out    bytes.Buffer
	db     *sql.DB
}

func (f *connectorFixture) open(t *testing.T) *OAuth {
	t.Helper()
	repo, err := sqlite.OpenWithClock(t.Context(), f.path, func() time.Time { return f.now })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(repo.Close)
	if err = repo.Bootstrap(t.Context()); err != nil {
		t.Fatal(err)
	}
	return NewOAuth(connectorOrigin, repo, &f.keys, rand.Reader)
}

func newConnector(t *testing.T) *connectorFixture {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	f := &connectorFixture{path: filepath.Join(dir, "test.sqlite3"), now: time.Date(2026, 1, 1, 0, 1, 2, 123456000, time.UTC)}
	f.log = slog.New(slog.NewJSONHandler(&f.out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f.keys.set(connectorKey)
	f.a, f.b = f.open(t), f.open(t)
	db, err := sql.Open("sqlite", f.path)
	if err != nil {
		t.Fatal(err)
	}
	f.db = db
	t.Cleanup(func() { db.Close() })
	f.client, err = f.a.Register(t.Context(), f.log, []string{connectorCallback}, "client_secret_post")
	if err != nil || f.client.Secret == "" {
		t.Fatal("registration failed", err)
	}
	return f
}

func (f *connectorFixture) request() OAuthRequest {
	h := sha256.Sum256([]byte(strings.Repeat("Z", 43)))
	return OAuthRequest{ClientID: f.client.ID, RedirectURI: connectorCallback, State: "state-private", StatePresent: true,
		Resource: connectorOrigin + "/mcp", Scope: "offline_access mcp", ResponseType: "code", ChallengeMethod: "S256", Challenge: base64.RawURLEncoding.EncodeToString(h[:])}
}
func (f *connectorFixture) start(t *testing.T) OAuthConsent {
	t.Helper()
	page, err := f.a.Authorize(t.Context(), f.log, f.request())
	if err != nil || page.Destination != connectorCallback || page.Scope != "mcp offline_access" {
		t.Fatal("consent page", err)
	}
	return page
}
func (f *connectorFixture) code(t *testing.T) OAuthTokenRequest {
	t.Helper()
	return f.codeFor(t, connectorKey)
}
func (f *connectorFixture) codeFor(t *testing.T, key string) OAuthTokenRequest {
	t.Helper()
	p := f.start(t)
	r, err := f.b.Consent(t.Context(), f.log, p.FlowID, p.Cookie, p.CSRF, key, true)
	if err != nil || r.State != f.request().State || !r.StatePresent || !auth.ValidToken(r.Code, auth.OAuthCodePrefix) {
		t.Fatal("code issue", err)
	}
	return OAuthTokenRequest{ClientID: f.client.ID, Secret: f.client.Secret, Method: f.client.Method, GrantType: "authorization_code",
		Code: r.Code, RedirectURI: connectorCallback, Verifier: strings.Repeat("Z", 43), Resource: connectorOrigin + "/mcp"}
}
func (f *connectorFixture) refresh(token string) OAuthTokenRequest {
	return OAuthTokenRequest{ClientID: f.client.ID, Secret: f.client.Secret, Method: f.client.Method, GrantType: "refresh_token", RefreshToken: token}
}
func (f *connectorFixture) issue(t *testing.T, svc *OAuth, r OAuthTokenRequest) OAuthTokens {
	t.Helper()
	tokens, err := svc.Exchange(t.Context(), f.log, r)
	if err != nil || !auth.ValidToken(tokens.AccessToken, auth.OAuthAccessPrefix) || !auth.ValidToken(tokens.RefreshToken, auth.OAuthRefreshPrefix) || tokens.Scope != "mcp offline_access" {
		t.Fatal("exchange failed", err)
	}
	return tokens
}
func rejectConnector(t *testing.T, err error, code string) {
	t.Helper()
	var p *OAuthError
	if !errors.As(err, &p) || p.Code != code {
		t.Fatalf("got %v; want %s", err, code)
	}
}
func (f *connectorFixture) one(t *testing.T) OAuthConnection {
	t.Helper()
	rows, err := f.b.List(t.Context(), f.log)
	if err != nil || len(rows) != 1 {
		t.Fatal("list", err)
	}
	return rows[0]
}

func TestConnectorClockAndRestart(t *testing.T) {
	f := newConnector(t)
	ctx := t.Context()
	request := f.code(t)
	f.now = f.now.Add(auth.OAuthCodeLifetime - time.Microsecond)
	issued := f.issue(t, f.a, request)
	if issued.ExpiresIn != 900 {
		t.Fatal("lifetime")
	}
	_, err := f.b.Exchange(ctx, f.log, request)
	rejectConnector(t, err, "invalid_grant")
	start := f.now
	if c := f.one(t); c.LastUsedAt != nil || !c.IdleExpiresAt.Equal(start.Add(720*time.Hour)) || c.Status != "active" {
		t.Fatal(c)
	}
	f.now = start.Add(15*time.Minute - time.Microsecond)
	restarted := f.open(t)
	if _, err = restarted.Access(ctx, f.log, issued.AccessToken); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Microsecond)
	_, err = f.a.Access(ctx, f.log, issued.AccessToken)
	rejectConnector(t, err, "invalid_token")
	f.now = start.Add(720*time.Hour - 2*time.Second)
	latest := f.issue(t, restarted, f.refresh(issued.RefreshToken))
	if latest.ExpiresIn != 2 || f.one(t).LastUsedAt != nil {
		t.Fatal("refresh extended grant")
	}
	f.now = start.Add(720*time.Hour - time.Microsecond)
	if _, err = f.b.Access(ctx, f.log, latest.AccessToken); err != nil {
		t.Fatal(err)
	}
	latest = f.issue(t, f.b, f.refresh(latest.RefreshToken))
	if latest.ExpiresIn != 0 {
		t.Fatal("subsecond expiry rounded up")
	}
	for _, delta := range []time.Duration{time.Microsecond, time.Second} {
		f.now = f.now.Add(delta)
		_, err = f.a.Access(ctx, f.log, latest.AccessToken)
		rejectConnector(t, err, "invalid_token")
		_, err = f.a.Exchange(ctx, f.log, f.refresh(latest.RefreshToken))
		rejectConnector(t, err, "invalid_grant")
	}
	if f.one(t).Status != "expired" {
		t.Fatal("inactive not shown")
	}
	f.issue(t, f.a, f.code(t)) // linked registrations survive expiry
	for _, s := range []string{connectorKey, f.client.Secret, request.Code, request.Verifier, f.request().Challenge, f.request().State, issued.AccessToken, latest.RefreshToken} {
		if strings.Contains(f.out.String(), s) {
			t.Fatal("credential logged")
		}
	}
	if !strings.Contains(f.out.String(), "idle_expired") {
		t.Fatal("expiry not diagnosable")
	}
}

func TestConnectorRetainsSpentDigestsAcrossRenewals(t *testing.T) {
	f := newConnector(t)
	ctx := t.Context()
	original := f.issue(t, f.a, f.code(t))
	current := original
	start := f.now
	broker := NewBroker(f.b.repo, rand.Reader, func() time.Time { return f.now }, nil)
	for _, day := range []int{29, 58} {
		f.now = start.Add(time.Duration(day) * 24 * time.Hour)
		current = f.issue(t, f.a, f.refresh(current.RefreshToken))
		if got := f.one(t).IdleExpiresAt; !got.Equal(start.Add(time.Duration(day+1) * 24 * time.Hour)) {
			t.Fatal("rotation moved deadline", got)
		}
		access, err := f.b.Access(ctx, f.log, current.AccessToken)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = broker.SubmitRequest(WithOAuthAccess(ctx, access), f.log, "owner", "", admissionPrompt("live")); err != nil {
			t.Fatal(err)
		}
		if c := f.one(t); c.LastUsedAt == nil || !c.LastUsedAt.Equal(f.now) || !c.IdleExpiresAt.Equal(f.now.Add(720*time.Hour)) {
			t.Fatal(c)
		}
	}
	_, err := f.a.Exchange(ctx, f.log, f.refresh(original.RefreshToken))
	rejectConnector(t, err, "invalid_grant")
	_, err = f.b.Access(ctx, f.log, current.AccessToken)
	rejectConnector(t, err, "invalid_token")
	_, err = f.b.Exchange(ctx, f.log, f.refresh(current.RefreshToken))
	rejectConnector(t, err, "invalid_grant")
	if f.one(t).Status != "revoked" || !strings.Contains(f.out.String(), "refresh_reuse") {
		t.Fatal("missing committed revocation")
	}
	f.start(t)
	var n int
	if err = f.db.QueryRow("SELECT count(*) FROM aaa_oauth_refresh").Scan(&n); err != nil || n != 1 {
		t.Fatal("inactive digest cleanup", n, err)
	}
}

func TestConnectorConcurrentExchangeAndRotation(t *testing.T) {
	f := newConnector(t)
	ctx := t.Context()
	race := func(r OAuthTokenRequest) OAuthTokens {
		t.Helper()
		type result struct {
			tokens OAuthTokens
			err    error
		}
		results := make(chan result, 2)
		start := make(chan struct{})
		for _, s := range []*OAuth{f.a, f.b} {
			go func() { <-start; tokens, err := s.Exchange(ctx, f.log, r); results <- result{tokens, err} }()
		}
		close(start)
		first, second := <-results, <-results
		if first.err != nil {
			first, second = second, first
		}
		if first.err != nil || first.tokens.AccessToken == "" {
			t.Fatal("no winner", first.err)
		}
		rejectConnector(t, second.err, "invalid_grant")
		return first.tokens
	}
	issued := race(f.code(t))
	rotated := race(f.refresh(issued.RefreshToken))
	_, err := f.a.Access(ctx, f.log, rotated.AccessToken)
	rejectConnector(t, err, "invalid_token")
	if f.one(t).Status != "revoked" {
		t.Fatal("concurrent refresh did not revoke")
	}
}

func TestConnectorObservedKeyReplacementAndRemoval(t *testing.T) {
	f := newConnector(t)
	ctx := t.Context()
	for _, replacement := range []string{"new-key", ""} {
		issued := f.issue(t, f.a, f.code(t))
		pending := f.code(t)
		f.keys.failure = errors.New("reload failed")
		_, err := f.b.Access(ctx, f.log, issued.AccessToken)
		rejectConnector(t, err, "temporarily_unavailable")
		_, err = f.a.Exchange(ctx, f.log, f.refresh(issued.RefreshToken))
		rejectConnector(t, err, "temporarily_unavailable")
		f.keys.failure = nil
		f.keys.set(replacement)
		if err = f.b.Observe(ctx, f.log); err != nil {
			t.Fatal(err)
		}
		f.keys.set(connectorKey)
		_, err = f.a.Access(ctx, f.log, issued.AccessToken)
		rejectConnector(t, err, "invalid_token")
		_, err = f.a.Exchange(ctx, f.log, pending)
		rejectConnector(t, err, "invalid_grant")
		_, err = f.a.Exchange(ctx, f.log, f.refresh(issued.RefreshToken))
		rejectConnector(t, err, "invalid_grant")
	}
	if !strings.Contains(f.out.String(), "key_changed") {
		t.Fatal("key revocation missing")
	}
}

func TestConnectorConsentBoundaries(t *testing.T) {
	f := newConnector(t)
	ctx := t.Context()
	google := "https://oauth-redirect.googleusercontent.com/r/project-1"
	for _, uris := range [][]string{nil, {connectorCallback, google}, {google, google}, {google + "#x"}, {google + "%2f"}, {google + "/*"}, {connectorCallback + "?x=1"}} {
		_, err := f.a.Register(ctx, f.log, uris, "none")
		rejectConnector(t, err, "invalid_redirect_uri")
	}
	c, err := f.b.Register(ctx, f.log, []string{google}, "none")
	if err != nil || c.Secret != "" {
		t.Fatal("public registration", err)
	}
	_, err = f.a.Register(ctx, f.log, []string{google}, "unsupported")
	rejectConnector(t, err, "invalid_client_metadata")
	bad := f.request()
	bad.RedirectURI = google
	page, err := f.a.Authorize(ctx, f.log, bad)
	if page.Destination != "" || err == nil {
		t.Fatal("untrusted redirect")
	}
	for _, tc := range []struct {
		key   string
		allow bool
	}{{"portal-password", true}, {"management-password", true}, {"", false}} {
		p := f.start(t)
		_, err = f.a.Consent(ctx, f.log, p.FlowID, p.Cookie, "wrong", tc.key, tc.allow)
		rejectConnector(t, err, "invalid_request")
		r, err := f.b.Consent(ctx, f.log, p.FlowID, p.Cookie, p.CSRF, tc.key, tc.allow)
		if err != nil || r.Error != "access_denied" || r.Code != "" || r.State != f.request().State {
			t.Fatal("denial", err)
		}
		_, err = f.a.Consent(ctx, f.log, p.FlowID, p.Cookie, p.CSRF, tc.key, tc.allow)
		rejectConnector(t, err, "invalid_request")
	}
	p := f.start(t)
	f.now = p.Deadline
	_, err = f.b.Consent(ctx, f.log, p.FlowID, p.Cookie, p.CSRF, "", false)
	rejectConnector(t, err, "invalid_request")
	pending := f.code(t)
	f.now = f.now.Add(auth.OAuthCodeLifetime)
	_, err = f.a.Exchange(ctx, f.log, pending)
	rejectConnector(t, err, "invalid_grant")
}

func TestConnectorExchangeRollbackRateAndRevocation(t *testing.T) {
	f := newConnector(t)
	ctx := t.Context()
	request := f.code(t)
	for _, tc := range []struct {
		set  func(*OAuthTokenRequest)
		code string
	}{
		{func(r *OAuthTokenRequest) { r.Verifier = strings.Repeat("Q", 43) }, "invalid_grant"},
		{func(r *OAuthTokenRequest) { r.Scope = "mcp" }, "invalid_scope"},
		{func(r *OAuthTokenRequest) { r.Resource = "" }, "invalid_target"},
		{func(r *OAuthTokenRequest) { r.Method = "none" }, "invalid_client"},
		{func(r *OAuthTokenRequest) { r.Secret = "wrong" }, "invalid_client"},
		{func(r *OAuthTokenRequest) { r.RedirectURI += "x" }, "invalid_grant"},
	} {
		bad := request
		tc.set(&bad)
		_, err := f.b.Exchange(ctx, f.log, bad)
		rejectConnector(t, err, tc.code)
	}
	current := f.issue(t, f.a, request)
	if _, err := f.db.Exec("CREATE TRIGGER block_rotation BEFORE INSERT ON aaa_oauth_refresh BEGIN SELECT RAISE(ABORT,'test_rotation'); END"); err != nil {
		t.Fatal(err)
	}
	failed, err := f.b.Exchange(ctx, f.log, f.refresh(current.RefreshToken))
	rejectConnector(t, err, "temporarily_unavailable")
	if failed != (OAuthTokens{}) || !strings.Contains(f.out.String(), "rolled_back") {
		t.Fatal("rotation failure leaked tokens or lacked diagnostics")
	}
	if _, err = f.a.Access(ctx, f.log, current.AccessToken); err != nil {
		t.Fatal("old access lost after rollback", err)
	}
	if _, err = f.db.Exec("DROP TRIGGER block_rotation"); err != nil {
		t.Fatal(err)
	}
	for range 12 {
		current = f.issue(t, f.b, f.refresh(current.RefreshToken))
	}
	_, err = f.a.Exchange(ctx, f.log, f.refresh(current.RefreshToken))
	rejectConnector(t, err, "temporarily_unavailable")
	f.now = f.now.Add(time.Minute)
	current = f.issue(t, f.b, f.refresh(current.RefreshToken))
	other, err := f.a.Register(ctx, f.log, []string{connectorCallback}, "none")
	if err != nil {
		t.Fatal(err)
	}
	if err = f.b.Revoke(ctx, f.log, OAuthTokenRequest{ClientID: other.ID, Method: "none"}, current.RefreshToken); err != nil {
		t.Fatal(err)
	}
	if err = f.b.Revoke(ctx, f.log, request, "unknown"); err != nil {
		t.Fatal(err)
	}
	if f.one(t).Status != "active" {
		t.Fatal("another client revoked grant")
	}
	if err = f.b.Revoke(ctx, f.log, request, current.AccessToken); err != nil {
		t.Fatal(err)
	}
	_, err = f.a.Exchange(ctx, f.log, f.refresh(current.RefreshToken))
	rejectConnector(t, err, "invalid_grant")
	if f.one(t).Status != "revoked" {
		t.Fatal("failed to revoke")
	}
}

func TestConnectorCapacityAndPruning(t *testing.T) {
	f := newConnector(t)
	ctx := t.Context()
	issued := f.issue(t, f.a, f.code(t))
	_, err := f.db.Exec(`WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<1024)
 INSERT INTO aaa_oauth_clients(id,issuer,method,secret_hash,callbacks,issued_at)
 SELECT 'unused'||x,issuer,method,secret_hash,callbacks,issued_at FROM aaa_oauth_clients,n WHERE id=?`, f.client.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.a.Register(ctx, f.log, []string{connectorCallback}, "none")
	rejectConnector(t, err, "temporarily_unavailable")
	p := f.start(t)
	_, err = f.db.Exec(`WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<511)
 INSERT INTO aaa_oauth_flows SELECT 'flow'||x,issuer,client_id,redirect_uri,scope,state,state_present,challenge,cookie_hash,csrf_hash,expires_at FROM aaa_oauth_flows,n WHERE id=?`, p.FlowID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.b.Authorize(ctx, f.log, f.request())
	rejectConnector(t, err, "temporarily_unavailable")
	f.now = f.now.Add(25 * time.Hour)
	f.start(t)
	var n int
	if err = f.db.QueryRow("SELECT count(*) FROM aaa_oauth_clients WHERE linked=0").Scan(&n); err != nil || n != 960 {
		t.Fatal("unbounded pruning", n, err)
	}
	f.issue(t, f.b, f.refresh(issued.RefreshToken))
}

func TestConnectorRetryInvalidationAfterRestore(t *testing.T) {
	f := newConnector(t)
	ctx := t.Context()
	issued := f.issue(t, f.a, f.code(t))
	pending := f.code(t)
	f.keys.set("replacement")
	if _, err := f.db.Exec("CREATE TRIGGER block_key_change BEFORE UPDATE OF reason ON aaa_oauth_grants BEGIN SELECT RAISE(ABORT,'test_key_change'); END"); err != nil {
		t.Fatal(err)
	}
	err := f.a.Observe(ctx, f.log)
	rejectConnector(t, err, "temporarily_unavailable")
	// The file is restored while the transaction still fails. Never fall
	// through to positive verification against that restored snapshot.
	f.keys.set(connectorKey)
	_, err = f.a.Access(ctx, f.log, issued.AccessToken)
	rejectConnector(t, err, "temporarily_unavailable")
	if _, err = f.db.Exec("DROP TRIGGER block_key_change"); err != nil {
		t.Fatal(err)
	}
	if err = f.a.Observe(ctx, f.log); err != nil {
		t.Fatal(err)
	}
	_, err = f.b.Access(ctx, f.log, issued.AccessToken)
	rejectConnector(t, err, "invalid_token")
	_, err = f.b.Exchange(ctx, f.log, pending)
	rejectConnector(t, err, "invalid_grant")
	if !strings.Contains(f.out.String(), "binding_invalidation_pending") || !strings.Contains(f.out.String(), "key_changed") {
		t.Fatal("missing diagnostic trail")
	}
}

func TestConnectorCurrentDigestRemainsDiagnosableAfterPrune(t *testing.T) {
	f := newConnector(t)
	ctx := t.Context()
	initial := f.issue(t, f.a, f.code(t))
	current := f.issue(t, f.a, f.refresh(initial.RefreshToken))
	conn := f.one(t)
	f.now = conn.IdleExpiresAt
	f.start(t) // unrelated pending flow prunes old digests
	_, err := f.b.Exchange(ctx, f.log, f.refresh(current.RefreshToken))
	rejectConnector(t, err, "invalid_grant")
	for _, field := range []string{`"cause":"idle_expired"`, `"grant_id":"` + conn.ID + `"`, `"idle_expires_at":`, `"grant_version":2`} {
		if !strings.Contains(f.out.String(), field) {
			t.Fatal("missing diagnosis field", field)
		}
	}
	var n int
	if err = f.db.QueryRow("SELECT count(*) FROM aaa_oauth_refresh").Scan(&n); err != nil || n != 1 {
		t.Fatal("terminal digest retention", n, err)
	}
	f.now = f.now.Add(91 * 24 * time.Hour)
	f.start(t)
	if err = f.db.QueryRow("SELECT count(*) FROM aaa_oauth_refresh").Scan(&n); err != nil || n != 0 {
		t.Fatal("terminal digest eviction", n, err)
	}
}

func TestConnectorNamespaceCollision(t *testing.T) {
	f := newConnector(t)
	ctx := t.Context()
	issued := f.issue(t, f.a, f.code(t))
	cfg := *f.keys.Current()
	cfg.Management.Key = config.Secret(issued.AccessToken)
	if err := ValidateOAuthCredentialNamespaces(ctx, f.log, f.a.repo, &cfg); err == nil {
		t.Fatal("persisted credential acquired direct authority")
	}
	for _, test := range []struct {
		value string
		clash bool
	}{{issued.AccessToken, true}, {issued.RefreshToken, true}, {f.client.Secret, true}, {connectorKey, false}} {
		got, err := OAuthCredentialCollision(ctx, f.a.repo, test.value)
		if err != nil || got != test.clash {
			t.Fatal("wrong namespace match", got, err)
		}
	}
	if strings.Contains(f.out.String(), issued.AccessToken) {
		t.Fatal("collision logged raw credential")
	}
}

func TestConnectorDeniesCredentialBearingKeyName(t *testing.T) {
	f := newConnector(t)
	cfg := *f.keys.Current()
	cfg.ClientKeys = map[string]config.Secret{"label-" + connectorKey: connectorKey}
	f.keys.current = &cfg
	p := f.start(t)
	denied, err := f.b.Consent(t.Context(), f.log, p.FlowID, p.Cookie, p.CSRF, connectorKey, true)
	if err != nil || denied.Error != "access_denied" || denied.Code != "" {
		t.Fatal("unsafe name linked", err)
	}
	for _, table := range []string{"aaa_oauth_bindings", "aaa_oauth_codes", "aaa_oauth_grants", "aaa_oauth_flows"} {
		var rows int
		if err = f.db.QueryRow("SELECT count(*) FROM " + table).Scan(&rows); err != nil || rows != 0 {
			t.Fatal("unsafe consent persisted state", table, err)
		}
	}
	if role, owner := auth.New(cfg).Identity("Bearer " + connectorKey); role != "client" || owner != "label-"+connectorKey {
		t.Fatal("legacy direct role changed")
	}
	if strings.Contains(f.out.String(), connectorKey) || !strings.Contains(f.out.String(), "unsafe_key_name") {
		t.Fatal("unsafe consent log")
	}
}

func TestConnectorDisabledObservationRetiresUnsafeExistingName(t *testing.T) {
	f := newConnector(t)
	ctx := t.Context()
	issued := f.issue(t, f.a, f.code(t))
	pending := f.code(t)
	cfg := *f.keys.Current()
	cfg.ClientKeys = map[string]config.Secret{"owner": connectorKey, "new-safe-label": "owner"}
	f.keys.current = &cfg
	disabled := NewOAuth("", f.b.repo, &f.keys, rand.Reader)
	if err := disabled.Observe(ctx, f.log); err != nil {
		t.Fatal(err)
	}
	// Restoration while the transport is disabled must not resurrect a
	// code or grant after a restart and re-enable.
	f.keys.set(connectorKey)
	reopened := f.open(t)
	_, err := reopened.Access(ctx, f.log, issued.AccessToken)
	rejectConnector(t, err, "invalid_token")
	_, err = reopened.Exchange(ctx, f.log, pending)
	rejectConnector(t, err, "invalid_grant")
	_, err = reopened.Exchange(ctx, f.log, f.refresh(issued.RefreshToken))
	rejectConnector(t, err, "invalid_grant")
	if c := f.one(t); c.Owner != "suppressed" || c.Status != "revoked" {
		t.Fatal("legacy label remains visible")
	}
}

func TestConnectorCanceledInitialReconciliationKeepsObservedSnapshot(t *testing.T) {
	f := newConnector(t)
	ctx := t.Context()
	issued := f.issue(t, f.a, f.code(t))
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	f.keys.set("replacement")
	rejectConnector(t, f.a.Observe(canceled, f.log), "temporarily_unavailable")
	f.keys.set(connectorKey)
	if err := f.a.Observe(ctx, f.log); err != nil {
		t.Fatal(err)
	}
	_, err := f.b.Access(ctx, f.log, issued.AccessToken)
	rejectConnector(t, err, "invalid_token")
}

// The staged immutable key source models Refresh publishing a verified file
// before OAuth reconciles the corresponding SQLite state.
type stagedConnectorKeys struct {
	live, input  atomic.Pointer[config.Config]
	afterRefresh func()
}

func (k *stagedConnectorKeys) Current() *config.Config { return k.live.Load() }
func (k *stagedConnectorKeys) Refresh() error {
	k.live.Store(k.input.Load())
	if hook := k.afterRefresh; hook != nil {
		k.afterRefresh = nil
		hook()
	}
	return nil
}

func TestConnectorContinuesDirectReloadDuringPendingOAuthWrites(t *testing.T) {
	f := newConnector(t)
	ctx := t.Context()
	const secondKey = "key-second"
	original := *f.keys.Current()
	original.ClientKeys = map[string]config.Secret{"owner": connectorKey, "second": secondKey}
	f.keys.current = &original
	first := f.issue(t, f.a, f.code(t))
	second := f.issue(t, f.a, f.codeFor(t, secondKey))
	staged := &stagedConnectorKeys{}
	staged.input.Store(&original)
	staged.live.Store(&original)
	observer := NewOAuth(connectorOrigin, f.a.repo, staged, rand.Reader)
	direct := auth.NewWithConfiguration(staged.Current)
	if _, err := f.db.Exec("CREATE TRIGGER unavailable_binding_write BEFORE UPDATE OF reason ON aaa_oauth_grants BEGIN SELECT RAISE(ABORT,'test_binding_write'); END"); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ owner, changed, old string }{{"owner", "first-replacement", connectorKey}, {"second", "second-replacement", secondKey}} {
		input := original
		input.ClientKeys = maps.Clone(original.ClientKeys)
		input.ClientKeys[test.owner] = config.Secret(test.changed)
		staged.input.Store(&input)
		rejectConnector(t, observer.Observe(ctx, f.log), "temporarily_unavailable")
		if role, owner := direct.Identity("Bearer " + test.changed); role != "client" || owner != test.owner {
			t.Fatal("valid direct reload blocked by OAuth failure")
		}
		if role, _ := direct.Identity("Bearer " + test.old); role != "unauthenticated" {
			t.Fatal("old direct key retained")
		}
	}
	if _, err := f.db.Exec("DROP TRIGGER unavailable_binding_write"); err != nil {
		t.Fatal(err)
	}
	// A sibling commits the second invalidation and creates a new binding
	// under the restored config before our retry. Its fresh salt must survive.
	f.keys.current = staged.Current()
	if err := f.b.Observe(ctx, f.log); err != nil {
		t.Fatal(err)
	}
	f.keys.current = &original
	replacement := f.issue(t, f.b, f.codeFor(t, secondKey))
	staged.input.Store(&original)
	if err := observer.Observe(ctx, f.log); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{first.AccessToken, second.AccessToken} {
		_, err := f.b.Access(ctx, f.log, token)
		rejectConnector(t, err, "invalid_token")
	}
	if _, err := observer.Access(ctx, f.log, replacement.AccessToken); err != nil {
		t.Fatal("sibling replacement incorrectly retired", err)
	}
	if role, owner := direct.Identity("Bearer " + connectorKey); role != "client" || owner != "owner" {
		t.Fatal("restored direct key inaccessible")
	}
}

func TestConnectorObservationBacklogFencesCachedAuthorization(t *testing.T) {
	f := newConnector(t)
	ctx := t.Context()
	issued := f.issue(t, f.a, f.code(t))
	original := f.keys.Current()
	cached, err := f.a.snapshot(ctx, f.log)
	if err != nil {
		t.Fatal(err)
	}
	authenticated, err := f.a.Access(ctx, f.log, issued.AccessToken)
	if err != nil {
		t.Fatal(err)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	// Simulate no SQLite reads while accepted key-file revisions keep
	// changing. None of these unrelated keys alters the valid cached grant.
	for i := range maxPendingOAuthObservations + 1 {
		cfg := *original
		cfg.ClientKeys = maps.Clone(original.ClientKeys)
		cfg.ClientKeys["other"] = config.Secret(strings.Repeat("x", i+1))
		f.keys.current = &cfg
		rejectConnector(t, f.a.Observe(canceled, f.log), "temporarily_unavailable")
	}
	f.keys.current = original
	rejectConnector(t, f.a.Observe(ctx, f.log), "temporarily_unavailable")
	_, err = f.a.Access(ctx, f.log, issued.AccessToken)
	rejectConnector(t, err, "temporarily_unavailable")
	if err = f.a.repo.OAuthTransaction(ctx, false, func(q *sqlite.OAuthTx) error { return f.a.guard(q, cached) }); err == nil {
		t.Fatal("cached authorization bypassed backlog fence")
	}
	if _, err = f.b.Access(ctx, f.log, issued.AccessToken); err != nil {
		t.Fatal("unaffected sibling grant retired", err)
	}
	broker := NewBroker(f.a.repo, rand.Reader, func() time.Time { return f.now }, nil)
	if _, err = broker.SubmitRequest(WithOAuthAccess(ctx, authenticated), f.log, "owner", "", admissionPrompt("stale-authorization")); !errors.Is(err, auth.ErrOAuthAccess) {
		t.Fatal("cached authorization reached admission", err)
	}

	if !strings.Contains(f.out.String(), "key_observation_backlog_saturated") {
		t.Fatal("missing repair diagnosis")
	}
}

func TestConnectorDeferredReadCannotRetireSiblingNewBinding(t *testing.T) {
	for _, tc := range []struct {
		name  string
		delta time.Duration
	}{{"later", time.Microsecond}, {"same_microsecond", 0}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newConnector(t)
			ctx := t.Context()
			const siblingKey = "key-later"
			old := f.issue(t, f.a, f.code(t))
			pending := f.code(t)
			// Cache the exact old row so it remains identifiable even when the
			// injected clock has not advanced between the binding and observation.
			if _, err := f.a.Access(ctx, f.log, old.AccessToken); err != nil {
				t.Fatal(err)
			}
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			rejectConnector(t, f.a.Observe(canceled, f.log), "temporarily_unavailable")
			if len(f.a.pending) != 0 {
				t.Fatal("unchanged config cancellation incorrectly queued")
			}
			original := *f.keys.Current()
			f.keys.set("replacement")
			rejectConnector(t, f.a.Observe(canceled, f.log), "temporarily_unavailable")
			if len(f.a.pending) != 1 {
				t.Fatal("changed config observation lost")
			}
			f.now = f.now.Add(tc.delta)
			restored := original
			restored.ClientKeys = maps.Clone(original.ClientKeys)
			restored.ClientKeys["later"] = siblingKey
			f.keys.current = &restored
			// The second broker can issue a binding on the restored/expanded
			// snapshot while the first broker's read is deferred. Keep both
			// Authorize and Consent on the sibling for this next connection.
			first := f.a
			f.a = f.b
			sibling := f.issue(t, f.b, f.codeFor(t, siblingKey))
			f.a = first
			if err := f.a.Observe(ctx, f.log); err != nil {
				t.Fatal(err)
			}
			if _, err := f.a.Access(ctx, f.log, sibling.AccessToken); err != nil {
				t.Fatal("deferred read retired newly linked sibling", err)
			}
			_, err := f.b.Access(ctx, f.log, old.AccessToken)
			rejectConnector(t, err, "invalid_token")
			_, err = f.b.Exchange(ctx, f.log, pending)
			rejectConnector(t, err, "invalid_grant")
		})
	}
}

func TestConnectorSuccessfulReadReconfirmsConfigAfterSiblingLinks(t *testing.T) {
	for _, tc := range []struct {
		name  string
		delta time.Duration
	}{{"later", time.Microsecond}, {"same_microsecond", 0}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newConnector(t)
			ctx := t.Context()
			const otherKey = "sibling-fixture"
			old := f.issue(t, f.a, f.code(t))
			pending := f.code(t)
			original := *f.keys.Current()
			stages := &stagedConnectorKeys{}
			stages.input.Store(&original)
			stages.live.Store(&original)
			observer := NewOAuth(connectorOrigin, f.a.repo, stages, rand.Reader)
			if _, err := observer.Access(ctx, f.log, old.AccessToken); err != nil {
				t.Fatal(err)
			}
			older := original
			older.ClientKeys = map[string]config.Secret{"owner": "replacement-key"}
			stages.input.Store(&older)
			var sibling OAuthTokens
			stages.afterRefresh = func() {
				f.now = f.now.Add(tc.delta)
				latest := original
				latest.ClientKeys = maps.Clone(original.ClientKeys)
				latest.ClientKeys["sibling"] = otherKey
				f.keys.current = &latest
				first := f.a
				f.a = f.b
				sibling = f.issue(t, f.b, f.codeFor(t, otherKey))
				f.a = first
				stages.input.Store(&latest)
			}
			if err := observer.Observe(ctx, f.log); err != nil {
				t.Fatal(err)
			}
			if _, err := observer.Access(ctx, f.log, sibling.AccessToken); err != nil {
				t.Fatal("successful read applied older config to new sibling", err)
			}
			_, err := f.b.Access(ctx, f.log, old.AccessToken)
			rejectConnector(t, err, "invalid_token")
			_, err = f.b.Exchange(ctx, f.log, pending)
			rejectConnector(t, err, "invalid_grant")
		})
	}
}

func TestOAuthOriginRetryInvalidationAfterRestore(t *testing.T) {
	f := newConnector(t)
	ctx := t.Context()
	issued := f.issue(t, f.a, f.code(t))
	pending := f.code(t)
	observer := NewOAuth("", f.a.repo, &f.keys, rand.Reader)
	if err := observer.Observe(ctx, f.log); err != nil {
		t.Fatal(err)
	}
	f.keys.set("replacement")
	if _, err := f.db.Exec("CREATE TRIGGER block_key_change BEFORE UPDATE OF reason ON aaa_oauth_grants BEGIN SELECT RAISE(ABORT,'test_key_change'); END"); err != nil {
		t.Fatal(err)
	}
	f.keys.current.MCPOAuth.Origin = connectorOrigin
	_, _, err := observer.ConfiguredIssuer(ctx, f.log)
	rejectConnector(t, err, "temporarily_unavailable")
	f.keys.set(connectorKey)
	f.keys.current.MCPOAuth.Origin = connectorOrigin
	_, _, err = observer.ConfiguredIssuer(ctx, f.log)
	rejectConnector(t, err, "temporarily_unavailable")
	if _, err = f.db.Exec("DROP TRIGGER block_key_change"); err != nil {
		t.Fatal(err)
	}
	origin, active, err := observer.ConfiguredIssuer(ctx, f.log)
	if err != nil || origin != connectorOrigin || active.oauthObserver != observer.oauthObserver || active.pendingFence.Load() {
		t.Fatal("activation lost the observer or failed to reconcile", err)
	}
	_, err = active.Access(ctx, f.log, issued.AccessToken)
	rejectConnector(t, err, "invalid_token")
	_, err = f.b.Access(ctx, f.log, issued.AccessToken)
	rejectConnector(t, err, "invalid_token")
	_, err = f.b.Exchange(ctx, f.log, pending)
	rejectConnector(t, err, "invalid_grant")
	if !strings.Contains(f.out.String(), "binding_invalidation_pending") || !strings.Contains(f.out.String(), "key_changed") {
		t.Fatal("missing diagnostic trail")
	}
}
