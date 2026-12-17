import { afterEach, expect, test } from 'vitest';
import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { APIError, BrowserAPI, type MCPConnection } from '../src/api';
import { App } from '../src/app';
import { PortalController } from '../src/controller';
import { TestAPI, TestSystem, deferred, settle } from './helpers';

const endpoint = 'https://broker.test:8443/mcp';
const first: MCPConnection = {
  id: '1'.repeat(32), owner: '<img src=x>', destination: 'https://chatgpt.com/connector_platform_oauth_redirect',
  linked_at: '2026-11-12T00:00:00.123456Z', last_used_at: null, idle_expires_at: '2026-12-12T00:00:00.123456Z', status: 'active',
};
const second = { ...first, id: '2'.repeat(32), last_used_at: '2026-11-13T00:00:00Z', idle_expires_at: '2026-12-13T00:00:00Z' };
const revoked: MCPConnection = { ...first, status: 'revoked' };
const list = (...connections: MCPConnection[]) => ({ value: { endpoint, connections }, requestID: 'connections-read' });
const restores: (() => void)[] = [];
afterEach(() => { cleanup(); for (const restore of restores.splice(0)) restore(); });

function fixture() {
  for (const [method, open] of [['showModal', true], ['close', false]] as const) {
    const original = Object.getOwnPropertyDescriptor(HTMLDialogElement.prototype, method);
    Object.defineProperty(HTMLDialogElement.prototype, method, { configurable: true, value: function(this: HTMLDialogElement) { this.open = open; } });
    restores.push(() => { if (original) Object.defineProperty(HTMLDialogElement.prototype, method, original); else Reflect.deleteProperty(HTMLDialogElement.prototype, method); });
  }
  const system = new TestSystem(), api = new TestAPI(system);
  const controller = new PortalController(api, system);
  api.mcpConnections = async () => list(first, second);
  restores.push(() => controller.dispose());
  return { controller, api, system };
}

test('adapter uses only same-origin portal operations and rejects malformed snapshots, paths and acknowledgements', async () => {
  const { value } = list(first, second);
  let response = Response.json(value);
  const calls: { path: string; options: RequestInit }[] = [];
  const api = new BrowserAPI((async (path, options) => {
    calls.push({ path: String(path), options: options! });
    return response;
  }) as typeof fetch);
  const signal = new AbortController().signal;
  expect((await api.mcpConnections('read-op', signal)).value).toEqual(value);
  await expect(api.revokeConnection('../other', 'write-op', signal)).rejects.toMatchObject({ causeCode: 'invalid_connection_id' });
  response = new Response(null, { status: 204, headers: { 'X-Request-Id': 'ack' } });
  expect(await api.revokeConnection(first.id, 'write-op', signal)).toEqual({ requestID: 'ack' });
  expect(calls.map(({ path, options }) => [path, options.method, new Headers(options.headers).get('X-Portal-Operation-Id')]))
    .toEqual([['/api/v1/portal/mcp-connections', 'GET', 'read-op'], ['/api/v1/portal/mcp-connections/' + first.id + '/revoke', 'POST', 'write-op']]);
  expect(calls.every(({ options }) => !options.body && options.credentials === 'same-origin' && options.redirect === 'error' &&
    options.cache === 'no-store' && !new Headers(options.headers).has('Authorization'))).toBe(true);
  response = Response.json({});
  await expect(api.revokeConnection(first.id, 'write-op', signal)).rejects.toMatchObject({ causeCode: 'invalid_response' });
  for (const data of [{ endpoint: '', connections: [first] }, { endpoint: 'http://broker.test/mcp', connections: [] },
    list(first, first).value, list({ ...first, linked_at: 'bogus' }).value, list({ ...first, id: '/' }).value,
    { endpoint, connections: [{ ...first, secret: 'not-for-the-browser' }] }, { endpoint, connections: [{ ...first, status: 'unknown' }] }]) {
    response = Response.json(data);
    await expect(api.mcpConnections('read-op', signal)).rejects.toMatchObject({ causeCode: 'invalid_response' });
  }
  response = Response.json({ endpoint: '', connections: [] });
  expect((await api.mcpConnections('read-op', signal)).value.endpoint).toBe('');
});

test('loading, independent failure, safe correlation, empty and disabled states are distinct', async () => {
  const { controller, api } = fixture();
  const pending = deferred<ReturnType<typeof list>>();
  api.mcpConnections = () => pending.promise;
  await controller.login('password'); render(<App controller={controller} />);
  expect(screen.getByText('Loading connections…')).toBeTruthy();
  await act(async () => { pending.reject(new APIError('private', 503, 'read-failed')); await settle(); });
  expect(screen.getByText(/Could not refresh connections/)).toBeTruthy();
  expect(screen.getByText('read-failed')).toBeTruthy();
  expect(screen.getByText('Current snapshot')).toBeTruthy();
  expect(screen.queryByText('No connections yet.')).toBeNull();
  expect(JSON.stringify(api.reports)).not.toContain('private');
  expect(api.reports[0]).toMatchObject({ event: 'portal.state_stale', cause: 'service_unavailable', request_id: 'read-failed', last_good_at: null });
  api.mcpConnections = async () => list();
  await act(async () => { fireEvent.click(screen.getByRole('button', { name: 'Refresh connections' })); await settle(); });
  expect(screen.getByText('No connections yet.')).toBeTruthy();
  expect(screen.getByText(endpoint)).toBeTruthy();
  api.mcpConnections = async () => ({ value: { endpoint: '', connections: [] }, requestID: 'disabled' });
  await act(async () => { await controller.refreshConnections(); });
  expect(screen.getByText(/OAuth linking is off/)).toBeTruthy();
  expect(screen.queryByText(endpoint)).toBeNull();
});

test('real settings confirmation targets just one of two same-owner grants and fences an older in-flight read', async () => {
  const { controller, api } = fixture();
  const writes: string[] = [];
  const pending = deferred<{ requestID: string }>(), old = deferred<ReturnType<typeof list>>();
  api.revokeConnection = async id => { writes.push(id); return pending.promise; };
  await controller.login('password'); render(<App controller={controller} />);
  expect(screen.getAllByText(first.owner)).toHaveLength(2);
  expect(document.querySelector('img')).toBeNull();
  expect(screen.getByText('Never')).toBeTruthy();
  expect(screen.getByText('2026-12-13 00:00:00 UTC')).toBeTruthy();
  const begin = () => fireEvent.click(screen.getByRole('button', { name: 'Revoke connection ' + first.id }));
  begin();
  const dialog = within(screen.getByRole('dialog', { name: 'Revoke this connection?' }));
  expect(dialog.getByText(first.id)).toBeTruthy();
  expect(dialog.queryByText(second.id)).toBeNull();
  fireEvent.click(dialog.getByText('Cancel'));
  expect(writes).toEqual([]);
  api.mcpConnections = () => old.promise;
  act(() => { void controller.refreshConnections(); });
  begin();
  fireEvent.click(dialog.getByText('Confirm revocation'));
  expect(screen.getByText('Revoking connection…')).toBeTruthy();
  await controller.revokeConnection(second.id);
  expect(writes).toEqual([first.id]);
  api.mcpConnections = async () => list(revoked, second);
  await act(async () => { pending.resolve({ requestID: 'commit' }); await settle(); old.resolve(list(first, second)); await settle(); });
  expect(screen.getByText('Connection revoked.')).toBeTruthy();
  expect(screen.getByText('Revoked')).toBeTruthy();
  expect(screen.queryByRole('button', { name: 'Revoke connection ' + first.id })).toBeNull();
  expect(screen.getByRole('button', { name: 'Revoke connection ' + second.id })).toBeTruthy();
});

test('uncertain writes and failed reconciliation cannot be retried against stale data; rejected writes also refetch', async () => {
  const { controller, api } = fixture();
  let attempts = 0;
  await controller.login('password');
  api.revokeConnection = async () => { attempts++; throw new APIError('request_timeout'); };
  api.mcpConnections = async () => { throw new Error('untrusted'); };
  await controller.revokeConnection(first.id);
  expect(controller.snapshot().revoke?.message).toContain('outcome unknown');
  expect(controller.snapshot().mcp.stale).toBe(true);
  await controller.revokeConnection(first.id);
  expect(attempts).toBe(1);
  api.mcpConnections = async () => list(revoked, second);
  await controller.refreshConnections();
  await controller.revokeConnection(first.id);
  expect(attempts).toBe(1);
  api.revokeConnection = async () => { throw new APIError('request_failed', 404, 'missing'); };
  api.mcpConnections = async () => list(revoked, { ...second, status: 'expired' });
  await controller.revokeConnection(second.id);
  expect(controller.snapshot().revoke?.message).toContain('rejected');
  expect(controller.snapshot().mcp.data?.connections[1].status).toBe('expired');
});

test('staleness dismisses confirmation, suspended timers do not authorize writes and a late response cannot follow navigation', async () => {
  const { controller, system, api } = fixture();
  await controller.login('password'); render(<App controller={controller} />);
  const button = screen.getByRole('button', { name: 'Revoke connection ' + first.id }) as HTMLButtonElement;
  fireEvent.click(button);
  await act(async () => { await system.visibility(false); system.time += 60_001; await controller.revokeConnection(first.id); });
  expect(button.disabled).toBe(true);
  expect(screen.queryByRole('dialog')).toBeNull();
  expect(controller.snapshot().revoke).toBeNull();
  expect(screen.getByText(/Connections are out of date/)).toBeTruthy();
  const delayed = deferred<ReturnType<typeof list>>();
  api.mcpConnections = () => delayed.promise;
  await act(async () => {
    void controller.refreshConnections(); controller.navigate('workers');
    api.mcpConnections = async () => list(second);
    controller.navigate('settings'); await settle();
    delayed.reject(new APIError('invalid_session', 401)); await settle();
  });
  expect(controller.snapshot().phase).toBe('authenticated');
  expect(controller.snapshot().mcp.data).toEqual(list(second).value);
});

test('session loss clears connection data, and late writes cannot leak into a new session', async () => {
  for (const path of ['list', 'revoke', 'late']) {
    const { controller, api } = fixture();
    await controller.login('password');
    const denied = async () => { throw new APIError('invalid_session', 401, 'expired-session'); };
    if (path === 'list') {
      api.mcpConnections = denied; await controller.refreshConnections();
    } else if (path === 'revoke') {
      api.revokeConnection = denied; await controller.revokeConnection(first.id);
    } else {
      const late = deferred<{ requestID: string }>();
      api.revokeConnection = () => late.promise;
      const pending = controller.revokeConnection(first.id);
      await controller.logout(); await controller.login('password');
      late.resolve({ requestID: 'old-session' }); await pending;
      expect(controller.snapshot().phase).toBe('authenticated');
      expect(controller.snapshot().revoke).toBeNull();
      continue;
    }
    expect(controller.snapshot().phase).toBe('login');
    expect(controller.snapshot().mcp.data).toBeNull();
    expect(controller.snapshot().requestID).toBe('expired-session');
  }
});

const address = new URL(endpoint).origin;
const disabled = () => ({ value: { endpoint: '', connections: [] }, requestID: 'off' });

test('the browser sends its own HTTPS origin once and requires a 204 acknowledgement', async () => {
  const calls: RequestInit[] = [];
  let reply = new Response(null, { status: 204, headers: { 'X-Request-Id': 'accepted' } });
  const api = new BrowserAPI(async (path, init) => {
    expect(path).toEqual('/api/v1/portal/mcp-connections/enable');
    calls.push(init!);
    return reply;
  }, undefined, () => address);
  const signal = new AbortController().signal;
  await expect(api.enableOAuth('https://other.test', 'attempt', signal)).rejects.toMatchObject({ causeCode: 'https_origin_required' });
  expect(await api.enableOAuth(address, 'enable-id', signal)).toEqual({ requestID: 'accepted' });
  expect(calls).toHaveLength(1);
  expect(calls[0]).toMatchObject({ method: 'POST', mode: 'same-origin', credentials: 'same-origin', redirect: 'error',
    referrerPolicy: 'strict-origin', headers: { 'Content-Type': 'application/json', 'X-Portal-Operation-Id': 'enable-id' },
    body: JSON.stringify({ origin: address }) });
  reply = Response.json({});
  await expect(api.enableOAuth(address, 'attempt', signal)).rejects.toMatchObject({ causeCode: 'invalid_response' });
});

test('OAuth confirmation fences old reads, repeated clicks and competing saves', async () => {
  const { controller, api } = fixture();
  api.mcpConnections = async () => disabled();
  const old = deferred<ReturnType<typeof list>>(), pending = deferred<{ requestID: string }>();
  const writes: string[] = [];
  api.enableOAuth = async origin => { writes.push(origin); return pending.promise; };
  await controller.login('password'); render(<App controller={controller} />);
  const button = screen.getByRole('button', { name: 'Enable OAuth' }) as HTMLButtonElement;
  expect(screen.getByText(address)).toBeTruthy();
  expect(screen.queryByText(endpoint)).toBeNull();
  expect(writes).toEqual([]);
  api.mcpConnections = () => old.promise;
  act(() => { void controller.refreshConnections(); });
  fireEvent.click(button);
  expect(button.disabled).toBe(true);
  await controller.enableOAuth(address);
  await controller.createClientKey('blocked', 'other');
  expect(writes).toEqual([address]);
  expect(controller.snapshot().keySave).toBeNull();
  api.mcpConnections = async () => list();
  await act(async () => { pending.resolve({ requestID: 'saved' }); await settle(); old.resolve(disabled()); await settle(); });
  expect(screen.getByText(endpoint)).toBeTruthy();
  expect(screen.queryByRole('button', { name: 'Enable OAuth' })).toBeNull();
  expect(api.settingsCalls).toBeGreaterThan(1);
});

test('HTTP, stale settings and login changes prevent activation or late success', async () => {
  const { controller, api, system } = fixture();
  api.browserOrigin = () => 'http://localhost';
  api.mcpConnections = async () => disabled();
  await controller.login('password'); render(<App controller={controller} />);
  expect(screen.getByText(/Open Settings at your public HTTPS/)).toBeTruthy();
  expect(screen.queryByRole('button', { name: 'Enable OAuth' })).toBeNull();
  api.browserOrigin = () => address;
  system.time += 61_000;
  await act(async () => { await controller.enableOAuth(address); });
  expect(controller.snapshot().enable).toBeNull();
  await act(async () => { await controller.refresh(); await settle(); });
  const pending = deferred<{ requestID: string }>();
  api.enableOAuth = () => pending.promise;
  await act(async () => {
    const write = controller.enableOAuth(address);
    await controller.logout();
    pending.resolve({ requestID: 'late' }); await write;
  });
  expect(controller.snapshot().enable).toBeNull();
  expect(controller.snapshot().phase).toBe('login');
});

test.each([
  [409, 'oauth_origin_conflict', 'configuration changed'],
  [403, 'origin_mismatch', 'rejected the address'],
  [503, 'oauth_origin_save_failed', 'directory permissions'],
  [503, 'oauth_origin_save_uncertain', 'Verify config.yaml'],
  [503, 'oauth_origin_unavailable', 'unavailable'],
  [0, 'request_timeout', 'response was lost'],
])('OAuth %s %s reconciles against the latest endpoint', async (status, cause, message) => {
  const { controller, api } = fixture();
  api.mcpConnections = async () => disabled();
  await controller.login('password');
  api.enableOAuth = async () => { throw new APIError(cause, status, 'failure'); };
  api.mcpConnections = async () => list();
  await controller.enableOAuth(address); await settle();
  expect(controller.snapshot().enable?.message).toContain(message);
  expect(controller.snapshot().mcp.data?.endpoint).toBe(endpoint);
});

test('lost activation and failed reconciliation require a fresh read, expired sessions clear the view', async () => {
  const { controller, api } = fixture();
  api.mcpConnections = async () => disabled();
  await controller.login('password');
  api.enableOAuth = async () => { throw new APIError('request_failed'); };
  api.mcpConnections = async () => { throw new APIError('service_unavailable', 503); };
  await controller.enableOAuth(address); await settle();
  expect(controller.snapshot().enable?.unknown).toBe(true);
  expect(controller.snapshot().mcp.stale).toBe(true);
  api.mcpConnections = async () => disabled();
  await controller.refreshConnections();
  expect(controller.snapshot().enable?.message).toContain('not confirmed');
  api.enableOAuth = async () => { throw new APIError('unauthorized', 401); };
  await controller.enableOAuth(address);
  expect(controller.snapshot().phase).toBe('login');
});

test('an alias keeps the configured endpoint and revocation controls without offering activation', async () => {
  const { controller, api } = fixture();
  api.browserOrigin = () => 'https://alias.test';
  api.mcpConnections = async () => list(first);
  await controller.login('password');
  render(<App controller={controller} />);
  expect(screen.getByText(endpoint)).toBeTruthy();
  expect(screen.getByText(/This portal address differs from the configured address/)).toBeTruthy();
  expect((screen.getByRole('button', { name: 'Revoke connection ' + first.id }) as HTMLButtonElement).disabled).toBe(false);
  expect(screen.queryByRole('button', { name: 'Enable OAuth' })).toBeNull();
});
