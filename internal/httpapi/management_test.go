package httpapi

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/markhuangai/AaA-muse-ai/internal/config"
	"github.com/markhuangai/AaA-muse-ai/internal/inference"
	"github.com/markhuangai/AaA-muse-ai/internal/service"
	"github.com/markhuangai/AaA-muse-ai/internal/worker"
)

func TestManagementAcrossPairedUpgrade(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	path := filepath.Join(mediaSQLiteDirectory(t), "broker.sqlite3")
	clock := func() time.Time { return now }
	h, repo := openPullHTTP(t, path, clock)
	key, id := controlWorker(t, h)
	other, _ := controlWorker(t, h)
	root := adminWorkerPrefix + id
	hook := "aaa-muse-worker-" + id
	pair := worker.Contact{Version: h.Service.Build().Version, Digest: h.Service.Build().WorkerPackage.SHA256, Contract: worker.UpdateContract}
	headers := map[string]string{"X-Muse-Management-Hook": hook, service.WorkerVersionHeader: pair.Version, service.WorkerDigestHeader: pair.Digest}
	check := worker.ManagementCheck{Version: 1, Sequence: 1, Invocation: "initial", Tasks: true}
	controlExchange(t, h, "POST", managementCheck, key, check, headers, 409, nil)
	controlExchange(t, h, "POST", workerPullRoute, key, inference.Pull{Version: 1, Sequence: 1, Checker: hook, Occurrence: "pull-one", ScheduledAt: now, EnteredAt: now}, map[string]string{worker.AgentTasksHeader: "1", weeklyUsageHeader: usageHeaderValue(38, now)}, 200, nil)
	controlExchange(t, h, "POST", managementCheck, key, check, nil, 409, nil)
	controlExchange(t, h, "POST", managementCheck, key, check, headers, 200, nil)
	view := func() workerView {
		var list struct{ Workers []workerView }
		controlExchange(t, h, "GET", "/api/v1/admin/workers", testManagementKey, nil, nil, 200, &list)
		for _, w := range list.Workers {
			if w.ID == id {
				return w
			}
		}
		t.Fatal("worker missing")
		return workerView{}
	}
	before := view()
	build := service.Build{Version: "1.3.0", Revision: strings.Repeat("b", 40), WorkerPackage: service.PairedWorker("1.3.0", strings.Repeat("c", 64))}
	h.Service = service.New(repo, config.Defaults(), build, "upgraded", clock, h.Logger)
	now = now.Add(11 * time.Minute)
	if projected := view(); projected.ConnectionStatus != "offline" || projected.RetryReady == nil || !*projected.RetryReady || projected.RequiredVersion != build.Version {
		t.Fatal("offline management eligibility missing")
	}
	controlExchange(t, h, "GET", workerStatusRoute, key, nil, headers, 426, nil)
	var task worker.ControlItem
	prompt := worker.TaskRequest{ControlRequest: worker.ControlRequest{Version: 1, SubmissionID: "prompt-one"}, Prompt: "private fixture", Installation: &pair}
	controlExchange(t, h, "POST", root+"/agent-tasks", testManagementKey, prompt, nil, 202, &task)
	check.Sequence, check.Invocation = 2, "next"
	var announced worker.ManagementReply
	response := controlExchange(t, h, "POST", managementCheck, key, check, headers, 200, &announced)
	if announced.Task != task.ID || bytes.Contains(response.Body.Bytes(), []byte(prompt.Prompt)) {
		t.Fatal("announcement leaked or lost task")
	}
	pickup := worker.TaskPickup{Version: 1, Task: task.ID, Invocation: "next", SubmissionID: "pickup-one"}
	var grant worker.ControlGrant
	first := controlExchange(t, h, "POST", managementPickup, key, pickup, headers, 200, &grant)
	sibling := pullHTTPClock(t, path, clock)
	again := controlExchange(t, sibling, "POST", managementPickup, key, pickup, headers, 200, nil)
	if grant.ID != task.ID || !bytes.Equal(first.Body.Bytes(), again.Body.Bytes()) {
		t.Fatal("lost pickup did not replay")
	}
	pickup.Invocation = "changed"
	controlExchange(t, h, "POST", managementPickup, key, pickup, headers, 409, nil)
	pickup.SubmissionID = "second"
	controlExchange(t, h, "POST", managementPickup, key, pickup, headers, 409, nil)
	var op worker.ControlItem
	controlExchange(t, h, "POST", root+"/ops", testManagementKey, controlOp(worker.Doctor, "held-doctor"), nil, 202, &op)
	check.Sequence, check.Invocation, check.Blocker = 3, "held", "pending_task"
	var report worker.ManagementReply
	first = controlExchange(t, h, "POST", managementCheck, key, check, headers, 200, &report)
	if report.Doctor == nil || report.Doctor.ID != op.ID || report.Task != "" || report.Blocker != "worker_has_held_work" {
		t.Fatal("held worker could not diagnose independently")
	}
	now = now.Add(time.Second)
	again = controlExchange(t, sibling, "POST", managementCheck, key, check, headers, 200, nil)
	if !bytes.Equal(first.Body.Bytes(), again.Body.Bytes()) {
		t.Fatal("check replay changed")
	}
	check.Blocker = ""
	controlExchange(t, h, "POST", managementCheck, key, check, headers, 409, nil)
	result := worker.ControlResult{Version: 1, SubmissionID: "management-result", ClaimID: report.Doctor.ClaimID, Generation: 1, Outcome: "succeeded", Result: json.RawMessage(`{"blocker":"pending_task"}`)}
	suffix := "ops/" + op.ID + "/result"
	controlExchange(t, h, "POST", managementPrefix+suffix, other, result, headers, 404, nil)
	controlExchange(t, h, "POST", managementPrefix+suffix, key, result, headers, 200, nil)
	controlExchange(t, sibling, "POST", workerPrefix+suffix, key, result, nil, 409, nil)
	controlExchange(t, sibling, "POST", managementPrefix+suffix, key, result, headers, 200, nil)
	after := view()
	if before.WeeklyUsage == nil || after.WeeklyUsage == nil || !before.WeeklyUsage.ObservedAt.Equal(after.WeeklyUsage.ObservedAt) || after.WeeklyUsage.UsedPercent != 38 || after.ConnectionStatus != "offline" {
		t.Fatal("management refreshed usage or work status")
	}
	if after.Management == nil || !after.Management.Checked.Equal(now.Add(-time.Second)) || after.CurrentAgentTask == nil || after.CurrentAgentTask.ID != task.ID ||
		!after.CurrentAgentTask.DeadlineAt.Equal(task.DeadlineAt) || !before.LastPollAt.Equal(*after.LastPollAt) || !before.LastContactAt.Equal(*after.LastContactAt) {
		t.Fatal("management altered work freshness or held slot")
	}
	taskPath := managementPrefix + "agent-tasks/" + task.ID
	bind := inference.WakeBinding{Version: 1, SubmissionID: "bind", ClaimID: grant.ClaimID, Generation: 1, Checker: hook, Previous: "next", Invocation: "wake"}
	controlExchange(t, h, "POST", taskPath+"/bind", key, bind, headers, 200, nil)
	controlExchange(t, sibling, "POST", workerPrefix+"agent-tasks/"+task.ID+"/bind", key, bind, nil, 409, nil)
	start := inference.WorkStart{Version: 1, ClaimID: grant.ClaimID, Generation: 1, LaunchID: "launch", NativeJob: hook, Verification: &inference.NativeStartProof{Reference: grant.ClaimID, NativeJob: hook, NativeRun: "event-hook-wrong", Status: "running"}}
	controlExchange(t, h, "POST", taskPath+"/start", key, start, headers, 409, nil)
	start.Verification.NativeRun = "event-hook-wake"
	first = controlExchange(t, h, "POST", taskPath+"/start", key, start, headers, 200, nil)
	again = controlExchange(t, sibling, "POST", taskPath+"/start", key, start, headers, 200, nil)
	if !bytes.Equal(first.Body.Bytes(), again.Body.Bytes()) {
		t.Fatal("lost start changed brief")
	}
	presence := inference.BusyCheck{Version: 1, ClaimID: grant.ClaimID, Generation: 1, Checker: hook, Occurrence: "still-held", ScheduledAt: now, Reason: "native_observation_pending"}
	controlExchange(t, h, "POST", taskPath+"/presence", key, presence, headers, 200, nil)
	answer := worker.TaskResult{Version: 1, SubmissionID: "answer", ClaimID: grant.ClaimID, Generation: 1, LaunchID: "wrong", Outcome: "completed", Text: "done"}
	controlExchange(t, h, "POST", taskPath+"/result", key, answer, headers, 409, nil)
	answer.LaunchID = "launch"
	controlExchange(t, h, "POST", taskPath+"/result", key, answer, headers, 200, nil)
	controlExchange(t, sibling, "POST", taskPath+"/result", key, answer, headers, 200, nil)
	stop := inference.Interruption{Version: 1, SubmissionID: "stop", ClaimID: grant.ClaimID, Generation: 1, LaunchID: "launch", NativeJob: hook, NativeRun: "event-hook-wrong", Reason: "execution_confirmed_stopped", VerifiedStart: true}
	controlExchange(t, h, "POST", taskPath+"/interrupt", key, stop, headers, 409, nil)
	if view().CurrentAgentTask == nil {
		t.Fatal("uncertain task lost slot")
	}
	stop.NativeRun = "event-hook-wake"
	controlExchange(t, h, "POST", taskPath+"/interrupt", key, stop, headers, 200, nil)
	if view().CurrentAgentTask != nil {
		t.Fatal("verified settlement retained slot")
	}
	controlExchange(t, h, "POST", root+"/revoke", testManagementKey, nil, nil, 200, nil)
	controlExchange(t, sibling, "POST", managementPrefix+suffix, key, result, headers, 401, nil)
}

func TestManagementInterruptionEvidence(t *testing.T) {
	now := time.Now()
	for _, state := range []string{"cancelled", "interrupted"} {
		for _, item := range []worker.ControlItem{
			{Kind: worker.RetryUpdate, SeenAt: &now},
			{Kind: worker.RetryUpdate, SeenAt: &now, UpdateID: "offered"},
			{Kind: worker.Doctor, Management: true, SeenAt: &now, ClaimedAt: &now},
		} {
			record := worker.ControlRecord{ControlItem: item}
			record.Interrupt(state, "deadline_exceeded", now)
			outcome, stage := "unknown", "native_execution"
			if item.UpdateID == "" && item.ClaimedAt == nil {
				outcome, stage = "not_started", "dispatch_queue"
			}
			if record.RemoteOutcome != outcome || record.Interruption["stage"] != stage {
				t.Fatal("incorrect interruption evidence", record.RemoteOutcome, record.Interruption)
			}
		}
	}
}

func TestManagementRetryAndTaskOrdering(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	path := filepath.Join(mediaSQLiteDirectory(t), "broker.sqlite3")
	clock := func() time.Time { return now }
	h, repo := openPullHTTP(t, path, clock)
	sibling := pullHTTPClock(t, path, clock)
	key, id := controlWorker(t, h)
	root := adminWorkerPrefix + id
	hook := "aaa-muse-worker-" + id
	pair := worker.Contact{Version: h.Service.Build().Version, Digest: h.Service.Build().WorkerPackage.SHA256, Contract: worker.UpdateContract}
	headers := map[string]string{"X-Muse-Management-Hook": hook, service.WorkerVersionHeader: pair.Version, service.WorkerDigestHeader: pair.Digest, worker.AgentTasksHeader: "1"}
	tick := inference.Pull{Version: 1, Sequence: 1, Checker: hook, Occurrence: "idle", ScheduledAt: now, EnteredAt: now}
	poll := func() inference.PullResult {
		var reply inference.PullResult
		controlExchange(t, h, "POST", workerPullRoute, key, tick, headers, 200, &reply)
		return reply
	}
	fresh := func(name string) inference.PullResult {
		now = now.Add(time.Second)
		tick.Sequence++
		tick.ScheduledAt, tick.EnteredAt, tick.Occurrence = now, now, name
		return poll()
	}
	var evidence bytes.Buffer
	h.Logger = slog.New(slog.NewJSONHandler(&evidence, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var seq int64
	check := func(tasks bool, blocker string) worker.ManagementReply {
		seq++
		evidence.Reset()
		var reply worker.ManagementReply
		controlExchange(t, h, "POST", managementCheck, key, worker.ManagementCheck{Version: 1, Sequence: seq, Invocation: "check", Tasks: tasks, Blocker: blocker}, headers, 200, &reply)
		for _, line := range bytes.Split(bytes.TrimSpace(evidence.Bytes()), []byte("\n")) {
			var event map[string]any
			if err := json.Unmarshal(line, &event); err != nil {
				t.Fatal(err)
			}
			if event["msg"] == "worker.management_check" {
				id, present := event["operation_id"]
				if present != (reply.Retry != "") || present && id != reply.Retry {
					t.Fatal("management diagnostic operation ID must be omitted unless a retry is correlated")
				}
				return reply
			}
		}
		t.Fatal("management check diagnostic missing")
		return reply
	}
	view := func() workerView {
		var list struct{ Workers []workerView }
		controlExchange(t, h, "GET", "/api/v1/admin/workers", testManagementKey, nil, nil, 200, &list)
		return list.Workers[0]
	}
	poll()
	check(false, "")
	if !view().AgentTasksReady {
		t.Fatal("paired prompt disabled by management handover")
	}
	check(true, "")
	build := service.Build{Version: "1.3.0", Revision: strings.Repeat("b", 40), WorkerPackage: service.PairedWorker("1.3.0", strings.Repeat("c", 64))}
	h.Service = service.New(repo, config.Defaults(), build, "upgraded", clock, h.Logger)
	enable := func(handler *Handler, name string, target *worker.UpdateTarget) {
		if err := handler.Broker.EnableUpdates(t.Context(), handler.Logger, name, target); err != nil {
			t.Fatal(err)
		}
	}
	target := build.UpdateTarget()
	enable(h, "primary", target)
	var retry worker.ControlItem
	controlExchange(t, h, "POST", root+"/ops", testManagementKey, controlOp(worker.RetryUpdate, "retry"), nil, 202, &retry)
	if reply := check(true, "pending_pull"); reply.Retry != retry.ID || reply.Blocker != "pending_pull" {
		t.Fatal("pending pull not acknowledged")
	}
	controlExchange(t, h, "GET", root+"/ops/"+retry.ID, testManagementKey, nil, nil, 200, &retry)
	if retry.SeenAt == nil || retry.State != "queued" || retry.UpdateID != "" {
		t.Fatal("check started update")
	}
	for range 2 {
		if poll().Update != nil {
			t.Fatal("replayed idle poll offered an update")
		}
	}
	peer := *target
	peer.Version = "1.4.0"
	enable(sibling, "peer", &peer)
	if fresh("mixed").Update != nil || check(true, "").Blocker != "mixed_broker_releases" {
		t.Fatal("disagreement ignored")
	}
	peer.Version = target.Version
	peer.SHA256 = strings.Repeat("d", 64)
	enable(sibling, "peer", &peer)
	if check(true, "").Blocker != "release_digest_conflict" {
		t.Fatal("stale deferral hid digest conflict")
	}
	now = now.Add(31 * time.Second)
	enable(h, "primary", nil)
	if check(true, "").Blocker != "update_target_unavailable" {
		t.Fatal("missing target ignored")
	}
	peer.Version, peer.SHA256 = pair.Version, pair.Digest
	enable(h, "primary", &peer)
	if check(true, "").Blocker != "update_requires_newer_pair" {
		t.Fatal("non-advancing target accepted")
	}
	peer.Version = "1.4.0"
	enable(h, "primary", &peer)
	if check(true, "").Blocker != "update_target_changed" {
		t.Fatal("changed target accepted")
	}
	enable(h, "primary", target)
	if check(true, "").Blocker != "" {
		t.Fatal("obsolete deferral retained")
	}
	submit := func(name string) worker.ControlItem {
		var task worker.ControlItem
		controlExchange(t, h, "POST", root+"/agent-tasks", testManagementKey, worker.TaskRequest{ControlRequest: worker.ControlRequest{Version: 1, SubmissionID: name, TimeoutSeconds: 30}, Prompt: "controlled task", Installation: &pair}, nil, 202, &task)
		return task
	}
	task := submit("priority")
	if check(false, "").Task != "" || check(true, "pending_pull").Task != "" || check(true, "").Task != task.ID {
		t.Fatal("unsafe announcement")
	}
	if fresh("priority").Update != nil {
		t.Fatal("new retry offer displaced recovery task")
	}
	pickup := worker.TaskPickup{Version: 1, Task: task.ID, Invocation: "check", SubmissionID: "pickup"}
	controlExchange(t, h, "POST", managementPickup, key, pickup, headers, 200, nil)
	controlExchange(t, h, "POST", root+"/agent-tasks/"+task.ID+"/cancel", testManagementKey, inference.Cancel{Version: 1, SubmissionID: "cancel"}, nil, 200, &task)
	if !task.Held || task.State != "cancelled" || fresh("held").Update != nil {
		t.Fatal("cancellation released an uncertain claim")
	}
	now = now.Add(31 * time.Second)
	if err := h.Broker.Sweep(t.Context(), h.Logger); err != nil {
		t.Fatal(err)
	}
	if view().CurrentAgentTask == nil {
		t.Fatal("deadline cleared cancelled hold")
	}
}

func TestManagementOfferFencesAndHandover(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }
	path := filepath.Join(mediaSQLiteDirectory(t), "broker.sqlite3")
	h, repo := openPullHTTP(t, path, clock)
	sibling, peer := openPullHTTP(t, path, clock)
	first := setUpdateBuild(t, h, repo, clock, "primary", "1.1.0", "a", "")
	key, id := controlWorker(t, h)
	hook := "aaa-muse-worker-" + id
	root := adminWorkerPrefix + id + "/agent-tasks"
	old := worker.Contact{Version: first.Version, Contract: first.Contract, Digest: first.SHA256}
	headers := map[string]string{worker.AgentTasksHeader: "1", "X-Muse-Management-Hook": hook, service.WorkerVersionHeader: old.Version, service.WorkerDigestHeader: old.Digest}
	poll := func(seq int64, name string) inference.PullResult {
		now = now.Add(time.Second)
		var reply inference.PullResult
		controlExchange(t, h, "POST", workerPullRoute, key, inference.Pull{Version: 1, Sequence: seq, Checker: hook, Occurrence: name, ScheduledAt: now, EnteredAt: now}, headers, 200, &reply)
		return reply
	}
	check := func(seq int64) worker.ManagementReply {
		var reply worker.ManagementReply
		controlExchange(t, h, "POST", managementCheck, key, worker.ManagementCheck{Version: 1, Sequence: seq, Invocation: "tick", Tasks: true}, headers, 200, &reply)
		return reply
	}
	apply := func(offer *worker.UpdateOffer) {
		if offer == nil {
			t.Fatal("missing verified update offer")
		}
		for _, action := range []string{"begin", "activate", "applied"} {
			if action == "applied" {
				headers[service.WorkerVersionHeader], headers[service.WorkerDigestHeader] = offer.Target.Version, offer.Target.SHA256
			}
			controlExchange(t, h, "POST", workerUpdateRoute, key, worker.UpdateRequest{Action: action, ID: offer.ID, Target: offer.Target}, headers, 200, nil)
		}
	}
	headers[service.WorkerVersionHeader] = "1.0.0"
	headers[service.WorkerDigestHeader] = strings.Repeat("e", 64)
	apply(poll(1, "initial").Update)
	poll(2, "confirm")
	check(1)
	setUpdateBuild(t, h, repo, clock, "primary", "1.2.0", "b", "")
	setUpdateBuild(t, sibling, peer, clock, "peer", "1.2.0", "b", "")
	view := func() workerView {
		var list struct{ Workers []workerView }
		controlExchange(t, h, "GET", "/api/v1/admin/workers", testManagementKey, nil, nil, 200, &list)
		return list.Workers[0]
	}
	prior := view()
	if prior.Update.State != "confirmed" || prior.RequiredVersion != "1.2.0" || prior.RetryReady == nil || !*prior.RetryReady || prior.RetryReason != "" {
		t.Fatal("historical confirmation hid newer pair")
	}
	offer := poll(3, "previous-offer").Update
	var task worker.ControlItem
	submit := func(name string) {
		controlExchange(t, h, "POST", root, testManagementKey, worker.TaskRequest{ControlRequest: worker.ControlRequest{Version: 1, SubmissionID: name, TimeoutSeconds: 30}, Prompt: "controlled", Installation: &old}, nil, 202, &task)
	}
	submit("waiting")
	pickup := worker.TaskPickup{Version: 1, Task: task.ID, Invocation: "tick", SubmissionID: "attempt"}
	if check(2).Task != "" {
		t.Fatal("unresolved offer permitted announcement")
	}
	controlExchange(t, h, "POST", managementPickup, key, pickup, headers, 409, nil)
	newer := poll(4, "superseding").Update
	if newer == nil || offer == nil || newer.ID == offer.ID {
		t.Fatal("offer not superseded")
	}
	controlExchange(t, sibling, "POST", workerUpdateRoute, key, worker.UpdateRequest{Action: "begin", ID: offer.ID, Target: offer.Target}, headers, 409, nil)
	apply(newer)
	poll(5, "successor")
	if !view().AgentTasksReady {
		t.Fatal("paired v2 prompt not ready during handover")
	}
	if check(3).Task != "" {
		t.Fatal("new release accepted stale prompt")
	}
	controlExchange(t, h, "GET", root+"/"+task.ID, testManagementKey, nil, nil, 200, &task)
	if task.Reason != "management_installation_changed" || task.Held {
		t.Fatal("stale task was not interrupted")
	}
	old.Version, old.Digest = newer.Target.Version, newer.Target.SHA256
	var ordinary worker.ControlItem
	controlExchange(t, h, "POST", root, testManagementKey, worker.TaskRequest{ControlRequest: worker.ControlRequest{Version: 1, SubmissionID: "ordinary"}, Prompt: "ordinary task"}, nil, 202, &ordinary)
	grant := poll(6, "regular").AgentTask
	if grant == nil || grant.ID != ordinary.ID {
		t.Fatal("paired task not delivered")
	}
	bind := inference.WakeBinding{Version: 1, SubmissionID: "ordinary-bind", ClaimID: grant.ClaimID, Generation: 1, Checker: hook, Previous: "regular", Invocation: "rebound"}
	suffix := "agent-tasks/" + ordinary.ID + "/bind"
	controlExchange(t, h, "POST", workerPrefix+suffix, key, bind, headers, 200, nil)
	controlExchange(t, h, "POST", managementPrefix+suffix, key, bind, headers, 409, nil)
	controlExchange(t, h, "POST", root+"/"+ordinary.ID+"/cancel", testManagementKey, inference.Cancel{Version: 1, SubmissionID: "cancel-ordinary"}, nil, 200, nil)
	stop := inference.Interruption{Version: 1, SubmissionID: "ordinary-stop", ClaimID: grant.ClaimID, Generation: 1, LaunchID: "unused", Reason: "launch_not_authorized", VerifiedStart: true}
	controlExchange(t, h, "POST", workerPrefix+"agent-tasks/"+ordinary.ID+"/interrupt", key, stop, headers, 200, nil)
	submit("expiry")
	if check(4).Task != task.ID || poll(7, "ordinary").AgentTask != nil {
		t.Fatal("ordinary poll consumed management task")
	}
	pickup.Task = task.ID
	controlExchange(t, h, "POST", managementPickup, key, pickup, headers, 200, nil)
	now = now.Add(31 * time.Second)
	if err := h.Broker.Sweep(t.Context(), h.Logger); err != nil {
		t.Fatal(err)
	}
	controlExchange(t, h, "GET", root+"/"+task.ID, testManagementKey, nil, nil, 200, &task)
	if task.State != "interrupted" || !task.Held || task.RemoteOutcome != "unknown" {
		t.Fatal("expired management grant lost its hold")
	}
}

func TestManagementPromotedBetweenBrokerUpgrades(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }
	h, repo := openPullHTTP(t, filepath.Join(mediaSQLiteDirectory(t), "state.sqlite3"), clock)
	a := setUpdateBuild(t, h, repo, clock, "primary", "1.1.0", "a", "")
	key, id := controlWorker(t, h)
	hook := "aaa-muse-worker-" + id
	headers := map[string]string{"X-Muse-Management-Hook": hook, service.WorkerVersionHeader: a.Version, service.WorkerDigestHeader: a.SHA256}
	poll := func(seq int64, name string) *worker.UpdateOffer {
		now = now.Add(time.Second)
		var reply inference.PullResult
		controlExchange(t, h, "POST", workerPullRoute, key, inference.Pull{Version: 1, Sequence: seq, Checker: hook, Occurrence: name, ScheduledAt: now, EnteredAt: now}, headers, 200, &reply)
		return reply.Update
	}
	check := func(seq int64, probe bool, status int) {
		controlExchange(t, h, "POST", managementCheck, key, worker.ManagementCheck{Version: 1, Sequence: seq, Invocation: "check", Probe: probe}, headers, status, nil)
	}
	manager := func() worker.Contact {
		var list struct{ Workers []workerView }
		controlExchange(t, h, "GET", "/api/v1/admin/workers", testManagementKey, nil, nil, 200, &list)
		if len(list.Workers) != 1 || list.Workers[0].Management == nil {
			t.Fatal("manager missing")
		}
		return list.Workers[0].Management.Pair
	}
	poll(1, "first")
	check(1, false, 200)
	b := setUpdateBuild(t, h, repo, clock, "primary", "1.2.0", "b", "")
	offer := poll(2, "upgrade")
	if offer == nil {
		t.Fatal("missing successor offer")
	}
	for _, action := range []string{"begin", "activate", "applied"} {
		if action == "applied" {
			headers[service.WorkerVersionHeader], headers[service.WorkerDigestHeader] = b.Version, b.SHA256
		}
		controlExchange(t, h, "POST", workerUpdateRoute, key, worker.UpdateRequest{Action: action, ID: offer.ID, Target: b}, headers, 200, nil)
	}
	poll(3, "confirm")
	check(2, true, 200)
	if manager().Version != a.Version {
		t.Fatal("probe prematurely retired the previous manager")
	}
	setUpdateBuild(t, h, repo, clock, "primary", "1.3.0", "c", "")
	check(2, true, 409)
	headers[service.WorkerDigestHeader] = strings.Repeat("d", 64)
	check(2, false, 409)
	headers[service.WorkerDigestHeader] = b.SHA256
	check(2, false, 200)
	if current := manager(); current.Version != b.Version || current.Digest != b.SHA256 {
		t.Fatal("confirmed manager lost between releases")
	}
	headers[service.WorkerVersionHeader], headers[service.WorkerDigestHeader] = a.Version, a.SHA256
	check(3, false, 409)
}

func TestManagementRejectsInvalidRequestsWithoutConsumingSequence(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	h, _ := openPullHTTP(t, filepath.Join(mediaSQLiteDirectory(t), "broker.sqlite3"), func() time.Time { return now })
	key, id := controlWorker(t, h)
	other, _ := controlWorker(t, h)
	hook := "aaa-muse-worker-" + id
	build := h.Service.Build()
	headers := map[string]string{"X-Muse-Management-Hook": hook, service.WorkerVersionHeader: build.Version, service.WorkerDigestHeader: build.WorkerPackage.SHA256}
	controlExchange(t, h, "POST", workerPullRoute, key, inference.Pull{Version: 1, Sequence: 1, Checker: hook, Occurrence: "pull-one", ScheduledAt: now, EnteredAt: now}, nil, 200, nil)
	check := worker.ManagementCheck{Version: 1, Sequence: 1, Invocation: "first"}
	controlExchange(t, h, "POST", managementCheck, other, check, headers, 409, nil)
	invalid := check
	invalid.Sequence = 0
	controlExchange(t, h, "POST", managementCheck, key, invalid, headers, 400, nil)
	invalid = check
	invalid.Blocker = "unknown"
	controlExchange(t, h, "POST", managementCheck, key, invalid, headers, 400, nil)
	pickup := worker.TaskPickup{Version: 2, Task: "task-one", Invocation: "first", SubmissionID: "pickup-one"}
	controlExchange(t, h, "POST", managementPickup, key, pickup, headers, 400, nil)
	pickup.Version, pickup.Invocation = 1, "invalid invocation"
	controlExchange(t, h, "POST", managementPickup, key, pickup, headers, 400, nil)
	first := controlExchange(t, h, "POST", managementCheck, key, check, headers, 200, nil)
	invalid = check
	invalid.Invocation = "different"
	controlExchange(t, h, "POST", managementCheck, key, invalid, headers, 409, nil)
	replay := controlExchange(t, h, "POST", managementCheck, key, check, headers, 200, nil)
	if !bytes.Equal(first.Body.Bytes(), replay.Body.Bytes()) {
		t.Fatal("conflicting check changed the management receipt")
	}
}
