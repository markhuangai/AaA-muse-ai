import { chromium, expect } from '@playwright/test';
import { existsSync, readFileSync, renameSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { execFileSync } from 'node:child_process';
import { inspectTaste } from './taste.mjs';
import { browserSessionHeaders, checkBrowserSession } from './session.mjs';

const fixture = JSON.parse(readFileSync(process.argv[process.argv.indexOf('--fixture') + 1], 'utf8'));
const origin = fixture.browser_origin;
const secrets = [];
const receipt = { source_sha: fixture.source_sha, outcome: 'failed', cases: [], diagnostics: [], screenshots: [], design: [] };
const recentEvents = [];
let step = 'initializing';
let canaryError;
const writeAtomic = (name, value) => {
  const path = join(fixture.directory, name);
  writeFileSync(`${path}.tmp`, value, { mode: 0o600 });
  renameSync(`${path}.tmp`, path);
};
const save = (name, value) => writeAtomic(name, JSON.stringify(value, null, 2));
const redactSafe = value => {
  let text = String(value);
  for (const secret of [fixture.password, ...secrets].filter(value => typeof value === 'string' && value).sort((left, right) => right.length - left.length)) {
    text = text.split(secret).join('[REDACTED]');
  }
  return text.replace(/__Host-muse_portal\s*=\s*[^\s;,"']+/gi, '__Host-muse_portal=[REDACTED]')
    .replace(/\bBearer\s+[^\s;,"']+/gi, 'Bearer [REDACTED]')
    .replace(/\b(?:muse|aaa_muse_ai)_[A-Za-z0-9_-]+/gi, '[REDACTED]');
};
const progress = () => ({ step, passed_cases: receipt.cases.map(item => item.case).slice(-100), recent_events: recentEvents });
const saveProgress = () => save(`worker-browser-progress-${fixture.phase}.json`, progress());
const setStep = value => { step = value; saveProgress(); };
const passed = (name, details = {}) => { receipt.cases.push({ case: name, outcome: 'passed', ...details }); saveProgress(); };
const remember = secret => { secrets.push(secret); save(`worker-browser-secrets-${fixture.phase}.json`, secrets); };
const pause = milliseconds => new Promise(resolve => setTimeout(resolve, milliseconds));
let browser;

const pathSegments = new Set(['api', 'v1', 'admin', 'portal', 'worker', 'workers', 'hook', 'settings', 'login', 'logout', 'events',
  'status', 'readyz', 'enroll', 'enrollments', 'setup-prompts', 'agent-tasks', 'pull', 'revoke', 'start', 'result', 'interrupt']);
function safePath(url) {
  try {
    const path = new URL(url, origin).pathname;
    if (path.startsWith('/assets/')) return '/assets/{asset}';
    return redactSafe(path.split('/').map(segment => !segment || pathSegments.has(segment) || /^[a-f0-9]{32}$/.test(segment) ? segment : '{omitted}').join('/')).slice(0, 240);
  } catch {
    return '/{omitted}';
  }
}

function recordEvent(event) {
  recentEvents.push(event);
  if (recentEvents.length > 10) recentEvents.shift();
  saveProgress();
}

async function newContext(options) {
  const context = await browser.newContext(options);
  context.on('page', page => {
    page.on('response', response => {
      const request = response.request();
      const requestID = response.headers()['x-request-id'];
      const method = /^(?:GET|POST|PATCH|PUT|DELETE|OPTIONS|HEAD)$/.test(request.method()) ? request.method() : 'OTHER';
      recordEvent({ kind: 'response', method, path: safePath(request.url()), status: response.status(),
        request_id: /^[a-f0-9]{32}$/.test(requestID || '') ? redactSafe(requestID) : null });
    });
    page.on('requestfailed', request => {
      const error = redactSafe(request.failure()?.errorText.match(/\bnet::ERR_[A-Z0-9_]+\b/)?.[0] || 'request_failed').slice(0, 100);
      const method = /^(?:GET|POST|PATCH|PUT|DELETE|OPTIONS|HEAD)$/.test(request.method()) ? request.method() : 'OTHER';
      recordEvent({ kind: 'requestfailed', method, path: safePath(request.url()), error });
    });
    page.on('pageerror', error => {
      const name = /^(?:Error|TypeError|ReferenceError|SyntaxError|RangeError|URIError|EvalError|AggregateError)$/.test(error.name) ? error.name : 'Error';
      recordEvent({ kind: 'pageerror', error: name });
    });
  });
  return context;
}

function failureDetails(error) {
  const text = String(error?.message || '');
  const name = /^(?:Error|AssertionError|TimeoutError|TypeError|ReferenceError|SyntaxError|RangeError)$/.test(error?.name) ? error.name : 'Error';
  const operation = text.match(/^(?:page|browser|browserType|browserContext|locator)\.(?:goto|click|fill|close|launch|newContext|newPage|screenshot|waitForResponse|evaluate|press|route|unroute)\b/)?.[0] ||
    text.match(/^expect\([^\n]*?\)\.(toBeVisible|toBeEnabled|toBeFocused|toHaveText|toContainText|toHaveCount|toEqual|toBe)\b/)?.[1];
  const cause = text.match(/\b(?:Timeout \d+ms exceeded|net::ERR_[A-Z0-9_]+)\b/)?.[0];
  const classifications = [
    ['browser_executable_missing', /Executable doesn't exist/i],
    ['browser_shared_library_missing', /error while loading shared libraries/i],
    ['browser_sandbox_unavailable', /No usable sandbox|sandbox.*(?:not permitted|permission denied)/i],
    ['browser_process_closed', /Target page, context or browser has been closed|browser has been closed/i],
    ['browser_timeout', /Timeout \d+ms exceeded/i],
    ['browser_launch_failed', /^browserType\.launch:/i],
  ];
  const diagnosticCause = canaryError && error === canaryError ? 'diagnostic_canary' :
    text.match(/\bnet::ERR_[A-Z0-9_]+\b/)?.[0] || classifications.find(([, pattern]) => pattern.test(text))?.[0] || 'unclassified';
  const message = canaryError && error === canaryError
    ? redactSafe(text).slice(0, 500)
    : redactSafe(['Browser operation failed', operation, cause].filter(Boolean).join(': ')).slice(0, 500);
  const stackHead = String(error?.stack || '').split('\n').map(line => line.match(/(?:^|\/)tests\/portal\/workers\.mjs:(\d+):(\d+)/))
    .filter(Boolean).slice(0, 10).map(match => `tests/portal/workers.mjs:${match[1]}:${match[2]}`);
  return { ...progress(), error_name: name, message, diagnostic_cause: redactSafe(diagnosticCause), stack_head: stackHead };
}

async function control(path, { method = 'GET', key, body, cookie, workerVersion, workerHeaders } = {}) {
  const headers = { 'Content-Type': 'application/json' };
  if (cookie) Object.assign(headers, browserSessionHeaders(cookie, fixture.origin));
  if (key) headers.Authorization = `Bearer ${key}`;
  if (workerVersion) Object.assign(headers, { 'X-Muse-Worker-Version': workerVersion, 'X-Muse-Worker-Updater': 'managed-hook-v1',
    'X-Muse-Worker-SHA256': fixture.pin.sha256 });
  Object.assign(headers, workerHeaders);
  const safeMethod = /^(?:GET|POST|PATCH|PUT|DELETE|OPTIONS|HEAD)$/.test(method) ? method : 'OTHER';
  let response;
  try {
    response = await fetch(fixture.origin + path, { method, headers, body: body === undefined ? undefined : JSON.stringify(body), signal: AbortSignal.timeout(10_000) });
  } catch (error) {
    const code = String(error?.cause?.code || error?.code || '');
    const cause = /^(?:ECONNREFUSED|ECONNRESET|EHOSTUNREACH|EPIPE|ETIMEDOUT|UND_ERR_[A-Z0-9_]{1,60})$/.test(code) ? code : 'request_failed';
    recordEvent({ kind: 'requestfailed', method: safeMethod, path: safePath(path), error: redactSafe(cause) });
    throw error;
  }
  const requestID = response.headers.get('x-request-id');
  recordEvent({ kind: 'response', method: safeMethod, path: safePath(path), status: response.status,
    request_id: /^[a-f0-9]{32}$/.test(requestID || '') ? redactSafe(requestID) : null });
  const data = response.status === 204 ? null : await response.json();
  return { response, data };
}

async function enroll(code) {
  const route = '/api/v1/worker/hook/enroll';
  const request = { method: 'POST', workerVersion: fixture.pin.version };
  const prepared = await control(route, { ...request, body: { enrollment_code: code, phase: 'prepare' } });
  if (prepared.response.status !== 201) return prepared;
  const credential = prepared.data.credential;
  const activated = await control(route, { ...request, key: credential, body: { enrollment_code: code, phase: 'activate' } });
  return { ...activated, data: { ...activated.data, credential } };
}

async function login(page) {
  await page.goto(`${origin}/workers`);
  await page.getByLabel('Portal password').fill(fixture.password);
  const pending = page.waitForResponse(response => new URL(response.url()).pathname === '/api/v1/portal/login' && response.status() === 200);
  await page.getByRole('button', { name: 'Sign in', exact: true }).click();
  const session = await checkBrowserSession(page, await pending); remember(session.value);
  await expect(page.getByRole('heading', { name: 'Workers', exact: true })).toBeVisible();
  await expect(page.getByRole('button', { name: 'Refresh workers', exact: true })).toBeEnabled();
  return session;
}

async function privateStorage(page, context, cookieCount = 1) {
  const actual = await page.evaluate(async () => ({ local: Object.keys(localStorage), session: Object.keys(sessionStorage),
    databases: typeof indexedDB.databases === 'function' ? (await indexedDB.databases()).length : 0,
    caches: typeof caches === 'undefined' ? [] : await caches.keys(), workers: 'serviceWorker' in navigator ? (await navigator.serviceWorker.getRegistrations()).length : 0 }));
  expect(actual).toEqual({ local: [], session: [], databases: 0, caches: [], workers: 0 });
  expect((await context.cookies()).length).toBe(cookieCount);
  expect(await page.evaluate(() => document.cookie)).toBe('');
}

async function screenshot(page, kind, width) {
  expect(await page.locator('[data-sensitive]').count()).toBe(0);
  const text = await page.locator('body').innerText();
  expect([fixture.password, ...secrets].some(secret => text.includes(secret))).toBe(false);
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1)).toBe(true);
  const name = `workers-${kind}-${width}.png`;
  const modal = await page.locator('dialog:modal').count();
  await page.screenshot({ path: join(fixture.directory, name), fullPage: modal === 0, animations: 'disabled' });
  receipt.design.push(await inspectTaste(page, fixture.directory, name.replace('.png', '')));
  receipt.screenshots.push(name);
}

async function openWorker(page, id) {
  await page.locator('tbody tr').filter({ hasText: id }).getByRole('button').click();
  await expect(page.getByRole('region', { name: 'Worker detail' })).toBeVisible();
  const drawer = page.locator('.worker-drawer');
  await expect(drawer.getByRole('heading', { level: 2 })).toBeFocused();
  expect(new URL(page.url()).pathname).toBe('/workers');
  expect(await page.locator('tbody tr').filter({ hasText: id }).count()).toBe(1);
}

async function remoteActions(page, enrolled, width) {
  const worker = enrolled.worker;
  const path = '/api/v1/admin/workers/' + worker.id;
  const tasks = page.getByRole('heading', { name: 'Background agent tasks' }).locator('..');
  const drawer = page.locator('.worker-drawer');
  await expect(drawer.locator('.data-panel h3').first()).toHaveText('Registration and access');
  await expect(tasks.getByText('Hook prompt update required')).toBeVisible();
  await tasks.getByRole('button', { name: 'Show hook upgrade prompt' }).click();
  const prompt = tasks.getByLabel('Main chat upgrade prompt');
  await expect(prompt).toHaveValue(new RegExp('--worker-id ' + worker.id));
  expect(await prompt.getAttribute('data-sensitive')).toBeNull();
  const pull = async sequence => {
    const moment = new Date(Date.now() + sequence * 1000).toISOString();
    const result = await control('/api/v1/worker/hook/pull', { key: enrolled.credential, workerVersion: fixture.pin.version, method: 'POST',
      workerHeaders: { 'X-Muse-Worker-Hook-Proof': '1', 'X-Muse-Worker-Agent-Tasks': '1' },
      body: { protocol_version: 1, sequence, checker_job_id: 'aaa-muse-worker-' + worker.id, checker_run_id: 'browser-task-' + sequence,
        scheduled_at: moment, entered_at: moment, media_jobs: false, prompt_wav: false } });
    expect(result.response.status).toBe(200);
    return result.data;
  };
  await pull(1);
  await drawer.getByRole('button', { name: 'Refresh workers' }).click();
  await expect(tasks.getByText('Ready', { exact: true })).toBeVisible();
  await tasks.getByLabel('Task prompt').fill('Check the controlled result <b>without HTML</b>.');
  const review = tasks.getByRole('button', { name: 'Review task' });
  await review.click();
  const dialog = drawer.getByRole('dialog', { name: 'Queue this background task?' });
  await expect(dialog.getByText(worker.id)).toBeVisible();
  await expect(dialog.getByText(/permission approvals/)).toBeVisible();
  await expect(dialog.getByRole('button', { name: 'Cancel' })).toBeFocused();
  await page.keyboard.press('Escape');
  await expect(dialog).not.toBeVisible();
  await expect(drawer).toBeVisible();
  await expect(review).toBeFocused();
  await review.click();
  const taskURL = '**' + path + '/agent-tasks';
  const refreshRemote = drawer.getByRole('button', { name: 'Refresh remote activity' });
  let task, posts = 0;
  const lostTask = async route => {
    const reply = await route.fetch();
    if (route.request().method() === 'POST') {
      posts++;
      expect(reply.status()).toBe(202);
      task = await reply.json();
      return route.abort('failed');
    }
    const data = await reply.json();
    const unrelated = { ...task, id: 'b'.repeat(32), submission_id: 'unrelated', state: 'completed' };
    return route.fulfill({ response: reply, json: { ...data, items: [unrelated] } });
  };
  await page.route(taskURL, lostTask);
  await dialog.getByRole('button', { name: 'Confirm task' }).click();
  await expect(drawer.getByText(/broker response was unconfirmed/)).toBeVisible();
  await expect(review).toBeDisabled();
  await refreshRemote.click();
  await expect(drawer.getByText(/Outcome unknown/)).toBeVisible();
  await expect(review).toBeDisabled();
  await page.unroute(taskURL, lostTask);
  const listed = page.waitForResponse(response => new URL(response.url()).pathname === path + '/agent-tasks' && response.request().method() === 'GET');
  await refreshRemote.click();
  await expect(review).toBeEnabled();
  expect((await (await listed).json()).items.filter(entry => entry.submission_id === task.submission_id)).toHaveLength(1);
  expect(posts).toBe(1);
  const picked = await pull(2);
  expect(picked.agent_task.id).toBe(task.id);
  expect((await pull(3)).agent_task).toBeFalsy();
  const taskPath = '/api/v1/worker/hook/agent-tasks/' + task.id;
  const identity = { protocol_version: 1, claim_id: picked.agent_task.claim_id, generation: picked.agent_task.generation, launch_id: 'browser-task-launch' };
  const exchange = (suffix, body) => control(taskPath + '/' + suffix, { key: enrolled.credential, workerVersion: fixture.pin.version, method: 'POST', body });
  const authorized = await exchange('start', { ...identity, native_job_id: 'aaa-muse-worker-' + worker.id,
    verification: { reference: identity.claim_id, native_job_id: 'aaa-muse-worker-' + worker.id, native_run_id: 'event-hook-browser-task-2', status: 'running' } });
  expect(authorized.response.status).toBe(200);
  expect(authorized.data.prompt).toContain('without HTML');
  const literal = '<img src=x onerror=alert(1)>';
  const result = await exchange('result', { ...identity, submission_id: 'browser-task-result', outcome: 'completed', result_text: literal });
  expect(result.response.status).toBe(200);
  expect(result.data.held).toBe(true);
  const settled = await exchange('interrupt', { ...identity, submission_id: 'browser-task-settlement', reason: 'execution_confirmed_stopped',
    native_job_id: 'aaa-muse-worker-' + worker.id, native_run_id: 'event-hook-browser-task-2', verified_start: true });
  expect(settled.response.status).toBe(200);
  await expect(tasks.getByRole('button', { name: /Background task.*Completed/ })).toBeVisible({ timeout: 9000 });
  await tasks.getByRole('button', { name: /Background task.*Completed/ }).click();
  await expect(tasks.getByLabel('Worker output')).toHaveText(literal);
  expect(await tasks.locator('img').count()).toBe(0);
  await expect(drawer.getByText(/No management check received/)).toBeVisible();
  const check = await control('/api/v1/worker/hook/management/v1/check', {
    key: enrolled.credential, workerVersion: fixture.pin.version, method: 'POST',
    workerHeaders: { 'X-Muse-Management-Hook': 'aaa-muse-worker-' + worker.id },
    body: { protocol_version: 1, sequence: 1, invocation_id: 'browser-check', agent_tasks: true, blocker: 'pending_pull' },
  });
  expect(check.response.status).toBe(200);
  await drawer.getByRole('button', { name: 'Refresh workers' }).click();
  await expect(drawer.getByText('Management reachable at the last check.')).toBeVisible();
  await expect(drawer.getByText('No report yet in recent activity.')).toBeVisible();
  await expect(drawer.getByRole('button', { name: 'Run doctor' })).toBeEnabled();
  let accepted;
  const dropDoctor = async route => {
    if (route.request().method() !== 'POST') return route.continue();
    const reply = await route.fetch();
    expect(reply.status()).toBe(202);
    accepted = await reply.json();
    await route.abort('failed');
  };
  await page.route('**' + path + '/ops', dropDoctor);
  const doctor = drawer.getByRole('button', { name: 'Run doctor' });
  await doctor.click();
  await expect(drawer.getByText(/broker response was unconfirmed/)).toBeVisible();
  await page.unroute('**' + path + '/ops', dropDoctor);
  await expect(doctor).toBeDisabled();
  const refreshed = page.waitForResponse(response => new URL(response.url()).pathname === path + '/ops' && response.request().method() === 'GET');
  await drawer.getByRole('button', { name: 'Refresh remote activity' }).click();
  await expect(doctor).toBeEnabled();
  const history = await (await refreshed).json();
  expect(history.items.filter(entry => entry.submission_id === accepted.submission_id)).toHaveLength(1);
  await recoveryDrawer(page, drawer, tasks, worker, accepted, path);
  await screenshot(page, 'remote', width);
  passed('portal.worker_remote_task', { width, same_origin: true, verified_target: true, plain_text_output: true });
}

async function recoveryDrawer(page, drawer, tasks, worker, accepted, path) {
  const workersURL = '**/api/v1/admin/workers';
  const opsURL = '**' + path + '/ops';
  const refresh = drawer.getByRole('button', { name: 'Refresh workers' });
  const review = tasks.getByRole('button', { name: 'Review task' });
  const confirm = drawer.getByRole('button', { name: 'Confirm task' });
  const release = async route => {
    const reply = await route.fetch();
    const data = await reply.json();
    const item = data.workers.find(entry => entry.id === worker.id);
    item.management.checked_at = new Date(Date.now() - 120000).toISOString();
    item.required_version = '1.9.0';
    item.worker_update = { state: 'confirmed', version: '1.7.0', target: { version: '1.7.0' } };
    item.management.pair.version = '1.7.0';
    item.worker_ops_ready = false;
    item.retry_ready = true;
    return route.fulfill({ response: reply, json: data });
  };
  await tasks.getByLabel('Task prompt').fill('Check the selected release');
  await review.click();
  await expect(confirm).toBeEnabled();
  await page.route(workersURL, release);
  await refresh.evaluate(button => button.click());
  await expect(confirm).toBeDisabled({ timeout: 12000 });
  await page.keyboard.press('Escape');
  await expect(drawer.getByText('Previously confirmed 1.7.0')).toBeVisible();
  await expect(drawer.getByText(/Management check overdue.*owning Muse chat/)).toBeVisible();
  await expect(drawer.getByRole('button', { name: 'Retry update' })).toBeEnabled();
  const history = async route => {
    const response = await route.fetch();
    const expired = { ...accepted, state: 'interrupted', reason: 'deadline_exceeded' };
    const items = [{ ...expired, remote_outcome: 'not_started' },
      { ...expired, id: 'b'.repeat(32), remote_outcome: 'unknown' },
      { ...accepted, id: 'c'.repeat(32), state: 'running', kind: 'retry_update' },
      { ...accepted, id: 'd'.repeat(32), state: 'queued', seen_at: accepted.created_at }];
    return route.fulfill({ response, json: { items } });
  };
  await page.route(opsURL, history);
  const remote = drawer.getByRole('button', { name: 'Refresh remote activity' });
  await remote.click();
  for (const label of ['Expired before pickup', 'Expired · outcome unknown', 'Seen by worker · waiting', 'Update offered · waiting for confirmation']) {
    await expect(drawer.getByText(label, { exact: true })).toBeVisible();
  }
  await page.unroute(opsURL, history);
  await page.unroute(workersURL, release);
  await refresh.click();
  await expect(drawer.getByText('Management reachable at the last check.')).toBeVisible();
  await remote.click();
  await expect(drawer.getByText('Expired before pickup')).not.toBeVisible();
}

async function action(page, path, invoke, status = 200) {
  const pending = page.waitForResponse(response => new URL(response.url()).pathname === path && response.request().method() !== 'GET');
  await invoke(); const response = await pending;
  expect(response.status()).toBe(status);
  const data = await response.json();
  receipt.diagnostics.push({ request_id: response.headers()['x-request-id'], event: 'portal.worker_action', status,
  });
  return { response, data };
}

async function report(page, cause) {
  const response = await page.waitForResponse(response => new URL(response.url()).pathname === '/api/v1/portal/events' && response.status() === 204 &&
    response.request().postDataJSON().event === 'portal.worker_state_stale' && response.request().postDataJSON().cause === cause);
  const data = response.request().postDataJSON();
  expect(data.build).toBe(fixture.source_sha);
  expect([fixture.password, ...secrets].some(secret => JSON.stringify(data).includes(secret))).toBe(false);
  receipt.diagnostics.push({ operation_id: data.operation_id, event: data.event, cause });
  return data;
}

async function emptyViews() {
  for (const width of [1440, 768, 390]) {
    setStep(`empty/${width}/login`);
    const context = await newContext({ ignoreHTTPSErrors: true, viewport: { width, height: width === 390 ? 844 : 900 }, serviceWorkers: 'block' }); const page = await context.newPage();
    await login(page); await expect(page.getByText(/No workers have access/)).toBeVisible();
    setStep(`empty/${width}/screenshot`);
    await screenshot(page, 'empty', width); await privateStorage(page, context);
    passed('portal.workers_empty', { width }); await context.close();
  }
}

async function verifyDrawerDismissal(page, opener, width, scroll) {
  const drawer = page.locator('.worker-drawer');
  const name = drawer.getByLabel('Display name', { exact: true });
  const close = drawer.getByRole('button', { name: 'Close', exact: true });
  await expect(drawer.locator('.data-panel').first().getByRole('heading')).toHaveText('Registration and access');
  await expect(name).toBeInViewport();
  await expect(drawer.getByRole('button', { name: 'Save name', exact: true })).toBeInViewport();
  await expect.poll(() => drawer.evaluate(element => Math.abs(new DOMMatrix(getComputedStyle(element).transform).m41))).toBeLessThan(1);
  const drawerBox = await drawer.boundingBox();
  expect(drawerBox.x).toBeGreaterThanOrEqual(44);
  if (width === 390) expect(drawerBox.x + drawerBox.width).toBeCloseTo(width, 0);
  const rowBox = await opener.boundingBox();
  const x = rowBox.x + 3;
  const y = rowBox.y + rowBox.height / 2;
  expect(x).toBeLessThan(drawerBox.x);

  await page.mouse.click(drawerBox.x + 6, y);
  await page.mouse.move(drawerBox.x + 6, y);
  await page.mouse.down();
  await page.mouse.move(x, y);
  await page.mouse.up();
  await expect(drawer).toBeVisible();
  await page.mouse.move(x, y);
  await page.mouse.down();
  await page.mouse.move(drawerBox.x + 6, y);
  await page.mouse.up();
  await expect(drawer).toBeVisible();
  await drawer.getByRole('button', { name: 'Revoke worker', exact: true }).click();
  const confirm = page.getByRole('dialog', { name: 'Revoke this worker?' });
  await expect(confirm).toBeVisible();
  await page.mouse.click(x, y);
  await expect(confirm).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(confirm).not.toBeVisible();
  await expect(drawer).toBeVisible();
  await opener.evaluate(element => element.addEventListener('click', () => { element.dataset.backgroundClicked = 'yes'; }, { once: true }));
  if (width === 390) await page.touchscreen.tap(x, y);
  else await page.mouse.click(x, y);
  await expect(drawer).not.toBeVisible();
  await expect(opener).toBeFocused();
  expect(await opener.getAttribute('data-background-clicked')).toBeNull();
  expect(await page.evaluate(() => scrollY)).toBe(scroll);
  const id = await opener.locator('..').locator('.worker-id').textContent();
  await openWorker(page, id);
  await close.click();
  await expect(drawer).not.toBeVisible();
  await expect(opener).toBeFocused();
  expect(await page.evaluate(() => scrollY)).toBe(scroll);
  passed('portal.worker_drawer_dismissal', { width, rename_in_viewport: true, close: true, backdrop: true, drag_ignored: true,
    nested_confirmation: true, focus_restored: true, scroll_preserved: true, touch: width === 390 });
}

async function viewports() {
  for (const width of [1440, 768, 390]) {
    setStep(`viewports/${width}/login`);
    const context = await newContext({ ignoreHTTPSErrors: true, viewport: { width, height: width === 390 ? 844 : 900 }, hasTouch: width === 390,
      serviceWorkers: 'block', permissions: ['clipboard-read', 'clipboard-write'] }); const page = await context.newPage();
    const origins = new Set(); const telemetry = []; page.on('request', request => {
      origins.add(new URL(request.url()).origin);
      if (new URL(request.url()).pathname === '/api/v1/portal/events') telemetry.push(request.postData() || '');
    });
    const session = await login(page);
    setStep(`viewports/${width}/worker-list`);
    const row = id => page.locator('tbody tr').filter({ hasText: id });
    await expect(row(fixture.workers.offline_id)).toContainText('Offline');
    await expect(row(fixture.workers.offline_id).locator('.offline-duration .num')).toHaveText(/^\d+h \d+m \d+s$/);
    if (width === 390) await expect(row(fixture.workers.offline_id).locator('.offline-label')).toBeVisible();
    expect(await page.evaluate(() => window.__unsafe === undefined && document.querySelector('tbody img') === null)).toBe(true);
    await expect(row(fixture.workers.never_id)).toContainText('Never seen');
    await expect(row(fixture.workers.never_id)).toContainText('Version Not reported');
    await expect(row(fixture.workers.quiet_id)).toContainText('Quiet');
    await expect(page.getByRole('columnheader', { name: 'Qualification' })).toHaveCount(0);
    await expect(row(fixture.workers.busy_id)).toContainText('Busy');
    await expect(row(fixture.workers.busy_id).getByText(/^(Recent contact|Quiet)$/)).toBeVisible();
    await expect(row(fixture.workers.busy_id)).toContainText('Background process launch unverified');
    await expect(row(fixture.workers.waiting_id)).toContainText('1 client-tool waits');
    await expect(row(fixture.workers.transport_id)).toContainText('Idle');
    await expect(row(fixture.workers.transport_id).locator('.weekly-allowance .num')).toHaveText('67%');
    await expect(row(fixture.workers.offline_id).locator('.weekly-allowance .num')).toHaveText('Stale');
    await expect(row(fixture.workers.never_id).locator('.weekly-allowance .num')).toHaveText('Unknown');
    if (width === 390) await expect(row(fixture.workers.transport_id).locator('.allowance-label')).toBeVisible();
    await screenshot(page, 'list', width);
    await page.evaluate(() => scrollTo(0, 100));
    await row(fixture.workers.transport_id).getByRole('button').scrollIntoViewIfNeeded();
    const listScroll = await page.evaluate(() => scrollY);
    expect(listScroll).toBeGreaterThan(0);
    await openWorker(page, fixture.workers.transport_id);
    setStep(`viewports/${width}/worker-drawer`);
    await expect(page.getByRole('heading', { name: 'Reported by Muse during setup' })).toBeVisible();
    await expect(page.getByText('Used at last sample', { exact: true }).locator('..')).toContainText('33%');
    await expect(page.getByText('Sample time', { exact: true }).locator('..')).toContainText('UTC');
    await expect(page.getByText('Muse reports reset', { exact: true }).locator('..')).toContainText('Nov 29 at 7:49 AM EST');
    await expect(page.getByText('Last work poll', { exact: true }).locator('..')).not.toContainText('Not reported');
    await page.keyboard.press('Escape');
    await expect(row(fixture.workers.transport_id).getByRole('button')).toBeFocused();
    expect(await page.evaluate(() => scrollY)).toBe(listScroll);
    await openWorker(page, fixture.workers.transport_id);
    await verifyDrawerDismissal(page, row(fixture.workers.transport_id).getByRole('button'), width, listScroll);
    await openWorker(page, fixture.workers.busy_id);
    await expect(page.getByText(fixture.workers.busy_job_id, { exact: true })).toBeVisible();
    await expect(page.getByText('Last reported hold', { exact: true })).toBeVisible();
    await expect(page.getByText('Execution started', { exact: true })).toBeVisible();
    await expect(page.getByText('Deadline', { exact: true })).toBeVisible();
    await expect(page.getByRole('heading', { name: 'Inference qualification' })).toHaveCount(0);
    await expect(page.getByText('Installed version', { exact: true }).locator('..')).toContainText(fixture.pin.version);
    await expect(page.getByText('Not independently observed', { exact: true })).toBeVisible();
    const acceptedName = `Research agent ${width} 名称`;
    await page.getByLabel('Display name', { exact: true }).fill(`  ${acceptedName}  `);
    const renamed = await action(page, `/api/v1/admin/workers/${fixture.workers.busy_id}`, () => page.getByRole('button', { name: 'Save name', exact: true }).click());
    expect(renamed.data.id).toBe(fixture.workers.busy_id); expect(renamed.data.name).toBe(acceptedName);
    expect(renamed.data.current_job.job_id).toBe(fixture.workers.busy_job_id);
    await expect(page.getByRole('heading', { name: acceptedName, exact: true })).toBeVisible();
    await expect(page.getByRole('button', { name: 'Save name' })).toBeFocused();
    await page.locator('.worker-drawer').getByRole('button', { name: 'Refresh workers' }).click();
    await expect(page.locator('.worker-drawer').getByRole('button', { name: 'Refresh workers' })).toBeEnabled();
    await expect(page.locator('.worker-drawer').getByRole('button', { name: 'Refresh workers' })).toBeFocused();
    await expect(page.getByRole('heading', { name: acceptedName, exact: true })).toBeVisible();
    await page.getByLabel('Display name', { exact: true }).fill('   ');
    const invalid = await action(page, `/api/v1/admin/workers/${fixture.workers.busy_id}`, () => page.getByRole('button', { name: 'Save name', exact: true }).click(), 400);
    await expect(page.getByText(/Name not accepted/)).toBeVisible(); await expect(page.getByText(invalid.response.headers()['x-request-id'], { exact: true })).toBeVisible();
    await expect(page.getByRole('button', { name: 'Save name' })).toBeFocused();
    const drawer = page.locator('.worker-drawer');
    await expect(page.getByLabel('Display name', { exact: true })).toBeInViewport();
    await drawer.evaluate(element => { element.scrollTop = 0; });
    await screenshot(page, 'detail', width);
    await page.emulateMedia({ colorScheme: 'dark', reducedMotion: 'reduce' });
    expect(await drawer.evaluate(element => getComputedStyle(element).transitionDuration)).toBe('0s');
    await screenshot(page, 'detail-dark', width);
    await page.emulateMedia({ colorScheme: 'light', reducedMotion: 'no-preference' });
    await page.getByRole('button', { name: 'Close', exact: true }).click(); await expect(row(fixture.workers.busy_id)).toContainText(acceptedName);
    setStep(`viewports/${width}/enrollment`);
    const generated = await action(page, '/api/v1/admin/setup-prompts', () => page.getByRole('button', { name: 'Generate setup prompt' }).click(), 201);
    const code = generated.data.setup_prompt.match(/muse_enroll_[A-Za-z0-9_-]{43}/)?.[0]; expect(!!code).toBe(true); remember(code);
    const text = page.getByLabel('Complete setup prompt', { exact: true });
    expect((await text.inputValue()) === generated.data.setup_prompt).toBe(true);
    expect(generated.data.worker_package.version).toBe(fixture.pin.version); expect(generated.data.worker_package.sha256).toBe(fixture.pin.sha256);
    for (const instruction of ['poll_interval_secs: 15', 'every: "5m"', 'hook-confirm', 'sha256sum']) {
      expect(generated.data.setup_prompt.includes(instruction)).toBe(true);
    }
    expect((Date.parse(generated.data.expires_at) - Date.parse(generated.data.created_at)) / 1000).toBe(900);
    await page.getByRole('button', { name: 'Copy complete prompt' }).click();
    await expect(page.getByText('Copied. Keep this single-use enrollment private.')).toBeVisible();
    expect((await page.evaluate(() => navigator.clipboard.readText())) === generated.data.setup_prompt).toBe(true);
    await page.evaluate(() => { Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: async () => { throw new Error('controlled clipboard denial'); } } }); });
    await page.getByRole('button', { name: 'Copy complete prompt' }).click(); await expect(page.getByText(/Clipboard access failed/)).toBeVisible();
    await page.getByRole('button', { name: 'Select text', exact: true }).click(); await expect(text).toBeFocused();
    expect(await text.evaluate(element => element.selectionEnd - element.selectionStart) === generated.data.setup_prompt.length).toBe(true);
    const enrolled = await enroll(code);
    expect(enrolled.response.status).toBe(201); remember(enrolled.data.credential);
    expect((await enroll(code)).response.status).toBe(409);
    await page.getByLabel('Enrollment format').selectOption('code');
    const token = await action(page, '/api/v1/admin/enrollments', () => page.getByRole('button', { name: 'Generate enrollment code' }).click(), 201);
    remember(token.data.enrollment_code); expect((await page.getByLabel('Single-use enrollment code').inputValue()) === token.data.enrollment_code).toBe(true);
    expect(await text.count()).toBe(0);
    await privateStorage(page, context);
    await page.getByRole('link', { name: 'Settings', exact: true }).click(); await expect(page.getByRole('heading', { name: 'Service settings' })).toBeVisible();
    await page.goBack(); await expect(page.getByRole('heading', { name: 'Workers', exact: true })).toBeVisible();
    expect(await page.locator('[data-sensitive]').count()).toBe(0);
    await page.goForward(); await expect(page.getByRole('heading', { name: 'Service settings' })).toBeVisible();
    await page.getByRole('link', { name: 'Workers', exact: true }).click();
    await expect(page.getByRole('button', { name: 'Refresh workers' })).toBeEnabled();
    await openWorker(page, enrolled.data.worker.id);
    setStep(`viewports/${width}/remote-actions`);
    await remoteActions(page, enrolled.data, width);
    setStep(`viewports/${width}/revocation`);
    await page.getByRole('button', { name: 'Revoke worker', exact: true }).focus(); await page.keyboard.press('Enter');
    const dialog = page.getByRole('dialog', { name: 'Revoke this worker?' }); await expect(dialog).toBeVisible();
    await expect(dialog.getByRole('button', { name: 'Cancel', exact: true })).toBeFocused();
    await page.keyboard.press('Escape'); await expect(dialog).not.toBeVisible();
    await expect(page.locator('.worker-drawer')).toBeVisible();
    expect((await control('/api/v1/worker/status', { key: enrolled.data.credential })).response.status).toBe(200);
    await page.getByRole('button', { name: 'Revoke worker', exact: true }).click(); await screenshot(page, 'revoke', width);
    const revoked = await action(page, `/api/v1/admin/workers/${enrolled.data.worker.id}/revoke`, () => dialog.getByRole('button', { name: 'Confirm revocation' }).click());
    expect(!!revoked.data.revoked_at).toBe(true); await expect(page.getByText(/server confirmed revocation/)).toBeVisible();
    await expect(page.locator('.worker-drawer')).not.toBeVisible();
    await expect(page.getByRole('heading', { name: 'Workers', exact: true })).toBeFocused();
    await expect(row(enrolled.data.worker.id)).toHaveCount(0);
    expect((await control('/api/v1/worker/status', { key: enrolled.data.credential })).response.status).toBe(401);
    const retained = await control('/api/v1/admin/workers', { cookie: session });
    expect(retained.data.workers.some(worker => worker.id === enrolled.data.worker.id && worker.revoked_at)).toBe(true);
    expect(telemetry.every(value => !secrets.some(secret => value.includes(secret)))).toBe(true);
    expect([...origins]).toEqual([new URL(origin).origin]);
    passed('portal.workers_actions', { width, accepted_rename: true, identity_and_assignment_preserved: true, full_prompt: true, single_use: true, confirmed_revocation: true, keyboard: true, persistent_credentials: false });
    await context.close();
  }
}

async function offlineDuration() {
  const contexts = [];
  const views = [];
  try {
    for (const width of [1440, 768, 390]) {
      setStep(`offline-duration/${width}/login`);
      const context = await newContext({ ignoreHTTPSErrors: true, serviceWorkers: 'block', viewport: { width, height: 844 } });
      contexts.push(context);
      const page = await context.newPage();
      await page.clock.install({ time: new Date('2026-11-20T00:00:00Z') });
      await page.clock.pauseAt(new Date('2026-11-20T00:10:00Z'));
      let reads = 0;
      page.on('request', request => { if (new URL(request.url()).pathname === '/api/v1/admin/workers') reads++; });
      await login(page);
      const row = page.locator('tbody tr').filter({ hasText: fixture.workers.reconnect_id });
      const cell = row.locator('.offline-duration .num');
      await expect(cell).toHaveText(/^\d+h \d+m \d+s$/);
      const initial = await cell.textContent();
      const before = reads;
      await page.clock.runFor(2_100);
      await expect(cell).not.toHaveText(initial);
      expect(reads).toBe(before);
      views.push({ page, row, cell, width });
    }
    setStep('offline-duration/wait-for-poll');
    save('worker-browser-resume-poll', {});
    await expect.poll(() => existsSync(join(fixture.directory, 'worker-browser-poll-ready')), { timeout: 25_000 }).toBe(true);
    for (const { page, row, cell, width } of views) {
      setStep(`offline-duration/${width}/refresh`);
      await page.locator('.page-heading').getByRole('button', { name: 'Refresh workers', exact: true }).click();
      await expect(row.getByText('Recent contact', { exact: true })).toBeVisible();
      await expect(cell).toHaveText('-');
      passed('portal.worker_offline_timer', { width, seconds_advance_locally: true, no_extra_requests: true, authenticated_poll: true });
    }
  } finally {
    await Promise.all(contexts.map(context => context.close()));
  }
}

async function orderingAndUncertainty(width) {
  setStep(`ordering/${width}/login`);
  const context = await newContext({ ignoreHTTPSErrors: true, viewport: { width, height: 900 }, serviceWorkers: 'block' }); const page = await context.newPage();
  const session = await login(page); await openWorker(page, fixture.workers.busy_id);
  setStep(`ordering/${width}/rename`);
  let release, seen; const gate = new Promise(resolve => { release = resolve; }); const observed = new Promise(resolve => { seen = resolve; });
  await page.route('**/api/v1/admin/workers', async route => { const response = await route.fetch(); seen(); await gate; await route.fulfill({ response }); });
  await page.locator('.worker-drawer').getByRole('button', { name: 'Refresh workers' }).click(); await observed;
  await page.getByLabel('Display name', { exact: true }).fill('Newest accepted name');
  await action(page, `/api/v1/admin/workers/${fixture.workers.busy_id}`, () => page.getByRole('button', { name: 'Save name', exact: true }).click());
  const stale = report(page, 'obsolete_response'); release(); await stale;
  await expect(page.getByRole('heading', { name: 'Newest accepted name', exact: true })).toBeVisible(); await page.unroute('**/api/v1/admin/workers');
  let committedRequestID = '';
  await page.route(`**/api/v1/admin/workers/${fixture.workers.busy_id}`, async route => { const response = await route.fetch(); committedRequestID = response.headers()['x-request-id']; await route.abort('failed'); });
  await page.getByLabel('Display name', { exact: true }).fill('Committed before response loss');
  const failure = report(page, 'request_failed'); await page.getByRole('button', { name: 'Save name', exact: true }).click(); await failure;
  receipt.diagnostics.push({ request_id: committedRequestID, event: 'worker.renamed', client_unconfirmed: true });
  await expect(page.getByText(/action could not be confirmed/)).toBeVisible();
  await expect(page.getByRole('button', { name: 'Revoke worker', exact: true })).toBeDisabled();
  await page.unroute(`**/api/v1/admin/workers/${fixture.workers.busy_id}`);
  await page.locator('.worker-drawer').getByRole('button', { name: 'Refresh workers' }).click();
  await expect(page.getByRole('heading', { name: 'Committed before response loss', exact: true })).toBeVisible();
  const actual = await control('/api/v1/admin/workers', { cookie: session });
  expect(actual.data.workers.find(worker => worker.id === fixture.workers.busy_id).current_job.job_id).toBe(fixture.workers.busy_job_id);
  if (width === 1440) await screenshot(page, 'error', width);
  passed('portal.worker_ordering_and_uncertainty', { width, obsolete_response_discarded: true, committed_response_loss_reconciled: true, automatic_mutation_retry: false });
  await page.getByRole('button', { name: 'Close', exact: true }).click();
  setStep(`ordering/${width}/revocation`);
  await page.getByLabel('Enrollment format').selectOption('code');
  const registration = await action(page, '/api/v1/admin/enrollments', () => page.getByRole('button', { name: 'Generate enrollment code' }).click(), 201);
  remember(registration.data.enrollment_code);
  const enrolled = await enroll(registration.data.enrollment_code);
  expect(enrolled.response.status).toBe(201);
  remember(enrolled.data.credential);
  const offline = enrolled.data.worker.id;
  await page.locator('.page-heading').getByRole('button', { name: 'Refresh workers', exact: true }).click();
  await openWorker(page, offline);
  const drawer = page.locator('.worker-drawer');
  let releaseOld, seeOld, heldRequestID;
  const held = new Promise(resolve => { releaseOld = resolve; });
  const hasOld = new Promise(resolve => { seeOld = resolve; });
  await page.route('**/api/v1/admin/workers', async route => {
    const response = await route.fetch();
    heldRequestID = response.headers()['x-request-id'];
    seeOld(); await held; await route.fulfill({ response });
  });
  await drawer.getByRole('button', { name: 'Refresh workers' }).click(); await hasOld;
  const revokePath = `/api/v1/admin/workers/${offline}/revoke`;
  await page.route('**' + revokePath, async route => {
    const committed = await route.fetch();
    expect(committed.status()).toBe(200);
    receipt.diagnostics.push({ request_id: committed.headers()['x-request-id'], event: 'worker.revoked', client_unconfirmed: true });
    await route.abort('failed');
  }, { times: 1 });
  await drawer.getByRole('button', { name: 'Revoke worker', exact: true }).click();
  const lost = report(page, 'request_failed');
  await page.getByRole('dialog', { name: 'Revoke this worker?' }).getByRole('button', { name: 'Confirm revocation' }).click();
  await lost;
  await expect(drawer.getByText(/action could not be confirmed/)).toBeVisible();
  await expect(drawer).toBeVisible();
  const discard = report(page, 'obsolete_response');
  releaseOld();
  expect((await discard).request_id).toBe(heldRequestID);
  await page.unroute('**/api/v1/admin/workers');
  await expect(drawer).toBeVisible();
  await drawer.getByRole('button', { name: 'Refresh workers' }).click();
  await expect(drawer).not.toBeVisible();
  await expect(page.locator('tbody tr').filter({ hasText: offline })).toHaveCount(0);
  await expect(page.getByText('The refreshed list shows that worker access is revoked.')).toBeVisible();
  await expect(page.getByRole('heading', { name: 'Workers', exact: true })).toBeFocused();
  passed('portal.revocation_response_loss_and_stale_poll', { width, authoritative_refresh: true, prior_read_discarded: true });
  await context.close();
}

function verifyOwner(identity) {
  const actual = JSON.parse(execFileSync('docker', ['inspect', identity], { encoding: 'utf8' }))[0];
  expect(actual.Config.Labels['io.aaa-muse.test-owner']).toBe(fixture.owner);
}

async function independentRevocation() {
  const options = { ignoreHTTPSErrors: true, serviceWorkers: 'block' };
  const first = await newContext(options), second = await newContext(options);
  try {
    const primary = await first.newPage(), other = await second.newPage();
    await primary.clock.install();
    const primarySession = await login(primary);
    const otherSession = await login(other);
    expect(primarySession.value === otherSession.value).toBe(false);
    const id = fixture.workers.offline_id;
    for (const page of [primary, other]) {
      await openWorker(page, id);
      await page.getByRole('button', { name: 'Revoke worker', exact: true }).click();
      await expect(page.getByRole('dialog', { name: 'Revoke this worker?' })).toBeVisible();
    }
    const revoke = await action(other, `/api/v1/admin/workers/${id}/revoke`, () => other.getByRole('button', { name: 'Confirm revocation' }).click());
    expect(Boolean(revoke.data.revoked_at)).toBe(true);
    await expect(primary.getByRole('dialog', { name: 'Revoke this worker?' })).toBeVisible();
    const refreshed = primary.waitForResponse(response => new URL(response.url()).pathname === '/api/v1/admin/workers' && response.status() === 200);
    await primary.clock.fastForward(30_001);
    await refreshed;
    await expect(primary.locator('dialog:modal')).toHaveCount(0);
    await expect(primary.locator('tbody tr').filter({ hasText: id })).toHaveCount(0);
    await expect(primary.getByRole('heading', { name: 'Workers', exact: true })).toBeFocused();
    passed('portal.worker_revoked_from_another_browser_closes_both_dialogs');
  } finally {
    await first.close();
    await second.close();
  }
}

function fixtureSQL(sql) {
  verifyOwner(fixture.database);
  execFileSync('docker', ['exec', '-i', '--user', '10001:10001', fixture.database, 'sqlite3', '-bail', '-batch', '-cmd', '.timeout 4000',
    '/var/lib/aaa-muse-ai/state/broker.sqlite3'], { input: sql, stdio: ['pipe', 'pipe', 'pipe'] });
}

async function outageAndDenial() {
  const context = await newContext({ ignoreHTTPSErrors: true, serviceWorkers: 'block' }); const page = await context.newPage(); const session = await login(page);
  fixtureSQL('ALTER TABLE aaa_workers RENAME TO hidden_aaa_workers;');
  try {
    const backend = page.waitForResponse(response => new URL(response.url()).pathname === '/api/v1/admin/workers' && response.status() === 503);
    const stale = report(page, 'service_unavailable'); await page.getByRole('button', { name: 'Refresh workers' }).click();
    const response = await backend; await stale;
    await expect(page.getByText('Could not refresh workers. Check the connection and retry.')).toBeVisible();
    receipt.diagnostics.push({ request_id: response.headers()['x-request-id'], event: 'worker.operation_failed' });
  } finally { fixtureSQL('ALTER TABLE hidden_aaa_workers RENAME TO aaa_workers;'); }
  const deadline = Date.now() + 30_000; let ready = false;
  while (Date.now() < deadline) { const result = await control('/readyz'); if (result.response.status === 200) { ready = true; break; } await pause(100); }
  expect(ready).toBe(true); await page.getByRole('button', { name: 'Refresh workers' }).click(); await expect(page.getByText('Stale snapshot · Refresh before changing worker access.')).not.toBeVisible();
  await action(page, '/api/v1/admin/enrollments', async () => { await page.getByLabel('Enrollment format').selectOption('code'); await page.getByRole('button', { name: 'Generate enrollment code' }).click(); }, 201).then(value => remember(value.data.enrollment_code));
  expect((await control('/api/v1/portal/logout', { cookie: session, method: 'POST' })).response.status).toBe(204);
  const denied = page.waitForResponse(response => new URL(response.url()).pathname === '/api/v1/admin/workers' && response.status() === 401);
  await page.getByRole('button', { name: 'Refresh workers' }).click(); const rejected = await denied;
  await expect(page.getByText('Your session ended. Sign in again.')).toBeVisible();
  const request = rejected.headers()['x-request-id'];
  const operation = rejected.request().headers()['x-portal-operation-id'];
  await expect(page.getByText(request, { exact: true })).toBeVisible();
  await expect(page.getByText(operation, { exact: true })).toBeVisible();
  receipt.diagnostics.push({ request_id: request, operation_id: operation, event: 'portal.auth_failed' });
  expect(await page.locator('[data-sensitive]').count()).toBe(0); await privateStorage(page, context);
  passed('portal.worker_outage_recovery_and_denial', { real_sqlite_fault: true, invalid_session_clears_enrollment: true }); await context.close();
}

async function expiryAndLateLogout() {
  const context = await newContext({ ignoreHTTPSErrors: true, serviceWorkers: 'block' }); const page = await context.newPage(); await page.clock.install(); await login(page);
  await page.getByLabel('Enrollment format').selectOption('code');
  const issued = await action(page, '/api/v1/admin/enrollments', () => page.getByRole('button', { name: 'Generate enrollment code' }).click(), 201); remember(issued.data.enrollment_code);
  await page.clock.fastForward(900_001); await expect(page.getByText(/Enrollment expired/)).toBeVisible();
  expect(await page.locator('[data-sensitive]').count()).toBe(0); expect(await page.getByRole('button', { name: 'Copy enrollment code' }).count()).toBe(0);
  passed('portal.worker_browser_enrollment_expiry', { browser_clock_controlled: true, server_expiry_tested_separately: true }); await context.close();
  const second = await newContext({ ignoreHTTPSErrors: true, serviceWorkers: 'block' }); const delayed = await second.newPage(); await login(delayed);
  let release, seen, done; const gate = new Promise(resolve => { release = resolve; }); const observed = new Promise(resolve => { seen = resolve; }); const finished = new Promise(resolve => { done = resolve; });
  await delayed.route('**/api/v1/admin/workers', async route => { const response = await route.fetch(); seen(); await gate; try { await route.fulfill({ response }); } catch (error) { if (!route.request().failure()) throw error; } finally { done(); } });
  await delayed.getByRole('button', { name: 'Refresh workers' }).click(); await observed; await delayed.getByRole('button', { name: 'Sign out' }).click(); release(); await finished;
  await expect(delayed.getByRole('heading', { name: 'Service access' })).toBeVisible(); expect(await delayed.getByRole('region', { name: 'Registered workers' }).count()).toBe(0);
  passed('portal.worker_late_response_after_logout'); await second.close();
  const third = await newContext({ ignoreHTTPSErrors: true, serviceWorkers: 'block' }); const timed = await third.newPage(); await timed.clock.install(); await login(timed);
  let unblock, reached; const blocked = new Promise(resolve => { unblock = resolve; }); const requested = new Promise(resolve => { reached = resolve; });
  await timed.route('**/api/v1/admin/workers', async route => { const response = await route.fetch(); reached(); await blocked; try { await route.fulfill({ response }); } catch (error) { if (!route.request().failure()) throw error; } });
  const deadlineReport = report(timed, 'request_timeout'); await timed.getByRole('button', { name: 'Refresh workers' }).click(); await requested;
  await timed.clock.fastForward(10_001); await deadlineReport; await expect(timed.getByText('Could not refresh workers. Check the connection and retry.')).toBeVisible();
  unblock(); await third.close(); passed('portal.worker_request_deadline', { deadline_ms: 10000 });
}

try {
  save(`worker-browser-secrets-${fixture.phase}.json`, secrets);
  setStep('browser/launch');
  const canary = process.env.PORTAL_WORKERS_DIAGNOSTIC_CANARY;
  if (canary) {
    remember(canary);
    if (process.env.PORTAL_WORKERS_DIAGNOSTIC_HTTP === '1') {
      setStep('diagnostics/direct-http');
      const response = await control('/api/v1/worker/pull?credential=' + encodeURIComponent(canary), { method: 'POST', key: canary, body: {} });
      expect(response.response.status).toBe(200);
    }
    canaryError = new Error(`Controlled diagnostics canary: ${canary} muse_worker_DIAGNOSTICREGEXCANARY aaa_muse_ai_DIAGNOSTICREGEXCANARY Bearer DIAGNOSTICBEARERCANARY __Host-muse_portal=DIAGNOSTICCOOKIECANARY`);
    throw canaryError;
  }
  browser = await chromium.launch({ headless: true });
  if (fixture.phase === 'empty') await emptyViews();
  else {
    setStep('offline-duration');
    await offlineDuration();
    setStep('viewports');
    await viewports();
    for (const width of [1440, 768, 390]) await orderingAndUncertainty(width);
    setStep('independent-revocation');
    await independentRevocation();
    setStep('expiry-and-logout');
    await expiryAndLateLogout();
    setStep('outage-and-denial');
    await outageAndDenial();
  }
  setStep('browser/close');
  await browser.close();
  browser = null;
  receipt.outcome = 'passed';
  console.log(JSON.stringify({ case: 'portal.workers_browser_conformance', outcome: 'passed', cases: receipt.cases.length, screenshots: receipt.screenshots.length }));
} catch (error) {
  receipt.failure = failureDetails(error);
  save(`worker-browser-failure-${fixture.phase}.json`, receipt.failure);
  writeAtomic(`worker-browser-failure-${fixture.phase}.txt`, [receipt.failure.message, ...receipt.failure.stack_head].join('\n'));
  console.error('Worker browser conformance failed; inspect private worker-browser evidence.'); process.exitCode = 1;
} finally {
  save(`worker-browser-receipt-${fixture.phase}.json`, receipt);
  if (browser) {
    try { await browser.close(); } catch { console.error('Worker browser shutdown failed.'); process.exitCode = 1; }
  }
}
