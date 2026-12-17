package worker

import (
	"context"
	"time"
)

type ManagementIdentity struct {
	Contact Contact
	Hook    string
	Exact   bool
}

type managementKey struct{}

func WithManagement(ctx context.Context, identity ManagementIdentity) context.Context {
	return context.WithValue(ctx, managementKey{}, identity)
}

func ManagementFrom(ctx context.Context) (ManagementIdentity, bool) {
	m, ok := ctx.Value(managementKey{}).(ManagementIdentity)
	return m, ok
}

type ManagementStatus struct {
	Pair    Contact   `json:"pair"`
	Hook    string    `json:"hook_id"`
	Checked time.Time `json:"checked_at"`
	Tasks   bool      `json:"agent_tasks"`
	Blocker string    `json:"blocker,omitempty"`
}

type ManagementCheck struct {
	Probe      bool   `json:"probe,omitempty"`
	Version    int    `json:"protocol_version"`
	Sequence   int64  `json:"sequence"`
	Invocation string `json:"invocation_id"`
	Tasks      bool   `json:"agent_tasks"`
	Blocker    string `json:"blocker,omitempty"`
}

type ManagementReply struct {
	Sequence int64         `json:"sequence"`
	WorkerID string        `json:"worker_id"`
	Doctor   *ControlGrant `json:"doctor,omitempty"`
	Task     string        `json:"task_id,omitempty"`
	Retry    string        `json:"retry_id,omitempty"`
	Blocker  string        `json:"blocker,omitempty"`
}

type TaskPickup struct {
	Version      int    `json:"protocol_version"`
	SubmissionID string `json:"submission_id"`
	Invocation   string `json:"invocation_id"`
	Task         string `json:"task_id"`
}
