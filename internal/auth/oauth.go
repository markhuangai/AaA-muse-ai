package auth

import (
	"errors"
	"sync/atomic"
	"time"
)

const (
	OAuthAccessPrefix   = "ma_"
	OAuthRefreshPrefix  = "mr_"
	OAuthCodePrefix     = "mc_"
	OAuthSecretPrefix   = "ms_"
	OAuthBrowserPrefix  = "mb_"
	OAuthCSRFPrefix     = "mx_"
	OAuthIdleLifetime   = 720 * time.Hour
	OAuthAccessLifetime = 15 * time.Minute
	OAuthCodeLifetime   = 5 * time.Minute
)

var ErrOAuthAccess = errors.New("oauth_access_inactive")

// OAuthAccess is an authorization reference, not a credential. Version binds
// a tool admission to the exact access token checked at the HTTP boundary.
type OAuthAccess struct {
	GrantID, Owner, Issuer string
	Version                int64
	fence                  *atomic.Bool
}

// WithLocalFence lets an in-flight call recheck its broker's key-state
// availability after obtaining the admission writer lock. Durable grants
// remain authoritative across brokers.
func (a OAuthAccess) WithLocalFence(fence *atomic.Bool) OAuthAccess {
	a.fence = fence
	return a
}
func (a OAuthAccess) Blocked() bool { return a.fence != nil && a.fence.Load() }

type OAuthActivity struct {
	AccessUntil                         time.Time
	Scope, ClientID, RedirectURI        string
	GrantID, Owner, Reason              string
	Before, After, At, LastUsed, Linked time.Time
}
