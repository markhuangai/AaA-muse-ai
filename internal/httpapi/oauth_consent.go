package httpapi

import (
	"bytes"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/markhuangai/AaA-muse-ai/internal/auth"
	"github.com/markhuangai/AaA-muse-ai/internal/service"
)

const oauthConsentCookie = "__Host-muse-consent"

var consentPage = template.Must(template.New("consent").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Connect to Muse?</title>
<style>
:root{color-scheme:light dark;font:100%/1.5 system-ui,sans-serif}
body{margin:0;background:light-dark(#f5f7fa,#101419);color:light-dark(#172533,#e7eef7)}
main{max-width:34rem;margin:4vh auto;padding:clamp(1rem,5vw,2rem);background:light-dark(white,#1b232b);border-radius:1rem}
h1{font-size:1.8rem;margin:0 0 .75rem}p{margin:.75rem 0}code{overflow-wrap:anywhere}
label,strong{font-weight:650}form{margin-top:1.4rem}
input,button{font:inherit;padding:.75rem 1rem;border:1px solid;border-radius:.55rem}
input{box-sizing:border-box;width:100%;display:block;margin:.35rem 0 1rem}
button{cursor:pointer;background:transparent;color:inherit}
button[value=allow]{background:#175cb4;color:white;border-color:#175cb4;margin-right:.6rem}
:focus-visible{outline:3px solid light-dark(#904313,#ffbf8c);outline-offset:3px}
</style></head><body><main>
<h1>Connect to Muse?</h1>
<p>Only approve a connection you started. The connector will receive access at this destination:</p>
<p><code>{{.Destination}}</code></p>
<p>It can send text with <code>ask_muse</code>, create media with <code>generate_wav</code> and <code>generate_video</code>, and check jobs and get links with <code>download_wav</code> and <code>download_video</code>.</p>
<p><strong>Shared jobs:</strong> Connections using this key share access to the same jobs. Use a separate key for isolation.</p>
<p>Allow ongoing access until you revoke it in Settings or 30 days (720 hours) pass without an accepted tool call. Status checks count. Token refresh does not.</p>
<form action="/oauth/authorize" method="post" autocomplete="off">
<input type="hidden" name="flow_id" value="{{.FlowID}}">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<label for="key">Model-client key</label>
<input type="password" id="key" name="key" autocomplete="off" required aria-describedby="privacy">
<p id="privacy">Your key stays with this broker. It is not sent to the connector.</p>
<button type="submit" name="decision" value="allow">Allow</button>
<button type="submit" name="decision" value="cancel" formnovalidate>Cancel</button>
</form></main></body></html>`))

func consentCookie(w *response, value string, seconds int) {
	http.SetCookie(w, &http.Cookie{Name: oauthConsentCookie, Value: value, Path: "/", MaxAge: seconds,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
}

func (o *oauthHTTP) redirect(w *response, result service.OAuthRedirect) {
	query := url.Values{"iss": {o.origin}}
	if result.StatePresent {
		query.Set("state", result.State)
	}
	if result.Error != "" {
		query.Set("error", result.Error)
	} else {
		query.Set("code", result.Code)
	}
	// Only the service's exact registered target can reach this point. A 303
	// switches to GET and must never forward a consent body. No HTML echo.
	w.Header().Set("Location", result.RedirectURI+"?"+query.Encode())
	w.WriteHeader(http.StatusSeeOther)
}

func (o *oauthHTTP) authorize(w *response, r *http.Request, l *slog.Logger, now func() time.Time) {
	f, ok := oauthFields(r.URL.RawQuery, oauthBodyLimit, "client_id redirect_uri state scope resource code_challenge code_challenge_method response_type prompt response_mode")
	if !ok || (f.Has("response_mode") && f.Get("response_mode") != "query") ||
		(f.Has("prompt") && f.Get("prompt") != "consent") || (f.Has("scope") && f.Get("scope") == "") {
		oauthReject(w, l, 400, "invalid_request", "invalid_authorization_parameters")
		return
	}
	a := service.OAuthRequest{
		ClientID: f.Get("client_id"), RedirectURI: f.Get("redirect_uri"),
		State: f.Get("state"), StatePresent: f.Has("state"), Scope: f.Get("scope"), Resource: f.Get("resource"),
		Challenge: f.Get("code_challenge"), ChallengeMethod: f.Get("code_challenge_method"), ResponseType: f.Get("response_type"),
	}
	page, err := o.Authorize(r.Context(), l, a)
	if err != nil {
		status, code := oauthFailure(err)
		if page.Destination != "" && status == 400 {
			l.Warn("oauth.rejected", "phase", "authorize", "cause", code, "status", 303, "outcome", "redirected")
			o.redirect(w, service.OAuthRedirect{RedirectURI: page.Destination, State: a.State, StatePresent: a.StatePresent, Error: code})
			return
		}
		oauthServiceError(w, l, err)
		return
	}
	var rendered bytes.Buffer
	if err := consentPage.Execute(&rendered, page); err != nil {
		oauthReject(w, l, 503, "temporarily_unavailable", "render_failed")
		return
	}
	// Chromium applies form-action to the 303 destination too. Allow only
	// this registered callback, never a client-provided brand or URL.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'; script-src 'none'; style-src 'unsafe-inline'; form-action 'self' "+page.Destination)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	consentCookie(w, page.Cookie, max(1, int(page.Deadline.Sub(now())/time.Second)))
	l.Debug("oauth.exchange", "phase", "authorize", "operation_id", page.FlowID, "client_id", a.ClientID, "scope", page.Scope,
		"destination", page.Destination, "deadline", page.Deadline, "status", 200, "outcome", "awaiting_consent")
	_, _ = w.Write(rendered.Bytes())
}

func (o *oauthHTTP) sameOriginForm(r *http.Request) bool {
	origins, sites := r.Header.Values("Origin"), r.Header.Values("Sec-Fetch-Site")
	if len(origins) != 1 || len(sites) > 1 || (len(sites) == 1 && sites[0] != "same-origin") {
		return false
	}
	if origins[0] == o.origin {
		return true
	}
	// no-referrer can serialize a browser POST origin as "null". Require
	// affirmative same-origin navigation metadata as well as the pinned
	// request host, secure cookie and one-time CSRF proof in that case.
	mode, dest := r.Header.Values("Sec-Fetch-Mode"), r.Header.Values("Sec-Fetch-Dest")
	return origins[0] == "null" && len(sites) == 1 && len(mode) == 1 && mode[0] == "navigate" && len(dest) == 1 && dest[0] == "document"
}

func (o *oauthHTTP) consent(w *response, r *http.Request, l *slog.Logger, body []byte) {
	cookies := r.CookiesNamed(oauthConsentCookie)
	if !o.sameOriginForm(r) || len(cookies) != 1 || !auth.ValidToken(cookies[0].Value, auth.OAuthBrowserPrefix) {
		oauthReject(w, l, 403, "invalid_request", "unverified_browser")
		return
	}
	f, ok := oauthFields(string(body), oauthConsentBodyLimit, "flow_id csrf key decision")
	decision := f.Get("decision")
	if !ok || (decision != "allow" && decision != "cancel") || !auth.ValidToken(f.Get("csrf"), auth.OAuthCSRFPrefix) || !workerIDPattern.MatchString(f.Get("flow_id")) {
		oauthReject(w, l, 400, "invalid_request", "invalid_consent_parameters")
		return
	}
	l = l.With("operation_id", f.Get("flow_id"), "decision", decision)
	result, err := o.Consent(r.Context(), l, f.Get("flow_id"), cookies[0].Value, f.Get("csrf"), f.Get("key"), decision == "allow")
	if err != nil {
		oauthServiceError(w, l, err)
		return
	}
	consentCookie(w, "", -1)
	l.Debug("oauth.exchange",
		"destination", result.RedirectURI, "status", 303, "cause", result.Error, "outcome", "redirected")
	o.redirect(w, result)
}
