package httpapi

import (
	"context"
	"database/sql"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/markhuangai/AaA-muse-ai/internal/auth"
	"github.com/markhuangai/AaA-muse-ai/internal/config"
	"github.com/markhuangai/AaA-muse-ai/internal/service"
)

func TestOAuthCredentialNamespaceLegacyKeys(t *testing.T) {
	f := newOAuthFixture(t)
	c := f.registerClient("none", testCallback)
	access, _ := f.exchange(c, f.issue(c))
	unrelated := "ma_" + strings.Repeat("A", 43)
	cfg := *f.ClientKeys.Current()
	cfg.ClientKeys = map[string]config.Secret{"unrelated": config.Secret(unrelated), "client": testKey}
	if err := service.ValidateOAuthCredentialNamespaces(t.Context(), f.Logger, f.repo, &cfg); err != nil {
		t.Fatal("unused legacy namespace blocked startup")
	}
	// A preflight on a configuration created after issuance must reject the
	// collision even when this process has no OAuth endpoints enabled.
	cfg.ClientKeys["old-label"] = config.Secret(access)
	if err := service.ValidateOAuthCredentialNamespaces(t.Context(), f.Logger, f.repo, &cfg); err == nil {
		t.Fatal("startup accepted a conflicting issued credential")
	}
	h := *f.Handler
	h.Authority = auth.New(cfg)
	for _, enabled := range []bool{true, false} {
		if !enabled {
			h.oauth = nil
		}
		if w := portalHTTP(&h, "GET", "/v1/models", access, "", nil); w.Code != 401 {
			t.Fatal("known credential gained model-client role", enabled)
		}
		if w := portalHTTP(&h, "GET", "/v1/models", unrelated, "", nil); w.Code != 200 {
			t.Fatal("unused legacy credential lost direct role", enabled)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, oauthMCPRequest(access, listMCPTools))
		if w.Code != 401 {
			t.Fatal("known credential escaped MCP grant verification", enabled)
		}
	}
	h.CheckOAuthCredential = func(context.Context, string) (bool, error) { return false, context.Canceled }
	if w := portalHTTP(&h, "GET", "/v1/models", unrelated, "", nil); w.Code != 503 {
		t.Fatal("unverified shaped credential did not fail closed")
	}
	if w := portalHTTP(&h, "GET", "/v1/models", testKey, "", nil); w.Code != 200 {
		t.Fatal("unrelated direct-key authority regressed")
	}
	f.privateEvidence()
}

func TestOAuthConsentAcceptsLongEncodedManualKey(t *testing.T) {
	f := newOAuthFixture(t)
	c := f.registerClient("none", testCallback)
	// UTF-8 bytes admitted by the direct key syntax are tripled by URL encoding.
	key := strings.Repeat("é", 8192)
	// It is an operator-managed manual key, not a portal key-creation case.
	// Keep this fixture independent of directory-lock/ownership privileges.
	data, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	data = []byte(strings.Replace(string(data), "client-keys:\n", "client-keys:\n  long manual: "+key+"\n", 1))
	if err := os.WriteFile(f.path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if w := portalHTTP(f.Handler, "GET", "/v1/models", key, "", nil); w.Code != 200 {
		t.Fatalf("valid long manual key was not loaded for direct access: %d", w.Code)
	}
	fields, cookie := f.consentForm(c, strings.Repeat("v", 43))
	fields.Set("key", key)
	if len(fields.Encode()) <= oauthBodyLimit {
		t.Fatal("fixture did not exercise larger consent budget")
	}
	f.finish(c, fields, cookie, "")
	f.send(formRequest(oauthAuthorize, strings.Repeat("x", oauthConsentBodyLimit+1)), 413)
	f.secrets = append(f.secrets, key)
	f.privateEvidence()
}

func TestOAuthInsufficientScopeChallenge(t *testing.T) {
	f := newOAuthFixture(t)
	c := f.registerClient("none", testCallback)
	access, _ := f.exchange(c, f.issue(c))
	// Simulate a storage-side policy rejection. Normal issuance cannot create
	// an over/under-scoped access token.
	db, err := sql.Open("sqlite", f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.ExecContext(t.Context(), "UPDATE aaa_oauth_grants SET scope = 'other'"); err != nil {
		t.Fatal(err)
	}
	w := f.send(oauthMCPRequest(access, listMCPTools), 403)
	if !strings.Contains(w.Header().Get("WWW-Authenticate"), `error="insufficient_scope"`) ||
		!strings.Contains(w.Header().Get("WWW-Authenticate"), testIssuer+oauthResource) {
		t.Fatal("scope denial lacked discovery")
	}
	f.privateEvidence()
}
