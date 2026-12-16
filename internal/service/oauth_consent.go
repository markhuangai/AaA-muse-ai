package service

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"time"

	"github.com/go-oauth2/oauth2/v4/server"

	"github.com/markhuangai/AaA-muse-ai/internal/auth"
	"github.com/markhuangai/AaA-muse-ai/internal/sqlite"
)

type OAuthClient struct {
	ID, Secret, Method string
	IssuedAt           time.Time
}
type OAuthRequest struct {
	ClientID, RedirectURI, State, Scope, Resource, Challenge, ChallengeMethod, ResponseType string
	StatePresent                                                                            bool
}
type OAuthConsent struct {
	FlowID, Cookie, CSRF, Destination, Scope string
	Deadline                                 time.Time
}
type OAuthRedirect struct {
	RedirectURI, State, Code, Error string
	StatePresent                    bool
}

var googleCallback = regexp.MustCompile(`^https://oauth-redirect\.googleusercontent\.com/[ra]/[a-zA-Z0-9][a-zA-Z0-9_.:-]{0,127}$`)

func validCallbacks(uris []string) bool {
	if len(uris) < 1 || len(uris) > 8 {
		return false
	}
	for i, u := range uris {
		if u == "https://chatgpt.com/connector_platform_oauth_redirect" {
			return i == 0 && len(uris) == 1
		}
		if !googleCallback.MatchString(u) || slices.Contains(uris[:i], u) {
			return false
		}
	}
	return true
}

func (o *OAuth) Register(ctx context.Context, log *slog.Logger, redirects []string, method string) (OAuthClient, error) {
	if method == "" {
		method = "client_secret_basic"
	}
	if !validCallbacks(redirects) {
		return OAuthClient{}, invalidOAuth("invalid_redirect_uri")
	}
	if method != "none" && method != "client_secret_basic" && method != "client_secret_post" {
		return OAuthClient{}, invalidOAuth("invalid_client_metadata")
	}
	if err := o.Observe(ctx, log); err != nil {
		return OAuthClient{}, err
	}
	log = o.logger(log, "registration").With("method", method, "destination", redirects[0])
	id, err := auth.ID(o.random)
	if err != nil {
		return OAuthClient{}, oauthFailure(log, err)
	}
	c := OAuthClient{ID: id, Method: method}
	if method != "none" {
		c.Secret, err = o.credential(auth.OAuthSecretPrefix)
		if err != nil {
			return OAuthClient{}, oauthFailure(log, err)
		}
	}
	hash := auth.Digest(c.Secret)
	err = o.repo.OAuthTransaction(ctx, true, func(q *sqlite.OAuthTx) error {
		if err := q.Prune(); err != nil {
			return err
		}
		c.IssuedAt = q.Now
		return q.AddClient(sqlite.OAuthClient{ID: id, Issuer: o.origin, Method: method, SecretHash: hash[:], Redirects: redirects})
	})
	if err != nil {
		return OAuthClient{}, oauthFailure(log, err)
	}
	log.Debug("oauth.exchange", "client_id", id, "decision", "registered", "outcome", "committed", "issued_at", c.IssuedAt)
	return c, nil
}

func oauthScope(scope string) string {
	switch scope {
	case "", "mcp":
		return "mcp"
	case "mcp offline_access", "offline_access mcp":
		return "mcp offline_access"
	}
	return ""
}

// The protocol library receives only the fields validated by the broker,
// never the browser request, cookies or key.
func authorizeRequest(s *server.Server, f sqlite.OAuthFlow) (*server.AuthorizeRequest, error) {
	return s.ValidationAuthorizeRequest(&http.Request{Method: http.MethodGet, Form: url.Values{
		"client_id": {f.ClientID}, "redirect_uri": {f.RedirectURI}, "response_type": {"code"}, "scope": {f.Scope},
		"code_challenge": {f.Challenge}, "code_challenge_method": {"S256"},
	}})
}
func (o *OAuth) Authorize(ctx context.Context, log *slog.Logger, a OAuthRequest) (OAuthConsent, error) {
	if err := o.Observe(ctx, log); err != nil {
		return OAuthConsent{}, err
	}
	log = o.logger(log, "authorize")
	var out OAuthConsent
	err := o.repo.OAuthTransaction(ctx, true, func(q *sqlite.OAuthTx) error {
		if err := q.Prune(); err != nil {
			return err
		}
		c, err := q.Client(o.origin, a.ClientID)
		if errors.Is(err, sql.ErrNoRows) {
			log.Warn("oauth.rejected", "cause", "unregistered_client", "outcome", "local_error")
			return invalidOAuth("invalid_request")
		}
		if err != nil {
			return err
		}
		if !slices.Contains(c.Redirects, a.RedirectURI) {
			log.Warn("oauth.rejected", "cause", "redirect_mismatch", "client_id", c.ID, "outcome", "local_error")
			return invalidOAuth("invalid_request")
		}
		out.Destination = a.RedirectURI
		log = log.With("client_id", c.ID, "destination", a.RedirectURI)
		out.Scope = oauthScope(a.Scope)
		switch {
		case a.Resource != o.origin+"/mcp":
			return invalidOAuth("invalid_target")
		case a.ResponseType != "code":
			return invalidOAuth("unsupported_response_type")
		case out.Scope == "":
			return invalidOAuth("invalid_scope")
		case a.ChallengeMethod != "S256" || !auth.ValidToken(a.Challenge, "") || len(a.State) > 4096:
			return invalidOAuth("invalid_request")
		}
		out.FlowID, err = auth.ID(o.random)
		if err != nil {
			return err
		}
		out.Cookie, err = o.credential(auth.OAuthBrowserPrefix)
		if err != nil {
			return err
		}
		out.CSRF, err = o.credential(auth.OAuthCSRFPrefix)
		if err != nil {
			return err
		}
		out.Deadline = q.Now.Add(10 * time.Minute)
		cookie, csrf := auth.Digest(out.Cookie), auth.Digest(out.CSRF)
		f := sqlite.OAuthFlow{ID: out.FlowID, Issuer: o.origin, ClientID: c.ID, RedirectURI: a.RedirectURI, Scope: out.Scope, State: a.State,
			StatePresent: a.StatePresent, Challenge: a.Challenge, CookieHash: cookie[:], CSRFHash: csrf[:], Deadline: out.Deadline}
		if _, err = authorizeRequest((&oauthStore{service: o, q: q, client: c}).server(), f); err != nil {
			return invalidOAuth("invalid_request")
		}
		return q.AddFlow(f)
	})
	if err != nil {
		return OAuthConsent{Destination: out.Destination}, oauthFailure(log, err)
	}
	log.Info("oauth.consent_started", "flow_id", out.FlowID, "operation_id", out.FlowID, "scope", out.Scope, "deadline", out.Deadline, "validation", "passed", "outcome", "pending")
	return out, nil
}

func (o *OAuth) Consent(ctx context.Context, log *slog.Logger, flowID, cookie, csrf, key string, allow bool) (OAuthRedirect, error) {
	snap, err := o.snapshot(ctx, log)
	if err != nil {
		return OAuthRedirect{}, err
	}
	log = o.logger(log, "consent")
	var binding sqlite.OAuthBinding
	var owner string
	unsafeName := false
	if allow {
		role, name := auth.New(*snap.config).Identity("Bearer " + key)
		if role == "client" {
			unsafeName = unsafeOAuthOwner(snap.config, name)
			if !unsafeName {
				owner = name
				if _, ok := snap.bindings[name]; !ok {
					binding.Owner, binding.Salt = name, make([]byte, 32)
					if _, err = io.ReadFull(o.random, binding.Salt); err != nil {
						return OAuthRedirect{}, oauthFailure(log, err)
					}
					binding.Verifier, err = portalPasswordVerifier(key, binding.Salt)
					if err != nil {
						return OAuthRedirect{}, oauthFailure(log, err)
					}
				}
			}
		}
	}

	var out OAuthRedirect
	err = o.repo.OAuthTransaction(ctx, true, func(q *sqlite.OAuthTx) error {
		if err := o.guard(q, snap); err != nil {
			return err
		}
		f, err := q.TakeFlow(o.origin, flowID, auth.Digest(cookie), auth.Digest(csrf))
		if errors.Is(err, sql.ErrNoRows) {
			log.Warn("oauth.rejected", "cause", "browser_binding_invalid_or_expired", "outcome", "no_code")
			return invalidOAuth("invalid_request")
		}
		if err != nil {
			return err
		}
		log = log.With("flow_id", f.ID, "operation_id", f.ID, "client_id", f.ClientID, "destination", f.RedirectURI, "deadline", f.Deadline, "scope", f.Scope)
		out = OAuthRedirect{RedirectURI: f.RedirectURI, State: f.State, StatePresent: f.StatePresent}
		if !allow || owner == "" {
			out.Error = "access_denied"
			return nil
		}
		c, err := q.Client(o.origin, f.ClientID)
		if err != nil {
			return err
		}
		if binding.Owner != "" {
			if err = q.AddBinding(binding); err != nil {
				return err
			}
		}
		store := oauthStore{service: o, q: q, client: c}
		s := store.server()
		req, err := authorizeRequest(s, f)
		if err != nil {
			return err
		}
		req.UserID = owner
		info, err := s.GetAuthorizeToken(ctx, req)
		if err != nil {
			return err
		}
		out.Code = info.GetCode()
		return nil
	})
	if err != nil {
		return OAuthRedirect{}, oauthFailure(log, err)
	}
	switch {
	case !allow:
		log.Info("oauth.declined", "cause", "denied", "outcome", "no_code")
	case unsafeName:
		log.Warn("oauth.rejected", "cause", "unsafe_key_name", "outcome", "no_code")
	case owner == "":
		log.Warn("oauth.rejected", "cause", "invalid_key", "outcome", "no_code")
	default:
		log.Debug("oauth.exchange", "owner", owner, "decision", "approved", "outcome", "committed")
	}
	return out, nil
}
