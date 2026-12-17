package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/markhuangai/AaA-muse-ai/internal/inference"
	"github.com/markhuangai/AaA-muse-ai/internal/worker"
)

func readManagement(ctx context.Context, tx *sql.Tx, id string) (*worker.ManagementStatus, error) {
	var raw []byte
	err := tx.QueryRowContext(ctx, "SELECT status FROM aaa_worker_management WHERE worker_id=?1", id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var result worker.ManagementStatus
	return &result, decodeInference(raw, &result)
}

func verifyManagement(ctx context.Context, tx *sql.Tx, id string, m worker.ManagementIdentity) (*worker.ManagementStatus, error) {
	status, err := readManagement(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if status == nil || status.Pair != m.Contact || status.Hook != m.Hook {
		return nil, inference.Reject("management_installation_changed", 409)
	}
	return status, nil
}

func (r *Repository) CheckManagement(ctx context.Context, key [32]byte, in worker.ManagementCheck, broker worker.UpdateBroker) (reply worker.ManagementReply, changed, replay bool, err error) {
	m, ok := worker.ManagementFrom(ctx)
	if !ok {
		return reply, false, false, inference.Reject("management_route_required", 409)
	}
	hash, err := inference.Hash([]any{in, m.Contact, m.Hook})
	if err != nil {
		return
	}
	err = r.write(ctx, func(tx *sql.Tx) error {
		id, e := nativeWorker(ctx, tx, key)
		if e != nil {
			return e
		}
		if m.Hook != "aaa-muse-worker-"+id {
			return inference.Reject("foreign_hook", 409)
		}
		prior, e := readManagement(ctx, tx, id)
		if e != nil {
			return e
		}
		update, e := readWorkerUpdate(ctx, tx, id)
		if e != nil {
			return e
		}
		if prior == nil || prior.Pair != m.Contact || prior.Hook != m.Hook {
			var anchored bool
			if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM aaa_worker_management_pairs
                WHERE worker_id=?1 AND hook=?2 AND version=?3 AND digest=?4)`, id, m.Hook, m.Contact.Version, m.Contact.Digest).Scan(&anchored); e != nil {
				return e
			}
			// A second broker upgrade can occur after the paired probe but before the promoted manager's first check.
			if !anchored || update.Contact != m.Contact || update.Active() || (prior != nil && !(worker.UpdateTarget{PackagePin: worker.PackagePin{Version: m.Contact.Version}, Contract: m.Contact.Contract}).Advances(prior.Pair)) {
				return inference.Reject("management_pair_unverified", 409)
			}
		}
		if in.Probe {
			if !m.Exact || update.Contact != m.Contact || update.Active() {
				return inference.Reject("management_pair_unverified", 409)
			}
			reply.WorkerID, reply.Sequence = id, in.Sequence
			return nil
		}
		if prior != nil {
			var seq int64
			var input string
			var saved []byte
			if e = tx.QueryRowContext(ctx, "SELECT sequence,request_hash,response FROM aaa_worker_management WHERE worker_id=?1", id).Scan(&seq, &input, &saved); e != nil {
				return e
			}
			if in.Sequence < seq || (in.Sequence == seq && input != hash) {
				return inference.Reject("management_sequence_conflict", 409)
			}
			if in.Sequence == seq {
				replay = true
				return decodeInference(saved, &reply)
			}
		}
		now := r.databaseTime()
		status := worker.ManagementStatus{Pair: m.Contact, Hook: m.Hook, Checked: now, Tasks: in.Tasks, Blocker: in.Blocker}
		var held bool
		if e = tx.QueryRowContext(ctx, heldPullJob, id).Scan(&held); e != nil {
			return e
		}
		switch {
		case held:
			status.Blocker = "worker_has_held_work"
		case update.Active() || update.State == "offered":
			status.Blocker = "update_" + update.State
		}
		reply.WorkerID, reply.Sequence = id, in.Sequence
		if e = managementDoctor(ctx, tx, id, status, &reply); e != nil {
			return e
		}
		retry, e := retryUpdateOp(ctx, tx, id, "queued", "", now)
		if e != nil {
			return e
		}
		if retry == nil && status.Blocker == "" && update.State == "deferred" {
			status.Blocker = update.Reason
		}
		if retry != nil {
			reply.Retry = retry.ID
			if status.Blocker == "" {
				target, reason, e := agreedTarget(ctx, tx, now, broker)
				if e != nil {
					return e
				}
				if reason == "" {
					switch {
					case target == nil:
						reason = "update_target_unavailable"
					case target.Contract != m.Contact.Contract:
						reason = "unsupported_worker_migration"
					case target.Version == m.Contact.Version && target.SHA256 != m.Contact.Digest:
						reason = "release_digest_conflict"
					case !target.Advances(m.Contact):
						reason = "update_requires_newer_pair"
					case retry.Pair.Version != "" && (retry.Pair.Version != target.Version || retry.Pair.Digest != target.SHA256 || retry.Pair.Contract != target.Contract):
						reason = "update_target_changed"
					}
				}
				status.Blocker = reason
			}
			firstSeen := retry.SeenAt == nil
			if firstSeen {
				retry.SeenAt = &now
			}
			if retry.Reason != status.Blocker || firstSeen {
				retry.Reason = status.Blocker
				if e = saveControl(ctx, tx, worker.WorkerOp, *retry); e != nil {
					return e
				}
			}
		}
		if in.Tasks && !held && !update.Active() && update.State != "offered" && in.Blocker == "" && update.Contact == m.Contact {
			reply.Task, e = waitingManagementTask(ctx, tx, id, now, m.Contact)
			if e != nil {
				return e
			}
		}
		reply.Blocker = status.Blocker
		changed = prior == nil || prior.Blocker != status.Blocker
		data, e := json.Marshal(status)
		if e != nil {
			return e
		}
		response, e := json.Marshal(reply)
		if e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, `INSERT INTO aaa_worker_management(worker_id,status,sequence,request_hash,response)
  VALUES(?1,?2,?3,?4,?5) ON CONFLICT(worker_id) DO UPDATE SET status=excluded.status, sequence=excluded.sequence,
  request_hash=excluded.request_hash,response=excluded.response`, id, data, in.Sequence, hash, response)
		return e
	})
	return
}

func managementDoctor(ctx context.Context, tx *sql.Tx, id string, s worker.ManagementStatus, reply *worker.ManagementReply) error {
	var op string
	err := tx.QueryRowContext(ctx, `SELECT id FROM aaa_worker_ops WHERE worker_id=?1 AND kind='doctor' AND state='queued'
 AND deadline_at>?2 AND json_extract(CAST(data AS TEXT),'$.management')=1 ORDER BY created_at,id LIMIT 1`, id, s.Checked.UnixMicro()).Scan(&op)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	record, err := readControl(ctx, tx, worker.WorkerOp, op, true)
	if err != nil {
		return err
	}
	reply.Doctor = &worker.ControlGrant{ID: op, OperationID: op, ClaimID: "doctor-" + op, Generation: 1, ClaimedAt: s.Checked, DeadlineAt: record.DeadlineAt, Kind: worker.Doctor}
	record.State, record.Claim, record.ClaimedAt, record.SeenAt = "claimed", reply.Doctor, &s.Checked, &s.Checked
	record.Pair, record.Checker = s.Pair, s.Hook
	return saveControl(ctx, tx, worker.WorkerOp, record)
}

func waitingManagementTask(ctx context.Context, tx *sql.Tx, id string, now time.Time, pair worker.Contact) (string, error) {
	for {
		var task string
		err := tx.QueryRowContext(ctx, `SELECT id FROM aaa_agent_tasks WHERE worker_id=?1 AND state='queued' AND deadline_at>?2
 AND json_extract(CAST(data AS TEXT),'$.management')=1 ORDER BY created_at,id LIMIT 1`, id, now.UnixMicro()).Scan(&task)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		record, err := readControl(ctx, tx, worker.AgentTask, task, true)
		if err != nil {
			return "", err
		}
		if record.Pair == pair {
			return task, nil
		}
		record.Interrupt("interrupted", "management_installation_changed", now)
		if err = saveControl(ctx, tx, worker.AgentTask, record); err != nil {
			return "", err
		}
	}
}

func managementPickup(ctx context.Context, tx *sql.Tx, owner string, m worker.ManagementIdentity, now time.Time) (worker.ControlAdmission, error) {
	state := worker.ControlAdmission{Now: now}
	status, err := verifyManagement(ctx, tx, owner, m)
	if err != nil {
		return state, err
	}
	update, err := readWorkerUpdate(ctx, tx, owner)
	if err != nil {
		return state, err
	}
	var held bool
	if err = tx.QueryRowContext(ctx, heldPullJob, owner).Scan(&held); err != nil {
		return state, err
	}
	capability, err := workerCapability(ctx, tx, owner)
	if err != nil {
		return state, err
	}
	if held || capability == nil || !capability.AgentTasks || !status.Tasks || update.Active() || update.State == "offered" || update.Contact != m.Contact || now.Sub(status.Checked) > time.Minute {
		return state, inference.Reject("management_pickup_blocked", 409)
	}
	state.Management = status
	return state, nil
}
