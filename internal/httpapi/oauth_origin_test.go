package httpapi

import (
	"crypto/rand"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/markhuangai/AaA-muse-ai/internal/auth"
	"github.com/markhuangai/AaA-muse-ai/internal/config"
	"github.com/markhuangai/AaA-muse-ai/internal/diagnostics"
	"github.com/markhuangai/AaA-muse-ai/internal/service"
)

func unpinnedHandler(t *testing.T, f *oauthFixture) *Handler {
	t.Helper()
	cfg, err := config.Load(os.ReadFile, os.LookupEnv, f.path)
	if err != nil || cfg.MCPOAuth.Origin != "" {
		t.Fatal("expected disabled fixture", err)
	}
	h := *f.Handler
	h.oauth = nil
	h.ClientKeys = config.NewClientKeyFile(f.path, os.LookupEnv, cfg)
	h.Authority = auth.NewWithConfiguration(h.ClientKeys.Current)
	h.Portal = service.NewPortal(h.Authority, rand.Reader, h.Now)
	if err := h.Portal.ConfigureBrowser(t.Context(), h.Logger, f.repo, string(cfg.Portal.Password)); err != nil {
		t.Fatal(err)
	}
	h.ConfigureOAuth("", service.NewOAuth("", f.repo, h.ClientKeys, rand.Reader))
	h.InitMCP()
	return &h
}

func removeFixtureOrigin(t *testing.T, f *oauthFixture) {
	t.Helper()
	data, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.path, []byte(strings.Split(string(data), "mcp-oauth:")[0]), 0600); err != nil {
		t.Fatal(err)
	}
	f.Handler = unpinnedHandler(t, f)
	f.Service.UseConfiguration(f.ClientKeys.Current)
}

func enableRequest(cookie *http.Cookie, origin string) *http.Request {
	r := httptest.NewRequest("POST", origin+oauthEnable, strings.NewReader(`{"origin":"`+origin+`"}`))
	r.AddCookie(cookie)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(portalOperationHeader, "confirm-address")
	r.Header.Set("Origin", origin)
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	return r
}

func browserCookie(t *testing.T, h *Handler) *http.Cookie {
	t.Helper()
	w := portalHTTP(h, "POST", "/api/v1/portal/login", "", `{"password":"portal-private-sentinel","remember_me":false}`, map[string]string{portalOperationHeader: "sign-in", "Origin": testIssuer, "Sec-Fetch-Site": "same-origin"})
	if w.Code != 200 || len(w.Result().Cookies()) != 1 {
		t.Fatal("login failed", w.Code)
	}
	return w.Result().Cookies()[0]
}

func TestOAuthOriginBrowserBoundary(t *testing.T) {
	f := newOAuthFixture(t)
	removeFixtureOrigin(t, f)
	cookie := browserCookie(t, f.Handler)
	bearer := portalLogin(t, f.Handler).Token
	f.secrets = append(f.secrets, cookie.Value, bearer, "rejected-body-canary")
	for _, tc := range []struct {
		header, value string
		status        int
	}{
		{"Origin", "", 403}, {"Origin", "null", 403}, {"Origin", "https://other.test", 403},
		{"Sec-Fetch-Site", "cross-site", 403}, {portalOperationHeader, "", 403}, {portalOperationHeader, "bad value", 400},
		{"Cookie", "", 401}, {"Authorization", "Bearer " + bearer, 401}, {"Authorization", "Bearer " + testKey, 401},
		{"Content-Type", "text/plain", 415},
	} {
		r := enableRequest(cookie, testIssuer)
		if tc.value == "" {
			r.Header.Del(tc.header)
		} else {
			r.Header.Set(tc.header, tc.value)
		}
		f.send(r, tc.status)
	}
	for name, status := range map[string]int{"Origin": 403, "Cookie": 401, "Sec-Fetch-Site": 403, portalOperationHeader: 400, "Content-Type": 415} {
		r := enableRequest(cookie, testIssuer)
		r.Header.Add(name, r.Header.Get(name))
		f.send(r, status)
	}
	r := enableRequest(cookie, testIssuer)
	r.Host = "other.test"
	r.Header.Set("X-Forwarded-Host", "example.com")
	f.send(r, 403)
	for _, body := range []string{`{}`, `{"origin":"http://insecure.test"}`, `{"origin":"https://example.com","extra":"rejected-body-canary"}`, `{"origin":"https://example.com","origin":"https://example.com"}`, `{"origin":"https://example.com/"}`} {
		r := enableRequest(cookie, testIssuer)
		r.Body = httptest.NewRequest("POST", "/", strings.NewReader(body)).Body
		f.send(r, 400)
	}
	r = enableRequest(cookie, testIssuer)
	r.Body = httptest.NewRequest("POST", "/", strings.NewReader(strings.Repeat("x", 1025))).Body
	f.send(r, 413)
	for _, target := range []string{oauthEnable + "?", oauthEnable + "?q=1", oauthConnections + "/%65nable"} {
		r = enableRequest(cookie, testIssuer)
		r.URL = httptest.NewRequest("POST", target, nil).URL
		f.send(r, 400)
	}
	r = enableRequest(cookie, testIssuer)
	r.Method = "GET"
	f.send(r, 405)
	f.send(httptest.NewRequest("GET", oauthMetadata, nil), 404)
	if c, err := config.Load(os.ReadFile, os.LookupEnv, f.path); err != nil || c.MCPOAuth.Origin != "" {
		t.Fatal("unconfirmed write")
	}
	r = enableRequest(cookie, testIssuer)
	r.Header.Set("X-Forwarded-Host", "other.test")
	f.send(r, 204)
	f.send(enableRequest(cookie, testIssuer), 204)
	f.send(enableRequest(cookie, "https://other.test"), 409)
	if w := f.send(httptest.NewRequest("GET", oauthMetadata, nil), 200); !strings.Contains(w.Body.String(), testIssuer) {
		t.Fatal("wrong issuer")
	}
	if w := portalHTTP(f.Handler, "GET", "/api/v1/portal/settings", bearer, "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), testIssuer) {
		t.Fatal("stale settings", w.Code)
	}
	if !strings.Contains(f.out.String(), "portal.oauth_origin_saved") || !strings.Contains(f.out.String(), "portal.oauth_origin_rejected") {
		t.Fatal("missing outcomes")
	}
	f.privateEvidence()
}

func TestOAuthOriginImmediateSiblingAndPriorGrants(t *testing.T) {
	f := newOAuthFixture(t)
	c := f.registerClient("none", testCallback)
	old, refresh := f.exchange(c, f.issue(c))
	f.send(c.request(oauthRevoke, url.Values{"token": {refresh}}), 200)
	valid, _ := f.exchange(c, f.issue(c))
	removeFixtureOrigin(t, f)
	sibling := unpinnedHandler(t, f)
	sibling.Logger = slog.New(slog.DiscardHandler)
	cookie := browserCookie(t, f.Handler)
	f.send(oauthMCPRequest(valid, listMCPTools), 401)
	f.send(oauthMCPRequest(testKey, listMCPTools), 200)
	f.send(enableRequest(cookie, testIssuer), 204)
	done := make(chan bool, 8)
	for i := range 8 {
		go func() {
			w := httptest.NewRecorder()
			if i%2 == 0 {
				sibling.ServeHTTP(w, httptest.NewRequest("GET", oauthResource, nil))
				done <- w.Code == 200 && strings.Contains(w.Body.String(), testIssuer+mcpRoute)
			} else {
				sibling.ServeHTTP(w, oauthMCPRequest(valid, listMCPTools))
				done <- w.Code == 200 && strings.Count(w.Body.String(), `"securitySchemes"`) == 5
			}
		}()
	}
	for range 8 {
		if !<-done {
			t.Error("inconsistent first-request catalog")
		}
	}
	f.send(oauthMCPRequest(old, listMCPTools), 401)
	f.send(oauthMCPRequest(valid, listMCPTools), 200)
	f.now = f.now.Add(16 * time.Minute)
	f.send(oauthMCPRequest(valid, listMCPTools), 401)
}

func TestOAuthOriginOperatorPinAndUnavailableFile(t *testing.T) {
	f := newOAuthFixture(t)
	c := f.registerClient("none", testCallback)
	token, _ := f.exchange(c, f.issue(c))
	removeFixtureOrigin(t, f)
	raw, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.path, []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	f.send(httptest.NewRequest("GET", oauthMetadata, nil), 503)
	f.send(oauthMCPRequest("", listMCPTools), 503)
	f.send(oauthMCPRequest(testKey, listMCPTools), 200)
	if err := os.WriteFile(f.path, append(raw, []byte("mcp-oauth:\n  origin: https://alias.test\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	r := oauthMCPRequest(token, listMCPTools)
	r.Host = "alias.test"
	f.send(r, 401)
	f.send(httptest.NewRequest("GET", oauthMetadata, nil), 400)
	f.send(httptest.NewRequest("GET", "https://alias.test"+oauthMetadata, nil), 200)
}

func TestOAuthOriginSaveOutcomes(t *testing.T) {
	f := newOAuthFixture(t)
	removeFixtureOrigin(t, f)
	cookie := browserCookie(t, f.Handler)
	f.secrets = append(f.secrets, cookie.Value, f.path)
	var failRename, failSync bool
	file := config.NewClientKeyFileWithPersistence(f.path, os.LookupEnv, *f.ClientKeys.Current(), func(from, to string) error {
		if failRename {
			return syscall.EROFS
		}
		return os.Rename(from, to)
	}, func(dir *os.File) error {
		if failSync {
			return syscall.EIO
		}
		return dir.Sync()
	})
	f.ConfigureOAuth("", service.NewOAuth("", f.repo, file, rand.Reader))
	f.Service.UseConfiguration(file.Current)
	check := func(code, stage, cause, outcome string, visible bool) {
		t.Helper()
		w := f.send(enableRequest(cookie, testIssuer), 503)
		var body map[string]string
		if json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body) != 1 || body["error"] != code {
			t.Fatalf("expected safe %s response", code)
		}
		for _, event := range capturedHTTP(t, f.capture) {
			if event["request_id"] == w.Header().Get("X-Request-Id") && event["msg"] == "portal.oauth_origin_failed" &&
				event["level"] == "ERROR" && event["stage"] == stage && event["cause"] == cause &&
				event["visible"] == visible && event["outcome"] == outcome {
				return
			}
		}
		t.Fatalf("missing %s diagnostic", stage)
	}
	f.ClientKeys = nil
	check("oauth_origin_unavailable", "configuration", "oauth_dependencies_unavailable", "failed", false)
	f.ClientKeys = file
	failRename = true
	check("oauth_origin_save_failed", "replace", syscall.EROFS.Error(), "failed", false)
	f.send(httptest.NewRequest("GET", oauthMetadata, nil), 404)
	failRename, failSync = false, true
	for range 2 {
		check("oauth_origin_save_uncertain", "sync_directory", syscall.EIO.Error(), "uncertain", true)
		w := f.send(httptest.NewRequest("GET", oauthMetadata, nil), 200)
		if !strings.Contains(w.Body.String(), testIssuer) {
			t.Fatal("visible issuer missing")
		}
	}
	failSync = false
	f.send(enableRequest(cookie, testIssuer), 204)
	f.privateEvidence()
}

func TestOAuthOriginValidationDuringReloadFailure(t *testing.T) {
	f := newOAuthFixture(t)
	removeFixtureOrigin(t, f)
	cookie := browserCookie(t, f.Handler)
	raw, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.path, []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}

	bad := enableRequest(cookie, testIssuer)
	bad.Body = httptest.NewRequest("POST", "/", strings.NewReader("{")).Body
	f.send(bad, 400)
	duplicate := enableRequest(cookie, testIssuer)
	duplicate.Header.Add(portalOperationHeader, "second")
	f.send(duplicate, 400)
	mismatch := enableRequest(cookie, testIssuer)
	mismatch.Header.Set("Origin", "https://other.test")
	f.send(mismatch, 403)
	w := f.send(enableRequest(cookie, testIssuer), 503)
	if strings.TrimSpace(w.Body.String()) != `{"error":"oauth_origin_save_failed"}` {
		t.Fatal("invalid file did not reach serialized save")
	}
	if data, err := os.ReadFile(f.path); err != nil || string(data) != "invalid" {
		t.Fatal("invalid source changed")
	}

	checkRead := func(operation, event string, status int) {
		t.Helper()
		r := httptest.NewRequest("GET", testIssuer+oauthConnections, nil)
		r.AddCookie(cookie)
		r.Header.Set(portalOperationHeader, operation)
		read := f.send(r, status)
		export := portalHTTP(f.Handler, "GET", "/api/v1/admin/diagnostics/export?operation_id="+operation, "admin-private-sentinel", "", nil)
		decoder := json.NewDecoder(export.Body)
		var metadata diagnostics.Metadata
		if export.Code != 200 || decoder.Decode(&metadata) != nil || !metadata.Complete || len(metadata.Omissions) != 0 {
			t.Fatal("incomplete activation export")
		}
		var payload strings.Builder
		for decoder.More() {
			var row diagnostics.Record
			if decoder.Decode(&row) != nil {
				t.Fatal("invalid export record")
			}
			if row.Event == event && row.RequestID == read.Header().Get("X-Request-Id") {
				payload.Write(mustDecode(t, row.Data))
			}
		}
		var fields map[string]any
		if json.Unmarshal([]byte(payload.String()), &fields) != nil || fields["version"] != f.Service.Build().Version ||
			fields["operation_id"] != operation || fields["portal_session_id"] == nil || fields["portal_session_id"] == "" ||
			fields["source"] != "shared_config" || (status == 503 && fields["visible"] != false) {
			t.Fatal("missing correlated activation evidence", event)
		}
	}
	checkRead("invalid-source", "portal.oauth_origin_failed", 503)
	if err := os.WriteFile(f.path, append(raw, []byte("mcp-oauth:\n  origin: "+testIssuer+"\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	checkRead("repaired-source", "oauth.configured", 200)
}
