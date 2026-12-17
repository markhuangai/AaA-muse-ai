package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/markhuangai/AaA-muse-ai/internal/auth"
	"github.com/markhuangai/AaA-muse-ai/internal/config"
	"github.com/markhuangai/AaA-muse-ai/internal/diagnostics"
	"github.com/markhuangai/AaA-muse-ai/internal/media"
	"github.com/markhuangai/AaA-muse-ai/internal/service"
	"github.com/markhuangai/AaA-muse-ai/internal/sqlite"
)

const (
	testIssuer   = "https://example.com"
	testCallback = "https://chatgpt.com/connector_platform_oauth_redirect"
	testKey      = "client-private-sentinel"
	testState    = "state-private-sentinel +&="
)

type oauthFixture struct {
	*Handler
	t       *testing.T
	now     time.Time
	out     *bytes.Buffer
	capture *diagnostics.Store
	secrets []string
	path    string
	dbPath  string
	repo    *sqlite.Repository
}

func newOAuthFixture(t *testing.T) *oauthFixture {
	t.Helper()
	h, _, out, store := portalHTTPFixture(t)
	f := &oauthFixture{Handler: h, t: t, now: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC), out: out, capture: store}
	h.Now = func() time.Time { return f.now }
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	f.path = filepath.Join(dir, "config.yaml")
	data := []byte("management:\n  key: admin-private-sentinel\ncontrol-portal:\n  password: portal-private-sentinel\nclient-keys:\n  client: " + testKey + "\nmcp-oauth:\n  origin: " + testIssuer + "\n")
	if err := os.WriteFile(f.path, data, 0600); err != nil {
		t.Fatal(err)
	}
	settings, err := config.Parse(data, os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	h.ClientKeys = config.NewClientKeyFile(f.path, os.LookupEnv, settings)
	h.Authority = auth.NewWithConfiguration(h.ClientKeys.Current)
	h.Portal = service.NewPortal(h.Authority, rand.Reader, h.Now)
	state := filepath.Join(dir, "state")
	if err := os.Mkdir(state, 0700); err != nil {
		t.Fatal(err)
	}
	f.dbPath = filepath.Join(state, "broker.sqlite3")
	repo, err := sqlite.OpenWithClock(t.Context(), f.dbPath, h.Now)
	if err != nil {
		t.Fatal(err)
	}
	f.repo = repo
	t.Cleanup(repo.Close)
	if err := repo.Bootstrap(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.Broker = service.NewBroker(repo, rand.Reader, h.Now, nil)
	h.Broker.Media = media.New(t.TempDir())
	h.EnableOAuth(testIssuer, service.NewOAuth(testIssuer, repo, h.ClientKeys, rand.Reader))
	h.CheckOAuthCredential = func(ctx context.Context, value string) (bool, error) {
		return service.OAuthCredentialCollision(ctx, repo, value)
	}
	h.InitMCP()
	return f
}

func (f *oauthFixture) send(r *http.Request, want int) *httptest.ResponseRecorder {
	f.t.Helper()
	w := httptest.NewRecorder()
	f.ServeHTTP(w, r)
	if w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
		f.t.Fatalf("%s %s: status %d, want %d, or missing no-store", r.Method, r.URL.Path, w.Code, want)
	}
	return w
}

func formRequest(path, body string) *http.Request {
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return r
}

func dcrRequest(body string) *http.Request {
	r := httptest.NewRequest("POST", oauthRegister, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	return r
}

type oauthRegistration struct{ id, secret, method, redirect string }

func (f *oauthFixture) registerClient(method, redirect string) oauthRegistration {
	f.t.Helper()
	body := `{"redirect_uris":["` + redirect + `"],"client_name":"unverified-label","token_endpoint_auth_method":"` + method + `"}`
	w := f.send(dcrRequest(body), 201)
	var data map[string]any
	if json.Unmarshal(w.Body.Bytes(), &data) != nil || data["client_id"] == nil || data["token_endpoint_auth_method"] != method ||
		data["client_name"] != nil {
		f.t.Fatal("registration metadata mismatch")
	}
	secret, _ := data["client_secret"].(string)
	if method == "none" {
		if secret != "" || data["client_secret_expires_at"] != nil {
			f.t.Fatal("public client received a secret")
		}
	} else if !auth.ValidToken(secret, auth.OAuthSecretPrefix) || data["client_secret_expires_at"] != float64(0) {
		f.t.Fatal("confidential client did not receive numeric zero expiry")
	}
	f.secrets = append(f.secrets, secret)
	return oauthRegistration{data["client_id"].(string), secret, method, redirect}
}
func (c oauthRegistration) request(path string, values url.Values) *http.Request {
	if c.method != "client_secret_basic" {
		values.Set("client_id", c.id)
	}
	if c.method == "client_secret_post" {
		values.Set("client_secret", c.secret)
	}
	r := formRequest(path, values.Encode())
	if c.method == "client_secret_basic" {
		r.SetBasicAuth(c.id, c.secret)
	}
	return r
}

func (c oauthRegistration) authorization(verifier string) url.Values {
	sum := sha256.Sum256([]byte(verifier))
	return url.Values{"client_id": {c.id}, "redirect_uri": {c.redirect}, "state": {testState},
		"response_type": {"code"}, "scope": {"mcp offline_access"}, "resource": {testIssuer + mcpRoute},
		"code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}}
}

func (f *oauthFixture) consentForm(c oauthRegistration, verifier string) (url.Values, *http.Cookie) {
	f.t.Helper()
	query := c.authorization(verifier)
	w := f.send(httptest.NewRequest("GET", oauthAuthorize+"?"+query.Encode(), nil), 200)
	page := w.Body.String()
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || !cookies[0].Secure || cookies[0].SameSite != http.SameSiteStrictMode ||
		cookies[0].Name != oauthConsentCookie || cookies[0].Path != "/" || cookies[0].MaxAge != 600 ||
		!strings.Contains(w.Header().Get("Content-Security-Policy"), "form-action 'self' "+c.redirect) ||
		w.Header().Get("Referrer-Policy") != "no-referrer" || !strings.Contains(page, c.redirect) ||
		!strings.Contains(page, `type="password"`) || strings.Contains(page, "unverified-label") {
		f.t.Fatal("consent protections or disclosure missing")
	}
	values := url.Values{"key": {testKey}, "decision": {"allow"}}
	for _, name := range []string{"flow_id", "csrf"} {
		match := regexp.MustCompile(`name="` + name + `" value="([^"]+)"`).FindStringSubmatch(page)
		if match == nil {
			f.t.Fatal("missing hidden control", name)
		}
		values.Set(name, match[1])
	}
	f.secrets = append(f.secrets, query.Get("code_challenge"), verifier, values.Get("csrf"), cookies[0].Value, testKey, testState, "state-private-sentinel")
	return values, cookies[0]
}

func consentPost(fields url.Values, cookie *http.Cookie) *http.Request {
	r := formRequest(oauthAuthorize, fields.Encode())
	r.Header.Set("Origin", testIssuer)
	r.AddCookie(cookie)
	return r
}
func (f *oauthFixture) finish(c oauthRegistration, fields url.Values, cookie *http.Cookie, wantError string) string {
	f.t.Helper()
	w := f.send(consentPost(fields, cookie), 303)
	u, err := url.Parse(w.Header().Get("Location"))
	if err != nil || "https://"+u.Host+u.Path != c.redirect || u.Query().Get("state") != testState ||
		u.Query().Get("iss") != testIssuer || u.Query().Get("error") != wantError ||
		(wantError == "") != (u.Query().Get("code") != "") || w.Body.Len() != 0 {
		f.t.Fatal("unsafe consent redirect")
	}
	code := u.Query().Get("code")
	f.secrets = append(f.secrets, code)
	return code
}
func (f *oauthFixture) issue(c oauthRegistration) url.Values {
	f.t.Helper()
	verifier := strings.Repeat("v", 43)
	fields, cookie := f.consentForm(c, verifier)
	code := f.finish(c, fields, cookie, "")
	f.send(consentPost(fields, cookie), 400)
	return url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier},
		"resource": {testIssuer + mcpRoute}, "redirect_uri": {c.redirect}}
}

func (f *oauthFixture) exchange(c oauthRegistration, v url.Values) (string, string) {
	f.t.Helper()
	w := f.send(c.request(oauthToken, v), 200)
	var tokens map[string]any
	if json.Unmarshal(w.Body.Bytes(), &tokens) != nil || tokens["token_type"] != "Bearer" || tokens["scope"] != "mcp offline_access" ||
		tokens["expires_in"] != float64(900) || w.Header().Get("Pragma") != "no-cache" {
		f.t.Fatal("bad token response")
	}
	access, _ := tokens["access_token"].(string)
	refresh, _ := tokens["refresh_token"].(string)
	if !auth.ValidToken(access, auth.OAuthAccessPrefix) || !auth.ValidToken(refresh, auth.OAuthRefreshPrefix) {
		f.t.Fatal("bad issued credentials")
	}
	f.secrets = append(f.secrets, access, refresh)
	return access, refresh
}
func (f *oauthFixture) privateEvidence() {
	f.t.Helper()
	events, err := json.Marshal(capturedHTTP(f.t, f.capture))
	if err != nil {
		f.t.Fatal(err)
	}
	for _, secret := range f.secrets {
		if secret != "" && (bytes.Contains(events, []byte(secret)) || strings.Contains(f.out.String(), secret)) {
			f.t.Fatal("sensitive OAuth material appeared in diagnostics")
		}
	}
	if !bytes.Contains(events, []byte("oauth.exchange")) || !bytes.Contains(events, []byte("credentials_omitted")) ||
		strings.Contains(f.out.String(), "oauth.exchange") {
		f.t.Fatal("unsafe capture or wrong severity filtering")
	}
}
