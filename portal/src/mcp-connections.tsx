import { useLayoutEffect, useRef, useState } from 'react';
import type { PortalController, View } from './controller';
import { timestamp } from './workers';

const labels = { active: 'Active', revoked: 'Revoked', expired: 'Expired' };

function Notice({ notice }: { notice: { message: string; operationID: string; requestID: string; id?: string } }) {
  return <div className="notice" role="status">
    <p>{notice.message}</p>
    {notice.id && <p className="trace">Connection <code>{notice.id}</code></p>}
    {notice.requestID && <p className="trace">Request <code>{notice.requestID}</code></p>}
    <p className="trace">Operation <code>{notice.operationID}</code></p>
  </div>;
}

export function MCPConnections({ controller, view }: { controller: PortalController; view: View }) {
  const { mcp, revoke, enable } = view;
  const origin = controller.browserOrigin;
  const [selected, select] = useState('');
  const dialog = useRef<HTMLDialogElement>(null);
  const heading = useRef<HTMLHeadingElement>(null);
  const rows = mcp.data?.connections ?? [];
  const blocked = !view.settings || view.stale || mcp.stale || !!revoke?.pending || !!enable?.pending;
  const target = blocked ? undefined : rows.find(row => row.id === selected && row.status === 'active');
  useLayoutEffect(() => {
    if (target && !dialog.current?.open) dialog.current?.showModal();
    if (!target && selected) {
      dialog.current?.close();
      select('');
      heading.current?.focus();
    }
  }, [target, selected]);

  function close() { dialog.current?.close(); select(''); }

  return <section className="settings-section" aria-labelledby="mcp-title">
    <div className="section-intro">
      <h2 id="mcp-title" ref={heading} tabIndex={-1}>MCP connections</h2>
      <p>Paste the endpoint into a supported connector. Enter a client key only on the broker’s consent page.</p>
      <p className="scope-note">Access expires after 30 days without accepted tool use. Job status checks count. Token refreshes don’t.</p>
    </div>
    <div className="data-panel mcp-panel">
      <div className="mcp-actions">
        <span className="muted" role="status">{mcp.loading ? mcp.data ? 'Refreshing connections…' : 'Loading connections…' :
          mcp.stale && mcp.data ? 'Outdated connection list' : mcp.lastGood !== null ? 'Updated ' + timestamp(new Date(mcp.lastGood).toISOString()) : ''}</span>
        <button onClick={() => void controller.refreshConnections()} disabled={mcp.loading || revoke?.pending || enable?.pending}>Refresh connections</button>
      </div>
      {mcp.message && <Notice notice={mcp} />}
      {enable && <Notice notice={enable} />}
      {revoke && <Notice notice={revoke} />}
      {mcp.data && (!mcp.data.endpoint ?
        <div className="oauth-setup">
          <p>OAuth linking is off.</p>
          {origin.startsWith('https://') ? <>
            <dl className="identity-list"><div><dt>Detected address</dt><dd><code>{origin}</code></dd></div></dl>
            <p id="oauth-warning" className="field-note">Confirm this is the public address for your connector. Otherwise, reopen Settings at the correct address. Previously linked clients with valid grants may regain access.</p>
            <button type="button" className="primary" aria-describedby="oauth-warning"
              disabled={blocked || !view.settings?.ready || view.keySave?.pending}
              onClick={() => void controller.enableOAuth(origin)}>Enable OAuth</button>
          </> : <p className="field-note">Open Settings at your public HTTPS address to enable OAuth.</p>}
          <p className="field-note">For read-only mounts, set <code>mcp-oauth.origin</code> in config.yaml to the public HTTPS address without a path.</p>
        </div> :
        <>
          <dl className="identity-list"><div><dt>Endpoint</dt><dd><code>{mcp.data.endpoint}</code></dd></div></dl>
          {mcp.data.endpoint !== origin + '/mcp' && <p className="field-note">This portal address differs from the configured address. Use the endpoint above for your connector.</p>}
          {!rows.length && <p className="field-note">No connections yet.</p>}
          {rows.length > 0 && <ul className="mcp-list" aria-label="Linked connectors">{rows.map(row =>
            <li key={row.id}>
              <div className="mcp-actions">
                <span className={row.status === 'active' && !mcp.stale ? 'status healthy' : 'status'}>{labels[row.status]}</span>
                {row.status === 'active' && <button className="danger-action" aria-haspopup="dialog" disabled={blocked}
                  aria-label={'Revoke connection ' + row.id} onClick={() => select(row.id)}>Revoke</button>}
              </div>
              <dl className="identity-list">
                <div><dt>Destination</dt><dd><bdi>{row.destination}</bdi></dd></div>
                <div><dt>Source key</dt><dd><bdi>{row.owner}</bdi></dd></div>
                <div><dt>Connection ID</dt><dd><code>{row.id}</code></dd></div>
                <div><dt>Linked</dt><dd>{timestamp(row.linked_at)}</dd></div>
                <div><dt>Last used</dt><dd>{row.last_used_at ? timestamp(row.last_used_at) : 'Never'}</dd></div>
                <div><dt>Idle expiry</dt><dd>{timestamp(row.idle_expires_at)}</dd></div>
              </dl>
            </li>)}</ul>}
        </>)}
      <dialog ref={dialog} aria-labelledby="mcp-revoke-title" aria-describedby="mcp-revoke-details" onCancel={close}>
        <h2 id="mcp-revoke-title">Revoke this connection?</h2>
        {target && <>
          <p><bdi>{target.destination}</bdi><br />Source key: <bdi>{target.owner}</bdi><br /><code>{target.id}</code></p>
          <p id="mcp-revoke-details">This blocks new calls and refreshes for this connection only. The client key, other connections, accepted jobs and existing download links are unaffected.</p>
          <form onSubmit={event => {
            event.preventDefault();
            close();
            heading.current?.focus();
            void controller.revokeConnection(target.id);
          }}>
            <button type="button" onClick={close}>Cancel</button>
            <button className="danger-action" type="submit">Confirm revocation</button>
          </form>
        </>}
      </dialog>
    </div>
  </section>;
}
