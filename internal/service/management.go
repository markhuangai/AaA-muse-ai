package service

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/markhuangai/AaA-muse-ai/internal/auth"
	"github.com/markhuangai/AaA-muse-ai/internal/inference"
	"github.com/markhuangai/AaA-muse-ai/internal/worker"
)

type managementRepository interface {
	CheckManagement(context.Context, [32]byte, worker.ManagementCheck, worker.UpdateBroker) (worker.ManagementReply, bool, bool, error)
}

func (b *Broker) CheckManagement(ctx context.Context, logger *slog.Logger, credential string, in worker.ManagementCheck) (worker.ManagementReply, error) {
	var reply worker.ManagementReply
	if !auth.ValidToken(credential, auth.WorkerPrefix) {
		return reply, inference.Reject("invalid_worker_credential", 401)
	}
	if in.Version != 1 || in.Sequence < 1 || !inference.Identifier.MatchString(in.Invocation) {
		return reply, inference.Reject("invalid_management_check", 400)
	}
	switch in.Blocker {
	case "", "pending_pull", "pending_claim", "pending_operation", "pending_task", "pending_update", "state_unavailable", "pending_pickup":
	default:
		return reply, inference.Reject("invalid_management_blocker", 400)
	}
	repo, ok := b.repo.(managementRepository)
	if !ok {
		return reply, errors.New("management_unavailable")
	}
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	started := b.now()
	broker, _ := b.updateRecord()
	reply, changed, replayed, err := repo.CheckManagement(bounded, auth.Digest(credential), in, broker)
	m, _ := worker.ManagementFrom(ctx)
	logger = logger.With("worker_id", reply.WorkerID, "hook_id", m.Hook, "invocation_id", in.Invocation, "management_sequence", in.Sequence, "protocol_version", in.Version, "worker_version", m.Contact.Version, "target", broker.Target, "duration_ms", b.now().Sub(started).Milliseconds())
	if reply.Retry != "" {
		logger = logger.With("operation_id", reply.Retry)
	}
	if err != nil {
		var rejection *inference.Rejection
		if !errors.As(err, &rejection) {
			logger.Error("worker.management_failed", "cause", err.Error(), "phase", "check")
		}
		return reply, err
	}
	if reply.Doctor != nil {
		logger = logger.With("doctor_id", reply.Doctor.ID)
	}
	logger.Debug("worker.management_check", "input", in, "output", reply, "replayed", replayed)
	if changed && reply.Blocker != "" {
		logger.Warn("worker.management_deferred", "reason", reply.Blocker, "corrective_action", "Resolve the reported blocker before update or task pickup.")
	}
	return reply, nil
}

func (b *Broker) PickupManagementTask(ctx context.Context, logger *slog.Logger, credential string, input worker.TaskPickup) (json.RawMessage, string, error) {
	if err := inference.VersionAndID(input.Version, input.SubmissionID); err != nil {
		return nil, "", err
	}
	if !inference.Identifier.MatchString("event-hook-"+input.Invocation) || input.Invocation == "" || !inference.Identifier.MatchString(input.Task) {
		return nil, "", inference.Reject("invalid_management_pickup", 400)
	}
	ref, err := workerControlRef(worker.AgentTask, credential, input.Task, input.SubmissionID)
	if err != nil {
		return nil, "", err
	}
	ref.Pickup = true
	return b.changeWorkerControl(ctx, logger, ref, "claimed", input, func(record *worker.ControlRecord, state worker.ControlAdmission) (any, error) {
		if !record.Management || state.Management == nil || record.State != "queued" || !state.Now.Before(record.DeadlineAt) {
			return nil, inference.Reject("management_pickup_blocked", 409)
		}
		grant := &worker.ControlGrant{ID: record.ID, OperationID: record.ID, ClaimID: "agent_task-" + record.ID, Generation: 1, ClaimedAt: state.Now, DeadlineAt: record.DeadlineAt}
		record.Held, record.Claim, record.ClaimedAt, record.State = true, grant, &state.Now, "claimed"
		record.PullOccurrence = input.Invocation
		return grant, nil
	})
}
