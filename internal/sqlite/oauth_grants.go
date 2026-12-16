package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/markhuangai/AaA-muse-ai/internal/auth"
)

type OAuthGrant struct {
	ID, Issuer, ClientID, RedirectURI, Owner, Scope, Reason string
	Linked, Idle, LastUsed, AccessUntil, Window             time.Time
	Version                                                 int64
	Rotations                                               int
}

const oauthGrantColumns = "id,issuer,client_id,redirect_uri,owner,scope,linked_at,idle_expires_at,last_used_at,access_expires_at,version,reason,window_start,rotations"

func scanGrant(row scanner) (g OAuthGrant, err error) {
	var linked, idle, until, window int64
	var used *int64
	err = row.Scan(&g.ID, &g.Issuer, &g.ClientID, &g.RedirectURI, &g.Owner, &g.Scope, &linked, &idle, &used, &until, &g.Version, &g.Reason, &window, &g.Rotations)
	if err == nil {
		g.Linked, g.Idle, g.AccessUntil, g.Window = time.UnixMicro(linked).UTC(), time.UnixMicro(idle).UTC(), time.UnixMicro(until).UTC(), time.UnixMicro(window).UTC()
		if used != nil {
			g.LastUsed = *instant(used)
		}
	}
	return
}
func collectGrants(rows *sql.Rows) ([]OAuthGrant, error) {
	defer rows.Close()
	var result []OAuthGrant
	for rows.Next() {
		g, err := scanGrant(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, g)
	}
	return result, rows.Err()
}
func (q *OAuthTx) Grants(issuer string) ([]OAuthGrant, error) {
	rows, err := q.tx.QueryContext(q.ctx, "SELECT "+oauthGrantColumns+" FROM aaa_oauth_grants WHERE issuer=? ORDER BY linked_at DESC,id", issuer)
	if err != nil {
		return nil, err
	}
	return collectGrants(rows)
}
func (q *OAuthTx) Grant(issuer, id string) (OAuthGrant, error) {
	return scanGrant(q.row("SELECT "+oauthGrantColumns+" FROM aaa_oauth_grants WHERE issuer=? AND id=?", issuer, id))
}
func (q *OAuthTx) AccessGrant(issuer string, hash [32]byte) (OAuthGrant, error) {
	return scanGrant(q.row("SELECT "+oauthGrantColumns+" FROM aaa_oauth_grants WHERE issuer=? AND access_hash=?", issuer, hash[:]))
}
func (q *OAuthTx) RefreshGrant(issuer string, hash [32]byte) (OAuthGrant, int64, error) {
	var id string
	var version int64
	err := q.row("SELECT grant_id,version FROM aaa_oauth_refresh WHERE digest=?", hash[:]).Scan(&id, &version)
	if err != nil {
		return OAuthGrant{}, 0, err
	}
	g, err := q.Grant(issuer, id)
	return g, version, err
}
func (q *OAuthTx) Revoke(g OAuthGrant, reason string) error {
	return q.exec("UPDATE aaa_oauth_grants SET reason=? WHERE issuer=? AND id=? AND reason=''", reason, g.Issuer, g.ID)
}
func (q *OAuthTx) SaveRotation(g OAuthGrant, access, refresh [32]byte) error {
	if g.Version == 1 {
		if err := q.exec(`INSERT INTO aaa_oauth_grants(id,issuer,client_id,redirect_uri,owner,scope,linked_at,idle_expires_at,access_expires_at,access_hash)
 VALUES(?,?,?,?,?,?,?,?,?,?)`, g.ID, g.Issuer, g.ClientID, g.RedirectURI, g.Owner, g.Scope, g.Linked.UnixMicro(), g.Idle.UnixMicro(), g.AccessUntil.UnixMicro(), access[:]); err != nil {
			return err
		}
		if err := q.exec("UPDATE aaa_oauth_clients SET linked=1 WHERE id=?", g.ClientID); err != nil {
			return err
		}
	} else {
		if err := q.exec(`UPDATE aaa_oauth_grants SET access_hash=?,access_expires_at=?,version=?,window_start=?,rotations=?
 WHERE id=?`, access[:], g.AccessUntil.UnixMicro(), g.Version, g.Window.UnixMicro(), g.Rotations, g.ID); err != nil {
			return err
		}
	}
	return q.exec("INSERT INTO aaa_oauth_refresh(digest,grant_id,version) VALUES(?,?,?)", refresh[:], g.ID, g.Version)
}
func (g OAuthGrant) Inactive(now time.Time, access bool) string {
	switch {
	case g.Reason != "":
		return g.Reason
	case !now.Before(g.Idle):
		return "idle_expired"
	case access && !now.Before(g.AccessUntil):
		return "access_expired"
	case g.Scope != "mcp" && g.Scope != "mcp offline_access":
		return "insufficient_scope"
	}
	return ""
}

// acceptOAuth runs inside the existing receipt/admission transaction. Any
// later rejection therefore rolls back this update along with the receipt.
func (r *Repository) acceptOAuth(ctx context.Context, tx *sql.Tx, access auth.OAuthAccess) (auth.OAuthActivity, error) {
	if access == (auth.OAuthAccess{}) {
		return auth.OAuthActivity{}, nil
	}
	q := OAuthTx{ctx, tx, r.databaseTime()}
	a := auth.OAuthActivity{GrantID: access.GrantID, Owner: access.Owner, At: q.Now}
	g, err := q.Grant(access.Issuer, access.GrantID)
	if errors.Is(err, sql.ErrNoRows) {
		a.Reason = "unknown_grant"
		return a, auth.ErrOAuthAccess
	}
	if err != nil {
		return a, err
	}
	a.Before, a.Linked, a.LastUsed = g.Idle, g.Linked, g.LastUsed
	a.AccessUntil, a.Scope, a.ClientID, a.RedirectURI = g.AccessUntil, g.Scope, g.ClientID, g.RedirectURI
	a.Reason = g.Inactive(q.Now, true)
	if a.Reason == "" && access.Blocked() {
		a.Reason = "key_reconciliation_pending"
	}
	if a.Reason == "" && (access.Version != g.Version || access.Owner != g.Owner) {
		a.Reason = "authorization_changed"
	}
	if a.Reason != "" {
		return a, auth.ErrOAuthAccess
	}
	a.After = q.Now.Add(auth.OAuthIdleLifetime)
	err = q.exec("UPDATE aaa_oauth_grants SET last_used_at=?,idle_expires_at=? WHERE id=?", q.Now.UnixMicro(), a.After.UnixMicro(), g.ID)
	return a, err
}
