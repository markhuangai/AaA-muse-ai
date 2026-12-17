package service

import (
	"bytes"
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"log/slog"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/markhuangai/AaA-muse-ai/internal/auth"
	"github.com/markhuangai/AaA-muse-ai/internal/config"
	"github.com/markhuangai/AaA-muse-ai/internal/sqlite"
)

type OAuthKeys interface {
	Current() *config.Config
	Refresh() error
}

type OAuth struct {
	origin string
	*oauthObserver
}

type oauthObserver struct {
	repo         *sqlite.Repository
	keys         OAuthKeys
	random       io.Reader
	mu           sync.Mutex
	cache        *oauthSnapshot
	pending      []*oauthObservation
	pendingFence atomic.Bool
	saturated    bool
}

func NewOAuth(origin string, repo *sqlite.Repository, keys OAuthKeys, random io.Reader) *OAuth {
	return &OAuth{origin: origin, oauthObserver: &oauthObserver{repo: repo, keys: keys, random: random}}
}

type OAuthError struct {
	Code   string
	Status int
}

func (e *OAuthError) Error() string  { return e.Code }
func invalidOAuth(code string) error { return &OAuthError{code, 400} }

func (o *OAuth) logger(log *slog.Logger, phase string) *slog.Logger {
	return log.With("component", "oauth", "phase", phase, "issuer", o.origin, "audience", o.origin+"/mcp", "attempt", 1)
}
func oauthFailure(log *slog.Logger, err error) error {
	var problem *OAuthError
	var failure *sqlite.Failure
	if errors.As(err, &failure) && failure.Outcome == "uncertain" {
		// Never translate an uncertain database outcome into a definitive rejection.
	} else if errors.As(err, &problem) || errors.Is(err, sqlite.ErrOAuthCapacity) {
		if problem == nil {
			problem = &OAuthError{"temporarily_unavailable", 429}
		}
		log.Warn("oauth.rejected", "cause", problem.Code, "status", problem.Status, "outcome", "rejected")
		return problem
	}
	f := sqlite.Classify(err)
	log.Error("oauth.failed", "cause", f.Reason, "sqlite_code", f.Code, "database_phase", f.Phase, "transaction_outcome", f.Outcome, "status", 503)
	return &OAuthError{"temporarily_unavailable", 503}
}

func (o *OAuth) grantLog(log *slog.Logger, g sqlite.OAuthGrant, now time.Time) *slog.Logger {
	if unsafeOAuthOwner(o.keys.Current(), g.Owner) {
		g.Owner = ""
	}

	return log.With("grant_id", g.ID, "client_id", g.ClientID, "owner", g.Owner, "scope", g.Scope, "destination", g.RedirectURI,
		"linked_at", g.Linked, "last_used_at", g.LastUsed, "idle_expires_at", g.Idle, "access_expires_at", g.AccessUntil, "now", now, "grant_version", g.Version)
}

type oauthSnapshot struct {
	config   *config.Config
	revision int64
	bindings map[string]sqlite.OAuthBinding
}

// Retain outstanding observations across storage failures. A restored key
// file cannot erase a pending invalidation. When reads work, pin exactly
// the mismatch pairs that existed before processing the pending writes.
type oauthObservation struct {
	config     *config.Config
	observedAt int64                          // before Refresh, on the same clock as binding records
	known      map[string]sqlite.OAuthBinding // previously verified immutable rows
	deferred   bool
	historical bool
	successor  *oauthObservation
	invalid    map[string]sqlite.OAuthBinding
	suppress   map[string]bool
}

func (p *oauthObservation) canApply(b sqlite.OAuthBinding) bool {
	if (!p.deferred && !p.historical) || b.CreatedAt < p.observedAt {
		return true
	}
	// An equal wall-clock microsecond does not order two transactions.
	// A cached exact pair proves that this binding already existed.
	old, ok := p.known[b.Owner]
	return b.CreatedAt == p.observedAt && ok && sameOAuthBinding(old, b)
}

func sameOAuthBinding(a, b sqlite.OAuthBinding) bool {
	return a.CreatedAt == b.CreatedAt && bytes.Equal(a.Salt, b.Salt) && bytes.Equal(a.Verifier, b.Verifier)
}

const maxPendingOAuthObservations = 8

var errOAuthCredentialCollision = errors.New("oauth_credential_collision")

func (o *OAuth) Observe(ctx context.Context, log *slog.Logger) error {
	_, err := o.snapshot(ctx, log)
	return err
}

func (o *OAuth) snapshot(ctx context.Context, log *slog.Logger) (*oauthSnapshot, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	log = o.logger(log, "key_reload")
	// Direct authority consumes this immutable snapshot independently of
	// SQLite. Do not delay loading a valid file because OAuth cannot write.
	observation := oauthObservation{observedAt: o.repo.OAuthObservationTime()}
	previous := o.cache
	if previous != nil {
		observation.known = previous.bindings
	} else {
		for i := len(o.pending) - 1; i >= 0; i-- {
			if known := o.pending[i].known; known != nil {
				observation.known = known
				break
			}
		}
	}
	refreshErr := o.keys.Refresh()
	if refreshErr == nil {
		observation.config = o.keys.Current()
	}
	if len(o.pending) > 0 {
		for len(o.pending) > 0 {
			if err := o.reconcile(ctx, log, o.pending[0]); err != nil && !errors.Is(err, errOAuthCredentialCollision) {
				o.remember(ctx, &observation, log)
				return nil, oauthFailure(log, err)
			}
			o.pending[0] = nil
			o.pending = o.pending[1:]
		}
	}
	if o.saturated {
		log.Error("oauth.failed", "cause", "key_observation_backlog_saturated", "outcome", "operator_repair_required", "status", 503)
		return nil, &OAuthError{"temporarily_unavailable", 503}
	}
	if refreshErr != nil {
		o.pendingFence.Store(true)
		var failure *config.ClientKeyError
		if errors.As(refreshErr, &failure) {
			log = log.With("config_stage", failure.Stage, "config_cause", failure.Cause)
		}
		log.Error("oauth.failed", "cause", "key_reload_failed", "outcome", "not_started", "status", 503)
		return nil, &OAuthError{"temporarily_unavailable", 503}
	}
	for range 3 {
		p := observation
		if err := o.reconcile(ctx, log, &p); err != nil {
			if errors.Is(err, errOAuthCredentialCollision) {
				log.Error("oauth.failed", "cause", "credential_namespace_collision", "outcome", "rejected", "status", 503)
				return nil, &OAuthError{"temporarily_unavailable", 503}
			}
			// A canceled read or temporary read failure of an unchanged
			// immutable config supplies no new key-rotation observation.
			// Fail this request; the next request still checks revision.
			if p.deferred && previous != nil && previous.config == p.config {
				return nil, oauthFailure(log, err)
			}
			successor := p.successor
			p.successor = nil
			o.pending = append(o.pending, &p)
			o.pendingFence.Store(true)
			if successor != nil {
				o.remember(ctx, successor, log)
			}
			return nil, oauthFailure(log, err)
		}
		if o.cache != nil && !p.historical {
			o.pendingFence.Store(false)
			return o.cache, nil
		}
		// Do not lose the second file publication while handling
		// the exact retirement from the first. Reconcile it next.
		if p.successor != nil {
			observation = *p.successor
		}

	}
	// No successful cache publication: keep the latest observed config
	// behind the same bounded retry fence.
	o.pending = append(o.pending, &observation)
	o.pendingFence.Store(true)
	return nil, oauthFailure(log, errors.New("oauth_snapshot_unstable"))
}

func (o *OAuth) remember(ctx context.Context, p *oauthObservation, log *slog.Logger) {
	fresh := p.config
	if fresh == nil || o.saturated {
		return
	}
	last := o.pending[len(o.pending)-1].config
	if fresh == last || (fresh.Management.Key == last.Management.Key && fresh.Portal.Password == last.Portal.Password && maps.Equal(fresh.ClientKeys, last.ClientKeys)) {
		return
	}
	p.historical = true
	next, err := o.prepareObservation(ctx, p)
	// When a consistent read establishes there was no mismatch, there is
	// nothing to retain. Namespace checks are repeated on the latest config.
	if next != nil || errors.Is(err, errOAuthCredentialCollision) {
		return
	}
	// Distinct key snapshots can flag the same old binding. Keep the
	// earliest exact pair and upgrade its suppression if needed.
	for owner, b := range p.invalid {
		for _, queued := range o.pending {
			if prev, ok := queued.invalid[owner]; ok && sameOAuthBinding(prev, b) {
				if p.suppress[owner] {
					queued.suppress[owner] = true
				}
				delete(p.invalid, owner)
				break
			}
		}
	}
	if p.invalid != nil && len(p.invalid) == 0 {
		return
	}
	if len(o.pending) >= maxPendingOAuthObservations {
		o.saturated = true
		o.pendingFence.Store(true)
		log.Error("oauth.failed", "cause", "key_observation_backlog_saturated", "outcome", "operator_repair_required", "status", 503)
		return
	}
	o.pending = append(o.pending, p)
}

func (o *OAuth) prepareObservation(ctx context.Context, p *oauthObservation) (*oauthSnapshot, error) {
	next := &oauthSnapshot{config: p.config}
	var conflict bool
	err := o.repo.OAuthTransaction(ctx, false, func(q *sqlite.OAuthTx) error {
		revision, err := q.Revision()
		if err != nil {
			return err
		}
		if o.cache != nil && o.cache.config == p.config && o.cache.revision == revision {
			next = o.cache
			return nil
		}
		next.revision = revision
		conflict, err = oauthConfigCollision(q, p.config)
		if err != nil {
			return err
		}
		next.bindings, err = q.Bindings()
		return err
	})
	if err != nil {
		p.deferred = true
		return nil, err
	}
	if !p.deferred && !p.historical && next != o.cache {
		// A binding could have been committed after the configured keys
		// were captured (including while older writes were draining).
		// Reconfirm the file *after* seeing the new rows. If it advanced,
		// retire only old generations from the superseded observation.
		newer := &oauthObservation{observedAt: o.repo.OAuthObservationTime(), known: next.bindings}
		if err := o.keys.Refresh(); err != nil {
			p.historical = true
			return nil, err
		}
		newer.config = o.keys.Current()
		if newer.config != p.config {
			p.historical = true
			p.successor = newer
			o.pendingFence.Store(true)
		}
	}
	invalid := make(map[string]sqlite.OAuthBinding)
	suppress := make(map[string]bool)
	if next != o.cache {
		for owner, b := range next.bindings {
			if !p.canApply(b) {
				continue
			}
			// A formerly safe name can later contain a different
			// newly configured credential. Revoke and suppress it.
			if unsafeOAuthOwner(p.config, owner) {
				invalid[owner], suppress[owner] = b, true
				continue
			}
			if o.cache != nil && o.cache.config == p.config {
				if prev, ok := o.cache.bindings[owner]; ok && sameOAuthBinding(prev, b) {
					continue
				}
			}
			if key, exists := p.config.ClientKeys[owner]; exists {
				v, err := portalPasswordVerifier(string(key), b.Salt)
				if err != nil {
					return nil, err
				}
				if subtle.ConstantTimeCompare(v, b.Verifier) == 1 {
					continue
				}
			}
			invalid[owner] = b
		}
	}

	if len(invalid) == 0 {
		if conflict && !p.historical {
			return nil, errOAuthCredentialCollision
		}
		return next, nil
	}
	p.invalid, p.suppress = invalid, suppress
	o.pendingFence.Store(true)
	o.cache = nil
	return nil, nil
}

func (o *OAuth) reconcile(ctx context.Context, log *slog.Logger, p *oauthObservation) error {
	if p.invalid == nil {
		next, err := o.prepareObservation(ctx, p)
		if err != nil {
			return err
		}
		if next != nil {
			// A deferred read may skip bindings from after its cutoff.
			// It can retire old rows but cannot prove current authority.
			if !p.deferred && !p.historical {
				o.cache = next
			}
			return nil
		}
	}
	o.cache = nil

	var changed []sqlite.OAuthGrant
	var now time.Time
	err := o.repo.OAuthTransaction(ctx, true, func(q *sqlite.OAuthTx) error {
		now = q.Now
		for owner, observed := range p.invalid {
			current, exists, err := q.Binding(owner)
			if err != nil {
				return err
			}
			// Never invalidate a replacement binding written by a sibling after
			// this observation. A distinct salt already implies the old one ended.
			if !exists || !sameOAuthBinding(current, observed) {
				continue
			}
			grants, err := q.DropBinding(owner, p.suppress[owner])
			if err != nil {
				return err
			}
			changed = append(changed, grants...)
		}
		return nil
	})
	if err != nil {
		log.Error("oauth.failed", "cause", "binding_invalidation_pending", "outcome", "retry_required", "pending_bindings", len(p.invalid))
		return err
	}
	for _, g := range changed {
		o.grantLog(log, g, now).Info("oauth.grant_changed", "cause", "key_changed", "outcome", "revoked")
	}
	return nil
}

func oauthConfigCollision(q *sqlite.OAuthTx, cfg *config.Config) (bool, error) {
	for _, value := range cfg.Secrets() {
		if !config.ReservedOAuthCredential(value) {
			continue
		}
		found, err := q.CredentialExists(auth.Digest(value))
		if err != nil || found {
			return found, err
		}
	}
	return false, nil
}

// OAuthCredentialCollision can protect an authenticated legacy role before
// routing it. An old-only key remains usable; a persisted issued credential
// must never acquire direct-key authority even if entered into configuration.
func OAuthCredentialCollision(ctx context.Context, repo *sqlite.Repository, value string) (bool, error) {
	if !config.ReservedOAuthCredential(value) {
		return false, nil
	}
	var found bool
	err := repo.OAuthTransaction(ctx, false, func(q *sqlite.OAuthTx) error {
		var err error
		found, err = q.CredentialExists(auth.Digest(value))
		return err
	})
	return found, err
}
func ValidateOAuthCredentialNamespaces(ctx context.Context, log *slog.Logger, repo *sqlite.Repository, cfg *config.Config) error {
	var found bool
	err := repo.OAuthTransaction(ctx, false, func(q *sqlite.OAuthTx) error {
		var err error
		found, err = oauthConfigCollision(q, cfg)
		return err
	})
	if err != nil {
		return oauthFailure(log, err)
	}
	if found {
		log.Error("oauth.failed", "phase", "startup", "cause", "credential_namespace_collision", "status", 503, "outcome", "rejected")
		return &OAuthError{"temporarily_unavailable", 503}
	}
	return nil
}

func (o *OAuth) guard(q *sqlite.OAuthTx, s *oauthSnapshot) error {
	revision, err := q.Revision()
	if err != nil {
		return err
	}
	if o.pendingFence.Load() || revision != s.revision || s.config != o.keys.Current() {
		return &OAuthError{"temporarily_unavailable", 503}
	}
	return nil
}
func (o *OAuth) credential(prefix string) (string, error) {
	value, err := auth.Token(prefix, o.random)
	if err != nil {
		return "", errors.New("oauth_random_failed")
	}
	for _, reserved := range o.keys.Current().Secrets() {
		if reserved == value {
			return "", errors.New("oauth_credential_collision")
		}
	}
	return value, nil
}
