import assert from 'node:assert/strict';
import * as fs from 'node:fs/promises';
import { join } from 'node:path';
import test from 'node:test';
import { Cron } from '../dist/cron.js';
import { digest } from '../dist/diagnostics.js';
import { HookRunner, emitHook } from '../dist/hook.js';
import { HookSetup } from '../dist/hook-setup.js';
import { HookWatchdog } from '../dist/hook-watchdog.js';
import { installationIO } from '../dist/install-io.js';
import { Worker } from '../dist/worker.js';
import { VERSION } from '../dist/version.js';
import { fixture, claimed, CODE, ID, JOB, EXP, CONV, KEY } from './helpers.mjs';

const pin = 'a'.repeat(64);
const hookID = 'aaa-muse-worker-' + ID;
const scope = 'https://broker.example.test';
const claimID = 'hook-' + 'f'.repeat(32);
const startTime = Date.now();
function env(invocation) {
  return { HATCH_HOOK_RUNTIME: '/controlled/runtime', HATCH_HOOK_ID: hookID, HATCH_HOOK_INVOCATION_ID: invocation };
}
function hookReply(value, status = 200, version = VERSION, digest = pin) {
  return Response.json(value, { status, headers: { 'x-muse-service-version': version, 'x-muse-paired-worker-sha256': digest } });
}
async function setup(t) {
  const f = await fixture(t);
  await f.state.write('config.json', JSON.stringify({ protocol_version: 1, origin: scope, worker_id: ID }));
  await f.state.write('installation.json', JSON.stringify({ worker_id: ID, package_sha256: pin }));
  await f.state.write('credential.key', KEY);
  await f.state.write('hook-installation.json', JSON.stringify({ hook_id: hookID, worker_id: ID, watchdog_job_id: 'watchdog', confirmed_at: new Date(startTime).toISOString() }));
  const actions = [];
  const worker = new Worker(f.state, f.logger, f.net, VERSION, true);
  const updater = { contactHeaders: async () => ({}), recover: async () => undefined };
  let usages = 0;
  const cron = new Cron(worker, undefined, updater, async () => { usages++; return { reading: { used_percent: 33 } }; });
  const runner = new HookRunner(cron, updater, async (_, action) => { actions.push(action); return action.reason; }, async () => 'boot');
  return { ...f, worker, actions, runner, usages: () => usages };
}
function jobGrant() {
  return { job_id: JOB, operation_id: EXP, claim_id: claimID, generation: 1,
    claimed_at: new Date().toISOString(), deadline_at: new Date(Date.now() + 360_000).toISOString() };
}

test('idle ticks report a post-occurrence weekly reading at most every 45 seconds', async t => {
  const f = await setup(t);
  f.broker.override = call => { if (call.path.endsWith('/pull')) return hookReply({ job: null }); };
  assert.equal(await f.runner.check(env('tick1')), 'idle');
  f.advance(15_000);
  assert.equal(await f.runner.check(env('tick2')), 'idle');
  f.advance(15_000);
  assert.equal(await f.runner.check(env('tick3')), 'idle');
  f.advance(15_001);
  assert.equal(await f.runner.check(env('tick4')), 'idle');
  assert.equal(f.usages(), 2);
  assert.equal(await f.runner.check(env('tick4')), 'occurrence_replayed');
  const calls = f.broker.calls.filter(call => call.path.endsWith('/pull'));
  assert.equal(calls.length, 4);
  assert(calls.every(call => call.path === '/api/v1/worker/hook/pull' && call.options.headers['X-Muse-Worker-Hook-Proof'] === '1'));
  assert.equal(calls[1].options.headers['X-Muse-Worker-Weekly-Usage'], undefined);
  const used = JSON.parse(Buffer.from(calls[3].options.headers['X-Muse-Worker-Weekly-Usage'], 'base64url'));
  assert(used.observed_at >= calls[3].input.scheduled_at);
});

test('unconfirmed, overlapping and clock-regressed occurrences stay silent without another pull', async t => {
  const f = await setup(t);
  const saved = await f.state.read('hook-installation.json');
  await f.state.remove('hook-installation.json');
  assert.equal(await f.runner.check(env('unconfirmed')), 'registration_unverified');
  assert.equal(f.broker.calls.length, 0);
  await f.state.write('hook-installation.json', saved);
  await assert.rejects(f.runner.check({ ...env('foreign'), HATCH_HOOK_ID: 'another-hook' }), /foreign_hook/);
  const entered = Promise.withResolvers(), reply = Promise.withResolvers();
  f.broker.override = async call => {
    assert(call.path.endsWith('/pull'));
    entered.resolve();
    return await reply.promise;
  };
  const original = f.runner.check(env('original'));
  await entered.promise;
  try {
    assert.equal(await f.runner.check(env('overlap')), 'tick_in_flight');
    assert.equal(f.broker.calls.length, 1);
  } finally {
    reply.resolve(hookReply({ job: null }));
    assert.equal(await original, 'idle');
  }
  f.advance(-60_000);
  assert.equal(await f.runner.check(env('earlier')), 'clock_regressed');
  assert.equal(f.broker.calls.length, 1);
});

test('update recovery and a new exact offer do not emit work', async t => {
  const f = await setup(t);
  const target = { version: '1.2.0', sha256: 'b'.repeat(64), contract: 'managed-hook-v1' };
  const offer = { id: 'offered-update', target };
  f.runner.updater.recover = async () => ({ outcome: 'update_awaiting_confirmation' });
  assert.equal(await f.runner.check(env('recover')), 'update_awaiting_confirmation');
  assert.equal(f.broker.calls.length, 0);
  f.runner.updater.recover = async () => undefined;
  f.runner.updater.offer = async reported => {
    assert.deepEqual(reported, offer);
    assert.equal(JSON.parse(await f.state.read('cron-tick.json')).pending, undefined);
    return { outcome: 'update_failed' };
  };
  f.advance(15_000);
  f.broker.override = () => hookReply({ job: null, update: offer }, 200, target.version, target.sha256);
  assert.equal(await f.runner.check(env('offer')), 'update_failed');
  assert(f.actions.every(action => action.kind === 'silent'));
});

test('lost grant and bind replies retain the original bytes and wake the actual invocation once', async t => {
  const f = await setup(t);
  let pull = 0, bind = 0, start = 0;
  f.broker.override = call => {
    if (call.path.endsWith('/pull')) {
      if (++pull === 1) throw Object.assign(new Error('lost reply'), { code: 'ECONNRESET' });
      return hookReply({ job: jobGrant() });
    }
    if (call.path.endsWith('/bind')) {
      if (++bind === 1) throw Object.assign(new Error('lost bind'), { code: 'ECONNRESET' });
      return hookReply({ job_id: JOB, claim_id: claimID, invocation_id: call.input.invocation_id });
    }
    if (call.path.endsWith('/start')) {
      start++;
      return hookReply(claimed({ connection_id: '', connection_generation: 0, native_job_id: hookID,
        lease_id: claimID, launch_id: call.input.launch_id, started_at: new Date().toISOString() }));
    }
    if (call.path.endsWith('/presence')) return hookReply({ recorded: true, received_at: new Date().toISOString() });
    if (call.path.endsWith('/interrupt')) return hookReply({ job_id: JOB, claim_id: claimID, state: 'interrupted' });
  };
  await assert.rejects(f.runner.check(env('first')), /broker_unreachable/);
  f.advance(15_000);
  await assert.rejects(f.runner.check(env('second')), /broker_unreachable/);
  f.advance(15_000);
  assert.equal(await f.runner.check(env('third')), 'work_claimed');
  assert.equal(f.actions.length, 1);
  const wake = f.actions[0].payload;
  assert.equal(wake.expected_run_id, 'event-hook:third');
  const requests = f.broker.calls;
  assert.equal(requests[0].options.body, requests[1].options.body);
  assert.equal(requests[2].options.body, requests[3].options.body);
  assert.equal(requests[4].input.previous_invocation_id, 'second');
  await assert.rejects(f.runner.start(wake.launch_id, 'event-hook:first'), /hook_run_mismatch/);
  assert.equal(start, 0);
  assert.equal((await f.runner.start(wake.launch_id, 'event-hook:third')).outcome, 'authorized');
  assert.equal(start, 1);
  await assert.rejects(f.runner.start(wake.launch_id, 'event-hook:third'), /work_already_started/);
  f.advance(15_000);
  assert.equal(await f.runner.check(env('fourth')), 'claim_active');
  await f.runner.abort(wake.launch_id, 'event-hook:third', 'execution_failed');
  f.advance(15_000);
  assert.equal(await f.runner.check(env('fifth')), 'work_settled');
  assert.equal(await f.state.read('cron-claim.json'), undefined);
});

test('mismatched and archived broker responses cannot emit a wake, and uncertain wake is held', async t => {
  const f = await setup(t);
  let mode = 'old';
  f.broker.override = call => {
    if (call.path.endsWith('/pull')) {
      if (mode === 'old') return Response.json({ error: 'not_found' }, { status: 404, headers: { 'x-muse-service-version': '1.1.0' } });
      if (mode === 'mismatch') return hookReply({ job: jobGrant() }, 200, '1.2.0');
      return hookReply({ job: jobGrant() });
    }
    if (call.path.endsWith('/bind')) return hookReply({ job_id: JOB, claim_id: claimID, invocation_id: call.input.invocation_id });
    if (call.path.endsWith('/presence')) return hookReply({ recorded: true, received_at: new Date().toISOString() });
  };
  await assert.rejects(f.runner.check(env('one')), /hook_broker_unavailable/);
  f.advance(15_000);
  mode = 'mismatch';
  await assert.rejects(f.runner.check(env('two')), /update_required/);
  assert.equal(await f.state.read('cron-claim.json'), undefined);
  f.advance(15_000);
  mode = 'good';
  f.runner.emit = async () => { throw new Error('no acknowledgement'); };
  await assert.rejects(f.runner.check(env('three')), /no acknowledgement/);
  f.runner.emit = async (_, action) => action.reason;
  f.advance(15_000);
  assert.equal(await f.runner.check(env('four')), 'claim_active');
});

test('terminal claims never expose a brief and settle with exact refusal evidence', async t => {
  for (const terminal of ['already_expired', 'before_start']) {
    const f = await setup(t);
    const grant = jobGrant();
    if (terminal === 'already_expired') {
      grant.claimed_at = new Date(f.state.sys.now() - 7_000).toISOString();
      grant.deadline_at = new Date(f.state.sys.now() - 1_000).toISOString();
    }
    f.broker.override = call => {
      if (call.path.endsWith('/pull')) return hookReply({ job: grant });
      if (call.path.endsWith('/start')) return hookReply({ error: 'hook_claim_terminal' }, 409);
      assert(call.path.endsWith('/interrupt'));
      assert.equal(call.input.reason, 'launch_not_authorized');
      assert.equal(call.input.native_run_id, '');
      assert.equal(call.input.verified_start, true);
      return hookReply({ job_id: JOB, claim_id: claimID, state: 'interrupted' });
    };
    if (terminal === 'already_expired') {
      assert.equal(await f.runner.check(env('expiry')), 'work_settled');
      assert(f.actions.every(action => action.kind === 'silent'));
    } else {
      assert.equal(await f.runner.check(env('refused')), 'work_claimed');
      const launch = f.actions[0].payload.launch_id;
      await assert.rejects(f.runner.start(launch, 'event-hook:refused'), { code: 'broker_rejected' });
      assert.equal((await f.runner.abort(launch, 'event-hook:refused', 'execution_refused')).outcome, 'abort_saved');
      f.advance(15_000);
      assert.equal(await f.runner.check(env('after')), 'work_settled');
    }
    assert.equal(await f.state.read('cron-claim.json'), undefined);
    assert.equal(JSON.parse(await f.state.read('cron-last-receipt.json')).claim_id, claimID);
  }
});

test('an uncertain decision fences abort until the same result receipt and settlement are observed', async t => {
  const f = await setup(t);
  let available = false;
  f.broker.override = call => {
    if (call.path.endsWith('/pull')) return hookReply({ job: jobGrant() });
    if (call.path.endsWith('/start')) return hookReply(claimed({ lease_id: claimID, native_job_id: hookID,
      launch_id: call.input.launch_id, connection_id: '', connection_generation: 0, started_at: new Date().toISOString() }));
    if (call.path.endsWith('/decisions')) {
      if (!available) throw Object.assign(new Error(), { code: 'ECONNRESET' });
      return hookReply({ id: EXP, worker_id: ID, conversation_id: CONV, state: 'completed' });
    }
    if (call.path.endsWith('/interrupt')) return hookReply({ job_id: JOB, claim_id: claimID, state: 'accepted' });
  };
  await f.runner.check(env('delivery'));
  const launch = f.actions[0].payload.launch_id;
  await f.runner.start(launch, 'event-hook:delivery');
  await assert.rejects(f.runner.claims.submit(JOB, '{"type":"final","text":"retained"}'), /broker_unreachable/);
  await assert.rejects(f.runner.abort(launch, 'event-hook:delivery', 'execution_failed'), /hook_abort_uncertain/);
  available = true;
  f.advance(15_000);
  assert.equal(await f.runner.check(env('settle')), 'work_settled');
  const attempts = f.broker.calls.filter(call => call.path.endsWith('/decisions'));
  assert.equal(attempts.length, 4);
  assert(attempts.every(call => call.options.body === attempts[0].options.body));
  assert.equal(JSON.parse(await f.state.read('cron-last-receipt.json')).receipt.state, 'accepted');
});

test('media start verifies the paired binary response before exposing a native destination', async t => {
  const f = await setup(t);
  const io = f.state.io;
  f.state.io = { ...io, async mkdtemp(prefix) {
    const directory = await io.mkdtemp(prefix);
    t.after(() => fs.rm(directory, { recursive: true }));
    return directory;
  } };
  const prompt = 'controlled media generation';
  f.broker.override = call => {
    if (call.path.endsWith('/pull')) return hookReply({ job: jobGrant() });
    if (call.path.endsWith('/start')) return hookReply(claimed({ lease_id: claimID, native_job_id: hookID,
      launch_id: call.input.launch_id, connection_id: '', connection_generation: 0, started_at: new Date().toISOString(),
      media: { profile: 'prompt_wav', prompt_sha256: digest(prompt) } }));
    if (call.path.endsWith('/media/prompt')) {
      assert.equal(call.options.headers['X-Muse-Worker-SHA256'], pin);
      return new Response(prompt, { headers: { 'x-muse-service-version': VERSION, 'x-muse-paired-worker-sha256': pin } });
    }
  };
  await f.runner.check(env('media'));
  const launch = f.actions[0].payload.launch_id;
  const brief = await f.runner.start(launch, 'event-hook:media');
  assert.equal(brief.action, 'generate_wav_from_prompt');
  assert.equal(brief.prompt, prompt);
  assert.equal((await fs.lstat(brief.output_dir)).mode & 0o777, 0o700);
  await assert.rejects(f.runner.start(launch, 'event-hook:media'), /work_already_started/);
});

test('watchdog deduplicates stale ticks and retained update failures, then reports recovery', async t => {
  const f = await setup(t);
  const watcher = new HookWatchdog(f.worker, async () => 'current-boot');
  assert.equal((await watcher.check()).notify, false);
  const old = new Date(startTime - 900_000).toISOString();
  await f.state.write('hook-tick-health.json', JSON.stringify({ last_tick_at: old, last_success_at: old, boot_id: 'old-boot' }));
  await f.state.write('cron-claim.json', JSON.stringify({ ...jobGrant(), deadline_at: old }));
  await f.state.write('hook-update-health.json', JSON.stringify({ operation_id: 'update', target_version: '1.2.0', cause: 'archive_digest_mismatch' }));
  const first = await watcher.check();
  assert(first.notify && first.boot_changed);
  assert.deepEqual(first.incidents.map(item => item.kind), ['hook_tick_stale', 'claim_deadline_exceeded', 'update_failed']);
  assert.equal((await watcher.check()).notify, false);
  await f.state.remove('cron-claim.json');
  await f.state.remove('hook-update-health.json');
  await f.state.write('hook-tick-health.json', JSON.stringify({ last_tick_at: new Date().toISOString(), last_success_at: new Date().toISOString(), boot_id: 'current-boot' }));
  assert.equal((await watcher.check()).outcome, 'recovered');
  assert.equal((await watcher.check()).notify, false);
  await f.state.write('cron-update.json', JSON.stringify({ id: 'stalled-update', target: { version: '1.3.0' },
    stage: 'downloading', started_at_ms: startTime - 900_000 }));
  assert.equal((await watcher.check()).incidents[0].kind, 'update_stalled');
});

test('a changed boot remains quiet through the five-minute staleness boundary', async t => {
  const f = await setup(t);
  let now = startTime;
  f.state.sys.now = () => now;
  const tick = new Date(now - 300_000).toISOString();
  await f.state.write('hook-tick-health.json', JSON.stringify({
    last_tick_at: tick, last_success_at: tick, boot_id: 'previous-boot',
  }));
  const watcher = new HookWatchdog(f.worker, async () => 'current-boot');
  const fresh = await watcher.check();
  assert.equal(fresh.boot_changed, true);
  assert.equal(fresh.notify, false);
  assert.deepEqual(fresh.incidents, []);
  now++;
  const stale = await watcher.check();
  assert.equal(stale.boot_changed, true);
  assert.equal(stale.notify, true);
  assert.equal(stale.incidents[0].kind, 'hook_tick_stale');
  assert.equal(stale.incidents[0].observed_age_ms, 300_001);
});

test('setup prepares private detector and resumes native registrations by exact readback', async t => {
  const f = await fixture(t);
  const wire = { ...f.net, fetch: async (...args) => {
    const response = await f.net.fetch(...args);
    response.headers.set('X-Muse-Paired-Worker-SHA256', pin);
    return response;
  } };
  const worker = new Worker(f.state, f.logger, wire, VERSION, true);
  const io = { home: f.state.root, node: process.execPath, entry: '/packed/main.js',
    asset: name => fs.readFile(new URL('../setup/' + name, import.meta.url), 'utf8'),
    prepareDirectory: path => fs.mkdir(path, { recursive: true, mode: 0o700 }) };
  const setup = new HookSetup(worker, io);
  const installed = await setup.install(scope, CODE, join(f.state.root, 'install'), '9'.repeat(32), pin);
  assert.equal(installed.worker_id, ID);
  assert.equal((await fs.stat(installed.detector)).mode & 0o777, 0o700);
  assert.match(await fs.readFile(installed.skill_path, 'utf8'), /A five-minute native cron calls/);
  const { hook, watchdog } = await setup.describe('owned-goal');
  assert.equal(hook.poll_interval_secs, 15);
  assert.equal(hook.script_timeout_secs, 120);
  assert.equal(watchdog.every, '5m');
  assert.equal(watchdog.kind, 'agent');
  assert.equal(watchdog.enabled, true);
  const blank = { goal_id: 'owned-goal', complete: true, hooks: [], watchdogs: [], target: 'hook' };
  assert((await setup.authorizeRegistration(JSON.stringify(blank))).add_hook);
  await assert.rejects(setup.authorizeRegistration(JSON.stringify(blank)), /hook_registration_uncertain/);
  const second = { ...blank, hooks: [hook], target: 'watchdog' };
  assert((await setup.authorizeRegistration(JSON.stringify(second))).add_watchdog);
  const actual = { ...second, dry_run: 'silent', watchdogs: [{ ...watchdog, native_job_id: 'native-watchdog' }] };
  const hourly = { ...actual, watchdogs: [{ ...actual.watchdogs[0], every: '1h' }] };
  await assert.rejects(setup.authorizeRegistration(JSON.stringify(hourly)), error => {
    assert.equal(error.code, 'watchdog_definition_mismatch');
    assert.equal(error.fields.expected.every, '5m');
    assert.equal(error.fields.observed.every, '1h');
    return true;
  });
  await assert.rejects(setup.confirm(JSON.stringify(hourly)), error => {
    assert.equal(error.code, 'hook_readback_mismatch');
    assert.equal(error.fields.expected.watchdog.every, '5m');
    assert.equal(error.fields.observed.watchdog.every, '1h');
    return true;
  });
  assert.equal((await setup.confirm(JSON.stringify(actual))).outcome, 'registered');
  await assert.rejects(setup.confirm(JSON.stringify({ ...actual, hooks: [{ ...hook, enabled: false }] })), /hook_readback_mismatch/);
});

test('an existing hourly definition refuses setup but preserves both check paths', async t => {
  const f = await setup(t);
  await f.state.write('installation.json', JSON.stringify({
    worker_id: ID, package_sha256: pin, launcher: '/packed/aaa-muse-worker', detector: '/hooks/detector.sh',
  }));
  const registration = new HookSetup(f.worker, installationIO(f.state.root));
  const definition = await registration.describe('owned-goal');
  await f.state.write('hook-expected.json', JSON.stringify({
    ...definition, watchdog: { ...definition.watchdog, every: '1h' },
  }));
  const snapshot = async () => {
    const names = (await f.state.list()).filter(name => name.endsWith('.json')).sort();
    return Promise.all(names.map(async name => [name, await f.state.read(name)]));
  };
  const before = await snapshot();
  await assert.rejects(registration.describe('owned-goal'), { code: 'hook_definition_changed' });
  assert.deepEqual(await snapshot(), before);

  f.broker.override = call => { if (call.path.endsWith('/pull')) return hookReply({ job: null }); };
  assert.equal(await f.runner.check(env('legacy-tick')), 'idle');
  const watchdog = await new HookWatchdog(f.worker, async () => 'boot').check();
  assert.equal(watchdog.outcome, 'healthy');
  assert.equal(watchdog.notify, false);
  assert.equal(JSON.parse(await f.state.read('hook-expected.json')).watchdog.every, '1h');
});

test('the real Bash adapter emits exactly one native action with an inert payload', async t => {
  const f = await fixture(t);
  const runtime = f.state.path('runtime');
  await fs.writeFile(runtime, 'silent() { printf "%s\\n" "$1"; }; wake() { printf "%s\\n%s\\n" "$1" "$2"; }\n');
  assert.equal(await emitHook(runtime, { kind: 'silent', reason: 'idle' }), 'idle\n');
  assert.equal(await emitHook(runtime, { kind: 'wake', reason: 'work_claimed', payload: { invocation: 'actual' } }),
    'work_claimed\n{"invocation":"actual"}\n');
  await assert.rejects(emitHook(f.state.path('missing'), { kind: 'silent', reason: 'idle' }), /hook_runtime_failed/);
});

test('v2 hook upgrade verifies the worker, goal and readback before advertising task support', async t => {
  const f = await setup(t);
  await f.state.write('installation.json', JSON.stringify({ worker_id: ID, launcher: '/installed/worker', detector: '/private/detector.sh', package_sha256: pin }));
  const hs = new HookSetup(f.worker, {});
  const v2 = await hs.describe('goal');
  const original = { ...v2, hook: { ...v2.hook, prompt: 'old hook prompt' } };
  await f.state.write('hook-expected.json', JSON.stringify(original));
  await assert.rejects(hs.describeUpgrade(JOB, 'goal'), /worker_identity_mismatch/);
  await assert.rejects(hs.describeUpgrade(ID, 'wrong'), /hook_goal_mismatch/);
  const candidate = await hs.describeUpgrade(ID, 'goal');
  assert.deepEqual(candidate, v2);
  const readback = expected => JSON.stringify({ goal_id: expected.goal_id, complete: true, dry_run: 'silent',
    hooks: [expected.hook], watchdogs: [{ ...expected.watchdog, native_job_id: 'watchdog' }] });
  await assert.rejects(hs.confirm(readback(original)), /hook_readback_mismatch/);
  f.broker.override = call => call.path.endsWith('/pull') ? hookReply({ job: null }) : undefined;
  await f.runner.check(env('before-confirm'));
  assert.equal(f.broker.calls.at(-1).options.headers['X-Muse-Worker-Agent-Tasks'], undefined);
  await hs.confirm(readback(candidate));
  const installed = JSON.parse(await f.state.read('hook-installation.json'));
  assert.equal(installed.confirmed_at, new Date(startTime).toISOString());
  assert.equal(installed.hook_prompt_sha256, digest(v2.hook.prompt));
  assert.equal(await f.state.read('hook-upgrade-expected.json'), undefined);
  f.advance(15000);
  await f.runner.check(env('after-confirm'));
  assert.equal(f.broker.calls.at(-1).options.headers['X-Muse-Worker-Agent-Tasks'], '1');
});

test('a doctor grant runs on the quiet hook and replays saved bytes after a lost result', async t => {
  const f = await setup(t);
  const payload = { id: JOB, operation_id: JOB, claim_id: 'operation-claim', generation: 1, kind: 'doctor',
    claimed_at: new Date().toISOString(), deadline_at: new Date(Date.now() + 120_000).toISOString() };
  const bodies = [];
  f.broker.override = call => {
    if (call.path.endsWith('/pull')) return hookReply({ job: null, worker_op: payload });
    if (call.path.endsWith('/result')) {
      bodies.push(call.options.body);
      if (bodies.length === 1) throw new Error('controlled reply loss');
      return hookReply({ id: JOB, held: false });
    }
  };
  await assert.rejects(f.runner.check(env('doctor-grant')), /broker_unreachable/);
  assert((await f.state.read('hook-op.json')).includes('pending_result'));
  assert.equal(JSON.parse(bodies[0]).result.state_permissions, 'verified');
  f.advance(15_000);
  assert.equal(await f.runner.check(env('doctor-replay')), 'worker_op_settled');
  assert.equal(bodies.length, 2);
  assert.equal(bodies[0], bodies[1]);
  assert.deepEqual(f.actions.map(action => action.kind), ['silent']);
  assert.equal(await f.state.read('hook-op.json'), undefined);
});

for (const management of [false, true]) test('task binding and started abort retain journals, management=' + management, async t => {
  const f = await setup(t);
  await f.state.write('installation.json', JSON.stringify({ worker_id: ID, launcher: '/installed/worker', detector: '/private/detector.sh', package_sha256: pin }));
  const hs = new HookSetup(f.worker, {});
  const definition = await hs.describe('goaltask');
  await hs.confirm(JSON.stringify({ goal_id: definition.goal_id, complete: true, dry_run: 'silent', hooks: [definition.hook],
    watchdogs: [{ ...definition.watchdog, native_job_id: 'watchdog' }] }));
  const grant = { id: JOB, operation_id: JOB, claim_id: 'task-claim', generation: 1,
    claimed_at: new Date().toISOString(), deadline_at: new Date(Date.now() + 120_000).toISOString() };
  const attempts = {};
  if (management) await (await f.state.child('management')).write('exchange.json', JSON.stringify({
    invocation_id: 'first-pull', task_id: JOB, pin,
  }));
  const reply = data => {
    const response = hookReply(data);
    if (management) response.headers.set('X-Muse-Management-Protocol', '1');
    return response;
  };
  f.broker.override = call => {
    assert.equal(call.path.includes('/management/v1/'), management);
    const stage = call.path.split('/').at(-1);
    (attempts[stage] ??= []).push(call.options.body);
    if (['pull', 'pickup', 'bind', 'start', 'result'].includes(stage) && attempts[stage].length === 1) throw new Error('controlled reply loss');
    switch (stage) {
      case 'pickup': return reply(grant);
      case 'pull': return reply({ job: null, agent_task: grant });
      case 'bind': return reply({ task_id: JOB, claim_id: grant.claim_id, invocation_id: call.input.invocation_id });
      case 'start': return reply({ id: JOB, worker_id: ID, claim: grant, state: 'running',
        prompt: 'Inspect the authorized fixture', started_at: new Date().toISOString(), deadline_at: grant.deadline_at });
      case 'result': return reply({ id: JOB, held: true, state: 'refused' });
      case 'interrupt': return reply({ id: JOB, held: false, state: 'refused' });
      default: throw new Error('unexpected route ' + stage);
    }
  };
  await assert.rejects(f.runner.check(env('first-pull')), /broker_unreachable/);
  f.advance(15_000);
  await assert.rejects(f.runner.check(env('first-bind')), /broker_unreachable/);
  f.advance(15_000);
  assert.equal(await f.runner.check(env('final-binding')), 'background_task');
  const pickup = management ? attempts.pickup : attempts.pull;
  assert.equal(pickup[0], pickup[1]);
  assert.equal(f.actions.filter(action => action.kind === 'wake').length, 1);
  assert.equal(attempts.bind[0], attempts.bind[1]);
  assert.equal(attempts.bind.length, 3);
  const wake = f.actions[0].payload;
  await assert.rejects(f.runner.tasks.start(wake.launch_id, 'event-hook:wrong'), /hook_run_mismatch/);
  assert.equal((await f.runner.tasks.start(wake.launch_id, wake.expected_run_id)).prompt, 'Inspect the authorized fixture');
  await assert.rejects(f.runner.tasks.start(wake.launch_id, wake.expected_run_id), /work_already_started/);
  assert.equal(attempts.start.length, 2);
  assert.equal(attempts.start[0], attempts.start[1]);
  await assert.rejects(f.runner.tasks.abort(wake.launch_id, wake.expected_run_id, 'execution_refused', 'Permission required'), /broker_unreachable/);
  assert.equal(JSON.parse(attempts.result[0]).summary, 'Permission required');
  f.advance(15_000);
  assert.equal(await f.runner.check(env('finish-settlement')), 'background_task_settled');
  assert.equal(attempts.result[0], attempts.result[1]);
  assert.equal(attempts.interrupt.length, 1);
  assert.equal(await f.state.read('hook-task.json'), undefined);
});

test('task start records an unstarted failure only on a first-attempt terminal refusal', async t => {
  for (const loseFirstReply of [false, true]) {
    const f = await setup(t);
    const at = new Date(f.state.sys.now()).toISOString();
    const tick = { checker_job_id: hookID, checker_run_id: 'wake', scheduled_at: at, entered_at: at };
    const grant = { id: JOB, operation_id: JOB, claim_id: 'task-claim', generation: 1,
      claimed_at: at, deadline_at: new Date(f.state.sys.now() + 30_000).toISOString() };
    await f.runner.tasks.saveGrant(grant, { ...tick, sequence: 1 });
    const { payload: wake } = await f.runner.tasks.active(tick, {});
    const bodies = [];
    f.broker.override = call => {
      assert(call.path.endsWith('/start'));
      bodies.push(call.options.body);
      if (loseFirstReply && bodies.length === 1) throw new Error('controlled reply loss');
      return hookReply({ error: 'hook_claim_terminal' }, 409);
    };
    await assert.rejects(f.runner.tasks.start(wake.launch_id, wake.expected_run_id), /broker_rejected/);
    const saved = JSON.parse(await f.state.read('hook-task.json'));
    assert(saved.start_requested_at);
    assert.equal(saved.started_at, undefined);
    if (loseFirstReply) {
      assert.equal(saved.failure, undefined);
      assert.deepEqual(bodies, [bodies[0], bodies[0]]);
      await assert.rejects(f.runner.tasks.abort(wake.launch_id, wake.expected_run_id, 'execution_failed', ''), /hook_task_abort_uncertain/);
    } else {
      assert.equal(saved.failure.reason, 'launch_not_authorized');
      assert.equal(bodies.length, 1);
    }
  }
});

test('a lost binding reply is reconciled before settling an expired task without a wake', async t => {
  const f = await setup(t);
  const at = () => new Date(f.state.sys.now()).toISOString();
  const tick = id => ({ checker_job_id: hookID, checker_run_id: id, scheduled_at: at(), entered_at: at() });
  const grant = { id: JOB, operation_id: JOB, claim_id: 'task-claim', generation: 1,
    claimed_at: at(), deadline_at: new Date(f.state.sys.now() + 30_000).toISOString() };
  await f.runner.tasks.saveGrant(grant, { ...tick('pulled'), sequence: 1 });
  const bindings = [];
  f.broker.override = call => {
    if (call.path.endsWith('/bind')) {
      bindings.push(call.options.body);
      if (bindings.length === 1) throw new Error('controlled loss after binding');
      assert.equal(bindings[1], bindings[0]);
      return hookReply({ task_id: JOB, claim_id: grant.claim_id, invocation_id: 'bound' });
    }
    assert(call.path.endsWith('/interrupt'));
    assert.equal(call.input.native_run_id, 'event-hook-bound');
    assert.equal(call.input.reason, 'launch_not_authorized');
    return hookReply({ id: JOB, held: false });
  };
  await assert.rejects(f.runner.tasks.active(tick('bound'), {}), /broker_unreachable/);
  f.advance(31_000);
  const action = await f.runner.tasks.active(tick('expired'), {});
  assert.deepEqual(action, { kind: 'silent', reason: 'background_task_settled' });
  assert.equal(bindings.length, 2);
  assert.equal(await f.state.read('hook-task.json'), undefined);
});

test('bounded diagnostics run quietly and exclude their raw result from HTTP capture', async t => {
  const f = await setup(t);
  await f.logger.log('DEBUG', 'worker.controlled_capture', { operation_id: 'filter-source', output: 'diagnostic payload' });
  const grant = { id: JOB, operation_id: JOB, claim_id: 'export-claim', generation: 1, kind: 'diagnostics_export',
    params: { operation_id: 'filter-source', decode: true, max_bytes: 8192 },
    claimed_at: new Date().toISOString(), deadline_at: new Date(Date.now() + 120_000).toISOString() };
  f.broker.override = call => call.path.endsWith('/pull') ? hookReply({ job: null, worker_op: grant }) : hookReply({ id: JOB, held: false });
  assert.equal(await f.runner.check(env('export')), 'worker_op_settled');
  const result = JSON.parse(f.broker.calls.at(-1).options.body).result;
  assert.equal(result.captures, 1);
  assert.match(result.output[0], /diagnostic payload/);
  const trace = await f.logger.capture.export({ operation_id: JOB }, true);
  assert(!trace.includes('diagnostic payload') && trace.includes('input_omitted'));
  assert.deepEqual(f.actions.map(action => action.kind), ['silent']);
});

test('task presence and watchdog preserve overdue tasks and stalled operations', async t => {
  const f = await setup(t);
  const at = Date.now() - 360_000;
  const task = { id: JOB, operation_id: JOB, claim_id: 'overdue-claim', generation: 1, checker_job_id: hookID, wake_invocation_id: 'wake',
    launch_id: 'task-launch', wake_attempted_at: new Date(at).toISOString(), deadline_at: new Date(at + 10_000).toISOString() };
  await f.state.write('hook-task.json', JSON.stringify(task));
  await f.state.write('hook-op.json', JSON.stringify({ ...task, kind: 'doctor', claimed_at: new Date(at).toISOString() }));
  const watchdog = new HookWatchdog(f.worker, async () => 'boot');
  const first = await watchdog.check();
  assert(first.incidents.some(item => item.kind === 'task_deadline_exceeded'));
  assert(first.incidents.some(item => item.kind === 'worker_op_stalled'));
  assert.equal((await watchdog.check()).notify, false);
  await f.state.remove('hook-op.json');
  f.broker.override = call => {
    assert(call.path.endsWith('/agent-tasks/' + JOB + '/presence'));
    return hookReply({ recorded: true });
  };
  assert.equal(await f.runner.check(env('busy-task')), 'background_task_active');
  assert(await f.state.read('hook-task.json'));
  assert.equal(f.broker.calls.length, 1);
  assert.equal(JSON.parse(f.broker.calls[0].options.body).hold_reason, 'native_observation_pending');
});

test('management reports a stalled pull under work locks and replays its exact private result', async t => {
  const { checkManagement } = await import('../dist/management.js');
  const f = await setup(t);
  const pending = JSON.stringify({ pending: { scheduled_at: new Date().toISOString(), private_fixture: 'excluded-content' } });
  await f.state.write('cron-tick.json', pending);
  await f.state.write('hook-update-health.json', JSON.stringify({ cause: 'archive_digest_mismatch' }));
  await f.state.write('hook-tick-health.json', JSON.stringify({ failed_lock: 'capture', failed_phase: 'worker.http_exchange' }));
  const locks = [await f.state.lock('hook'), await f.state.lock('cron'), await f.logger.capture.state.lock('capture')];

  const io = { network: f.net, stderr: line => f.output.push(line), env: env('first') };
  const deliveries = [];
  f.broker.override = call => {
    assert.equal(call.options.headers['X-Muse-Management-Hook'], hookID);
    const data = JSON.parse(call.options.body);
    let reply;
    if (call.path.endsWith('/management/v1/check')) {
      assert.equal(data.blocker, 'pending_pull');
      reply = { worker_id: ID, sequence: data.sequence, doctor: { id: EXP, operation_id: EXP, claim_id: 'doctor-' + EXP,
        kind: 'doctor', generation: 1, claimed_at: new Date().toISOString(), deadline_at: new Date(Date.now() + 30000).toISOString() } };
    } else {
      assert.equal(call.path, '/api/v1/worker/hook/management/v1/ops/' + EXP + '/result');
      deliveries.push(call.options.body);
      if (deliveries.length === 1) throw new Error('lost receipt');
      reply = { id: EXP, held: false };
    }
    const response = hookReply(reply, 200, '1.3.0', 'c'.repeat(64));
    response.headers.set('X-Muse-Management-Protocol', '1');
    return response;
  };
  await assert.rejects(checkManagement(f.state, io, pin));
  await checkManagement(f.state, { ...io, env: env('second') }, pin);
  for (const release of locks) await release();
  assert.equal(deliveries.length, 2);
  assert.equal(deliveries[0], deliveries[1]);
  const report = JSON.parse(deliveries[0]).result;
  assert.equal(report.failed_lock, 'capture');
  assert.equal(report.failed_phase, 'worker.http_exchange');
  assert.equal(report.last_failure, 'archive_digest_mismatch');
  assert.equal(report.blocker, 'pending_pull');
  assert.deepEqual(report.observed_locks, ['hook', 'cron', 'capture']);
  assert.equal(report.required_version, '1.3.0');
  assert.equal(report.pending_since, JSON.parse(pending).pending.scheduled_at);
  assert(!deliveries[0].includes('excluded-content') && !deliveries[0].includes(KEY));
  assert.equal(await f.state.read('cron-tick.json'), pending);
  assert.equal(f.actions.length, 0);
});

test('candidate handover needs a successful negotiated probe and leaves the old journal intact', async t => {
  const { checkManagement } = await import('../dist/management.js');
  const f = await setup(t);
  const storage = await f.state.child('management');
  const original = JSON.stringify({ sequence: 7, pin: 'b'.repeat(64) });
  await storage.write('exchange.json', original);
  const io = { network: f.net, stderr: line => f.output.push(line), env: env('candidate') };
  let promoted = 0;
  const probe = () => checkManagement(f.state, io, pin, async () => { promoted++; }, true);
  f.broker.override = () => { throw new Error('lost reply'); };
  await assert.rejects(probe());
  f.broker.override = () => hookReply({ worker_id: ID, sequence: 8 });
  await assert.rejects(probe(), /unsupported_management_contract/);
  assert.equal(promoted, 0);
  f.broker.override = call => {
    assert.equal(JSON.parse(call.options.body).probe, true);
    const response = hookReply({ worker_id: ID, sequence: 8 });
    response.headers.set('X-Muse-Management-Protocol', '1');
    return response;
  };
  await probe();
  assert.equal(promoted, 1);
  assert.equal(await storage.read('exchange.json'), original);
});

for (const failure of ['capture', 'cron', 'lost_reply']) test('committed start remains held after ' + failure, async t => {
  const { execute } = await import('../dist/cli.js');
  const f = await setup(t);
  const io = { files: fs, system: f.state.sys, network: f.net, env: {}, home: () => f.state.root, nodeVersion: process.version,
    metadata: async () => ({}), stderr: line => f.output.push(line), stdout: () => assert.fail('failed start exposed a brief') };
  let release, starts = 0;
  f.broker.override = async call => {
    if (call.path.endsWith('/pull')) return hookReply({ job: jobGrant() });
    if (call.path.endsWith('/jobs/' + JOB + '/start')) {
      starts++;
      if (failure === 'lost_reply') throw Object.assign(new Error('lost response'), { code: 'ECONNRESET' });
      const state = failure === 'capture' ? f.logger.capture.state : f.state;
      release = await state.lock(failure);
      f.state.sys.wait = async () => f.advance(10001);
      return hookReply(claimed({ lease_id: claimID, native_job_id: hookID, launch_id: call.input.launch_id,
        connection_id: '', connection_generation: 0, started_at: new Date().toISOString() }));
    }
  };
  await f.runner.check(env('start'));
  const launch = f.actions[0].payload.launch_id;
  assert.equal(await execute(['hook-start', '--state-dir', f.state.root, '--launch-id', launch, '--run-id', 'event-hook:start'], io), 1);
  await release?.();
  const event = f.output.map(line => JSON.parse(line)).find(record =>
    record.msg === (failure === 'capture' ? 'worker.capture_failed' : 'worker.command_failed'));
  assert.equal(event.command, 'hook-start');
  assert.equal(event.phase, failure === 'cron' ? 'save_brief' : failure === 'capture' ? 'capture' : 'start_exchange');
  assert.equal(event.worker_id, ID);
  assert.equal(event.operation_id, EXP);
  assert.equal(event.claim_id, claimID);
  assert.equal(event.generation, 1);
  assert.equal(event.launch_id, launch);
  assert.equal(event.job_id, JOB);
  if (failure !== 'lost_reply') {
    assert.equal(event.lock, failure);
    assert.equal(event.wait_budget_ms, 10000);
    assert.equal(event.cause, 'state_lock_timeout');
  }
  assert(!f.output.some(line => line.includes(KEY) || line.includes('client-only request') || line.includes('read_file')));
  await assert.rejects(f.runner.start(launch, 'event-hook:start'), /work_already_started/);
  await assert.rejects(f.runner.abort(launch, 'event-hook:start', 'execution_failed'), /hook_abort_uncertain/);
  const claim = JSON.parse(await f.state.read('cron-claim.json'));
  assert(claim.start_requested_at && !claim.brief && !claim.failure);
  assert.equal(starts, 1);
});

test('an unresolved poll precedes recovery pickup and an unverified prompt cannot wake', async t => {
  const f = await setup(t);
  const storage = await f.state.child('management');
  const announce = invocation_id => storage.write('exchange.json', JSON.stringify({ task_id: JOB, invocation_id, pin }));
  const requests = [];
  f.broker.override = call => {
    requests.push(call.options.body);
    if (requests.length === 1) throw new Error('lost empty reply');
    return hookReply({ job: null }, 200, '1.3.0', 'c'.repeat(64));
  };
  await assert.rejects(f.runner.check(env('old')), /broker_unreachable/);
  await announce('retry');
  f.advance(15000);
  assert.equal(await f.runner.check(env('retry')), 'idle');
  assert.equal(requests[0], requests[1]);
  await announce('unverified');
  f.advance(15000);
  await assert.rejects(f.runner.check(env('unverified')), /hook_prompt_unverified/);
  assert.equal(requests.length, 2);
  assert(f.actions.every(action => action.kind === 'silent'));
});

for (const afterRename of [false, true]) test('restart uses a complete management entry after interruption, renamed=' + afterRename, async t => {
  const { promoteManagement } = await import('../dist/management.js');
  const { State } = await import('../dist/state.js');
  const { launcherScript } = await import('../dist/install-io.js');
  const { execFile } = await import('node:child_process');
  const { promisify } = await import('node:util');
  const f = await setup(t);
  const bin = await f.state.child('bin');
  const launcher = 'aaa-muse-worker', manager = launcher + '.management';
  const setupIO = { node: process.execPath };
  const io = { env: env('handover'), network: f.net, stderr: line => f.output.push(line) };
  const install = async (name, digest) => {
    const dist = join(f.state.root, 'releases', 'bundle.' + name, 'package', 'dist');
    await fs.mkdir(dist, { recursive: true, mode: 0o700 });
    setupIO.entry = join(dist, 'main.js');
    await fs.writeFile(setupIO.entry, "process.stdout.write('" + name + ":' + process.argv[2])");
    await bin.write(launcher, launcherScript(process.execPath, setupIO.entry, f.state.root), 0o700);
    await f.state.write('installation.json', JSON.stringify({ root: f.state.root, worker_id: ID,
      launcher: bin.path(launcher), ...setupIO, package_version: VERSION, package_sha256: digest }));
    f.broker.override = call => {
      const response = hookReply({ worker_id: ID, sequence: JSON.parse(call.options.body).sequence }, 200, VERSION, digest);
      response.headers.set('X-Muse-Management-Protocol', '1');
      return response;
    };
  };
  await install('old', pin);
  await promoteManagement(f.state, io, setupIO);
  await install('new', 'c'.repeat(64));
  const interrupted = new State(f.state.root, { ...fs, async rename(from, to) {
    if (to !== bin.path(manager)) return fs.rename(from, to);
    if (afterRename) await fs.rename(from, to);
    throw new Error('controlled interruption');
  } }, f.state.sys);
  await promoteManagement(interrupted, io, setupIO);
  const run = async () => (await promisify(execFile)(bin.path(manager))).stdout;
  assert.equal(await run(), (afterRename ? 'new' : 'old') + ':management-check');
  await promoteManagement(new State(f.state.root), io, setupIO);
  assert.equal(await run(), 'new:management-check');
});
