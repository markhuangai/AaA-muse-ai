import { expect } from '@playwright/test';
import { createHash, randomBytes } from 'node:crypto';

const callback = 'https://chatgpt.com/connector_platform_oauth_redirect';
const listPath = '/api/v1/portal/mcp-connections';
const stamp = value => new Date(value).toISOString().slice(0, 19).replace('T', ' ') + ' UTC';
const fits = page => page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1);

// Intercept each hop, not just the original form POST. Chromium follows the
// actual broker redirect and applies its CSP. No vendor receives a request.
async function isolatedCallback(context, page, origin) {
  const session = await context.newCDPSession(page);
  const redirects = [];
  let unexpected = false;
  session.on('Fetch.requestPaused', async ({ requestId, request, resourceType }) => {
    try {
      if (new URL(request.url).origin === origin) {
        await session.send('Fetch.continueRequest', { requestId });
      } else if (request.url.startsWith(callback + '?') && resourceType === 'Document') {
        redirects.push(request);
        await session.send('Fetch.fulfillRequest', { requestId, responseCode: 200,
          responseHeaders: [{ name: 'Content-Type', value: 'text/html' }],
          body: Buffer.from('<title>Local callback</title><link rel="icon" href="data:,">').toString('base64') });
      } else {
        unexpected = true;
        await session.send('Fetch.failRequest', { requestId, errorReason: 'BlockedByClient' });
      }
    } catch { unexpected = true; }
  });
  await session.send('Fetch.enable', { patterns: [{ urlPattern: '*', requestStage: 'Request' }] });
  return () => { expect(unexpected).toBe(false); return redirects; };
}

async function consent({ browser, origin, width, client, remember, privateStorage }, colorScheme, action, key) {
  // No admin cookie or storage in this context. Never screenshot a consent form.
  const context = await browser.newContext({ viewport: { width, height: 900 }, colorScheme,
    serviceWorkers: 'block', ignoreHTTPSErrors: true });
  try {
    const page = await context.newPage();
    const callbacks = await isolatedCallback(context, page, origin);
    const verifier = randomBytes(32).toString('base64url'), state = randomBytes(20).toString('hex');
    const challenge = createHash('sha256').update(verifier).digest('base64url');
    remember(verifier, state, challenge);
    const params = new URLSearchParams({ client_id: client, redirect_uri: callback, response_type: 'code',
      resource: origin + '/mcp', scope: 'mcp offline_access', state, code_challenge_method: 'S256', code_challenge: challenge });
    const response = await page.goto(origin + '/oauth/authorize?' + params);
    expect(response.status()).toBe(200);
    expect(new URL(page.url()).origin === origin && await page.evaluate(() => isSecureContext)).toBe(true);
    expect(response.headers()['cache-control']).toContain('no-store');
    expect(response.headers()['referrer-policy']).toBe('no-referrer');
    const csp = response.headers()['content-security-policy'];
    expect(csp).toContain("frame-ancestors 'none'");
    expect(csp).toContain("script-src 'none'");
    const [cookie] = await context.cookies();
    expect(cookie).toMatchObject({ name: '__Host-muse-consent', httpOnly: true, secure: true, sameSite: 'Strict' });
    remember(cookie.value, await page.locator('[name=csrf]').inputValue());
    await privateStorage(page, context);
    await expect(page.getByRole('heading', { name: 'Connect to Muse?' })).toBeVisible();
    await expect(page.getByText(callback, { exact: true })).toBeVisible();
    for (const tool of ['ask_muse', 'generate_wav', 'generate_video', 'download_wav', 'download_video']) {
      await expect(page.getByText(tool, { exact: true })).toBeVisible();
    }
    await expect(page.getByText(/Shared jobs/)).toBeVisible();
    await expect(page.getByText(/720 hours/)).toBeVisible();
    expect(await fits(page)).toBe(true);
    const background = await page.locator('body').evaluate(node => getComputedStyle(node).backgroundColor);
    const input = page.getByLabel('Model-client key');
    await expect(input).toHaveAttribute('type', 'password');
    await page.keyboard.press('Tab');
    await expect(input).toBeFocused();
    if (action !== 'cancel') await input.fill(key);
    if (action === 'missing-csrf') await page.locator('[name=csrf]').evaluate(node => { node.value = ''; });
    await privateStorage(page, context);
    const pending = page.waitForResponse(r => r.url() === origin + '/oauth/authorize' && r.request().method() === 'POST');
    await page.getByRole('button', { name: action === 'cancel' ? 'Cancel' : 'Allow' }).click();
    const submitted = await pending;
    if (action === 'missing-csrf') {
      expect(submitted.status()).toBe(400);
      expect(callbacks().length).toBe(0);
      return background;
    }
    expect(submitted.status()).toBe(303);
    await expect(page).toHaveTitle('Local callback');
    const redirects = callbacks();
    expect(redirects.length).toBe(1);
    const [request] = redirects;
    expect(request.method === 'GET' && !request.hasPostData && !request.postData && !new Headers(request.headers).has('Referer')).toBe(true);
    const query = new URL(request.url).searchParams;
    expect(query.get('state') === state && query.get('iss') === origin && !request.url.includes(key)).toBe(true);
    if (action === 'cancel') {
      expect(query.get('error') === 'access_denied' && !query.has('code')).toBe(true);
      return background;
    }
    const code = query.get('code');
    expect(!!code && !query.has('error')).toBe(true);
    remember(code);
    const exchange = await context.request.post(origin + '/oauth/token', { maxRedirects: 0, form: {
      grant_type: 'authorization_code', client_id: client, resource: origin + '/mcp',
      redirect_uri: callback, code, code_verifier: verifier,
    } });
    expect(exchange.status()).toBe(200);
    const tokens = await exchange.json();
    expect(!!tokens.access_token && !!tokens.refresh_token).toBe(true);
    remember(tokens.access_token, tokens.refresh_token);
    const catalog = await context.request.post(origin + '/mcp', { maxRedirects: 0,
      headers: { Authorization: 'Bearer ' + tokens.access_token, Accept: 'application/json, text/event-stream' },
      data: { jsonrpc: '2.0', id: 1, method: 'tools/list', params: {} } });
    expect(catalog.status()).toBe(200);
    const tools = (await catalog.json()).result.tools;
    expect(tools.length === 5 && tools.every(tool => tool._meta.securitySchemes[0].type === 'oauth2')).toBe(true);
    return background;
  } finally { await context.close(); }
}

async function refresh(page) {
  const response = page.waitForResponse(r => new URL(r.url()).pathname === listPath);
  await page.getByRole('button', { name: 'Refresh connections' }).click();
  const snapshot = await response;
  expect(snapshot.status()).toBe(200);
  expect(!!snapshot.request().headers()['x-portal-operation-id']).toBe(true);
  await expect(page.getByRole('button', { name: 'Refresh connections' })).toBeEnabled();
  return (await snapshot.json()).connections;
}

async function manage(page, grants, origin, width, passed) {
  const [first, second] = grants;
  const panel = page.getByRole('region', { name: 'MCP connections' });
  const row = grant => panel.getByRole('listitem').filter({ hasText: grant.id });
  const revoke = grant => row(grant).getByRole('button', { name: 'Revoke connection ' + grant.id });
  const dialog = page.getByRole('dialog', { name: 'Revoke this connection?' });
  const confirm = dialog.getByRole('button', { name: 'Confirm revocation' });
  for (const mode of ['light', 'dark']) {
    await page.emulateMedia({ colorScheme: mode });
    await expect(panel.getByText(origin + '/mcp')).toBeVisible();
    for (const grant of grants) {
      expect(grant.destination === callback && grant.last_used_at === null).toBe(true);
      expect(Date.parse(grant.idle_expires_at) - Date.parse(grant.linked_at)).toBe(720 * 3600 * 1000);
      for (const text of ['Active', grant.owner, callback, grant.id, stamp(grant.linked_at), 'Never', stamp(grant.idle_expires_at)]) {
        await expect(row(grant).getByText(text, { exact: true })).toBeVisible();
      }
    }
    await revoke(first).click();
    await expect(dialog.getByText(first.id)).toBeVisible();
    await expect(dialog.getByRole('button', { name: 'Cancel' })).toBeFocused();
    expect(await fits(page)).toBe(true);
    await page.keyboard.press('Escape');
    await expect(revoke(first)).toBeFocused();
    passed('portal.oauth_connections_' + mode, { width });
  }

  // Hold a genuine pre-write snapshot. Drop a committed response, then fail
  // reconciliation once. A late successful read must not enable either grant.
  const held = Promise.withResolvers(), release = Promise.withResolvers(), finished = Promise.withResolvers();
  const path = listPath + '/' + first.id + '/revoke';
  let reads = 0, committed = false;
  await page.route(origin + listPath, async route => {
    if (++reads !== 1) return route.abort('failed');
    const response = await route.fetch({ maxRedirects: 0 });
    held.resolve(response.status());
    await release.promise;
    try { await route.fulfill({ response }); } finally { finished.resolve(); }
  });
  await page.route(origin + path, async route => {
    const response = await route.fetch({ maxRedirects: 0 });
    committed = response.status() === 204 && !!route.request().headers()['x-portal-operation-id'];
    await route.abort('failed');
  });
  try {
    await panel.getByRole('button', { name: 'Refresh connections' }).click();
    expect(await held.promise).toBe(200);
    await revoke(first).click();
    await confirm.click();
    await expect(panel.getByText(/Revocation outcome unknown/)).toBeVisible();
    await expect(panel.getByText(/Could not refresh connections/)).toBeVisible();
    expect(committed).toBe(true);
    release.resolve();
    await finished.promise;
    await expect(revoke(second)).toBeDisabled();
    await expect(panel.getByText('Outdated connection list')).toBeVisible();
  } finally {
    release.resolve();
    await page.unroute(origin + listPath);
    await page.unroute(origin + path);
  }
  await refresh(page);
  await expect(row(first).getByText('Revoked')).toBeVisible();
  await expect(revoke(first)).toHaveCount(0);
  await expect(revoke(second)).toBeEnabled();
  await revoke(second).click();
  await confirm.click();
  await expect(panel.getByText('Connection revoked.')).toBeVisible();
  await expect(row(second).getByText('Revoked')).toBeVisible();
  await expect(page.getByRole('heading', { name: 'MCP connections' })).toBeFocused();
  passed('portal.oauth_revocation_and_stale_poll', { width });
}

export async function checkConnections({ browser, page, origin, width, generated, manual, remember, privateStorage, passed }) {
  let phase = 'register';
  try {
    expect(/^https:\/\/localhost:\d+$/.test(origin)).toBe(true);
    const registration = await page.request.post(origin + '/oauth/register', { maxRedirects: 0, data: {
      redirect_uris: [callback], token_endpoint_auth_method: 'none', grant_types: ['authorization_code', 'refresh_token'],
      response_types: ['code'], scope: 'mcp offline_access',
    } });
    expect(registration.status()).toBe(201);
    const { client_id: client } = await registration.json();
    const options = { browser, origin, width, client, remember, privateStorage };
    phase = 'decline';
    await consent(options, 'light', 'cancel', generated);
    phase = 'csrf';
    await consent(options, 'dark', 'missing-csrf', generated);
    const before = await refresh(page);
    for (const name of ['light', 'dark']) {
      phase = 'allow-' + name;
      const background = await consent(options, name, 'allow', generated);
      if (name === 'light') options.light = background;
      else expect(background).not.toBe(options.light);
      passed('portal.oauth_consent_' + name, { width });
    }
    if (manual) {
      phase = 'manual';
      await consent(options, 'light', 'allow', manual);
      passed('portal.oauth_manual_key');
    }
    phase = 'connections';
    const fresh = (await refresh(page)).filter(next => !before.some(original => original.id === next.id));
    expect(fresh.length).toBe(manual ? 3 : 2);
    if (manual) expect(fresh.some(item => item.owner === 'Manual client')).toBe(true);
    const grants = fresh.filter(item => item.owner === 'Browser client ' + width);
    expect(grants.length === 2 && grants[0].id !== grants[1].id).toBe(true);
    await manage(page, grants, origin, width, passed);
    const direct = await page.request.get(origin + '/v1/models', { maxRedirects: 0, headers: { Authorization: 'Bearer ' + generated } });
    expect(direct.status()).toBe(200);
  } catch {
    // Playwright errors can include the full sensitive browser URL or POST.
    throw new Error('Controlled connector browser case failed: ' + phase + ' at ' + width);
  }
}

export async function enableFromSettings(page, origin, sibling, passed) {
  const panel = page.getByRole('region', { name: 'MCP connections' });
  const enable = panel.getByRole('button', { name: 'Enable OAuth' });
  const resource = '/.well-known/oauth-protected-resource';
  const metadata = '/.well-known/oauth-authorization-server';
  for (const width of [390, 768, 1440]) {
    await page.setViewportSize({ width, height: 900 });
    for (const colorScheme of ['light', 'dark']) {
      await page.emulateMedia({ colorScheme });
      await expect(enable).toBeEnabled();
      await expect(panel.getByText(origin, { exact: true })).toBeVisible();
      expect(await fits(page)).toBe(true);
    }
    passed('portal.oauth_origin_preview', { width });
  }
  await page.emulateMedia({ colorScheme: 'light' });
  expect((await page.request.get(origin + metadata)).status()).toBe(404);
  const path = origin + listPath + '/enable';
  const session = await page.context().newCDPSession(page);
  const held = Promise.withResolvers(), committed = Promise.withResolvers();
  let writes = 0, pausedRead, operationID, requestID, networkID;
  // Playwright cannot attach raw wire headers to a request whose response was dropped.
  const sameOrigin = new Set();
  await session.send('Network.enable');
  session.on('Network.requestWillBeSentExtraInfo', ({ requestId, headers }) => {
    const fields = new Headers(headers);
    if (fields.get('Origin') === origin && fields.get('Sec-Fetch-Site') === 'same-origin') sameOrigin.add(requestId);
  });
  // Pause responses so Chromium sends its real fetch metadata and session cookie.
  await session.send('Fetch.enable', { patterns: [origin + listPath, path].map(urlPattern => ({ urlPattern, requestStage: 'Response' })) });
  session.on('Fetch.requestPaused', async event => {
    const requestId = event.requestId;
    try {
      if (event.request.url === path) {
        writes++;
        networkID = event.networkId;
        requestID = event.responseHeaders?.find(header => header.name.toLowerCase() === 'x-request-id')?.value;
        await session.send('Fetch.failRequest', { requestId, errorReason: 'Failed' });
        committed.resolve(event.responseStatusCode);
      } else if (!pausedRead) {
        pausedRead = requestId;
        const data = await session.send('Fetch.getResponseBody', { requestId });
        const body = data.base64Encoded ? Buffer.from(data.body, 'base64').toString() : data.body;
        held.resolve(event.responseStatusCode === 200 && JSON.parse(body).endpoint === '');
      } else {
        await session.send('Fetch.continueResponse', { requestId });
      }
    } catch (error) {
      held.reject(error);
      committed.reject(error);
    }
  });
  try {
    await panel.getByRole('button', { name: 'Refresh connections' }).click();
    expect(await held.promise).toBe(true);
    const sent = page.waitForRequest(path);
    await enable.focus();
    await page.keyboard.press('Enter');
    const request = await sent;
    expect(await committed.promise).toBe(204);
    operationID = request.headers()['x-portal-operation-id'];
    expect(!!operationID && !!requestID && request.postDataJSON().origin === origin).toBe(true);
    expect(sameOrigin.has(networkID)).toBe(true);
    const endpoint = panel.getByText(origin + '/mcp', { exact: true });
    await expect(endpoint).toBeVisible();
    await expect(panel.getByText(/response was lost/)).toBeVisible();
    const received = page.waitForResponse(origin + listPath);
    await session.send('Fetch.continueResponse', { requestId: pausedRead });
    await (await received).finished();
    await page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))));
    await expect(endpoint).toBeVisible();
    await expect(enable).toHaveCount(0);
    expect(writes).toBe(1);
  } finally {
    await session.detach();
  }
  const since = new Date().toISOString();
  const firstRead = await page.request.get(sibling + resource + '/mcp', { headers: { Host: new URL(origin).host }, maxRedirects: 0 });
  expect(firstRead.status()).toBe(200);
  expect((await firstRead.json()).resource).toBe(origin + '/mcp');
  const discoveryID = firstRead.headers()['x-request-id'];
  expect(!!discoveryID && discoveryID !== requestID).toBe(true);
  // Round the inclusive upper bound up to cover sub-millisecond broker timestamps.
  const until = new Date(Date.now() + 1).toISOString();
  const discovery = await page.request.get(origin + resource);
  expect((await discovery.json()).authorization_servers).toEqual([origin]);
  expect((await (await page.request.get(origin + metadata)).json()).issuer).toBe(origin);
  const challenge = await page.request.post(origin + '/mcp', { data: { jsonrpc: '2.0', id: 1, method: 'ping' } });
  expect(challenge.status()).toBe(401);
  expect(challenge.headers()['www-authenticate']).toContain('resource_metadata="' + origin + resource + '/mcp"');
  passed('portal.oauth_origin_live', { confirmed: true, writes, first_sibling_discovery: true, response_lost: true,
    operation_id: operationID, request_id: requestID, discovery_request_id: discoveryID, since, until });
}
