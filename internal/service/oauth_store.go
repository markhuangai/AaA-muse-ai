package service

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/go-oauth2/oauth2/v4"
	oautherrors "github.com/go-oauth2/oauth2/v4/errors"
	"github.com/go-oauth2/oauth2/v4/manage"
	"github.com/go-oauth2/oauth2/v4/models"
	"github.com/go-oauth2/oauth2/v4/server"

	"github.com/markhuangai/AaA-muse-ai/internal/auth"
	"github.com/markhuangai/AaA-muse-ai/internal/sqlite"
)

// One adapter per writer transaction. No global manager or token cache.
// The client is the row selected and authenticated in that transaction.
type oauthStore struct {
	service *OAuth
	q       *sqlite.OAuthTx
	client  sqlite.OAuthClient
	request OAuthTokenRequest
	grant   sqlite.OAuthGrant
}

func (b *oauthStore) server() *server.Server {
	m := manage.NewManager()
	m.MapClientStorage(b)
	m.MapTokenStorage(b)
	m.MapAuthorizeGenerate(codeGenerator{b.service})
	m.MapAccessGenerate(accessGenerator{b.service})
	m.SetAuthorizeCodeExp(auth.OAuthCodeLifetime)
	m.SetAuthorizeCodeTokenCfg(&manage.Config{AccessTokenExp: auth.OAuthAccessLifetime, IsGenerateRefresh: true})
	// A refresh has no independent fixed lifetime. The shared idle deadline
	// gates loads; Create replaces access and appends a refresh digest atomically.
	m.SetRefreshTokenCfg(&manage.RefreshingConfig{AccessTokenExp: auth.OAuthAccessLifetime, IsGenerateRefresh: true})
	m.SetValidateURIHandler(func(_, uri string) error {
		if !slices.Contains(b.client.Redirects, uri) {
			return invalidOAuth("invalid_grant")
		}
		return nil
	})
	s := server.NewServer(&server.Config{
		TokenType: "Bearer", ForcePKCE: true, AllowedResponseTypes: []oauth2.ResponseType{oauth2.Code},
		AllowedGrantTypes:           []oauth2.GrantType{oauth2.AuthorizationCode, oauth2.Refreshing},
		AllowedCodeChallengeMethods: []oauth2.CodeChallengeMethod{oauth2.CodeChallengeS256},
	}, m)
	s.ClientInfoHandler = func(*http.Request) (string, string, error) { return b.request.ClientID, b.request.Secret, nil }
	return s
}

type codeGenerator struct{ service *OAuth }
type accessGenerator struct{ service *OAuth }

func (g codeGenerator) Token(context.Context, *oauth2.GenerateBasic) (string, error) {
	return g.service.credential(auth.OAuthCodePrefix)
}
func (g accessGenerator) Token(context.Context, *oauth2.GenerateBasic, bool) (string, string, error) {
	a, err := g.service.credential(auth.OAuthAccessPrefix)
	if err != nil {
		return "", "", err
	}
	r, err := g.service.credential(auth.OAuthRefreshPrefix)
	return a, r, err
}

type digestClient struct {
	models.Client
	hash []byte
}

func (c *digestClient) VerifyPassword(secret string) bool {
	hash := auth.Digest(secret)
	return subtle.ConstantTimeCompare(c.hash, hash[:]) == 1
}
func (b *oauthStore) GetByID(_ context.Context, id string) (oauth2.ClientInfo, error) {
	if id != b.client.ID {
		return nil, oautherrors.ErrInvalidClient
	}
	return &digestClient{models.Client{ID: id, Public: b.client.Method == "none"}, b.client.SecretHash}, nil
}
func (b *oauthStore) authenticate() error {
	c, err := b.q.Client(b.service.origin, b.request.ClientID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	verifier := digestClient{hash: c.SecretHash}
	if err != nil || c.Method != b.request.Method || !verifier.VerifyPassword(b.request.Secret) {
		return &OAuthError{"invalid_client", 401}
	}
	b.client = c
	return nil
}
func (b *oauthStore) Create(_ context.Context, t oauth2.TokenInfo) error {
	q := b.q
	if t.GetCode() != "" {
		return q.AddCode(auth.Digest(t.GetCode()), sqlite.OAuthCode{Issuer: b.service.origin, ClientID: t.GetClientID(),
			Owner: t.GetUserID(), Scope: t.GetScope(), RedirectURI: t.GetRedirectURI(), Challenge: t.GetCodeChallenge()})
	}
	if b.grant.ID == "" {
		id, err := auth.ID(b.service.random)
		if err != nil {
			return err
		}
		b.grant = sqlite.OAuthGrant{ID: id, Issuer: b.service.origin, ClientID: t.GetClientID(), Owner: t.GetUserID(), Scope: t.GetScope(),
			RedirectURI: t.GetRedirectURI(), Linked: q.Now, Idle: q.Now.Add(auth.OAuthIdleLifetime), Version: 1}
	} else {
		b.grant.Version++
		b.grant.Rotations++
	}
	b.grant.AccessUntil = q.Now.Add(auth.OAuthAccessLifetime)
	if b.grant.AccessUntil.After(b.grant.Idle) {
		b.grant.AccessUntil = b.grant.Idle
	}
	return q.SaveRotation(b.grant, auth.Digest(t.GetAccess()), auth.Digest(t.GetRefresh()))
}
func (b *oauthStore) GetByCode(_ context.Context, code string) (oauth2.TokenInfo, error) {
	c, err := b.q.Code(b.service.origin, auth.Digest(code))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, oautherrors.ErrInvalidAuthorizeCode
	}
	if err != nil {
		return nil, err
	}
	if c.ClientID != b.client.ID || c.RedirectURI != b.request.RedirectURI {
		return nil, oautherrors.ErrInvalidAuthorizeCode
	}
	if b.request.Scope != "" && b.request.Scope != c.Scope {
		return nil, invalidOAuth("invalid_scope")
	}
	t := models.NewToken()
	t.SetCode(code)
	t.SetUserID(c.Owner)
	t.SetClientID(c.ClientID)
	t.SetScope(c.Scope)
	t.SetRedirectURI(c.RedirectURI)
	t.SetCodeChallenge(c.Challenge)
	t.SetCodeChallengeMethod(oauth2.CodeChallengeS256)
	// SQLite already enforced the exact deadline using the injected clock.
	// Adapt to the library's internal wall-clock comparison, not vice versa.
	t.SetCodeCreateAt(time.Now())
	t.SetCodeExpiresIn(auth.OAuthCodeLifetime)
	return t, nil
}
func (b *oauthStore) RemoveByCode(_ context.Context, code string) error {
	return b.q.RemoveCode(auth.Digest(code))
}
func (b *oauthStore) GetByRefresh(_ context.Context, value string) (oauth2.TokenInfo, error) {
	// Exchange checked the digest, version, scope and active grant on this tx.
	g := b.grant
	if g.ID == "" || value != b.request.RefreshToken || g.ClientID != b.client.ID {
		return nil, oautherrors.ErrInvalidRefreshToken
	}
	t := models.NewToken()
	t.SetRefresh(value)
	t.SetClientID(g.ClientID)
	t.SetUserID(g.Owner)
	t.SetScope(g.Scope)
	t.SetRedirectURI(g.RedirectURI)
	return t, nil
}

// Never expose additional library endpoints; reject unexpected operations.
func (*oauthStore) GetByAccess(context.Context, string) (oauth2.TokenInfo, error) {
	return nil, oautherrors.ErrInvalidAccessToken
}
func (*oauthStore) RemoveByAccess(context.Context, string) error {
	return oautherrors.ErrInvalidAccessToken
}
func (*oauthStore) RemoveByRefresh(context.Context, string) error {
	return oautherrors.ErrInvalidRefreshToken
}
