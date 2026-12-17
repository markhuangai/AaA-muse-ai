# AaA-muse-ai

> [!WARNING]
> This project has only been shown to work with older versions of Muse. Newer Muse.ai versions may apply guardrails that block worker enrollment or unattended runs. On November 28, 2026, Muse declined to run the worker installer during a live check.

AaA-muse-ai is a self-hosted broker for using Muse from model clients. A managed shell hook checks for work over outbound HTTPS every 15 seconds. It wakes a Muse agent for each claim, and a five-minute watchdog reports stalls. Muse proposes answers and tool calls. The calling client runs its tools under its own permissions and returns the results.

- Use the OpenAI Chat Completions and Responses subsets for text and function tools, with JSON or buffered SSE. The model alias is `muse-ai`.
- Create client keys, enroll workers, and inspect requests in the control portal.
- Ask Muse a question or generate WAV and MP4 files from a Streamable HTTP MCP client at the broker's `/mcp` endpoint. Authenticate with a model-client key or opt in to a revocable OAuth connection.

## Quick start

Use Docker Compose on Linux with the Compose file for your paired release. If you already run the broker, check its installed major version, mounts, and owner before switching Compose files. [Paired releases](https://github.com/markhuangai/AaA-muse-ai/releases)

From the directory containing `compose.yaml` and `config.example.yaml`, put your configuration in `config/config.yaml`.

```sh
umask 077
mkdir -p config
cp -n config.example.yaml config/config.yaml
```

Set distinct values for `management.key` and `control-portal.password` in `config/config.yaml`. Compose creates the SQLite and media directories. The broker fixes permissions and serves as the non-root owner of your YAML.

```sh
docker compose up -d
curl -fsS http://127.0.0.1:8080/readyz
```

Serve the portal and API through your HTTPS reverse proxy. Sign in to the portal, open **Workers**, and paste the generated enrollment prompt into Muse as one message. Create a model-client key under **Settings → Client keys**. Point your client at the broker’s HTTPS `/v1` base URL. [Major-1 worker setup](worker/README.md)

Existing hourly watchdogs keep their registered Muse schedule through a launcher update. Check the goal’s native cron readback and its diagnostic timestamps to verify the cadence. Live VM retention at five minutes remains unverified. [Worker updates and diagnostics](worker/README.md#updates)

## MCP connector OAuth

OAuth is off by default. Open **Settings → MCP connections** at your public HTTPS address. Check the detected address before selecting **Enable OAuth**. If it is wrong, reopen the portal at the correct address. The broker saves the origin in the existing YAML and enables discovery immediately. Visiting the page or signing in leaves the setting unchanged. Valid connections from an earlier use of this same issuer may resume.

For a read-only mount, set `mcp-oauth.origin` in the operator YAML to the exact public HTTPS origin without a trailing slash, path, query or fragment. Same-version brokers sharing the file and database adopt the first valid origin on their next relevant request, including discovery. Coordinate external edits with portal saves. To change or remove an existing origin, edit the file and restart all brokers together. Disabling OAuth does not revoke grants. If the save outcome is uncertain, refresh connections and verify the file and storage before restarting.

The displayed endpoint confirms broker configuration only. Use a trusted HTTPS reverse proxy that preserves the public Host and forwards `/mcp`, `/oauth/`, `/.well-known/oauth-protected-resource`, `/.well-known/oauth-protected-resource/mcp` and `/.well-known/oauth-authorization-server`. The three discovery URLs should return HTTP 200 with JSON without signing in. Do not capture OAuth query strings, request bodies, cookies, or redirect locations in proxy logs. Before upgrading existing installations, drain all broker processes that share the SQLite database, back up the database and configuration, and start the upgraded processes together. An upgrade or rollback is an operator action.

1. In a compatible ChatGPT or Gemini custom connector, enter the broker's HTTPS `/mcp` URL.
2. On the broker's consent page, verify the broker origin and connector destination. Enter a valid model-client key, review the five MCP tools and approve. Do not enter a management, portal, or worker credential. The original key is not sent to the connector.
3. Open **Settings → MCP connections** to see the connection, its last accepted use and idle expiry, or to revoke it. Reconnect through the broker consent page after expiry or revocation.

The connection expires after 720 hours without an accepted MCP tool call. Committed requests, accepted identical replays, and valid authorized media status polling count as use. Discovery, token refresh, rejected calls, tool listing, and direct key use do not. Refresh rotation does not extend the deadline. If a refresh response is lost and a spent refresh token is reused, the broker revokes the connection; reconnect rather than trying that token again.

Revocation prevents future use of that connection. It does not cancel admitted work, invalidate another connection or the original key, or change an existing artifact link’s original ten-minute expiry. Revoking never starts a new download window. Connectors using the same underlying model-client key share that key's access to jobs and receipts; use distinct keys when you want to separate them. Direct model-client keys remain supported, and OAuth credentials are scoped to MCP, not the portal or direct APIs.

OAuth requires a client-key name that contains no configured credential. A legacy key with a credential-bearing name still works for direct access, but cannot be linked through OAuth. Create a separate key with a non-sensitive name to connect. An existing OAuth binding is revoked if a later configuration makes its name unsafe. This does not rewrite legacy direct-key records or backups.

For diagnosis, correlate the safe request or operation ID and grant ID with `oauth.exchange`, `oauth.activity`, `oauth.grant_changed` and rejection events in the broker's protected diagnostics. A refresh event alone is not evidence of use. If a grant was revoked, expired, or its source key changed, reconnect with an active key. Use one shared client-key configuration for sibling brokers. If a key change cannot be committed to an unavailable database, the broker that observed it rejects OAuth work until it can reconcile the changes, but continues to load valid changes for direct-key authentication. Other brokers and restarts share only committed invalidations: repair storage, keep the new valid configuration in place, and confirm revocation before restoring an earlier key or restarting. Never paste OAuth codes, tokens or client keys into a diagnostic report.

If the broker reports a saturated reconciliation backlog after repeated configuration changes during a storage outage, OAuth stays closed on that process. Fix storage and confirm that affected grants and pending codes are invalidated before restarting or restoring an earlier credential. The broker does not silently discard observations or revoke unrelated grants to make room.

Controlled connector fixtures are not live vendor qualification. Availability, setup screens, account eligibility, and refresh behavior depend on ChatGPT or Gemini. Successful OAuth setup does not qualify the Muse worker or guarantee that a vendor exposes all five tools on a given account.

## Qualification

The formal live qualification verdict remains inconclusive. The qualification record binds observations to the tested artifacts and distinguishes live trials from controlled software validation. [Live qualification record](https://github.com/markhuangai/AaA-muse-ai/issues/18#issuecomment-6947082016)

## Remote development

In **Actions → Remote development**, `Z-M-Huang` can dispatch a run from `main`. Select `codex` (the default) or `claude` in **runner**. The workflow passes the selected provider's credentials, `REMOTE_DEV_PAT`, and the optional `MCP_CONFIG_JSON` Actions secret to the runner. Use raw JSON with an `mcpServers` object for the shared MCP configuration. [Workflow](.github/workflows/remote-dev.yml) · [Upstream setup](https://github.com/markhuangai/agent-remote-dev/blob/4834e85a8b4416500fdde73bf09306c70942d4fd/docs/setup.md)

```sh
gh workflow run remote-dev.yml --repo markhuangai/AaA-muse-ai --ref main -f runner=claude -F plan=@plan.md
gh run download RUN_ID --repo markhuangai/AaA-muse-ai --pattern 'remote-dev-result-*'
gh workflow run remote-dev.yml --repo markhuangai/AaA-muse-ai --ref main -f runner=claude -f resume-run-id=RUN_ID -F plan=@context.md
```

Use public-safe prompts and fixtures because this repository stores conversation and result artifacts. Inspect the result artifact for the task outcome. Resume with the original runner and compatible version to restore the recorded published source revision. Include `$sdlc-plan-implementation` in the prompt when the task calls for an audited PR. Each execution can run for five hours, with up to three automatic continuations after timeouts. Cancel a run with `gh run cancel RUN_ID --repo markhuangai/AaA-muse-ai`. Check `gh run list --repo markhuangai/AaA-muse-ai --workflow remote-dev.yml` and cancel any already-queued continuation by its own run ID. [Project settings](.remote-dev.yml)

[Contributor instructions](AGENTS.md) · [Apache-2.0 license](LICENSE)
