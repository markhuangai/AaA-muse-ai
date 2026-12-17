package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/markhuangai/AaA-muse-ai/internal/auth"
)

// OAuthTx is valid only for the callback. Reads and writes each use one
// consistent snapshot. Writers sample time *after* BEGIN IMMEDIATE.
type OAuthTx struct {
	ctx context.Context
	tx  *sql.Tx
	Now time.Time
}

func (r *Repository) OAuthTransaction(ctx context.Context, write bool, fn func(*OAuthTx) error) error {
	run := r.read
	if write {
		run = r.write
	}
	return run(ctx, func(tx *sql.Tx) error { return fn(&OAuthTx{ctx, tx, r.databaseTime()}) })
}
func (q *OAuthTx) exec(s string, args ...any) error {
	_, err := q.tx.ExecContext(q.ctx, s, args...)
	return err
}
func (q *OAuthTx) row(s string, args ...any) *sql.Row { return q.tx.QueryRowContext(q.ctx, s, args...) }

var ErrOAuthCapacity = errors.New("oauth_capacity")

// Never evict a linked registration or an active refresh digest. Cleanup
// has a per-table deletion budget, including for very long-lived grants.
func (q *OAuthTx) Prune() error {
	for _, s := range []string{
		"DELETE FROM aaa_oauth_flows WHERE id IN (SELECT id FROM aaa_oauth_flows WHERE expires_at<=? LIMIT 64)",
		"DELETE FROM aaa_oauth_codes WHERE digest IN (SELECT digest FROM aaa_oauth_codes WHERE expires_at<=? LIMIT 64)",
		`DELETE FROM aaa_oauth_refresh WHERE digest IN (
    SELECT f.digest FROM aaa_oauth_grants g JOIN aaa_oauth_refresh f ON f.grant_id=g.id
    WHERE f.version<>g.version AND (g.reason<>'' OR g.idle_expires_at<=?) LIMIT 64)`,
	} {
		if err := q.exec(s, q.Now.UnixMicro()); err != nil {
			return err
		}
	}
	if err := q.exec(`DELETE FROM aaa_oauth_grants WHERE id IN (
 SELECT id FROM aaa_oauth_grants g WHERE idle_expires_at<? AND NOT EXISTS
 (SELECT 1 FROM aaa_oauth_refresh f WHERE f.grant_id=g.id AND f.version<>g.version) LIMIT 64)`, q.Now.Add(-90*24*time.Hour).UnixMicro()); err != nil {
		return err
	}
	return q.exec(`DELETE FROM aaa_oauth_clients WHERE id IN (
 SELECT id FROM aaa_oauth_clients c WHERE linked=0 AND issued_at<?
 AND NOT EXISTS(SELECT 1 FROM aaa_oauth_flows f WHERE f.client_id=c.id)
 AND NOT EXISTS(SELECT 1 FROM aaa_oauth_codes x WHERE x.client_id=c.id) LIMIT 64)`, q.Now.Add(-24*time.Hour).UnixMicro())
}

type OAuthClient struct {
	ID, Issuer, Method string
	SecretHash         []byte
	Redirects          []string
}

func (q *OAuthTx) AddClient(c OAuthClient) error {
	var n int
	if err := q.row("SELECT count(*) FROM aaa_oauth_clients WHERE linked=0").Scan(&n); err != nil {
		return err
	}
	if n >= 1024 {
		return ErrOAuthCapacity
	}
	callbacks, err := json.Marshal(c.Redirects)
	if err != nil {
		return err
	}
	return q.exec("INSERT INTO aaa_oauth_clients(id,issuer,method,secret_hash,callbacks,issued_at) VALUES(?,?,?,?,?,?)", c.ID, c.Issuer, c.Method, c.SecretHash, string(callbacks), q.Now.UnixMicro())
}
func (q *OAuthTx) Client(issuer, id string) (c OAuthClient, err error) {
	var callbacks string
	err = q.row("SELECT id,issuer,method,secret_hash,callbacks FROM aaa_oauth_clients WHERE issuer=? AND id=?", issuer, id).Scan(&c.ID, &c.Issuer, &c.Method, &c.SecretHash, &callbacks)
	if err == nil {
		err = json.Unmarshal([]byte(callbacks), &c.Redirects)
	}
	return
}

type OAuthFlow struct {
	ID, Issuer, ClientID, RedirectURI, Scope, State, Challenge string
	StatePresent                                               bool
	CookieHash, CSRFHash                                       []byte
	Deadline                                                   time.Time
}

func (q *OAuthTx) AddFlow(f OAuthFlow) error {
	var n int
	if err := q.row("SELECT count(*) FROM aaa_oauth_flows").Scan(&n); err != nil {
		return err
	}
	if n >= 512 {
		return ErrOAuthCapacity
	}
	return q.exec(`INSERT INTO aaa_oauth_flows(id,issuer,client_id,redirect_uri,scope,state,state_present,challenge,cookie_hash,csrf_hash,expires_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?)`, f.ID, f.Issuer, f.ClientID, f.RedirectURI, f.Scope, f.State, f.StatePresent, f.Challenge, f.CookieHash, f.CSRFHash, f.Deadline.UnixMicro())
}
func (q *OAuthTx) TakeFlow(issuer, id string, cookie, csrf [32]byte) (f OAuthFlow, err error) {
	var expires int64
	err = q.row(`DELETE FROM aaa_oauth_flows WHERE issuer=? AND id=? AND cookie_hash=? AND csrf_hash=? AND expires_at>?
 RETURNING id,issuer,client_id,redirect_uri,scope,state,state_present,challenge,expires_at`, issuer, id, cookie[:], csrf[:], q.Now.UnixMicro()).Scan(
		&f.ID, &f.Issuer, &f.ClientID, &f.RedirectURI, &f.Scope, &f.State, &f.StatePresent, &f.Challenge, &expires)
	f.Deadline = time.UnixMicro(expires).UTC()
	return
}

type OAuthBinding struct {
	Owner          string
	Salt, Verifier []byte
	CreatedAt      int64 // UTC Unix microseconds from the shared broker clock.
}

// OAuthObservationTime samples the repository's clock even if SQLite is
// unavailable. Take this before attempting a file refresh; deferred reads
// never apply that older observation to bindings created after the sample.
func (r *Repository) OAuthObservationTime() int64 { return r.databaseTime().UnixMicro() }

func (q *OAuthTx) Revision() (int64, error) {
	var n int64
	err := q.row("SELECT revision FROM aaa_oauth_binding_epoch WHERE singleton=1").Scan(&n)
	return n, err
}
func (q *OAuthTx) Bindings() (map[string]OAuthBinding, error) {
	rows, err := q.tx.QueryContext(q.ctx, "SELECT owner,salt,verifier,created_at FROM aaa_oauth_bindings")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	bindings := make(map[string]OAuthBinding)
	for rows.Next() {
		var b OAuthBinding
		if err = rows.Scan(&b.Owner, &b.Salt, &b.Verifier, &b.CreatedAt); err != nil {
			return nil, err
		}
		bindings[b.Owner] = b
	}
	return bindings, rows.Err()
}
func (q *OAuthTx) AddBinding(b OAuthBinding) error {
	if err := q.exec("INSERT INTO aaa_oauth_bindings(owner,salt,verifier,created_at) VALUES(?,?,?,?)", b.Owner, b.Salt, b.Verifier, q.Now.UnixMicro()); err != nil {
		return err
	}
	return q.exec("UPDATE aaa_oauth_binding_epoch SET revision=revision+1")
}

// DropBinding invalidates all codes (FK cascade) and all live grants
// in the same commit. A later reversion cannot reactivate either.
func (q *OAuthTx) DropBinding(owner string, suppressOwner bool) ([]OAuthGrant, error) {
	rows, err := q.tx.QueryContext(q.ctx, "UPDATE aaa_oauth_grants SET reason='key_changed' WHERE owner=? AND reason='' AND idle_expires_at>? RETURNING "+oauthGrantColumns, owner, q.Now.UnixMicro())
	if err != nil {
		return nil, err
	}
	changed, err := collectGrants(rows)
	if err != nil {
		return nil, err
	}
	if suppressOwner {
		if err = q.exec("UPDATE aaa_oauth_grants SET owner='suppressed' WHERE owner=?", owner); err != nil {
			return nil, err
		}
		for i := range changed {
			changed[i].Owner = "suppressed"
		}
	}
	if err = q.exec("DELETE FROM aaa_oauth_bindings WHERE owner=?", owner); err != nil {
		return nil, err
	}
	return changed, q.exec("UPDATE aaa_oauth_binding_epoch SET revision=revision+1")
}

type OAuthCode struct {
	Issuer, ClientID, Owner, Scope, RedirectURI, Challenge string
}

func (q *OAuthTx) AddCode(hash [32]byte, c OAuthCode) error {
	var n int
	if err := q.row("SELECT count(*) FROM aaa_oauth_codes").Scan(&n); err != nil {
		return err
	}
	if n >= 512 {
		return ErrOAuthCapacity
	}
	return q.exec(`INSERT INTO aaa_oauth_codes(digest,issuer,client_id,owner,scope,redirect_uri,challenge,expires_at)
 VALUES(?,?,?,?,?,?,?,?)`, hash[:], c.Issuer, c.ClientID, c.Owner, c.Scope, c.RedirectURI, c.Challenge, q.Now.Add(auth.OAuthCodeLifetime).UnixMicro())
}
func (q *OAuthTx) Code(issuer string, hash [32]byte) (c OAuthCode, err error) {
	err = q.row(`SELECT issuer,client_id,owner,scope,redirect_uri,challenge FROM aaa_oauth_codes
 WHERE issuer=? AND digest=? AND expires_at>?`, issuer, hash[:], q.Now.UnixMicro()).Scan(&c.Issuer, &c.ClientID, &c.Owner, &c.Scope, &c.RedirectURI, &c.Challenge)
	return
}
func (q *OAuthTx) RemoveCode(hash [32]byte) error {
	return q.exec("DELETE FROM aaa_oauth_codes WHERE digest=?", hash[:])
}

func (q *OAuthTx) Binding(owner string) (b OAuthBinding, exists bool, err error) {
	err = q.row("SELECT owner,salt,verifier,created_at FROM aaa_oauth_bindings WHERE owner=?", owner).Scan(&b.Owner, &b.Salt, &b.Verifier, &b.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return b, false, nil
	}
	return b, err == nil, err
}
func (q *OAuthTx) CredentialExists(digest [32]byte) (bool, error) {
	digestBytes := digest[:]
	var found bool
	err := q.row(`SELECT EXISTS (SELECT 1 FROM aaa_oauth_clients WHERE secret_hash=?1
 UNION ALL SELECT 1 FROM aaa_oauth_flows WHERE cookie_hash=?1 OR csrf_hash=?1
 UNION ALL SELECT 1 FROM aaa_oauth_codes WHERE digest=?1
 UNION ALL SELECT 1 FROM aaa_oauth_grants WHERE access_hash=?1
 UNION ALL SELECT 1 FROM aaa_oauth_refresh WHERE digest=?1)`, digestBytes).Scan(&found)
	return found, err
}
