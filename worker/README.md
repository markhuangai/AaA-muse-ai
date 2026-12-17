# AaA Muse worker

The major-1 managed shell hook checks for work over HTTPS every 15 seconds. It wakes a Muse agent for a claim and reports busy presence on later ticks. One native agent cron runs the watchdog every five minutes for new enrollments.

## Installation, detector and recovery

1. Open **Workers → Enroll a worker** in the HTTPS portal. Paste the pinned prompt into the main Muse chat for the goal that owns the worker. Review the actual native hook, cron, shell and site permissions.
2. Verify the authenticated worker ID. Read back the exact enabled 15-second hook, its 120-second script timeout and silent dry run, and one enabled agent watchdog with `every: "5m"`. Resume incomplete setup with the same worker and its saved registration intent.
3. Use the worker-specific paths under `~/.local/share/aaa-muse-worker-hook-v1` and `~/.local/state/aaa-muse-worker-hook-v1`, or the corresponding XDG paths. The detector and skill are installed in worker-ID-scoped directories. The credential file is private.
4. During the first cutover, keep the original worker's credential and cron until its claims are drained and the new registration is verified. The owner then retires the identified previous schedule and revokes that worker.

The wake agent uses `hook-start` with its own `event-hook:<invocation-id>` and the claim's launch ID. It executes the returned brief and submits a decision or media output. `hook-abort` records a clean early stop. The broker checks the bound invocation alongside the worker identity, generation and release. After a lost pull reply, a later tick can rebind the same claim when the journal proves the first tick never attempted a wake.

If a wake, start, output delivery or producer remains uncertain, the slot stays held. A matching receipt and stopped local delivery/producer processes permit settlement. The watchdog reports stale ticks, overdue uncertain claims and update failures. For a missing hook, inspect the registered hook from the main Muse chat and verify its next authenticated tick.

## Remote operations and background tasks

Open **Workers** and compare **Last management check**, **Last work poll** and **Last contact**. The 15-second detector makes a separate outbound management check before ordinary work. A successful check proves management reachability only. It cannot refresh a work lease, settle a claim or confirm an upgrade. The scheduler may serialize invocations.

- **Run doctor** requests a dated, read-only snapshot. It can run while work is held, the launcher fails or versions differ. Preserve uncertain claims. A prior report can be stale. Full filtered diagnostics still need an idle paired worker.
- **Retry update** queues one request for a newer verified pair. Wait for the worker to observe it, resolve pending exchanges and become idle. The brokers must agree on the release. Only a fresh matching work poll confirms the new installation. A historical confirmation names its original target.
- **Send prompt** queues a background task on the confirmed installation with a verified v2 hook. It uses existing Muse tools and waits for the exclusive slot. The default five minutes start at submission. Cancel queued tasks in the drawer. An uncertain launch remains held. If the response is lost, refresh activity and match the original submission before trying again.

The first capable pair requires a successful verified update and a matching work poll. Wait for a management check before relying on remote recovery. Workers on 1.1.1-rc.3 or 1.1.2-rc.0 cannot receive these checks yet. If the scheduler, detector, network or private state fails, inspect the registered hook and launcher in the owning main chat. That chat is also required to grant permissions or change native registrations. Preserve existing journals and enrollment. Never reinstall over an unresolved claim.

Before another broker change, stop new assignments, drain all jobs and tasks, and wait for outstanding update attempts to complete. Resolve any unknown outcomes on their original pair. Schema 8 retains earlier holds and receipts. Avoid downgrading a migrated store.

An idle paired update refreshes the detector and the on-disk skill using atomic file writes. The journal stays in place until these files and the installation record are updated and the broker acknowledges the new binary. During the first upgrade from `1.1.1-rc.1`, the candidate validates the detector and skill before the old updater switches the launcher.

The owning main Muse chat applies the portal's hook upgrade prompt to the existing registration. Use the existing worker ID and goal in `hook-upgrade-describe`, verify the native readback with `hook-confirm`, and wait for an authenticated tick. A task wake carries the exact launch and run IDs used by `hook-task-start`. Deliver the result with `hook-task-finish`, or report a clean failure or refusal with `hook-task-abort`. A lost reply replays the saved submission. The worker keeps the slot until settlement. The watchdog reports overdue tasks and stalled operations.

## Updates

The installed archive and the broker must match for enrollment and all work traffic. During version skew an idle managed worker can verify and install a newer 1.x archive pinned by the running brokers. The launcher switches atomically and the worker confirms the running version on its next authenticated pull. Drain work and update attempts before changing the broker version.

Muse retains the goal-owned cron definition when the launcher updates. For an hourly watchdog enrolled on `v1.1.1-rc.1`, edit the existing watchdog in Muse to `5m` and read it back using the same native job ID, prompt and enabled agent execution. Use the native cron tools for this edit and skip the setup helpers. The saved `hook-expected.json` retains the hourly definition, so re-running `hook-describe` fails with `hook_definition_changed`. If you need a newly verified definition, use fresh state and a fresh enrollment prompt, then retire the old registration after a drain and a verified authenticated tick.

## Diagnostics

Use `diagnostics-export --state-dir /absolute/path --since RFC3339 --until RFC3339 --decode`. Require `complete: true` and `omissions: []`. Keep the raw exports private. Match worker, hook, wake invocation, original poll, claim, launch and submission IDs. Join setup, request or operation IDs with the management-authenticated `/api/v1/admin/diagnostics/export` on each participating broker. INFO shows claim, binding and settlement. WARN records refusals and stalls. Protected DEBUG includes the bounded exchanges.

Use the same UTC range with `diagnostics-export --management --since RFC3339 --until RFC3339 --decode` for the separate 2 MiB management capture. The ordinary capture retains 126 MiB. Check both envelopes for omissions. Match `worker.management_check` by worker, invocation and sequence, then join operation and request IDs to the protected broker export. A missed check alone cannot identify the cause.

Filter `hook.watchdog_check` and `hook.watchdog_notice` by `worker_id`, `hook_id` and `watchdog_job_id`. Compare `checked_at` spacing with the scheduler’s native readback. `watchdog_every: "5m"` reports the launcher’s expected cadence. A tick older than `300_000` ms can raise a warning. Repeat checks on the same boot deduplicate the same stale-hook incident. A new boot ID can produce another warning during the same outage. Inspect the exact hook from the main Muse chat and verify its next authenticated tick and the INFO recovery notice.

Contact becomes Quiet at one minute and Offline at ten minutes. The November 25 owner probes cover available hook tools, the runtime command, scheduling during a wake and reclamation of an idle VM under the hourly schedule. Five-minute live VM retention, allowance consumption, live end-to-end pickup, watchdog alerts and VM replacement recovery still need live measurement.
