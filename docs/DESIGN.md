# usagent design

## Goal

`usagent` is a standalone Go microservice that fetches provider usage on a schedule and exposes normalized schema-version-2 usage JSON for Noctalia or any other client.

## Architecture

```text
Claude Code OAuth usage API ──refresh loop───────────────┐
ChatGPT WHAM usage API ─────refresh loop──────────────────┤
OpenAI Admin Costs API ────refresh loop──────────────────┤
z.ai quota API ────────────refresh loop──────────────────┤
Custom HTTP JSON APIs ─────refresh loop──────────────────┤
                                                          ▼
                                         in-memory snapshot cache
                                                          │
                                         atomic JSON state snapshot
                                                          ▼
                            GET /v1/usage, /v1/providers, /healthz
                                                          ▼
                                                Noctalia usage widget
```

Package layout:

- `cmd/usagent` wires config, state load, refresh loop, and HTTP serving.
- `internal/config` parses YAML, flags, env overrides, validation, `~`, and `%STATE%` expansion.
- `internal/model` owns the schema v2 response structs.
- `internal/cache` owns current provider snapshots, stale/error metadata, and atomic disk persistence.
- `internal/analysis` derives cached-only helper views such as usage analysis and expiring-usage opportunities from `model.Usage` snapshots.
- `internal/providers` defines the provider interface.
- `internal/providers/claude` implements Claude Code OAuth fetching and normalization.
- `internal/providers/chatgpt` implements ChatGPT Pro/Codex WHAM usage fetching and normalization.
- `internal/providers/openai` implements optional OpenAI Platform Admin Costs API fetching and budget normalization.
- `internal/providers/zai` implements z.ai quota fetching and normalization.
- `internal/providers/custom` implements deterministic HTTP JSON mapping for user-defined providers.
- `internal/providers/noop` keeps disabled provider metadata stable when requested by `usageView.providers`.
- `internal/httpapi` exposes the stable HTTP contract.
- `internal/resetevents` atomically persists successful comparison baselines and observed quota-replenishment events.
- `internal/desktop` filters desktop notifications, skips ignored events, and marks matching alerts read only on an explicit Mark read action.
- `internal/atomicfile` writes private JSON state through fsynced temporary files and atomic rename.

## Server and client roles

Server listening and client consumption are deliberately separate:

- `server.host` and `server.port` configure where `usagent serve` listens. Server-derived client destinations remain HTTP and map wildcard listen addresses to loopback.
- `client.url` is an optional absolute HTTP(S) origin used by CLI and MCP clients. It does not change the listen address.
- `client.mode` affects client commands only. It never disables `serve`, so a central host may serve and require its own local daemon with one config.

The modes are:

- `prefer-daemon` (default): read from the selected daemon first, then preserve compatible alternate-user-config and local refresh fallback behavior.
- `require-daemon`: fail closed on daemon or response failure and never try an alternate daemon or local provider/state/history paths.
- `local-only`: skip daemon access and use the local refresh/read path.

Destination precedence is explicit `--daemon-url`, explicit legacy `--host`/`--port`, `client.url`, then an HTTP origin derived from `server`. The resolver receives raw flag presence separately from normalized config so it can distinguish a real legacy override. Supplying either legacy flag selects legacy derivation wholesale; an omitted host or port comes from `server`, never from `client.url`. `--daemon-url` conflicts with legacy host/port, `--offline`, and `local-only`. It requires a loadable config because client mode remains configuration policy. An explicit daemon URL under `prefer-daemon` suppresses alternate-daemon lookup but still permits local fallback after failure.

A one-poller/many-reader topology puts provider credentials and refresh scheduling on one private central daemon. Local and remote CLI/MCP processes use `require-daemon`, so they read the daemon cache without creating duplicate provider traffic. A pure client should additionally disable every provider as defense in depth against accidentally starting `serve`. Intended config-file presence is part of the deployment's fail-closed contract: without `--config`, `USAGENT_CONFIG`, or an existing XDG user config, the current fallback is the CWD-relative `config.example.yaml`.

The security boundary for this design is a Tailnet or equivalent private network. Read authentication remains `none`-only. Plain HTTP must remain private; HTTPS can be terminated externally on a private proxy; the service must not be exposed to the internet. Enabling `providers.chatgpt.allowResetConsume` or `providers.claudeOAuth.allowResetConsume` exposes a mutating endpoint and is not suitable for a broadly reachable listener without a later security design.

This topology observes account-scoped usage; it does not reserve quota or prevent concurrent model calls. Host-specific Nix composition, firewall configuration, activation, and deployment are outside this design increment.

## Provider sources

### Claude Code / Fable

Claude subscription usage is polled directly from the Claude Code OAuth usage endpoint:

```text
GET https://api.anthropic.com/api/oauth/usage
Authorization: Bearer <runtime credentials claudeAiOauth.accessToken>
anthropic-beta: oauth-2025-04-20
anthropic-version: 2023-06-01
User-Agent: claude-code/2.0
```

The response is normalized as follows:

- `limits[]` entry with `kind: "session"` → current 5h/session bucket.
- `limits[]` entry with `kind: "weekly_all"` → current week, all models.
- `limits[]` entry with `kind: "weekly_scoped"` and model display/id containing `Fable` → current week, Fable.
- `extra_usage` with `is_enabled: true` and `monthly_limit` → Extra Credits monthly balance. The endpoint reports `monthly_limit` and `used_credits` in cents, so usagent converts them to the reported currency unit and computes `remaining = (monthly_limit - used_credits) / 100`.
- `cedar_ember.grants[].resets_left` → banked reset-credit count (`claude-code-rate-limit-reset-credits`). Missing `cedar_ember` blocks are not fabricated.

`usagent` requests `?cedar_ember=1` on the usage URL so Claude Code 2.1.278+ returns the banked-reset block. `GET /v1/claude-code/reset-credits` reuses that payload for grant IDs, status, and expiry. `POST /v1/claude-code/reset-credits/consume` calls `POST /api/organizations/{organizationUuid}/reset_rate_limits` with `program: "cedar_ember"`, `grant_id`, and `request_id`. Consume is disabled by default, requires `providers.claudeOAuth.allowResetConsume=true`, and requires both `x-usagent-action: consume-claude-code-reset-credit` and body `confirm: "consume-claude-code-reset-credit"`. Organization UUID is read from `~/.claude.json` `oauthAccount.organizationUuid`, with `GET /api/oauth/profile` as fallback. See [`CLAUDE_RESET_CREDITS.md`](CLAUDE_RESET_CREDITS.md).

Missing buckets are not fabricated. Disabled or uncapped `extra_usage` blocks are skipped because they do not expose a finite remaining balance. The OAuth access token is read from the configured credentials file for each refresh and is never exposed in responses. If usage returns `401`, `usagent` acquires Claude Code's refresh locks, rereads the credential, exchanges its refresh token when still needed, atomically persists rotated tokens, and retries usage once. Symlinked credentials are updated through their target; the target file and directory must be writable.

If Claude returns an error or rate limit after a previous success, the last cached quota items remain visible with stale/error metadata. `Retry-After` controls the next retry time when present.

### ChatGPT Pro / Codex

ChatGPT subscription usage is polled from the private ChatGPT/Codex WHAM endpoint when `providers.chatgpt.enabled=true`:

```text
GET https://chatgpt.com/backend-api/wham/usage
Authorization: Bearer <Codex/ChatGPT OAuth access token>
ChatGPT-Account-Id: <account id when available>
```

By default usagent reads `tokens.access_token` and `tokens.account_id` from `~/.codex/auth.json`, written by the Codex CLI ChatGPT login. The configured `authPath` may instead point to Pi's `~/.pi/agent/auth.json`; usagent reads `openai-codex.access` and `openai-codex.accountId` from that format. `CHATGPT_ACCESS_TOKEN` and `CHATGPT_ACCOUNT_ID` can override either file. The provider reads the file on every request so externally refreshed access tokens are picked up without restarting usagent, but it does not refresh OAuth grants itself. It does not expose tokens in responses. The provider normalizes `rate_limit.primary_window` as the session/5h row, `rate_limit.secondary_window` as the weekly row, any `additional_rate_limits[]` windows as model-specific rows, and `rate_limit_reset_credits.available_count` as a reset-credit count.

Reset banking uses the same credentials. `GET /v1/chatgpt/reset-credits` fetches `GET /backend-api/wham/rate-limit-reset-credits` and returns banked credit IDs/status/grant/expiry metadata. `POST /v1/chatgpt/reset-credits/consume` calls `POST /backend-api/wham/rate-limit-reset-credits/consume` with a `credit_id` and generated/requested `redeem_request_id`. The consume endpoint is disabled by default, requires `providers.chatgpt.allowResetConsume=true`, and requires both `x-usagent-action: consume-chatgpt-reset-credit` and body `confirm: "consume-chatgpt-reset-credit"`. See [`CHATGPT_RESET_CREDITS.md`](CHATGPT_RESET_CREDITS.md) for source references, request/response examples, and service-to-service guidance.

### OpenAI API costs

OpenAI Platform API spend is polled from the Admin Costs API when `providers.openai.enabled=true`. This is not ChatGPT Plus/Pro subscription quota:

```text
GET https://api.openai.com/v1/organization/costs?start_time=<unix>&end_time=<unix>&bucket_width=1d
Authorization: Bearer <runtime OPENAI_ADMIN_KEY>
```

Each configured budget produces one quota item. The provider requests the widest configured range once, follows `next_page` pagination with the `page` cursor and explicit `limit`, sums `amount.value` buckets matching the budget currency/window, and reports `used`, `remaining`, and `percentUsed` against the configured budget limit. Non-2xx responses honor `Retry-After` and are handled by stale-if-error cache behavior.

### z.ai

z.ai is polled when `providers.zAi.enabled=true`:

```text
GET https://api.z.ai/api/monitor/usage/quota/limit
Authorization: Bearer <runtime ZAI_API_KEY or GLM_API_KEY>
```

`data.limits[]` entries are normalized into quota items for token, session, rate, and count limits. `nextResetTime` is propagated to `window.resetAt`/`reset`. `percentage` is used directly when present; otherwise percent is computed from used and remaining values. `TIME_LIMIT`/web-search limits are excluded by default and may be changed in config. Unknown limit types are ignored only if excluded; otherwise they are exposed with stable IDs and custom windows.

### Custom HTTP JSON providers

`providers.custom[]` lets users map arbitrary JSON endpoints into quota items. Each endpoint can add static headers and runtime env-var auth (`none`, `bearer`, or raw `header`). `itemsPath` selects an array; omitting it maps the whole response as one item. Mapping string values are JSON dot paths by default, while `literal:<value>` forces a constant. Reset times support `unixMs`, `unixSeconds`, and `rfc3339`. Secrets are never read from generated config values; token values come from env vars.

## Cache and refresh behavior

HTTP callers never synchronously call provider APIs. The refresh loop checks provider `nextRefreshAt`, starts at most one in-flight refresh per provider, applies `refreshMs`/`staleMs`, and saves successful snapshots atomically to `server.statePath`. On startup the snapshot is loaded before serving.

## Reset notifications

`serve` enables reset-event recording before starting provider refreshes. Local
CLI refreshes never write this log. Only successful fetches are compared, per
provider and stable item/window/unit/limit. Visible fresh finite quota increasing
by at least 10 percentage points produces an observed-replenishment event;
changing the reset timestamp is neither sufficient nor required. Banked credit
counts are excluded. First or newly reappearing items establish a baseline.

`reset-events.json` holds a random stream ID, sequential event IDs, comparison
baselines, and all events. New events include the window kind for desktop filtering;
older events retain their display window label. Baselines and events commit together under one mutex;
failed writes do not advance either in memory. Corrupt logs fail startup rather
than silently resetting the stream. No retention cutoff discards unseen events.
The one-central-daemon deployment remains the supported writer topology.

`GET /v1/reset-events?stream=...&after=...` is cached-only and returns up to 100
ordered events. A mismatched stream starts from the beginning, allowing clients
to recover after deliberate daemon state replacement. There is no server-side
acknowledgement mutation or shared cross-desktop read state.

`usagent notify` runs in the graphical user session, reads only the selected
daemon (never provider APIs or fallback daemons), and applies its local YAML
`notifications` policy: `weekly` and `monthly` default to true;
`sessionBelowPercent` defaults to 20, selecting 5-hour/session replenishments whose
pre-reset remaining quota was strictly below that percentage. The threshold must
be finite and between 0 and 100; 0 disables session alerts. Other windows are silent.
The Home Manager module exposes these settings through
`services.usagent.config.notifications`. Restart the notifier to apply changes;
previously skipped events are not replayed when preferences change. Older events without a window
kind use known window labels (including Claude's Fable and monthly extra quota).
The daemon log remains unfiltered.

Matching events in each page are grouped into one non-expiring freedesktop
notification. Pages containing only ignored events advance the local per-daemon
cursor automatically; full ignored pages are drained immediately. Matching alerts
advance the cursor only when the user invokes Mark read. Action IDs identify the
last matching event in the exact displayed batch,
so a late click on an older notification cannot mark newer events read. Failed
delivery, expiry, DND/overflow removal, desktop shutdown, and shell restarts do
not acknowledge events. A local file lock prevents duplicate watchers sharing a
cursor. Notification-server actions are required; sticky display also requires
that the shell honor the requested zero expiry. Noctalia's
`notifications.respectExpireTimeout` must be true.

## JSON contract

`GET /v1/usage` returns schema version 2:

```json
{
  "schemaVersion": 2,
  "service": "usagent",
  "generatedAt": 1783287000000,
  "startedAt": 1783286900000,
  "stale": false,
  "providers": [
    {
      "id": "claude-code",
      "label": "Claude",
      "state": "fresh",
      "source": "pull",
      "lastUpdatedAt": 1783286900000
    }
  ],
  "quotaItems": [
    {
      "id": "claude-code-oauth-session",
      "provider": "claude-code",
      "label": "Claude 5h",
      "window": { "id": "session", "label": "S", "kind": "rolling" },
      "unit": "percent",
      "limit": 100,
      "used": 10,
      "remaining": 90,
      "percentUsed": 10,
      "state": "fresh",
      "severity": "ok",
      "visible": true
    }
  ]
}
```

`GET /v1/providers` returns `{ "providers": [...] }` using the same provider objects.

The `cliproxy` provider object also carries `modelRoutes` when CLIProxyAPI has model routes: `[{ "model": "gpt-6.3-astra", "fastMode": true }]`. `fastMode` is the default in effect (a runtime override from the panel wins over the configuration), not what a given client uses. The field is absent when there are no routes or they can't be read.

`GET /v1/usage/analysis` is a cached-only helper endpoint over `api.App.Usage(time.Now())`. It never calls provider APIs; it derives per-item percent remaining, reset and time remaining, inferred fixed/rolling window duration and start when possible, elapsed/time-remaining ratios, average pace, pressure to exhaust remaining quota by reset, projected exhaustion, confidence, and caveats.

## Storage

V1 uses:

- in-memory current state
- atomic JSON snapshot on disk for restart hydration
- durable JSON reset-event log for offline desktop catch-up
- per-desktop acknowledgement cursor, separate from provider state

No database in V1. Add SQLite/history later only if 24h trends are useful.

## Docker and Nix

The Dockerfile builds the Go binary in a multi-stage image and runs it without Node.

The flake exposes `packages.default`, `packages.usagent`, `packages.oci`, `apps.default`, `nixosModules.usagent`, and `homeManagerModules.usagent`.

Nix-generated config lives in the store and must not contain plaintext secrets. Use runtime credential paths, systemd credentials, agenix, sops-nix, or an environment file outside the store.
