package httpapi

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/markhuangai/AaA-muse-ai/internal/service"
	"github.com/markhuangai/AaA-muse-ai/internal/sqlite"
)

func oauthMCPRequest(token, body string) *http.Request {
	r := mcpRequest(body)
	if token == "" {
		r.Header.Del("Authorization")
	} else {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	return r
}

const listMCPTools = `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`

func TestOAuthDiscoveryAndAuthorizationBoundaries(t *testing.T) {
	off, _, _, _ := portalHTTPFixture(t)
	if w := portalHTTP(off, "GET", oauthMetadata, "", "", nil); w.Code != 404 {
		t.Fatal("discovery enabled by default")
	}
	if w := portalHTTP(off, "POST", mcpRoute, "", "", nil); w.Code != 401 || w.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Fatal("default direct-key challenge changed")
	}
	if w := portalHTTP(off, "GET", oauthConnections, portalLogin(t, off).Token, "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"endpoint":""`) {
		t.Fatal("disabled portal response")
	}
	f := newOAuthFixture(t)
	w := f.send(oauthMCPRequest("", listMCPTools), 401)
	if !strings.Contains(w.Header().Get("WWW-Authenticate"), `resource_metadata="`+testIssuer+oauthResource+`", scope="mcp"`) {
		t.Fatal("no discoverable challenge")
	}
	for _, route := range []string{oauthMetadata, oauthResource, oauthResourceRoot} {
		req := httptest.NewRequest("GET", route, nil)
		req.Header.Set("X-Forwarded-Host", "untrusted.invalid")
		w = f.send(req, 200)
		body := w.Body.String()
		if strings.Contains(body, "untrusted") || !strings.Contains(body, testIssuer) ||
			(route == oauthMetadata) != strings.Contains(body, "offline_access") {
			t.Fatal("metadata mismatch", route)
		}
		if route == oauthMetadata {
			for _, field := range []string{"registration_endpoint", "revocation_endpoint", "S256", "refresh_token", `"authorization_response_iss_parameter_supported":true`} {
				if !strings.Contains(body, field) {
					t.Fatal("missing discovery metadata", field)
				}
			}
		} else if !strings.Contains(body, testIssuer+mcpRoute) {
			t.Fatal("resource omitted /mcp")
		}
		f.send(httptest.NewRequest("OPTIONS", route, nil), 204)
		req.Host = "untrusted.invalid"
		f.send(req, 400)
	}
	f.send(httptest.NewRequest("GET", oauthToken, nil), 405)
	f.send(httptest.NewRequest("GET", oauthResource, strings.NewReader("data")), 400)
	f.send(httptest.NewRequest("POST", oauthRegister, nil), 415)
	f.send(dcrRequest(strings.Repeat("x", oauthBodyLimit+1)), 413)
	f.send(formRequest(oauthToken+"?grant_type=refresh_token", ""), 400)
	f.send(oauthMCPRequest("wrong", listMCPTools), 401)
	duplicate := oauthMCPRequest(testKey, listMCPTools)
	duplicate.Header.Add("Authorization", "Bearer ignored")
	f.send(duplicate, 400)
	f.send(oauthMCPRequest("malformed token", listMCPTools), 400)
	f.send(oauthMCPRequest(testKey, listMCPTools), 200)
	f.privateEvidence()
}

func TestOAuthConsentAndStrictParameters(t *testing.T) {
	f := newOAuthFixture(t)
	for _, bad := range []string{
		`{"redirect_uris":[],"redirect_uris":[]}`, `{"redirect_uris":["https://example.com"]}`,
		`{"redirect_uris":["` + testCallback + `#fragment"]}`, `{"redirect_uris":["` + testCallback + `","https://oauth-redirect.googleusercontent.com/r/id"]}`,
		`{"grant_types":["password"]}`, `{"scope":"management"}`, `{"response_types":["token"]}`,
		`{"token_endpoint_auth_method":""}`, `{"client_name":null}`,
	} {
		f.send(dcrRequest(bad), 400)
	}
	c := f.registerClient("none", testCallback)
	query := c.authorization(strings.Repeat("v", 43))
	for key, value := range map[string]string{"resource": "https://example.com/v1", "scope": "profile", "code_challenge_method": "plain", "response_type": "token"} {
		old := query.Get(key)
		query.Set(key, value)
		w := f.send(httptest.NewRequest("GET", oauthAuthorize+"?"+query.Encode(), nil), 303)
		u, err := url.Parse(w.Header().Get("Location"))
		if err != nil || u.Query().Get("iss") != testIssuer || u.Query().Get("state") != testState || u.Query().Get("error") == "" || u.Query().Has("code") {
			t.Fatal("authorization error not bound")
		}
		query.Set(key, old)
	}
	for _, extra := range []string{"&resource=x", "&state=x", "&prompt=none", "&response_mode=fragment", "&extra=1"} {
		f.send(httptest.NewRequest("GET", oauthAuthorize+"?"+query.Encode()+extra, nil), 400)
	}
	query.Set("redirect_uri", "https://oauth-redirect.googleusercontent.com/a/id")
	if w := f.send(httptest.NewRequest("GET", oauthAuthorize+"?"+query.Encode(), nil), 400); w.Header().Get("Location") != "" {
		t.Fatal("redirect to unregistered destination")
	}
	for _, decision := range []string{"cancel", "allow"} {
		fields, cookie := f.consentForm(c, strings.Repeat("v", 43))
		fields.Set("decision", decision)
		if decision == "allow" {
			fields.Set("key", "admin-private-sentinel")
		} else {
			fields.Del("key")
		}
		f.finish(c, fields, cookie, "access_denied")
	}
	fields, cookie := f.consentForm(c, strings.Repeat("v", 43))
	for _, origin := range []string{"", "null", "https://other.example"} {
		r := consentPost(fields, cookie)
		r.Header.Set("Origin", origin)
		f.send(r, 403)
	}
	r := consentPost(fields, cookie)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	f.send(r, 403)
	r = consentPost(fields, cookie)
	r.AddCookie(cookie)
	f.send(r, 403)
	save := fields.Get("csrf")
	fields.Set("csrf", "")
	f.send(consentPost(fields, cookie), 400)
	fields.Set("csrf", "not-the-proof")
	f.send(consentPost(fields, cookie), 400)
	fields.Set("csrf", save)
	r = consentPost(fields, cookie)
	r.Header.Set("Origin", "null")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.Header.Set("Sec-Fetch-Dest", "document")
	r.Header.Set("Sec-Fetch-Mode", "navigate")
	f.send(r, 303)
	fields, cookie = f.consentForm(c, strings.Repeat("v", 43))
	f.now = f.now.Add(10 * time.Minute)
	f.send(consentPost(fields, cookie), 400)
	f.privateEvidence()
}

func TestOAuthGrantMethodsRotationAndRoles(t *testing.T) {
	for _, method := range []string{"none", "client_secret_basic", "client_secret_post"} {
		t.Run(method, func(t *testing.T) {
			f := newOAuthFixture(t)
			destination := testCallback
			if method != "none" {
				destination = "https://oauth-redirect.googleusercontent.com/r/test-app"
			}
			c := f.registerClient(method, destination)
			code := f.issue(c)
			if method != "none" {
				bad := c
				bad.secret = "invalid-secret"
				f.send(bad.request(oauthToken, code), 401)
			}
			access, refresh := f.exchange(c, code)
			f.send(c.request(oauthToken, code), 400)
			for _, path := range []string{"/v1/models", "/api/v1/admin/status", oauthConnections} {
				if w := portalHTTP(f.Handler, "GET", path, access, "", nil); w.Code != 401 {
					t.Fatal("OAuth escaped MCP", path)
				}
			}
			f.send(oauthMCPRequest(access, `{"jsonrpc":"2.0","id":2,"method":"ping"}`), 200)
			w := f.send(oauthMCPRequest(access, listMCPTools), 200)
			if strings.Count(w.Body.String(), `"securitySchemes"`) != 5 || strings.Count(w.Body.String(), `"oauth2"`) != 5 {
				t.Fatal("not all tools protected")
			}
			f.now = f.now.Add(15 * time.Minute)
			f.send(oauthMCPRequest(access, listMCPTools), 401)
			v := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}}
			if method == "none" {
				v.Set("resource", testIssuer+mcpRoute)
			}
			next, newRefresh := f.exchange(c, v)
			if next == access || newRefresh == refresh {
				t.Fatal("credentials not rotated")
			}
			f.send(oauthMCPRequest(next, listMCPTools), 200)
			rows, err := f.oauth.List(t.Context(), f.Logger)
			if err != nil || len(rows) != 1 || rows[0].LastUsedAt != nil || !rows[0].IdleExpiresAt.Equal(rows[0].LinkedAt.Add(720*time.Hour)) {
				t.Fatal("metadata or refresh renewed grant")
			}
			for _, token := range []string{"unknown", newRefresh, newRefresh} {
				if w := f.send(c.request(oauthRevoke, url.Values{"token": {token}}), 200); w.Body.Len() != 0 {
					t.Fatal("revoke disclosed token existence")
				}
			}
			f.send(oauthMCPRequest(next, listMCPTools), 401)
			f.send(oauthMCPRequest(testKey, listMCPTools), 200)
			f.privateEvidence()
		})
	}
}

func TestOAuthPortalAndAdmissionRace(t *testing.T) {
	f := newOAuthFixture(t)
	c := f.registerClient("none", testCallback)
	access, refresh := f.exchange(c, f.issue(c))
	session := portalLogin(t, f.Handler).Token
	list := func() service.OAuthConnection {
		t.Helper()
		w := portalHTTP(f.Handler, "GET", oauthConnections, session, "", nil)
		var response struct {
			Endpoint    string
			Connections []service.OAuthConnection
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.Endpoint != testIssuer+mcpRoute ||
			len(response.Connections) != 1 || response.Connections[0].Owner != "client" {
			t.Fatal("connection list invalid")
		}
		return response.Connections[0]
	}
	item := list()
	route := oauthConnections + "/" + item.ID + "/revoke"
	for _, key := range []string{"admin-private-sentinel", testKey, access} {
		if w := portalHTTP(f.Handler, "GET", oauthConnections, key, "", nil); w.Code != 401 {
			t.Fatal("non-portal list access")
		}
	}
	if w := portalHTTP(f.Handler, "POST", route, session, "", nil); w.Code != 403 {
		t.Fatal("missing portal operation")
	}
	headers := map[string]string{portalOperationHeader: "test-disconnect", "Sec-Fetch-Site": "same-origin", "Origin": testIssuer}
	siblingStore, err := sqlite.OpenWithClock(t.Context(), f.dbPath, f.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(siblingStore.Close)
	sibling := *f.Handler
	sibling.EnableOAuth(testIssuer, service.NewOAuth(testIssuer, siblingStore, f.ClientKeys, rand.Reader))
	sibling.InitMCP()
	sdk := f.mcpHandler
	f.mcpHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Fatal("bearer leaked to MCP implementation")
		}
		if saved := portalHTTP(f.Handler, "POST", route, session, "", headers); saved.Code != 204 {
			t.Fatalf("disconnect %d", saved.Code)
		}
		sdk.ServeHTTP(w, r)
	})
	const create = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"generate_wav","arguments":{"prompt":"sample","submission_id":"race"}}}`
	w := f.send(oauthMCPRequest(access, create), 200)
	if !strings.Contains(w.Body.String(), "mcp/www_authenticate") || !strings.Contains(w.Body.String(), `"isError":true`) {
		t.Fatal("stale tool did not request reauthorization")
	}
	if after := list(); after.Status != "revoked" || after.LastUsedAt != nil {
		t.Fatal("stale admission altered grant")
	}
	f.send(c.request(oauthToken, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}}), 400)
	f.send(oauthMCPRequest(access, listMCPTools), 401)
	w = httptest.NewRecorder()
	sibling.ServeHTTP(w, oauthMCPRequest(access, listMCPTools))
	if w.Code != 401 {
		t.Fatal("sibling accepted revoked access")
	}
	f.privateEvidence()
}

func TestOAuthThrottleAndBoundedErrors(t *testing.T) {
	f := newOAuthFixture(t)
	for _, body := range []string{
		"grant_type=password&client_id=a", "grant_type=refresh_token&client_id=a&refresh_token=x&refresh_token=y",
		"grant_type=refresh_token&client_id=a&refresh_token=x&scope=", "grant_type=authorization_code&client_id=a&code=x",
		"grant_type=refresh_token&client_id=a&code=x&refresh_token=y", "grant_type=%00", "client_id=a&extra=1",
	} {
		f.send(formRequest(oauthToken, body), 400)
	}
	f.send(formRequest(oauthRevoke, "client_id=one"), 400)
	r := formRequest(oauthToken, "client_id=one")
	r.SetBasicAuth("one", "secret")
	f.send(r, 401)
	f.send(formRequest(oauthToken, "client_secret="), 401)
	for range 24 {
		f.send(dcrRequest("{}"), 400)
	}
	w := f.send(dcrRequest("{}"), 429)
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("missing retry delay")
	}
	f.now = f.now.Add(time.Minute)
	f.send(dcrRequest("{}"), 400)
	if err := os.WriteFile(f.path, []byte("not valid"), 0600); err != nil {
		t.Fatal(err)
	}
	f.send(dcrRequest(`{"redirect_uris":["`+testCallback+`"]}`), 503)
	f.send(oauthMCPRequest(testKey, listMCPTools), 200)
	f.privateEvidence()
}

func TestOAuthAggregateThrottleAndCredentialRedaction(t *testing.T) {
	f := newOAuthFixture(t)
	r := dcrRequest("{}")
	for i := range 240 {
		r.RemoteAddr = fmt.Sprintf("192.0.2.%d:443", i+1)
		if !f.oauth.permit(r, oauthRegister, f.now) {
			t.Fatal("early aggregate limit")
		}
	}
	r.RemoteAddr = "192.0.2.241:443"
	if f.oauth.permit(r, oauthRegister, f.now) || !f.oauth.permit(r, oauthRegister, f.now.Add(time.Minute)) {
		t.Fatal("aggregate limit or rollover missing")
	}
	for _, prefix := range []string{"ma_", "mr_", "mc_", "ms_", "mb_", "mx_"} {
		value := prefix + strings.Repeat("A", 43)
		if strings.Contains(f.Redactor.Text("echo "+value), value) {
			t.Fatal("unredacted OAuth credential")
		}
	}
}

func TestOAuthFailedReloadDoesNotAuthorizeOrBlockRevoke(t *testing.T) {
	f := newOAuthFixture(t)
	c := f.registerClient("none", testCallback)
	access, refresh := f.exchange(c, f.issue(c))
	session := portalLogin(t, f.Handler).Token
	if err := os.WriteFile(f.path, []byte("invalid config"), 0600); err != nil {
		t.Fatal(err)
	}
	f.send(oauthMCPRequest(access, listMCPTools), 503)
	f.send(c.request(oauthToken, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}}), 503)
	if w := portalHTTP(f.Handler, "GET", oauthConnections, session, "", nil); w.Code != 503 {
		t.Fatal("stale connection list")
	}
	f.send(c.request(oauthRevoke, url.Values{"token": {access}}), 200)
	f.send(oauthMCPRequest(testKey, listMCPTools), 200)
	f.privateEvidence()
}
