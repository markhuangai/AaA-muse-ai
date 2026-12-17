package httpapi

import (
	"errors"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/markhuangai/AaA-muse-ai/internal/service"
	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

const (
	oauthResourceRoot = "/.well-known/oauth-protected-resource"
	oauthResource     = oauthResourceRoot + mcpRoute
	oauthMetadata     = "/.well-known/oauth-authorization-server"
	oauthRegister     = "/oauth/register"
	oauthAuthorize    = "/oauth/authorize"
	oauthToken        = "/oauth/token"
	oauthRevoke       = "/oauth/revoke"
	oauthConnections  = "/api/v1/portal/mcp-connections"
	oauthEnable       = oauthConnections + "/enable"
	oauthDisconnect   = oauthConnections + "/{id}/revoke"
	oauthBodyLimit    = 16 * 1024
	// A valid manual Bearer key can occupy the broker's HTTP header limit
	// plus net/http's 4 KiB framing slack. Form encoding can triple its size.
	oauthConsentKeyLimit  = 20 * 1024
	oauthConsentBodyLimit = 72 * 1024
)

type oauthHTTP struct {
	*service.OAuth
	origin   string
	resource http.Handler
	mu       sync.Mutex
	windows  map[string]*oauthWindow
}

type oauthWindow struct {
	minute int64
	count  int
	peers  map[string]int
}

// ConfigureOAuth runs before serving. A disabled broker still tracks key invalidations.
func (h *Handler) ConfigureOAuth(origin string, svc *service.OAuth) {
	if origin == "" {
		h.ObserveOAuthKeys = svc.Observe
		h.activation = &oauthActivation{observer: svc}
		return
	}
	h.EnableOAuth(origin, svc)
}

func (h *Handler) EnableOAuth(origin string, svc *service.OAuth) {
	h.ObserveOAuthKeys = svc.Observe
	h.oauth = &oauthHTTP{
		OAuth: svc, origin: origin, windows: make(map[string]*oauthWindow),
		resource: sdkauth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
			Resource: origin + mcpRoute, AuthorizationServers: []string{origin},
			ScopesSupported: []string{"mcp"}, BearerMethodsSupported: []string{"header"},
		}),
	}
}

func publicOAuthRoute(route string) bool {
	switch route {
	case oauthResource, oauthResourceRoot, oauthMetadata, oauthRegister, oauthAuthorize, oauthToken, oauthRevoke:
		return true
	}
	return false
}

// Limit both request volume and memory per broker; never trust forwarding
// headers. Proxies should also apply caller-specific limits at the edge.
func (o *oauthHTTP) permit(r *http.Request, route string, now time.Time) bool {
	limit := 0
	switch route {
	case oauthRegister:
		limit = 24
	case oauthAuthorize:
		limit = 36
	case oauthToken, oauthRevoke:
		limit = 120
	default:
		return true
	}
	peer, _, _ := net.SplitHostPort(r.RemoteAddr)
	key, minute := route+r.Method, now.Unix()/60
	o.mu.Lock()
	defer o.mu.Unlock()
	window := o.windows[key]
	if window == nil || window.minute != minute {
		window = &oauthWindow{minute: minute, peers: make(map[string]int)}
		o.windows[key] = window
	}
	if window.count >= limit*10 || window.peers[peer] >= limit {
		return false
	}
	window.count++
	window.peers[peer]++
	return true
}

func oauthReject(w *response, l *slog.Logger, status int, code, cause string) {
	if status >= 500 {
		l.Error("oauth.failed", "cause", cause, "status", status, "outcome", "failed")
	} else {
		l.Warn("oauth.rejected", "cause", cause, "status", status, "outcome", "rejected")
	}
	if status == 429 {
		w.Header().Set("Retry-After", "60")
	}
	writeJSON(w, status, map[string]string{"error": code})
}

func oauthFailure(err error) (int, string) {
	var failure *service.OAuthError
	if errors.As(err, &failure) {
		return failure.Status, failure.Code
	}
	return http.StatusServiceUnavailable, "temporarily_unavailable"
}

func oauthServiceError(w *response, l *slog.Logger, err error) {
	status, code := oauthFailure(err)
	if status == 401 && code == "invalid_client" {
		w.Header().Set("WWW-Authenticate", `Basic realm="oauth"`)
	}
	oauthReject(w, l, status, code, code)
}

func (h *Handler) serveOAuth(w *response, r *http.Request, l *slog.Logger, route string) {
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	phase := "discovery"
	switch route {
	case oauthRegister:
		phase = "registration"
	case oauthAuthorize:
		phase = "authorize"
		if r.Method == http.MethodPost {
			phase = "consent"
		}
	case oauthToken:
		phase = "token"
	case oauthRevoke:
		phase = "client_revoke"
	}
	l = l.With("phase", phase)
	o := h.oauth
	if o == nil {
		writeJSON(w, 404, map[string]string{"error": "not_found"})
		return
	}
	if "https://"+r.Host != o.origin || r.URL.RawPath != "" || r.URL.ForceQuery ||
		(r.URL.RawQuery != "" && (route != oauthAuthorize || r.Method != http.MethodGet)) {
		oauthReject(w, l, 400, "invalid_request", "invalid_endpoint")
		return
	}
	metadata := route == oauthMetadata || route == oauthResource || route == oauthResourceRoot
	if !routeAllows(route, r.Method) && !(metadata && r.Method == http.MethodOptions) {
		w.Header().Set("Allow", routeAllowHeader(route))
		oauthReject(w, l, 405, "invalid_request", "method_not_allowed")
		return
	}
	select {
	case <-h.Failed:
		oauthReject(w, l, 503, "temporarily_unavailable", "diagnostics_unavailable")
		return
	default:
	}
	if !o.permit(r, route, h.Now()) {
		oauthReject(w, l, 429, "temporarily_unavailable", "rate_limit")
		return
	}
	if r.Method != http.MethodPost && (r.ContentLength != 0 || len(r.TransferEncoding) > 0) {
		oauthReject(w, l, 400, "invalid_request", "unexpected_body")
		return
	}
	if metadata {
		if route != oauthMetadata {
			o.resource.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		methods := []string{"none", "client_secret_basic", "client_secret_post"}
		writeJSON(w, 200, map[string]any{
			"issuer": o.origin, "authorization_endpoint": o.origin + oauthAuthorize,
			"registration_endpoint": o.origin + oauthRegister, "token_endpoint": o.origin + oauthToken,
			"revocation_endpoint":                   o.origin + oauthRevoke,
			"token_endpoint_auth_methods_supported": methods, "revocation_endpoint_auth_methods_supported": methods,
			"response_types_supported": []string{"code"}, "response_modes_supported": []string{"query"},
			"grant_types_supported":            []string{"authorization_code", "refresh_token"},
			"code_challenge_methods_supported": []string{"S256"}, "scopes_supported": []string{"mcp", "offline_access"},
			"authorization_response_iss_parameter_supported": true,
		})
		return
	}
	if route == oauthAuthorize && r.Method == http.MethodGet {
		o.authorize(w, r, l, h.Now)
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if len(r.Header.Values("Content-Type")) != 1 || err != nil ||
		(route == oauthRegister && media != "application/json") ||
		(route != oauthRegister && media != "application/x-www-form-urlencoded") {
		oauthReject(w, l, 415, "invalid_request", "unsupported_content_type")
		return
	}
	limit := int64(oauthBodyLimit)
	if route == oauthAuthorize && r.Method == http.MethodPost {
		limit = oauthConsentBodyLimit
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			oauthReject(w, l, 413, "invalid_request", "body_too_large")
		} else {
			oauthReject(w, l, 400, "invalid_request", "body_read_failed")
		}
		return
	}
	l = l.With("body_bytes", len(body))
	switch route {
	case oauthRegister:
		o.register(w, r, l, body)
	case oauthAuthorize:
		o.consent(w, r, l, body)
	default:
		o.credentials(w, r, l, route, body)
	}
}

// Do not use ParseForm: merging query and body would let duplicate parameters
// be interpreted differently by the client, broker and issuance library.
func oauthFields(raw string, limit int, allowed string) (url.Values, bool) {
	if len(raw) > limit {
		return nil, false
	}
	fields, err := url.ParseQuery(raw)
	if err != nil {
		return nil, false
	}
	for name, values := range fields {
		if len(values) != 1 || name == "" || strings.ContainsAny(name, " \t\r\n") ||
			!strings.Contains(" "+allowed+" ", " "+name+" ") ||
			!utf8.ValidString(values[0]) {
			return nil, false
		}
		if name == "key" {
			if len(values[0]) > oauthConsentKeyLimit || strings.ContainsFunc(values[0], func(r rune) bool { return r < 0x20 || r == 0x7f }) {
				return nil, false
			}
		} else if strings.ContainsFunc(values[0], unicode.IsControl) {
			return nil, false
		}
	}
	return fields, true
}

func (h *Handler) connections(w *response, r *http.Request, l *slog.Logger, route, id string, body []byte) {
	if len(body) != 0 && (route != oauthDisconnect || strings.TrimSpace(string(body)) != "{}") {
		oauthReject(w, l, 400, "invalid_request", "unexpected_body")
		return
	}
	if route == oauthDisconnect {
		if h.oauth == nil {
			writeJSON(w, 404, map[string]string{"error": "not_found"})
			return
		}
		if err := h.oauth.Disconnect(r.Context(), l, id); err != nil {
			l.Warn("portal.state_stale", "component", "mcp_connections", "grant_id", id, "outcome", "unknown")
			oauthServiceError(w, l, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	endpoint := ""
	var items []service.OAuthConnection
	if h.oauth != nil {
		endpoint = h.oauth.origin + mcpRoute
		var err error
		items, err = h.oauth.List(r.Context(), l)
		if err != nil {
			l.Warn("portal.state_stale", "component", "mcp_connections", "outcome", "unavailable")
			oauthServiceError(w, l, err)
			return
		}
	}
	if h.Redactor != nil {
		for i := range items {
			items[i].Owner = h.Redactor.Text(items[i].Owner)
		}
	}
	if items == nil {
		items = []service.OAuthConnection{}
	}
	writeJSON(w, 200, map[string]any{"endpoint": endpoint, "connections": items})
}
