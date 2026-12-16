package httpapi

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/markhuangai/AaA-muse-ai/internal/auth"
	"github.com/markhuangai/AaA-muse-ai/internal/config"
	"github.com/markhuangai/AaA-muse-ai/internal/service"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (o *oauthHTTP) challenge(code string) string {
	value := `Bearer resource_metadata="` + o.origin + oauthResource + `", scope="mcp"`
	if code != "" {
		value += `, error="` + code + `"`
	}
	return value
}

// Check an otherwise-authenticated legacy credential without introducing
// an OAuth lookup on ordinary direct keys. If the store cannot prove an exact
// namespace match belongs only to the legacy key, fail closed.
func (h *Handler) checkDirectOAuthNamespace(w *response, r *http.Request, l *slog.Logger) bool {
	value := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !config.ReservedOAuthCredential(value) {
		return true
	}
	l = l.With("phase", "direct_role_preflight")
	if h.CheckOAuthCredential == nil {
		oauthReject(w, l, 503, "temporarily_unavailable", "credential_namespace_unverified")
		return false
	}
	found, err := h.CheckOAuthCredential(r.Context(), value)
	if err != nil {
		oauthReject(w, l, 503, "temporarily_unavailable", "credential_namespace_unverified")
		return false
	}
	if !found {
		return true
	}
	challenge := "Bearer"
	if h.oauth != nil && w.mcp {
		challenge = h.oauth.challenge("invalid_token")
	}
	w.Header().Set("WWW-Authenticate", challenge)
	l.Warn("oauth.rejected", "cause", "credential_namespace_collision", "status", 401, "outcome", "rejected")
	writeJSON(w, 401, map[string]any{"error": "unauthorized"})
	return false
}

// Resolve access tokens only at /mcp. The SDK's default bearer middleware
// uses wall time and cannot enforce the broker's injected-clock grant policy.
func (o *oauthHTTP) mcpIdentity(w *response, r *http.Request, l *slog.Logger, role, owner string) (*http.Request, string, string, bool) {
	reject := func(status int, code string) (*http.Request, string, string, bool) {
		if status == 401 || status == 403 {
			w.Header().Set("WWW-Authenticate", o.challenge(code))
		}
		if code == "" {
			code = "unauthorized"
		}
		oauthReject(w, l, status, code, code)
		return r, role, "", false
	}
	headers := r.Header.Values("Authorization")
	if len(headers) > 1 || r.URL.RawQuery != "" || r.URL.RawPath != "" || r.URL.ForceQuery {
		return reject(400, "invalid_request")
	}
	if role == "client" {
		return r, role, owner, true
	}
	if "https://"+r.Host != o.origin {
		return reject(400, "invalid_request")
	}
	if len(headers) == 0 {
		return reject(401, "")
	}
	scheme, token, ok := strings.Cut(headers[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" || strings.ContainsAny(token, " ,\t\r\n") {
		return reject(400, "invalid_request")
	}
	if !auth.ValidToken(token, auth.OAuthAccessPrefix) {
		return reject(401, "invalid_token")
	}
	access, err := o.Access(r.Context(), l, token)
	if err != nil {
		status, code := oauthFailure(err)
		if status == 401 {
			code = "invalid_token"
		}
		if status == 403 {
			code = "insufficient_scope"
		}
		return reject(status, code)
	}
	return r.WithContext(service.WithOAuthAccess(r.Context(), access)), "client", access.Owner, true
}

func (h *Handler) oauthMeta() mcp.Meta {
	if h.oauth == nil {
		return nil
	}
	return mcp.Meta{"securitySchemes": []map[string]any{{"type": "oauth2", "scopes": []string{"mcp"}}}}
}

// A grant can change after initial authentication but before the admitting
// transaction. Keep this an MCP tool error, not a successful empty job.
func (h *Handler) oauthToolError(l *slog.Logger, err error) *mcp.CallToolResult {
	if h.oauth == nil || !errors.Is(err, auth.ErrOAuthAccess) {
		return nil
	}
	l.Warn("oauth.rejected", "phase", "admission", "cause", "inactive_grant", "outcome", "not_admitted")
	result := &mcp.CallToolResult{Meta: mcp.Meta{"mcp/www_authenticate": []string{h.oauth.challenge("invalid_token")}}}
	result.SetError(errors.New("Authorization changed. Reconnect to Muse."))
	return result
}
