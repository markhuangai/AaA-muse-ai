package service

import (
	"bytes"
	"crypto/rand"
	"errors"
	"testing"
)

func requireOAuthServiceUnavailable(t *testing.T, err error) {
	t.Helper()
	var problem *OAuthError
	if !errors.As(err, &problem) || problem.Code != "temporarily_unavailable" || problem.Status != 503 {
		t.Fatalf("OAuth operation returned %v; want OAuth 503", err)
	}
}

func requireOAuthRecoveryRows(t *testing.T, f *connectorFixture, query string, want int) {
	t.Helper()
	var got int
	if err := f.db.QueryRowContext(t.Context(), query).Scan(&got); err != nil || got != want {
		t.Fatalf("persistent row count = %d, %v; want %d", got, err, want)
	}
}

func TestOAuthRegistrationRandomFailureDoesNotPersistClient(t *testing.T) {
	f := newConnector(t)
	const count = "SELECT count(*) FROM aaa_oauth_clients"
	for _, tc := range []struct {
		name  string
		bytes int
	}{{"identifier", 0}, {"client secret", 16}} {
		t.Run(tc.name, func(t *testing.T) {
			f.a.random = bytes.NewReader(make([]byte, tc.bytes))
			client, err := f.a.Register(t.Context(), f.log, []string{connectorCallback}, "")
			requireOAuthServiceUnavailable(t, err)
			if client != (OAuthClient{}) {
				t.Fatal("failed registration exposed client fields")
			}
			requireOAuthRecoveryRows(t, f, count, 1)
		})
	}
	f.a.random = rand.Reader
	client, err := f.a.Register(t.Context(), f.log, []string{connectorCallback}, "")
	if err != nil || client.ID == "" || client.Secret == "" || client.Method != "client_secret_basic" {
		t.Fatalf("default confidential registration did not recover: %v", err)
	}
	requireOAuthRecoveryRows(t, f, count, 2)
}

func TestOAuthAuthorizeRandomFailureDoesNotPersistPartialFlow(t *testing.T) {
	f := newConnector(t)
	const count = "SELECT count(*) FROM aaa_oauth_flows"
	for _, tc := range []struct {
		name  string
		bytes int
	}{{"flow identifier", 0}, {"browser session", 16}, {"CSRF", 48}} {
		t.Run(tc.name, func(t *testing.T) {
			f.a.random = bytes.NewReader(make([]byte, tc.bytes))
			page, err := f.a.Authorize(t.Context(), f.log, f.request())
			requireOAuthServiceUnavailable(t, err)
			if page.FlowID != "" || page.Cookie != "" || page.CSRF != "" {
				t.Fatal("failed authorization exposed flow credentials")
			}
			requireOAuthRecoveryRows(t, f, count, 0)
		})
	}
	f.a.random = rand.Reader
	page := f.start(t)
	if page.FlowID == "" || page.Cookie == "" || page.CSRF == "" {
		t.Fatal("retry did not establish a complete flow")
	}
	requireOAuthRecoveryRows(t, f, count, 1)
}

func TestOAuthConsentRandomFailureLeavesFlowAvailable(t *testing.T) {
	f := newConnector(t)
	page := f.start(t)
	f.b.random = bytes.NewReader(nil)
	out, err := f.b.Consent(t.Context(), f.log, page.FlowID, page.Cookie, page.CSRF, connectorKey, true)
	requireOAuthServiceUnavailable(t, err)
	if out != (OAuthRedirect{}) {
		t.Fatal("failed consent returned a redirect or code")
	}
	requireOAuthRecoveryRows(t, f, "SELECT count(*) FROM aaa_oauth_codes", 0)
	requireOAuthRecoveryRows(t, f, "SELECT count(*) FROM aaa_oauth_bindings", 0)
	f.b.random = rand.Reader
	out, err = f.b.Consent(t.Context(), f.log, page.FlowID, page.Cookie, page.CSRF, connectorKey, true)
	if err != nil || out.Code == "" || out.RedirectURI != connectorCallback || out.Error != "" {
		t.Fatalf("retry of the original consent did not issue a code: %v", err)
	}
	requireOAuthRecoveryRows(t, f, "SELECT count(*) FROM aaa_oauth_codes", 1)
}

func TestOAuthGeminiRegistrationAllowsDistinctCallbacks(t *testing.T) {
	f := newConnector(t)
	const (
		first  = "https://oauth-redirect.googleusercontent.com/r/fixture-project"
		second = "https://oauth-redirect.googleusercontent.com/a/fixture-project"
	)
	ctx := t.Context()
	client, err := f.a.Register(ctx, f.log, []string{first, second}, "none")
	if err != nil || client.ID == "" || client.Secret != "" || client.Method != "none" {
		t.Fatalf("public Gemini registration failed: %v", err)
	}
	for _, dest := range []string{first, second} {
		req := f.request()
		req.ClientID, req.RedirectURI, req.Scope = client.ID, dest, ""
		page, err := f.b.Authorize(ctx, f.log, req)
		if err != nil || page.Destination != dest || page.Scope != "mcp" {
			t.Fatalf("registered Gemini callback did not begin consent: %v", err)
		}
	}
	_, err = f.a.Register(ctx, f.log, []string{first, first}, "none")
	rejectConnector(t, err, "invalid_redirect_uri")
	requireOAuthRecoveryRows(t, f, "SELECT count(*) FROM aaa_oauth_clients", 2)
}

// Move an isolated fixture table out of view to exercise real SQLite read/write
// errors, without changing a production database or substituting a fake store.
func moveOAuthFixtureTable(t *testing.T, f *connectorFixture, statement string) {
	t.Helper()
	if _, err := f.db.ExecContext(t.Context(), statement); err != nil {
		t.Fatalf("fixture schema change: %v", err)
	}
}

func TestOAuthFlowStoreUnavailableAndRecovers(t *testing.T) {
	f := newConnector(t)
	ctx := t.Context()
	page := f.start(t)
	moveOAuthFixtureTable(t, f, "ALTER TABLE aaa_oauth_flows RENAME TO fixture_flows_offline")
	client, err := f.a.Register(ctx, f.log, []string{connectorCallback}, "none")
	requireOAuthServiceUnavailable(t, err)
	if client != (OAuthClient{}) {
		t.Fatal("client registration reported success during store failure")
	}
	failedPage, err := f.a.Authorize(ctx, f.log, f.request())
	requireOAuthServiceUnavailable(t, err)
	if failedPage.FlowID != "" || failedPage.Cookie != "" || failedPage.CSRF != "" {
		t.Fatal("authorization reported a usable flow during store failure")
	}
	failedConsent, err := f.b.Consent(ctx, f.log, page.FlowID, page.Cookie, page.CSRF, connectorKey, true)
	requireOAuthServiceUnavailable(t, err)
	if failedConsent != (OAuthRedirect{}) {
		t.Fatal("consent returned a result without its durable flow")
	}
	moveOAuthFixtureTable(t, f, "ALTER TABLE fixture_flows_offline RENAME TO aaa_oauth_flows")
	requireOAuthRecoveryRows(t, f, "SELECT count(*) FROM aaa_oauth_clients", 1)
	out, err := f.b.Consent(ctx, f.log, page.FlowID, page.Cookie, page.CSRF, connectorKey, true)
	if err != nil || out.Code == "" || out.Error != "" {
		t.Fatalf("original consent did not recover: %v", err)
	}
}

func TestOAuthGrantStoreUnavailableDoesNotClaimSuccess(t *testing.T) {
	f := newConnector(t)
	ctx := t.Context()
	request := f.code(t)
	issued := f.issue(t, f.a, request)
	before := f.one(t)
	moveOAuthFixtureTable(t, f, "ALTER TABLE aaa_oauth_grants RENAME TO fixture_grants_offline")
	access, err := f.a.Access(ctx, f.log, issued.AccessToken)
	requireOAuthServiceUnavailable(t, err)
	if access.GrantID != "" {
		t.Fatal("access granted during store failure")
	}
	rows, err := f.b.List(ctx, f.log)
	requireOAuthServiceUnavailable(t, err)
	if rows != nil {
		t.Fatal("the portal received an authoritative list during store failure")
	}
	tokens, err := f.b.Exchange(ctx, f.log, f.refresh(issued.RefreshToken))
	requireOAuthServiceUnavailable(t, err)
	if tokens != (OAuthTokens{}) {
		t.Fatal("refresh returned tokens during store failure")
	}
	requireOAuthServiceUnavailable(t, f.a.Disconnect(ctx, f.log, before.ID))
	requireOAuthServiceUnavailable(t, f.b.Revoke(ctx, f.log, request, issued.AccessToken))
	moveOAuthFixtureTable(t, f, "ALTER TABLE fixture_grants_offline RENAME TO aaa_oauth_grants")
	if restored, err := f.a.Access(ctx, f.log, issued.AccessToken); err != nil || restored.GrantID != before.ID {
		t.Fatalf("original grant did not recover: %v", err)
	}
	if err := f.b.Disconnect(ctx, f.log, before.ID); err != nil || f.one(t).Status != "revoked" {
		t.Fatalf("retry did not revoke exactly the original grant: %v", err)
	}
}

func TestOAuthInvalidExchangeInputsDoNotConsumeCredentials(t *testing.T) {
	f := newConnector(t)
	ctx := t.Context()
	code := f.code(t)
	for _, tc := range []struct {
		name, want string
		change     func(*OAuthTokenRequest)
	}{
		{"missing proof", "invalid_request", func(r *OAuthTokenRequest) { r.Verifier = "" }},
		{"unsupported grant", "unsupported_grant_type", func(r *OAuthTokenRequest) { r.GrantType = "client_credentials" }},
		{"unsupported scope", "invalid_scope", func(r *OAuthTokenRequest) { r.Scope = "profile" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := code
			tc.change(&request)
			out, err := f.a.Exchange(ctx, f.log, request)
			rejectConnector(t, err, tc.want)
			if out != (OAuthTokens{}) {
				t.Fatal("invalid request returned credentials")
			}
		})
	}
	issued := f.issue(t, f.a, code)
	refresh := f.refresh(issued.RefreshToken)
	for _, tc := range []struct {
		name, want string
		change     func(*OAuthTokenRequest)
	}{
		{"wrong resource", "invalid_target", func(r *OAuthTokenRequest) { r.Resource = "https://other.example/mcp" }},
		{"code-only field", "invalid_request", func(r *OAuthTokenRequest) { r.RedirectURI = connectorCallback }},
		{"scope change", "invalid_scope", func(r *OAuthTokenRequest) { r.Scope = "mcp" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := refresh
			tc.change(&request)
			out, err := f.b.Exchange(ctx, f.log, request)
			rejectConnector(t, err, tc.want)
			if out != (OAuthTokens{}) {
				t.Fatal("invalid refresh returned credentials")
			}
		})
	}
	rotated := f.issue(t, f.b, refresh)
	if rotated.RefreshToken == issued.RefreshToken {
		t.Fatal("valid retry did not rotate the original refresh token")
	}
}
