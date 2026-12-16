package service

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"time"

	oautherrors "github.com/go-oauth2/oauth2/v4/errors"
	"github.com/markhuangai/AaA-muse-ai/internal/auth"
	"github.com/markhuangai/AaA-muse-ai/internal/sqlite"
)

type OAuthTokenRequest struct {
	ClientID, Secret, Method, GrantType, Code, RedirectURI, Verifier, Resource, Scope, RefreshToken string
}
type OAuthTokens struct {
	AccessToken, RefreshToken, Scope string
	ExpiresIn                        int64
}

var verifierSyntax = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)

func (o *OAuth) Exchange(ctx context.Context, log *slog.Logger, t OAuthTokenRequest) (OAuthTokens, error) {
	switch t.GrantType {
	case "authorization_code":
		if t.Resource != o.origin+"/mcp" {
			return OAuthTokens{}, invalidOAuth("invalid_target")
		}
		if !verifierSyntax.MatchString(t.Verifier) || t.RefreshToken != "" {
			return OAuthTokens{}, invalidOAuth("invalid_request")
		}
	case "refresh_token":
		if t.Resource != "" && t.Resource != o.origin+"/mcp" {
			return OAuthTokens{}, invalidOAuth("invalid_target")
		}
		if t.Code != "" || t.RedirectURI != "" || t.Verifier != "" {
			return OAuthTokens{}, invalidOAuth("invalid_request")
		}
	default:
		return OAuthTokens{}, invalidOAuth("unsupported_grant_type")
	}
	if t.Scope != "" {
		t.Scope = oauthScope(t.Scope)
		if t.Scope == "" {
			return OAuthTokens{}, invalidOAuth("invalid_scope")
		}
	}
	snap, err := o.snapshot(ctx, log)
	if err != nil {
		return OAuthTokens{}, err
	}
	log = o.logger(log, t.GrantType)
	var out OAuthTokens
	var reused bool
	err = o.repo.OAuthTransaction(ctx, true, func(q *sqlite.OAuthTx) error {
		if err := o.guard(q, snap); err != nil {
			return err
		}
		b := oauthStore{service: o, q: q, request: t}
		if err := b.authenticate(); err != nil {
			return err
		}
		log = log.With("client_id", b.client.ID, "method", b.client.Method)
		if t.GrantType == "refresh_token" {
			g, version, err := q.RefreshGrant(o.origin, auth.Digest(t.RefreshToken))
			if errors.Is(err, sql.ErrNoRows) {
				return invalidOAuth("invalid_grant")
			}
			if err != nil {
				return err
			}
			if g.ClientID != b.client.ID {
				return invalidOAuth("invalid_grant")
			}
			if reason := g.Inactive(q.Now, false); reason != "" {
				o.grantLog(log, g, q.Now).Warn("oauth.rejected", "cause", reason, "outcome", "rejected")
				return invalidOAuth("invalid_grant")
			}
			if _, ok := snap.bindings[g.Owner]; !ok {
				o.grantLog(log, g, q.Now).Warn("oauth.rejected", "cause", "key_unverified", "outcome", "rejected")
				return invalidOAuth("invalid_grant")
			}
			if version != g.Version {
				log = o.grantLog(log, g, q.Now)
				reused = true
				// A normal error here would roll the revocation back. Commit first.
				return q.Revoke(g, "refresh_reuse")
			}
			if t.Scope != "" && g.Scope != t.Scope {
				return invalidOAuth("invalid_scope")
			}
			if !q.Now.Before(g.Window.Add(time.Minute)) || g.Rotations == 0 {
				g.Window, g.Rotations = q.Now, 0
			}
			if g.Rotations >= 12 {
				return &OAuthError{"temporarily_unavailable", 429}
			}
			b.grant = g
		}
		s := b.server()
		gt, request, err := s.ValidationTokenRequest(&http.Request{Method: http.MethodPost, Form: url.Values{
			"grant_type": {t.GrantType}, "code": {t.Code}, "redirect_uri": {t.RedirectURI}, "code_verifier": {t.Verifier},
			"refresh_token": {t.RefreshToken}, "scope": {t.Scope},
		}})
		if err != nil {
			return invalidOAuth("invalid_request")
		}
		info, err := s.GetAccessToken(ctx, gt, request)
		if b.grant.ID != "" {
			log = o.grantLog(log, b.grant, q.Now)
		}
		if errors.Is(err, oautherrors.ErrInvalidGrant) {
			return invalidOAuth("invalid_grant")
		}
		if err != nil {
			return err
		}
		if _, ok := snap.bindings[b.grant.Owner]; !ok {
			return invalidOAuth("invalid_grant")
		}
		if err = q.Prune(); err != nil {
			return err
		}
		out = OAuthTokens{info.GetAccess(), info.GetRefresh(), info.GetScope(), int64(b.grant.AccessUntil.Sub(q.Now) / time.Second)}
		return nil
	})
	if err != nil {
		return OAuthTokens{}, oauthFailure(log, err)
	}
	if reused {
		log.Info("oauth.grant_changed", "cause", "refresh_reuse", "outcome", "revoked")
		log.Warn("oauth.rejected", "cause", "refresh_reuse", "outcome", "rejected")
		return OAuthTokens{}, invalidOAuth("invalid_grant")
	}
	if t.GrantType == "authorization_code" {
		log.Info("oauth.grant_changed", "cause", "code_exchanged", "outcome", "linked")
	}
	log.Debug("oauth.exchange", "decision", "issued", "activity", false, "expires_in", out.ExpiresIn, "outcome", "committed")
	return out, nil
}

func (o *OAuth) Access(ctx context.Context, log *slog.Logger, token string) (auth.OAuthAccess, error) {
	if !auth.ValidToken(token, auth.OAuthAccessPrefix) {
		return auth.OAuthAccess{}, &OAuthError{"invalid_token", 401}
	}
	snap, err := o.snapshot(ctx, log)
	if err != nil {
		return auth.OAuthAccess{}, err
	}
	log = o.logger(log, "access")
	var access auth.OAuthAccess
	err = o.repo.OAuthTransaction(ctx, false, func(q *sqlite.OAuthTx) error {
		if err := o.guard(q, snap); err != nil {
			return err
		}
		g, err := q.AccessGrant(o.origin, auth.Digest(token))
		if errors.Is(err, sql.ErrNoRows) {
			return &OAuthError{"invalid_token", 401}
		}
		if err != nil {
			return err
		}
		log = o.grantLog(log, g, q.Now)
		reason := g.Inactive(q.Now, true)
		_, ok := snap.bindings[g.Owner]
		if !ok && reason == "" {
			reason = "key_unverified"
		}
		if reason != "" {
			log.Warn("oauth.rejected", "cause", reason, "outcome", "rejected")
			if reason == "insufficient_scope" {
				return &OAuthError{reason, 403}
			}
			return &OAuthError{"invalid_token", 401}
		}
		access = (auth.OAuthAccess{GrantID: g.ID, Owner: g.Owner, Issuer: g.Issuer, Version: g.Version}).WithLocalFence(&o.pendingFence)
		return nil
	})
	if err != nil {
		return auth.OAuthAccess{}, oauthFailure(log, err)
	}
	log.Debug("oauth.exchange", "decision", "authorized", "activity", false, "outcome", "accepted")
	return access, nil
}

type OAuthConnection struct {
	ID            string     `json:"id"`
	Destination   string     `json:"destination"`
	Owner         string     `json:"owner"`
	LinkedAt      time.Time  `json:"linked_at"`
	LastUsedAt    *time.Time `json:"last_used_at"`
	IdleExpiresAt time.Time  `json:"idle_expires_at"`
	Status        string     `json:"status"`
}

func (o *OAuth) List(ctx context.Context, log *slog.Logger) ([]OAuthConnection, error) {
	snap, err := o.snapshot(ctx, log)
	if err != nil {
		return nil, err
	}
	log = o.logger(log, "connections")
	var out []OAuthConnection
	err = o.repo.OAuthTransaction(ctx, false, func(q *sqlite.OAuthTx) error {
		if err := o.guard(q, snap); err != nil {
			return err
		}
		rows, err := q.Grants(o.origin)
		if err != nil {
			return err
		}
		out = make([]OAuthConnection, 0, len(rows))
		for _, g := range rows {
			c := OAuthConnection{ID: g.ID, Destination: g.RedirectURI, Owner: g.Owner, LinkedAt: g.Linked, IdleExpiresAt: g.Idle, Status: "active"}
			if unsafeOAuthOwner(snap.config, c.Owner) {
				c.Owner = "suppressed"
			}
			if !g.LastUsed.IsZero() {
				c.LastUsedAt = &g.LastUsed
			}
			if g.Reason != "" {
				c.Status = "revoked"
			} else if !q.Now.Before(g.Idle) {
				c.Status = "expired"
			}
			out = append(out, c)
		}
		return nil
	})
	if err != nil {
		return nil, oauthFailure(log, err)
	}
	return out, nil
}
func (o *OAuth) Revoke(ctx context.Context, log *slog.Logger, t OAuthTokenRequest, token string) error {
	return o.disconnect(ctx, log, "client_revoke", func(q *sqlite.OAuthTx) (sqlite.OAuthGrant, error) {
		b := oauthStore{service: o, q: q, request: t}
		if err := b.authenticate(); err != nil {
			return sqlite.OAuthGrant{}, err
		}
		var g sqlite.OAuthGrant
		var err error
		switch {
		case auth.ValidToken(token, auth.OAuthRefreshPrefix):
			g, _, err = q.RefreshGrant(o.origin, auth.Digest(token))
		case auth.ValidToken(token, auth.OAuthAccessPrefix):
			g, err = q.AccessGrant(o.origin, auth.Digest(token))
		default:
			return g, sql.ErrNoRows
		}
		if err == nil && g.ClientID != b.client.ID {
			err = sql.ErrNoRows
		}
		return g, err
	})
}
func (o *OAuth) Disconnect(ctx context.Context, log *slog.Logger, id string) error {
	return o.disconnect(ctx, log, "portal_revoke", func(q *sqlite.OAuthTx) (sqlite.OAuthGrant, error) {
		g, err := q.Grant(o.origin, id)
		if errors.Is(err, sql.ErrNoRows) {
			return g, &OAuthError{"not_found", 404}
		}
		return g, err
	})
}
func (o *OAuth) disconnect(ctx context.Context, log *slog.Logger, reason string, lookup func(*sqlite.OAuthTx) (sqlite.OAuthGrant, error)) error {
	log = o.logger(log, reason)
	var changed bool
	err := o.repo.OAuthTransaction(ctx, true, func(q *sqlite.OAuthTx) error {
		g, err := lookup(q)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if g.Reason != "" {
			return nil
		}
		// Revocation must remain available even when the config cannot
		// be reconciled. Do not log an unverified owner label.
		g.Owner = ""
		log = o.grantLog(log, g, q.Now)
		changed = true
		return q.Revoke(g, reason)
	})
	if err != nil {
		return oauthFailure(log, err)
	}
	if changed {
		log.Info("oauth.grant_changed", "cause", reason, "outcome", "revoked")
	}
	return nil
}
