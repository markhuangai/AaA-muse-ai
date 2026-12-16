package service

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/markhuangai/AaA-muse-ai/internal/auth"
	"github.com/markhuangai/AaA-muse-ai/internal/inference"
	"github.com/markhuangai/AaA-muse-ai/internal/media"
	"github.com/markhuangai/AaA-muse-ai/internal/sqlite"
)

// Seed only the post-exchange grant state. Admissions run through the real
// broker and repository, with two broker handles sharing the database.
type admissionFixture struct {
	a, b        *Broker
	db          *sql.DB
	log         *slog.Logger
	out         bytes.Buffer
	now, linked time.Time
	access      auth.OAuthAccess
}

func newAdmissionFixture(t *testing.T) *admissionFixture {
	t.Helper()
	f := &admissionFixture{
		linked: time.Date(2026, 1, 1, 12, 33, 4, 123456000, time.UTC),
		access: auth.OAuthAccess{Owner: "owner", GrantID: strings.Repeat("a", 32), Issuer: "https://broker.example", Version: 1},
	}
	f.now = f.linked.Add(29 * 24 * time.Hour)
	f.log = slog.New(slog.NewJSONHandler(&f.out, &slog.HandlerOptions{Level: slog.LevelDebug})).With("request_id", "admission-fixture")
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "broker.sqlite3")
	store := media.New(t.TempDir())
	clock := func() time.Time { return f.now }
	open := func() *Broker {
		repo, err := sqlite.OpenWithClock(t.Context(), path, clock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(repo.Close)
		if err = repo.Bootstrap(t.Context()); err != nil {
			t.Fatal(err)
		}
		b := NewBroker(repo, rand.Reader, clock, nil)
		b.Media = store
		return b
	}
	f.a, f.b = open(), open()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f.db = db
	f.seed(t, f.access)
	return f
}

func (f *admissionFixture) seed(t *testing.T, access auth.OAuthAccess) {
	t.Helper()
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO aaa_oauth_grants
		(id,issuer,client_id,redirect_uri,owner,scope,linked_at,idle_expires_at,access_expires_at,access_hash)
		VALUES(?,?,'connector','https://chatgpt.com/connector_platform_oauth_redirect',?,'mcp',?,?,?,randomblob(32))`,
		access.GrantID, access.Issuer, access.Owner, f.linked.UnixMicro(), f.linked.Add(720*time.Hour).UnixMicro(), f.now.Add(15*time.Minute).UnixMicro())
	if err != nil {
		t.Fatal(err)
	}
}

func (f *admissionFixture) check(t *testing.T, access auth.OAuthAccess, last time.Time) {
	t.Helper()
	var used sql.NullInt64
	var expiry int64
	err := f.db.QueryRowContext(t.Context(), "SELECT last_used_at,idle_expires_at FROM aaa_oauth_grants WHERE id=?", access.GrantID).Scan(&used, &expiry)
	if err != nil {
		t.Fatal(err)
	}
	base := last
	if base.IsZero() {
		base = f.linked
	}
	if used.Valid != (!last.IsZero()) || (used.Valid && used.Int64 != last.UnixMicro()) || expiry != base.Add(720*time.Hour).UnixMicro() {
		t.Fatalf("unexpected activity for %s: used=%v deadline=%d want last=%v", access.GrantID, used, expiry, last)
	}
}

func admissionPrompt(id string) inference.RequestInput {
	return inference.RequestInput{Version: inference.Version, SubmissionID: id, TimeoutSeconds: 300,
		Messages: []inference.Item{{Type: "message", Role: "user", Text: "local fixture"}}, Tools: []inference.Tool{}}
}

func TestOAuthTextAdmissionReplayAndExclusions(t *testing.T) {
	f := newAdmissionFixture(t)
	ctx := WithOAuthAccess(t.Context(), f.access)
	other := f.access
	other.GrantID = strings.Repeat("b", 32)
	f.seed(t, other)
	input := admissionPrompt("text")
	view, err := f.a.SubmitRequest(ctx, f.log, "owner", "", input)
	if err != nil || view.State != "queued" {
		t.Fatal(view, err)
	}
	f.check(t, f.access, f.now)
	f.check(t, other, time.Time{})
	f.now = f.now.Add(time.Second)
	replayed, err := f.b.SubmitRequest(ctx, f.log, "owner", "", input)
	if err != nil || replayed.ID != view.ID {
		t.Fatal("lost response replay", err)
	}
	last := f.now
	f.check(t, f.access, last)
	f.now = f.now.Add(time.Second)
	for _, c := range []struct {
		name      string
		delegated bool
	}{{"direct", false}, {"other grant", true}} {
		callCtx := t.Context()
		if c.delegated {
			callCtx = WithOAuthAccess(callCtx, other)
		}
		got, err := f.a.SubmitRequest(callCtx, f.log, "owner", "", input)
		if err != nil || got.ID != view.ID {
			t.Fatal(c.name, err)
		}
		f.check(t, f.access, last)
	}
	f.check(t, other, f.now)
	f.now = f.now.Add(time.Second)
	if _, err = f.b.ReadRequest(ctx, f.log, "owner", view.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err = f.b.SubmitRequest(ctx, f.log, "wrong", "", input); !errors.Is(err, auth.ErrOAuthAccess) {
		t.Fatal(err)
	}
	input.Messages[0].Text = "different"
	_, err = f.b.SubmitRequest(ctx, f.log, "owner", "", input)
	requireInferenceReason(t, err, "submission_conflict")
	_, err = f.b.SubmitRequest(ctx, f.log, "owner", "", admissionPrompt(""))
	requireInferenceReason(t, err, "invalid_submission_id")
	f.check(t, f.access, last)
	var jobs int
	if err = f.db.QueryRowContext(ctx, "SELECT count(*) FROM aaa_inference_jobs").Scan(&jobs); err != nil || jobs != 1 {
		t.Fatal(jobs, err)
	}
	log := f.out.String()
	if strings.Count(log, `"msg":"oauth.activity"`) != 3 || !strings.Contains(log, `"receipt_replay":true`) ||
		!strings.Contains(log, `"idle_expires_at_before"`) || !strings.Contains(log, `"job_id"`) || !strings.Contains(log, `"msg":"oauth.rejected"`) {
		t.Fatal("missing or spurious committed activity/receipt evidence")
	}
}

func TestOAuthMediaCreationReplayAndPoll(t *testing.T) {
	for _, test := range []struct{ format, kind, wrong string }{{"wav", "audio/wav", "video/mp4"}, {"mp4", "video/mp4", "audio/wav"}} {
		t.Run(test.format, func(t *testing.T) {
			f := newAdmissionFixture(t)
			ctx := WithOAuthAccess(t.Context(), f.access)
			data, err := f.a.SubmitPromptMedia(ctx, f.log, "owner", "media", test.format, "fixture", nil)
			status := decodeResult[MediaStatus](t, data, err)
			f.check(t, f.access, f.now)
			f.now = f.now.Add(time.Second)
			data, err = f.b.SubmitPromptMedia(ctx, f.log, "owner", "media", test.format, "fixture", nil)
			if decodeResult[MediaStatus](t, data, err).ID != status.ID {
				t.Fatal("duplicated media")
			}
			f.check(t, f.access, f.now)
			for range 2 {
				f.now = f.now.Add(time.Minute)
				poll, token, err := f.b.PollMedia(ctx, f.log, "owner", status.ID, test.kind)
				if err != nil || token != "" || poll.State != "queued" {
					t.Fatal("status", err)
				}
				f.check(t, f.access, f.now)
			}
			last := f.now
			f.now = f.now.Add(time.Second)
			_, err = f.a.SubmitPromptMedia(ctx, f.log, "owner", "media", test.format, "changed", nil)
			requireInferenceReason(t, err, "submission_conflict")
			_, _, err = f.a.PollMedia(ctx, f.log, "owner", status.ID, test.wrong)
			requireInferenceReason(t, err, "media_not_found")
			_, _, err = f.a.PollMedia(ctx, f.log, "owner", strings.Repeat("0", 32), test.kind)
			requireInferenceReason(t, err, "inference_not_found")
			other := f.access
			other.GrantID, other.Owner = strings.Repeat("c", 32), "other"
			f.seed(t, other)
			_, _, err = f.a.PollMedia(WithOAuthAccess(t.Context(), other), f.log, "other", status.ID, test.kind)
			requireInferenceReason(t, err, "media_not_found")
			f.check(t, other, time.Time{})
			if _, _, err = f.a.PollMedia(t.Context(), f.log, "owner", status.ID, test.kind); err != nil {
				t.Fatal(err)
			}
			if _, _, err = f.a.ReadMedia(ctx, f.log, "owner", status.ID, false); err != nil {
				t.Fatal(err)
			}
			f.check(t, f.access, last)
			if strings.Count(f.out.String(), `"msg":"oauth.activity"`) != 4 {
				t.Fatal("incorrect poll activity count")
			}
		})
	}
}

func TestOAuthAdmissionLateStorageFailureRollsBack(t *testing.T) {
	f := newAdmissionFixture(t)
	ctx := WithOAuthAccess(t.Context(), f.access)
	if _, err := f.db.ExecContext(ctx, `CREATE TRIGGER fail_save BEFORE INSERT ON aaa_inference_receipts
		BEGIN SELECT RAISE(ABORT,'private_storage_sentinel'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.a.SubmitRequest(ctx, f.log, "owner", "", admissionPrompt("rollback")); err == nil || sqlite.Classify(err).Outcome != "rolled_back" {
		t.Fatal(err)
	}
	f.check(t, f.access, time.Time{})
	var saved int
	if err := f.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM aaa_inference_jobs)+(SELECT count(*) FROM aaa_experiments)+
		(SELECT count(*) FROM aaa_inference_receipts)+(SELECT count(*) FROM aaa_model_requests)`).Scan(&saved); err != nil || saved != 0 {
		t.Fatal(saved, err)
	}
	log := f.out.String()
	for _, field := range []string{`"msg":"oauth.failed"`, `"transaction_outcome":"rolled_back"`, `"grant_id"`, `"sqlite_code"`, `"storage_phase":"statement"`} {
		if !strings.Contains(log, field) {
			t.Fatal("missing rollback evidence", field)
		}
	}
	if strings.Contains(log, "private_storage_sentinel") || strings.Contains(log, "oauth.activity") {
		t.Fatal("leaked detail or reported uncommitted activity")
	}
}

func TestOAuthAdmissionRequiresAtomicRepository(t *testing.T) {
	b, repo, l, out := inferenceFixture()
	ctx := WithOAuthAccess(t.Context(), auth.OAuthAccess{Owner: "owner", GrantID: "grant", Version: 1})
	if _, err := b.SubmitRequest(ctx, l, "owner", "", admissionPrompt("unsupported")); !errors.Is(err, auth.ErrOAuthAccess) {
		t.Fatal(err)
	}
	repo.fail = &sqlite.Failure{Reason: "database_unavailable", Phase: "commit", Outcome: "uncertain"}
	if _, err := b.SubmitRequest(ctx, l, "owner", "", admissionPrompt("uncertain")); err == nil || err.Error() != "oauth_admission_uncertain" {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"transaction_outcome":"uncertain"`) || strings.Contains(out.String(), "oauth.activity") {
		t.Fatal("missing uncertain commit evidence")
	}
}

func TestOAuthReplayMustReturnAValidReceipt(t *testing.T) {
	f := newAdmissionFixture(t)
	ctx := WithOAuthAccess(t.Context(), f.access)
	input := admissionPrompt("text")
	if _, err := f.a.SubmitRequest(t.Context(), f.log, "owner", "", input); err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.SubmitPromptMedia(t.Context(), f.log, "owner", "media", "wav", "fixture", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE aaa_inference_receipts SET data=CAST(json_set(CAST(data AS TEXT),'$.result',json('{}')) AS BLOB)`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.SubmitRequest(ctx, f.log, "owner", "", input); err == nil {
		t.Fatal("accepted empty text receipt")
	}
	if _, err := f.a.SubmitPromptMedia(ctx, f.log, "owner", "media", "wav", "fixture", nil); err == nil {
		t.Fatal("accepted empty media receipt")
	}
	f.check(t, f.access, time.Time{})
}

func TestOAuthAdmissionRepeatedUseOutlivesInitialDeadline(t *testing.T) {
	f := newAdmissionFixture(t)
	input := admissionPrompt("long-lived")
	view, err := f.a.SubmitRequest(WithOAuthAccess(t.Context(), f.access), f.log, "owner", "", input)
	if err != nil {
		t.Fatal(err)
	}
	for _, day := range []int{58, 87} {
		prior := f.now
		f.now = f.linked.Add(time.Duration(day) * 24 * time.Hour)
		// The rotation changes the token version, not the idle deadline.
		repo := f.a.repo.(*sqlite.Repository)
		if err := repo.OAuthTransaction(t.Context(), true, func(q *sqlite.OAuthTx) error {
			g, err := q.Grant(f.access.Issuer, f.access.GrantID)
			if err != nil {
				return err
			}
			g.Version++
			g.AccessUntil = q.Now.Add(15 * time.Minute)
			return q.SaveRotation(g, [32]byte{byte(day)}, [32]byte{byte(day), 1})
		}); err != nil {
			t.Fatal(err)
		}
		f.check(t, f.access, prior)
		if _, err := f.b.SubmitRequest(WithOAuthAccess(t.Context(), f.access), f.log, "owner", "", input); !errors.Is(err, auth.ErrOAuthAccess) {
			t.Fatal("stale version unexpectedly replayed", err)
		}
		f.check(t, f.access, prior)
		f.access.Version++
		got, err := f.b.SubmitRequest(WithOAuthAccess(t.Context(), f.access), f.log, "owner", "", input)
		if err != nil || got.ID != view.ID {
			t.Fatal("current version did not reconcile original receipt", err)
		}
		f.check(t, f.access, f.now)
	}
}

func TestOAuthAdmissionDeadlineAndRevokedReplay(t *testing.T) {
	for _, offset := range []time.Duration{-time.Microsecond, 0, time.Microsecond} {
		t.Run(offset.String(), func(t *testing.T) {
			f := newAdmissionFixture(t)
			ctx := WithOAuthAccess(t.Context(), f.access)
			deadline := f.linked.Add(720 * time.Hour)
			f.now = deadline.Add(offset)
			if _, err := f.db.ExecContext(ctx, "UPDATE aaa_oauth_grants SET access_expires_at=?", deadline.Add(time.Minute).UnixMicro()); err != nil {
				t.Fatal(err)
			}
			input := admissionPrompt("deadline")
			view, err := f.a.SubmitRequest(ctx, f.log, "owner", "", input)
			if offset >= 0 {
				if !errors.Is(err, auth.ErrOAuthAccess) || !strings.Contains(f.out.String(), "idle_expired") {
					t.Fatal("expected idle rejection", err)
				}
				f.check(t, f.access, time.Time{})
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			last := f.now
			f.check(t, f.access, last)
			if _, err = f.db.ExecContext(ctx, "UPDATE aaa_oauth_grants SET reason='revoked'"); err != nil {
				t.Fatal(err)
			}
			f.now = f.now.Add(time.Second)
			if _, err = f.b.SubmitRequest(ctx, f.log, "owner", "", input); !errors.Is(err, auth.ErrOAuthAccess) {
				t.Fatal("revoked replay", err)
			}
			// Already admitted work remains readable by the waiting tool, and a
			// direct client still owns the same receipt.
			if got, err := f.a.ReadRequest(ctx, f.log, "owner", view.ID, ""); err != nil || got.ID != view.ID {
				t.Fatal("admitted work lost", err)
			}
			if got, err := f.b.SubmitRequest(t.Context(), f.log, "owner", "", input); err != nil || got.ID != view.ID {
				t.Fatal("direct replay lost", err)
			}
			f.check(t, f.access, last)
		})
	}
}
