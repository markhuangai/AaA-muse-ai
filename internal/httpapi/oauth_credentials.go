package httpapi

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"slices"

	"github.com/markhuangai/AaA-muse-ai/internal/inference"
	"github.com/markhuangai/AaA-muse-ai/internal/service"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// Project only policy-relevant DCR fields. Branding is unverified; never
// persist, fetch, log or reflect client-supplied labels or external content.
func (o *oauthHTTP) register(w *response, r *http.Request, l *slog.Logger, body []byte) {
	var m oauthex.ClientRegistrationMetadata
	var fields map[string]json.RawMessage
	if inference.Decode(body, &m) != nil || json.Unmarshal(body, &fields) != nil ||
		len(r.Header.Values("Authorization")) != 0 || !registrationAllowed(m, fields) {
		oauthReject(w, l, 400, "invalid_client_metadata", "invalid_registration")
		return
	}
	client, err := o.Register(r.Context(), l, m.RedirectURIs, m.TokenEndpointAuthMethod)
	if err != nil {
		oauthServiceError(w, l, err)
		return
	}
	response := map[string]any{
		"client_id": client.ID, "client_id_issued_at": client.IssuedAt.Unix(),
		"redirect_uris": m.RedirectURIs, "token_endpoint_auth_method": client.Method,
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
	}
	if client.Secret != "" {
		// SDK v1.8.0's ClientRegistrationResponse omits numeric zero.
		response["client_secret"], response["client_secret_expires_at"] = client.Secret, 0
	}
	l.Debug("oauth.exchange", "phase", "registration", "client_id", client.ID, "auth_method", client.Method,
		"registered_destinations", m.RedirectURIs, "status", 201, "outcome", "registered")
	writeJSON(w, 201, response)
}

func registrationAllowed(m oauthex.ClientRegistrationMetadata, fields map[string]json.RawMessage) bool {
	for _, v := range fields {
		if string(v) == "null" {
			return false
		}
	}
	if _, ok := fields["token_endpoint_auth_method"]; ok && m.TokenEndpointAuthMethod == "" {
		return false
	}
	if m.GrantTypes != nil && !(slices.Equal(m.GrantTypes, []string{"authorization_code"}) ||
		slices.Equal(m.GrantTypes, []string{"authorization_code", "refresh_token"}) ||
		slices.Equal(m.GrantTypes, []string{"refresh_token", "authorization_code"})) {
		return false
	}
	if m.ResponseTypes != nil && !slices.Equal(m.ResponseTypes, []string{"code"}) {
		return false
	}
	if _, ok := fields["scope"]; ok && m.Scope != "mcp" && m.Scope != "mcp offline_access" && m.Scope != "offline_access mcp" {
		return false
	}
	return m.JWKS == "" && m.JWKSURI == "" && m.SoftwareStatement == ""
}

func oauthClientAuth(r *http.Request, f url.Values, t *service.OAuthTokenRequest) bool {
	if n := len(r.Header.Values("Authorization")); n != 0 {
		if n != 1 || f.Has("client_id") || f.Has("client_secret") {
			return false
		}
		user, secret, ok := r.BasicAuth()
		if !ok {
			return false
		}
		id, errID := url.QueryUnescape(user)
		password, errSecret := url.QueryUnescape(secret)
		if errID != nil || errSecret != nil || id == "" || password == "" {
			return false
		}
		t.ClientID, t.Secret, t.Method = id, password, "client_secret_basic"
		return true
	}
	t.ClientID, t.Method = f.Get("client_id"), "none"
	if f.Has("client_secret") {
		t.Secret, t.Method = f.Get("client_secret"), "client_secret_post"
		if t.Secret == "" {
			return false
		}
	}
	return t.ClientID != ""
}

func (o *oauthHTTP) credentials(w *response, r *http.Request, l *slog.Logger, route string, body []byte) {
	allowed := "client_id client_secret grant_type code redirect_uri code_verifier resource scope refresh_token"
	if route == oauthRevoke {
		allowed = "client_id client_secret token token_type_hint"
	}
	f, ok := oauthFields(string(body), oauthBodyLimit, allowed)
	if !ok {
		oauthReject(w, l, 400, "invalid_request", "invalid_parameters")
		return
	}
	var t service.OAuthTokenRequest
	if !oauthClientAuth(r, f, &t) {
		w.Header().Set("WWW-Authenticate", `Basic realm="oauth"`)
		oauthReject(w, l, 401, "invalid_client", "invalid_client_authentication")
		return
	}
	l = l.With("auth_method", t.Method)
	if route == oauthRevoke {
		if f.Get("token") == "" {
			oauthReject(w, l, 400, "invalid_request", "missing_token")
			return
		}
		if err := o.Revoke(r.Context(), l, t, f.Get("token")); err != nil {
			oauthServiceError(w, l, err)
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	t.GrantType, t.Resource, t.Scope = f.Get("grant_type"), f.Get("resource"), f.Get("scope")
	if (f.Has("resource") && t.Resource == "") || (f.Has("scope") && t.Scope == "") {
		oauthReject(w, l, 400, "invalid_request", "empty_parameter")
		return
	}
	switch t.GrantType {
	case "authorization_code":
		t.Code, t.RedirectURI, t.Verifier = f.Get("code"), f.Get("redirect_uri"), f.Get("code_verifier")
		if f.Has("refresh_token") || t.Code == "" || t.RedirectURI == "" || t.Verifier == "" {
			oauthReject(w, l, 400, "invalid_request", "invalid_code_parameters")
			return
		}
	case "refresh_token":
		t.RefreshToken = f.Get("refresh_token")
		if t.RefreshToken == "" || f.Has("code") || f.Has("redirect_uri") || f.Has("code_verifier") {
			oauthReject(w, l, 400, "invalid_request", "invalid_refresh_parameters")
			return
		}
	default:
		oauthReject(w, l, 400, "unsupported_grant_type", "unsupported_grant_type")
		return
	}
	l = l.With("grant_type", t.GrantType, "explicit_resource", f.Has("resource"), "explicit_scope", f.Has("scope"))
	tokens, err := o.Exchange(r.Context(), l, t)
	if err != nil {
		oauthServiceError(w, l, err)
		return
	}
	l.Debug("oauth.exchange", "phase", "issuance", "scope", tokens.Scope, "expires_in", tokens.ExpiresIn,
		"activity", false, "status", 200, "outcome", "issued")
	writeJSON(w, 200, map[string]any{"token_type": "Bearer", "access_token": tokens.AccessToken,
		"refresh_token": tokens.RefreshToken, "expires_in": tokens.ExpiresIn, "scope": tokens.Scope})
}
