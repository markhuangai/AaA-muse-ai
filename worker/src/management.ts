import { join } from 'node:path';
import type { Adapters } from './cli.js';
import { Capture, Logger } from './diagnostics.js';
import { cause, Failure, requireValue } from './errors.js';
import { controlGrant, HookOps } from './hook-ops.js';
import { agentTasksHeader, hookInstallation, hookTaskCapability } from './hook-setup.js';
import type { HookTasks } from './hook-task.js';
import type { Tick } from './hook.js';
import { launcherScript, shellQuote, type InstallationIO } from './install-io.js';
import { encode, identifier, integer, object, parse, text, type ObjectValue } from './json.js';
import { State } from './state.js';
import { archiveDigest, verifyInstallEntry } from './update-archive.js';
import { VERSION } from './version.js';
import { Worker } from './worker.js';

const prefix = '/api/v1/worker/management/v1/';
const pickupFile = 'management-pickup.json';
const manager = 'aaa-muse-worker.management';
export const managementCaptureLimit = 2 * 1024 * 1024;

async function blocker(worker: Worker) {
  const read = (name: string) => worker.readRecord(worker.state, name);
  for (const [file, reason] of [['cron-claim.json', 'pending_claim'], ['hook-op.json', 'pending_operation'],
    ['hook-task.json', 'pending_task'], ['cron-update.json', 'pending_update']]) {
    if (await read(file)) return reason;
  }
  if ((await read('cron-tick.json'))?.pending) return 'pending_pull';
  if (await read(pickupFile)) return 'pending_pickup';
  return '';
}

function command(setup: InstallationIO, state: State, pin: string) {
  requireValue(archiveDigest.test(pin), 'worker_archive_digest_required');
  return '#!/usr/bin/env bash\nset -euo pipefail\nexec ' + shellQuote(setup.node) + ' ' + shellQuote(setup.entry) +
    ' management-check --archive-digest ' + pin + ' --state-dir ' + shellQuote(state.root) + '\n';
}

export async function promoteManagement(state: State, io: Adapters, setup: InstallationIO) {
  try {
    const installed = object(parse(text(await state.read('installation.json'))));
    const root = text(installed.root);
    verifyInstallEntry(root, setup.entry);
    const bin = new State(join(root, 'bin'), state.io, state.sys);
    const pin = text(installed.package_sha256);
    const script = command(setup, state, pin);
    const previous = await bin.read(manager, 0o700);
    if (previous === script) return;
    requireValue(installed.node === setup.node && installed.entry === setup.entry && installed.package_version === VERSION &&
      installed.launcher === bin.path('aaa-muse-worker') &&
      await bin.read('aaa-muse-worker', 0o700) === launcherScript(setup.node, setup.entry, state.root), 'management_installation_changed');
    await checkManagement(state, io, pin, async () => {
      requireValue(await bin.read('aaa-muse-worker', 0o700) === launcherScript(setup.node, setup.entry, state.root),
        'management_installation_changed');
      await bin.write(manager, script, 0o700);
    }, !!previous);
  } catch (error) {
    io.stderr(encode({ level: 'ERROR', msg: 'worker.management_failed', phase: 'handover', cause: cause(error) }) + '\n');
  }
}

async function snapshot(worker: Worker, required: string, reason: string) {
  const state = worker.state;
  const read = (name: string) => worker.readRecord(state, name);
  const report = await new HookOps(worker).doctor();
  const health = await read('hook-tick-health.json');
  const tick = await read('cron-tick.json');
  const pending = tick?.pending ? object(tick.pending) : undefined;
  const update = await read('cron-update.json');
  const failed = await read('hook-update-health.json');
  const installation = await read('installation.json');
  const locks: string[] = [];
  for (const [store, name] of [[state, 'hook'], [state, 'cron'], [new State(state.path('diagnostics'), state.io, state.sys), 'capture']] as const) {
    if (await store.lockOwner(name)) locks.push(name);
  }
  const safeCode = (value: unknown) => typeof value === 'string' && /^[a-zA-Z0-9_.]{1,80}$/.test(value) ? value : undefined;
  const date = (value: unknown) => typeof value === 'string' && Number.isFinite(Date.parse(value)) ? new Date(value).toISOString() : undefined;
  const installed = installation?.package_version;
  return { worker_id: report.worker_id, available_bytes: report.available_bytes, hook_confirmed: report.hook_confirmed,
    state_permissions: report.state_permissions, last_tick_at: date(report.last_tick_at), last_outcome: safeCode(report.last_outcome),
    incomplete: !health || !installation || reason === 'state_unavailable', observed_at: new Date(state.sys.now()).toISOString(), required_version: required,
    installed_version: typeof installed === 'string' && /^1\.\d+\.\d+(-(dev|rc)\.\d+)?$/.test(installed) ? installed : undefined, management_version: worker.productVersion, blocker: reason,
    pending_since: date(pending?.scheduled_at),
    pending_age_ms: date(pending?.scheduled_at) ? Math.max(0, state.sys.now() - Date.parse(text(pending?.scheduled_at))) : undefined, update_stage: safeCode(update?.stage),
    last_failure: safeCode(health?.cause ?? failed?.cause),
    failed_phase: safeCode(health?.failed_phase) ?? (failed?.cause ? 'update' : undefined), failed_lock: safeCode(health?.failed_lock), observed_locks: locks,
    snapshot_changed: reason !== await blocker(worker),
    next_action: reason === 'pending_claim' ? 'Preserve the claim until settlement.' :
      reason ? 'Reconcile the pending operation before retrying.' : 'Check release eligibility in Workers.' };
}

export async function checkManagement(state: State, io: Adapters, pin: string, promote?: () => Promise<void>, probe = false) {
  const hook = identifier(io.env.HATCH_HOOK_ID);
  const invocation = identifier(io.env.HATCH_HOOK_INVOCATION_ID);
  requireValue(io.env.HATCH_HOOK_RUNTIME && !['1', 'true'].includes(io.env.HATCH_HOOK_DRY_RUN ?? '') &&
    archiveDigest.test(pin), 'management_environment_required');
  const storage = await state.child('management');
  const release = await storage.lock('exchange', false);
  const started = state.sys.now();
  const logger = new Logger(state, new Capture(storage, managementCaptureLimit), io.stderr,
    { hook_id: hook, invocation_id: invocation, protocol_version: 1, worker_version: VERSION });
  try {
    const registered = object(parse(text(await state.read(hookInstallation))));
    requireValue(registered.hook_id === hook && hook === 'aaa-muse-worker-' + registered.worker_id, 'foreign_hook');
    const worker = new Worker(state, logger, io.network, VERSION, true);
    const transport = await worker.load(true, pin);
    requireValue(worker.config.worker_id === registered.worker_id, 'worker_identity_mismatch');
    const details = { checker_job_id: hook, worker_id: worker.config.worker_id };
    Object.assign(logger.base, { worker_id: details.worker_id });
    const read = () => worker.readRecord(storage, 'exchange.json');
    const save = (record: Record<string, unknown>) => storage.write('exchange.json', encode(record));
    const prior = await read();
    const deliver = async (op: string, input: ObjectValue, sequence: number) => {
      try {
        const reply = await transport.request(prefix + 'ops/' + op + '/result', 'POST', encode(input),
          { ...details, operation_id: op, submission_id: input.submission_id }, 1, 1600);
        requireValue(reply.data.id === op && reply.data.held === false, 'management_receipt_mismatch');
      } catch (error) {
        if (!(error instanceof Failure && error.fields.http_status === 409 && error.fields.reason === 'stale_assignment')) throw error;
        await logger.log('WARN', 'worker.management_deferred', { ...details, operation_id: op, reason: 'stale_assignment' });
      }
      await save({ sequence });
    };
    if (prior?.result) {
      requireValue(prior.pin === pin, 'management_previous_result_pending');
      await deliver(identifier(prior.operation_id), object(prior.result), integer(prior.sequence));
      return;
    }
    if (probe) {
      requireValue(!prior?.request && promote, 'management_previous_exchange_pending');
      const sequence = integer(prior?.sequence ?? 0) + 1;
      const reply = await transport.request(prefix + 'check', 'POST', encode({ protocol_version: 1, sequence,
        invocation_id: invocation, agent_tasks: false, probe: true }), { ...details, sequence }, 1, 1600);
      requireValue(reply.paired && reply.data.worker_id === details.worker_id && integer(reply.data.sequence) === sequence,
        'management_installation_changed');
      await promote();
      return;
    }
    let local = '', tasks = false;
    try {
      local = await blocker(worker);
      tasks = (await hookTaskCapability(worker))[agentTasksHeader] === '1';
    } catch (error) {
      local = 'state_unavailable';
      await logger.log('WARN', 'worker.management_deferred', { ...details, reason: local, cause: cause(error) });
    }
    const request = prior?.request && prior.pin === pin ? object(prior.request) : {
      protocol_version: 1, sequence: integer(prior?.sequence ?? 0) + 1, invocation_id: invocation, agent_tasks: tasks, blocker: local };
    const sequence = integer(request.sequence);
    await save({ sequence, pin, request });
    const reply = await transport.request(prefix + 'check', 'POST', encode(request), { ...details, sequence }, 1, 1600);
    const data = reply.data;
    requireValue(data.worker_id === details.worker_id && integer(data.sequence) === sequence, 'management_receipt_mismatch');
    await logger.log('DEBUG', 'worker.management_check', { ...details, sequence, blocker: data.blocker, operation_id: data.doctor ? object(data.doctor).id : data.retry_id, retry_id: data.retry_id,
      task_id: data.task_id, required_version: reply.requiredVersion, request_id: reply.requestId });
    if (promote) {
      requireValue(reply.paired, 'management_installation_changed');
      await promote();
    }
    if (data.doctor === undefined) {
      await save({ sequence, task_id: data.task_id, pin, invocation_id: invocation });
      return;
    }
    const grant = controlGrant(data.doctor, 'operation');
    requireValue(grant.kind === 'doctor', 'invalid_management_operation');
    const op = identifier(grant.id);
    const input: ObjectValue = { protocol_version: 1, claim_id: grant.claim_id, generation: grant.generation, submission_id: state.sys.uuid() };
    try {
      requireValue(Date.parse(text(grant.deadline_at)) > state.sys.now(), 'worker_op_deadline_exceeded');
      const report = await snapshot(worker, text(reply.requiredVersion), local);
      requireValue(Buffer.byteLength(encode(report)) <= 64 * 1024, 'worker_op_result_too_large');
      input.outcome = 'succeeded';
      input.result = object(parse(encode(report)));
    } catch (error) {
      input.outcome = 'failed';
      input.reason = cause(error);
    }
    await save({ sequence, operation_id: op, result: input, pin });
    await deliver(op, input, sequence);
  } catch (error) {
    await logger.log('ERROR', 'worker.management_failed', { phase: 'exchange', cause: cause(error), duration_ms: state.sys.now() - started, attempt: 1, request_timeout_ms: 1600 });
    throw error;
  } finally { await release(); }
}

export async function pickupManagementTask(tasks: HookTasks, tick: Tick, capability: Record<string, string>) {
  const { worker, state } = tasks;
  const saved = await worker.readRecord(state, pickupFile);
  const path = new State(state.path('management'), state.io, state.sys);
  let exchange: ObjectValue | undefined;
  if (!saved) {
    try {
      const raw = await path.read('exchange.json');
      if (raw) exchange = object(parse(raw));
    }
    catch (error) {
      if (cause(error) !== 'ENOENT') await worker.logger.log('WARN', 'worker.management_failed', { phase: 'announcement', cause: cause(error) });
      return false;
    }
  }
  if (!saved && (!exchange?.task_id || exchange.invocation_id !== tick.checker_run_id)) return false;
  requireValue(capability[agentTasksHeader] === '1', 'hook_prompt_unverified');
  const transport = await worker.load();
  const request = saved ? object(saved.request) : { protocol_version: 1, task_id: identifier(exchange?.task_id),
    submission_id: state.sys.uuid(), invocation_id: tick.checker_run_id };
  const pin = saved?.pin ?? exchange?.pin;
  requireValue(transport.hookDigest && pin === transport.hookDigest, 'management_installation_changed');
  if (!saved) await state.write(pickupFile, encode({ request, pin, management: true }));
  let reply;
  try {
    reply = await transport.request(prefix + 'pickup', 'POST', encode(request), { ...tick, operation_id: request.task_id,
      submission_id: request.submission_id }, 1, 3000);
  } catch (error) {
    if (!(error instanceof Failure && error.fields.http_status === 409 && error.fields.reason === 'management_pickup_blocked')) throw error;
    await state.remove(pickupFile);
    return false;
  }
  requireValue(reply.data.id === request.task_id && !(await worker.readRecord(state, 'cron-claim.json')) &&
    !(await worker.readRecord(state, 'hook-op.json')) && !(await worker.readRecord(state, 'cron-update.json')) &&
    !(await worker.readRecord(state, 'cron-tick.json'))?.pending &&
    (await hookTaskCapability(worker))[agentTasksHeader] === '1', 'management_pickup_uncertain');
  await tasks.saveGrant(reply.data, { management: true, submission_id: request.submission_id,
    checker_job_id: tick.checker_job_id, checker_run_id: request.invocation_id, sequence: 0 });
  await state.remove(pickupFile);
  return true;
}
