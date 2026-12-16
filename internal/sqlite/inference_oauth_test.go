package sqlite

import (
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/markhuangai/AaA-muse-ai/internal/auth"
	"github.com/markhuangai/AaA-muse-ai/internal/inference"
)

// Hold the first broker's IMMEDIATE transaction while a second broker starts
// admission. The second must sample time and read the grant after the lock,
// not use the authorization snapshot that entered the HTTP handler.
func TestOAuthAdmissionFenceAcrossWriters(t *testing.T) {
	for _, change := range []string{"revoke", "rotate", "idle", "access"} {
		for _, path := range []string{"routing", "ordinary"} {
			t.Run(change+"/"+path, func(t *testing.T) {
				ctx := t.Context()
				file := privatePath(t)
				first, second := openRepo(t, file), openRepo(t, file)
				if err := first.Bootstrap(ctx); err != nil {
					t.Fatal(err)
				}
				enroll(t, first, "worker")
				seed := seedRequest(t, first, "race", "worker", false)
				now := time.Date(2026, 2, 5, 13, 0, 0, 123456000, time.UTC)
				var micros atomic.Int64
				micros.Store(now.UnixMicro())
				clock := func() time.Time { return time.UnixMicro(micros.Load()).UTC() }
				first.now, second.now = clock, clock
				grant := OAuthGrant{ID: "only", Issuer: "https://broker.example", Owner: "owner", ClientID: "client", Scope: "mcp", Version: 1,
					Linked: now.Add(-time.Hour), Idle: now.Add(719 * time.Hour), AccessUntil: now.Add(time.Microsecond)}
				if change == "idle" {
					grant.Idle = now.Add(time.Microsecond)
					grant.Linked = grant.Idle.Add(-720 * time.Hour)
					grant.AccessUntil = now.Add(time.Minute)
				}
				if err := first.OAuthTransaction(ctx, true, func(q *OAuthTx) error { return q.SaveRotation(grant, [32]byte{1}, [32]byte{2}) }); err != nil {
					t.Fatal(err)
				}
				attempt := &inference.OAuthAdmission{Access: auth.OAuthAccess{GrantID: grant.ID, Issuer: grant.Issuer, Owner: grant.Owner, Version: 1}}
				ref := inference.Ref{OAuth: attempt, JobID: seed.JobID, Principal: "media:owner"}
				if path == "routing" {
					ref = inference.Ref{OAuth: attempt, Routing: true, Admission: true, Principal: "client:owner", ClientID: "owner", SubmissionID: "race"}
				}
				done := make(chan error, 1)
				var applied atomic.Bool
				err := first.OAuthTransaction(ctx, true, func(q *OAuthTx) error {
					switch change {
					case "revoke":
						if err := q.Revoke(grant, "revoked"); err != nil {
							return err
						}
					case "rotate":
						grant.Version++
						if err := q.SaveRotation(grant, [32]byte{3}, [32]byte{4}); err != nil {
							return err
						}
					}
					go func() {
						done <- second.WithinInference(ctx, ref, func(s *inference.State) error {
							applied.Store(true)
							return nil
						})
					}()
					deadline := time.Now().Add(time.Second)
					for len(second.writeSem) == 0 {
						if time.Now().After(deadline) {
							return errors.New("admission did not enter writer")
						}
						runtime.Gosched()
					}
					if change == "idle" || change == "access" {
						micros.Add(1)
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				if err = <-done; !errors.Is(err, auth.ErrOAuthAccess) || applied.Load() || Classify(err).Outcome != "rolled_back" {
					t.Fatal("stale grant reached callback or was not rolled back", err)
				}
				if !attempt.Activity.At.Equal(clock()) || attempt.Activity.Reason == "" {
					t.Fatal("missing post-lock activity evidence", attempt.Activity)
				}
				if err = first.OAuthTransaction(ctx, false, func(q *OAuthTx) error {
					got, err := q.Grant(grant.Issuer, grant.ID)
					if err != nil {
						return err
					}
					if !got.LastUsed.IsZero() || !got.Idle.Equal(grant.Idle) || got.Version != grant.Version || (change == "revoke" && got.Reason != "revoked") {
						return errors.New("denied admission changed grant state")
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}
