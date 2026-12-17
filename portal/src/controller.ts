import { APIError, BUILD, randomHex, schedule, type API, type BrowserReport, type MCPConnections, type Schedule, type Settings } from './api';
import { Reports } from './reports';
import { WorkersController } from './worker-controller';
import { HistoryController } from './history-controller';

type SignOutNotice = 'started' | 'confirmed';

export interface System {
  now(): number;
  monotonicNow(): number;
  id(): string;
  schedule: Schedule;
  visible(): boolean;
  watchVisibility(callback: () => void): () => void;
  watchSignOut(callback: (notice: SignOutNotice) => void): () => void;
  announceSignOut(notice: SignOutNotice): void;
}
const sessionChannel = 'muse-portal-session';
export const browserSystem: System = {
  now: () => Date.now(), monotonicNow: () => performance.now(), id: () => crypto.randomUUID?.() ?? randomHex(16), schedule,
  visible: () => document.visibilityState !== 'hidden',
  watchVisibility: callback => { document.addEventListener('visibilitychange', callback); return () => document.removeEventListener('visibilitychange', callback); },
  watchSignOut: callback => {
    if (!window.BroadcastChannel) return () => {};
    const channel = new BroadcastChannel(sessionChannel);
    channel.onmessage = event => { if (event.data === 'started' || event.data === 'confirmed') callback(event.data); };
    return () => channel.close();
  },
  announceSignOut: notice => {
    if (!window.BroadcastChannel) return;
    const channel = new BroadcastChannel(sessionChannel);
    channel.postMessage(notice);
    channel.close();
  },
};
interface ConnectionsView {
  data: MCPConnections | null;
  loading: boolean;
  stale: boolean;
  lastGood: number | null;
  message: string;
  operationID: string;
  requestID: string;
}
const emptyConnections = (): ConnectionsView => ({
  data: null, loading: false, stale: false, lastGood: null, message: '', operationID: '', requestID: '',
});
export interface View {
  mcp: ConnectionsView;
  enable: { pending: boolean; message: string; requestID: string; operationID: string; unknown?: boolean } | null;
  revoke: { id: string; pending: boolean; message: string; operationID: string; requestID: string } | null;
  page: 'settings' | 'workers' | 'requests';
  phase: 'login' | 'signing_in' | 'restoring' | 'restore_failed' | 'authenticated' | 'signing_out' | 'logout_unconfirmed';
  settings: Settings | null;
  loading: boolean;
  stale: boolean;
  lastGood: number | null;
  message: string;
  requestID: string;
  operationID: string;
  keySave: { pending: boolean; message: string; requestID: string; operationID: string } | null;
}
const initial = (page: View['page'] = 'settings'): View => ({ page, phase: 'login', settings: null, loading: false, stale: false, lastGood: null, message: '', requestID: '', operationID: '', keySave: null, enable: null, mcp: emptyConnections(), revoke: null });

export class PortalController {
  #view = initial();
  #listeners = new Set<() => void>();
  #generation = 0;
  #abort = new AbortController();
  #refreshTimer = () => {};
  #freshnessTimer = () => {};
  #visibility = () => {};
  #refreshing = false;
  #settingsVersion = 0;
  #mcpVersion = 0;
  #mcpTimer = () => {};
  #attempt = 0;
  #loggingOut = false;
  #stopSignOut: () => void;
  readonly reports: Reports;
  readonly workers: WorkersController;
  readonly history: HistoryController;
  constructor(private api: API, private system: System = browserSystem) {
    this.reports = new Reports(api);
    const authenticated = () => this.#view.phase === 'authenticated';
    const denied = (requestID: string, operationID: string) => this.endSession('Your session ended. Sign in again.', requestID, operationID);
    this.workers = new WorkersController(api, system, this.reports, authenticated, denied);
    this.history = new HistoryController(api, system, this.reports, authenticated, denied);
    this.#stopSignOut = system.watchSignOut(notice => {
      if (notice === 'confirmed') {
        this.endSession('Signed out.');
      } else if (['authenticated', 'restoring', 'signing_in'].includes(this.#view.phase) && !this.#loggingOut) {
        this.cancel();
        this.#view = initial(this.#view.page);
        this.change({ phase: 'logout_unconfirmed', message: 'Sign-out started in another tab. Retry to confirm this browser’s session ended.' });
      }
    });
  }
  snapshot = () => this.#view;
  subscribe = (listener: () => void) => { this.#listeners.add(listener); return () => { this.#listeners.delete(listener); }; };
  private change(patch: Partial<View>) { this.#view = { ...this.#view, ...patch }; for (const listener of this.#listeners) listener(); }
  private cancel() {
    this.#generation++;
    this.#mcpVersion++;
    this.#mcpTimer();
    this.#abort.abort();
    this.#abort = new AbortController();
    this.#refreshTimer(); this.#freshnessTimer(); this.#visibility();
    this.#refreshing = false;
    this.reports.clear();
    this.workers.reset();
    this.history.reset();
  }
  dispose() { this.cancel(); this.#stopSignOut(); this.#listeners.clear(); }

  private async enterSession() {
    this.change({ phase: 'authenticated', message: '', requestID: '' });
    this.#visibility = this.system.watchVisibility(() => { if (this.system.visible()) void this.refresh(); });
    this.tick();
    if (this.#view.page === 'workers') this.workers.activate();
    if (this.#view.page === 'requests') this.history.activate();
    await this.refresh();
  }

  async restore() {
    if (this.#view.phase !== 'login' && this.#view.phase !== 'restore_failed') return;
    this.cancel();
    const generation = this.#generation;
    const operation = this.system.id();
    this.change({ phase: 'restoring', message: 'Checking your session…', requestID: '', operationID: operation });
    try {
      await this.api.restore(operation, this.#abort.signal);
      if (generation === this.#generation) await this.enterSession();
    } catch (error) {
      if (generation !== this.#generation) return;
      const failure = error instanceof APIError ? error : new APIError('request_failed');
      if (failure.status === 401 && failure.causeCode === 'invalid_session') {
        this.endSession('Your session ended. Sign in again.', failure.requestID, operation);
      } else if (failure.status === 401) {
        this.change({ phase: 'login', message: '', operationID: '' });
      } else {
        this.change({ phase: 'restore_failed', message: 'Could not check your session. Check the connection and retry.', requestID: failure.requestID });
      }
    }
  }

  async login(password: string, remember = false) {
    this.cancel();
    const generation = this.#generation;
    const operation = this.system.id();
    this.#view = initial(this.#view.page);
    this.change({ phase: 'signing_in', operationID: operation });
    try {
      await this.api.login(password, remember, operation, this.#abort.signal);
      if (generation === this.#generation) await this.enterSession();
    } catch (error) {
      if (generation !== this.#generation) return;
      const failure = error instanceof APIError ? error : new APIError('request_failed');
      const message = failure.status === 401 ? 'Password not accepted. Try again.' :
        failure.status === 429 ? `Too many attempts. Try again in ${failure.retryAfter || 60} seconds.` :
        failure.causeCode === 'session_capacity_exhausted' ? 'The portal has reached its session limit. Sign out another browser or rotate the portal password.' :
        'Could not sign in. Check the service connection and try again.';
      this.change({ phase: 'login', message, requestID: failure.requestID });
    }
  }

  private endSession(message: string, requestID = '', operationID = '') {
    this.cancel();
    this.#view = initial(this.#view.page);
    this.change({ message, requestID, operationID });
  }

  navigate(page: View['page']) {
    if (page === this.#view.page) return;
    this.workers.reset();
    this.history.reset();
    this.#mcpVersion++;
    this.#mcpTimer();
    this.change({ page, mcp: emptyConnections() });
    if (page === 'settings') {
      if (this.#view.stale) void this.refresh();
      else void this.refreshConnections();
    }
    if (page === 'workers' && this.#view.phase === 'authenticated') this.workers.activate();
    if (page === 'requests' && this.#view.phase === 'authenticated') this.history.activate();
  }

  private tick() {
    this.#refreshTimer = this.system.schedule(() => {
      if (this.#view.phase !== 'authenticated') return;
      if (this.system.visible()) void this.refresh();
      this.tick();
    }, 30_000);
  }

  private freshness() {
    this.#freshnessTimer();
    if (this.#view.phase !== 'authenticated' || this.#view.lastGood === null) return;
    const remaining = 60_000 - (this.system.now() - this.#view.lastGood);
    if (remaining > 0) {
      this.#freshnessTimer = this.system.schedule(() => this.freshness(), remaining);
    } else if (!this.#view.stale) {
      this.change({ stale: true, message: 'Settings are out of date. Refresh to check the service.' });
      this.report('stale_data', this.#view.operationID, '', 0);
    }
  }

  async refresh() {
    if (this.#view.phase !== 'authenticated' || this.#view.enable?.pending) return;
    this.freshness();
    void this.refreshConnections();
    if (this.#refreshing) return;
    this.#refreshing = true;
    const generation = this.#generation;
    const version = this.#settingsVersion;
    const operation = this.system.id();
    const started = this.system.now();
    this.#attempt++;
    this.change({ loading: true, operationID: operation });
    try {
      const result = await this.api.settings(operation, this.#abort.signal);
      if (generation !== this.#generation || version !== this.#settingsVersion) return;
      const mismatch = result.value.build.revision !== BUILD;
      this.change({ settings: result.value, lastGood: this.system.now(), stale: mismatch, message: mismatch ? 'The service build changed. Reload the portal.' : '', requestID: result.requestID });
      this.freshness();
      if (mismatch) this.report('build_mismatch', operation, result.requestID, this.system.now() - started);
      await this.reports.flush();
    } catch (error) {
      if (generation !== this.#generation || version !== this.#settingsVersion) return;
      const failure = error instanceof APIError ? error : new APIError('request_failed');
      if (failure.status === 401) { this.endSession('Your session ended. Sign in again.', failure.requestID, operation); return; }
      this.change({ stale: true, message: 'Could not refresh settings. Check the connection and retry.', requestID: failure.requestID });
      this.report(failure.causeCode === 'request_timeout' ? 'request_timeout' : failure.causeCode === 'service_unavailable' ? 'service_unavailable' : 'request_failed', operation, failure.requestID, this.system.now() - started);
    } finally {
      if (generation === this.#generation) {
        this.#refreshing = false;
        this.change({ loading: false });
        if (version !== this.#settingsVersion) void this.refresh();
      }
    }
  }

  private connectionFreshness() {
    const { mcp } = this.#view;
    if (mcp.stale || mcp.lastGood === null || this.system.now() - mcp.lastGood < 60_000) return;
    this.change({ mcp: { ...mcp, stale: true, message: 'Connections are out of date. Refresh before making changes.' } });
    this.report('stale_data', mcp.operationID, mcp.requestID, 0, mcp.lastGood);
  }

  async refreshConnections() {
    if (this.#view.phase !== 'authenticated' || this.#view.page !== 'settings' || this.#view.enable?.pending || this.#view.revoke?.pending) return;
    this.connectionFreshness();
    if (this.#view.mcp.loading) return;
    const version = ++this.#mcpVersion;
    const operationID = this.system.id(), start = this.system.now();
    this.change({ mcp: { ...this.#view.mcp, loading: true } });
    try {
      const { value, requestID } = await this.api.mcpConnections(operationID, this.#abort.signal);
      if (version !== this.#mcpVersion) return;
      this.#mcpTimer();
      const enable = this.#view.enable;
      if (enable?.unknown) {
        this.change({ enable: { ...enable, unknown: false, message: value.endpoint
          ? 'The response was lost. Check the configured endpoint below.'
          : 'Activation was not confirmed. Check the address before trying again.' } });
      }
      this.change({ mcp: { data: value, loading: false, stale: false, lastGood: this.system.now(), message: '', operationID, requestID } });
      this.#mcpTimer = this.system.schedule(() => this.connectionFreshness(), 60_000);
    } catch (error) {
      if (version !== this.#mcpVersion) return;
      const failure = error instanceof APIError ? error : new APIError('request_failed');
      if (failure.status === 401) { this.endSession('Your session ended. Sign in again.', failure.requestID, operationID); return; }
      this.change({ mcp: { ...this.#view.mcp, stale: true, loading: false, operationID, requestID: failure.requestID,
        message: 'Could not refresh connections. Check the service and try again.' } });
      this.report(failure.causeCode === 'request_timeout' ? 'request_timeout' : failure.status >= 500 ? 'service_unavailable' : 'request_failed',
        operationID, failure.requestID, this.system.now() - start, this.#view.mcp.lastGood);
    }
  }

  get browserOrigin() { return this.api.browserOrigin(); }

  async enableOAuth(origin: string) {
    this.freshness();
    this.connectionFreshness();
    const { phase, page, settings, stale, enable, revoke, keySave, mcp } = this.#view;
    if (phase !== 'authenticated' || page !== 'settings' || !settings?.ready || stale || mcp.stale ||
      mcp.data?.endpoint !== '' || enable?.pending || revoke?.pending || keySave?.pending ||
      !origin.startsWith('https://') || origin !== this.browserOrigin) return;

    const generation = this.#generation;
    const version = ++this.#mcpVersion;
    this.#settingsVersion++;
    this.#mcpTimer();
    const operationID = this.system.id(), start = this.system.now();
    this.change({ stale: true, mcp: { ...mcp, stale: true, loading: false },
      enable: { pending: true, operationID, requestID: '', message: 'Enabling OAuth…' } });
    let notice: NonNullable<View['enable']>;
    try {
      const { requestID } = await this.api.enableOAuth(origin, operationID, this.#abort.signal);
      notice = { pending: false, operationID, requestID, message: 'The broker confirmed the OAuth configuration.' };
    } catch (error) {
      if (generation !== this.#generation) return;
      const failure = error instanceof APIError ? error : new APIError('request_failed');
      if (failure.status === 401) { this.endSession('Your session ended. Sign in again.', failure.requestID, operationID); return; }
      const message = failure.status === 409 ? 'The configuration changed. Check the current endpoint.' :
        failure.causeCode === 'oauth_origin_save_failed' ? 'Could not save config.yaml. Check the configuration directory permissions and broker logs.' :
        failure.causeCode === 'oauth_origin_save_uncertain' ? 'The change may be active. Verify config.yaml and its storage before relying on it after a restart.' :
        failure.causeCode === 'oauth_origin_unavailable' ? 'OAuth configuration is unavailable. Check the broker logs.' :
        failure.status >= 400 && failure.status < 500 ? 'The broker rejected the address. Check the public HTTPS address and proxy settings.' : '';
      notice = { pending: false, operationID, requestID: failure.requestID, unknown: !message,
        message: message || 'Activation outcome unknown. Refresh connections before trying again.' };
      this.report(failure.causeCode === 'request_timeout' ? 'request_timeout' : failure.status >= 500 ? 'service_unavailable' : 'request_failed',
        operationID, failure.requestID, this.system.now() - start, mcp.lastGood);
    }
    if (generation !== this.#generation) return;
    this.change({ enable: version === this.#mcpVersion ? notice : null });
    await this.refresh();
  }

  async revokeConnection(id: string) {
    this.connectionFreshness();
    const { phase, page, revoke, mcp, settings, stale } = this.#view;
    if (phase !== 'authenticated' || page !== 'settings' || !settings || stale || revoke?.pending || mcp.stale ||
      !mcp.data?.connections.some(row => row.id === id && row.status === 'active')) return;
    // A GET issued before this mutation cannot establish its outcome, even if it arrives last.
    this.#mcpVersion++;
    this.#mcpTimer();
    const generation = this.#generation;
    const operationID = this.system.id(), start = this.system.now();
    this.change({ mcp: { ...mcp, stale: true, loading: false }, revoke: { id, pending: true, operationID, requestID: '', message: 'Revoking connection…' } });
    try {
      const { requestID } = await this.api.revokeConnection(id, operationID, this.#abort.signal);
      if (generation !== this.#generation) return;
      this.change({ revoke: { id, pending: false, operationID, requestID, message: 'Connection revoked.' } });
    } catch (error) {
      if (generation !== this.#generation) return;
      const failure = error instanceof APIError ? error : new APIError('request_failed');
      if (failure.status === 401) { this.endSession('Your session ended. Sign in again.', failure.requestID, operationID); return; }
      const rejected = [400, 403, 404, 409, 429].includes(failure.status);
      this.change({ revoke: { id, pending: false, operationID, requestID: failure.requestID,
        message: rejected ? 'Revocation was rejected. Review the current status.' :
          'Revocation outcome unknown. Check the refreshed status before retrying.' } });
      this.report(failure.causeCode === 'request_timeout' ? 'request_timeout' : 'request_failed',
        operationID, failure.requestID, this.system.now() - start, mcp.lastGood);
    }
    await this.refreshConnections();
  }

  async createClientKey(name: string, key: string) {
    if (this.#view.phase !== 'authenticated' || this.#view.keySave?.pending || this.#view.enable?.pending) return;
    const generation = this.#generation;
    const operationID = this.system.id();
    this.change({ keySave: { pending: true, message: '', requestID: '', operationID } });
    try {
      const result = await this.api.createClientKey(name, key, operationID, this.#abort.signal);
      if (generation !== this.#generation) return;
      const settings = this.#view.settings;
      this.#settingsVersion++;
      this.change({
        settings: settings && { ...settings, client_key_names: [...new Set([...settings.client_key_names, result.value])].sort() },
        keySave: { pending: false, message: 'Client key saved.', requestID: result.requestID, operationID },
      });
      void this.refresh();
    } catch (error) {
      if (generation !== this.#generation) return;
      const failure = error instanceof APIError ? error : new APIError('request_failed');
      if (failure.status === 401) { this.endSession('Your session ended. Sign in again.', failure.requestID, operationID); return; }
      const message = failure.causeCode === 'client_key_conflict' ? 'The name or key is already in use, or the configuration changed. Review the current client keys.' :
        failure.causeCode === 'invalid_client_key' ? 'Enter a valid name and bearer key.' :
        failure.causeCode === 'client_key_save_failed' ? 'The broker could not write config.yaml. Check its configuration directory permissions and broker logs.' :
        'The save could not be confirmed. Check config.yaml before retrying.';
      this.change({ keySave: { pending: false, message, requestID: failure.requestID, operationID } });
    }
  }

  private report(cause: BrowserReport['cause'], operation: string, requestID: string, duration: number, lastGood = this.#view.lastGood) {
    this.reports.add({ event: 'portal.state_stale', component: 'settings', cause, request_id: requestID, operation_id: operation,
      expected_state: 'fresh', observed_state: 'stale', last_good_at: lastGood === null ? null : new Date(lastGood).toISOString(),
      duration_ms: Math.max(0, duration), attempt: this.#attempt || 1 });
  }

  renderFailed() {
    if (this.#view.phase !== 'authenticated') return;
    if (this.#view.page === 'requests') { this.history.renderFailed(); return; }
    this.reports.add({ event: 'portal.render_failed', component: 'shell', cause: 'render_exception', request_id: this.#view.requestID,
      operation_id: this.system.id(), expected_state: 'rendered', observed_state: 'failed', last_good_at: this.#view.lastGood === null ? null : new Date(this.#view.lastGood).toISOString(), duration_ms: 0, attempt: 1 });
  }

  async logout() {
    if (this.#loggingOut || this.#view.phase === 'signing_out') return;
    this.#loggingOut = true;
    const previous = this.#generation;
    if (this.history.hasPendingReads()) await this.history.abandon();
    this.#loggingOut = false;
    if (previous !== this.#generation) return;
    this.cancel();
    const generation = this.#generation;
    const operationID = this.system.id();
    this.#view = initial(this.#view.page);
    this.change({ phase: 'signing_out', message: 'Signing out…', operationID });
    this.system.announceSignOut('started');
    try {
      await this.api.logout(operationID, this.#abort.signal);
      if (generation !== this.#generation) return;
      this.endSession('Signed out.');
      this.system.announceSignOut('confirmed');
    }
    catch (error) {
      if (generation !== this.#generation) return;
      this.change({ phase: 'logout_unconfirmed', message: 'Sign-out could not be confirmed. Retry to end this browser’s session.',
        requestID: error instanceof APIError ? error.requestID : '' });
    }
  }
}
