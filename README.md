# usagent

Standalone Go usage/quota microservice for agent providers.

`usagent` refreshes provider usage for Claude Code/Fable, ChatGPT Pro/Codex, optional OpenAI API costs and Anthropic API credit estimates, and z.ai through a cache coordinator, normalizes the current snapshot to schema version 2, and exposes it over HTTP for Noctalia or any other client.

## Commands

```sh
devenv shell
check                 # go test ./...
start                 # go run ./cmd/usagent serve --config config.example.yaml
usage                 # go run ./cmd/usagent usage --config config.example.yaml
expiring              # go run ./cmd/usagent expiring-usage --config config.example.yaml --within 24h
mcp                   # go run ./cmd/usagent mcp --config config.example.yaml
```

Without devenv:

```sh
go test ./...
go run ./cmd/usagent serve --config config.example.yaml --host 127.0.0.1 --port 8787
go run ./cmd/usagent usage --config config.example.yaml
go run ./cmd/usagent expiring-usage --config config.example.yaml --within 24h
go run ./cmd/usagent mcp --config config.example.yaml
```

## CLI usage summary

`usagent` or `usagent usage` prints remaining quota for all providers in the configured usage view. With the default `client.mode: prefer-daemon`, it first calls the selected daemon's `/v1/usage` endpoint; if the daemon is unavailable, it may load the same config/state and refresh due providers locally. Use `usagent serve` to run the daemon. See [Central daemon operation](#central-daemon-operation) for fail-closed and local-only policies.

```sh
usagent
usagent usage --config ~/.config/usagent/config.yaml
usagent usage --json
usagent usage --offline  # skip daemon lookup and refresh/read locally
```

The table keeps provider errors short and shows each distinct error once per provider. Authentication failures show `authentication required; sign in again`; cached quotas retain their stale age. Use `usagent usage --json` for full error details.

`usagent expiring-usage` (alias `usagent expiring`) prints likely "use it or lose it" opportunities from `/v1/expiring-usage`. Daemon-backed requests are cached-only. Under the default `prefer-daemon` policy, an unavailable daemon may fall back to the same local refresh/read path as `usage --offline`; configured client policy governs this behavior. `require-daemon` fails closed, while `local-only` bypasses daemon access.

```sh
usagent expiring --within 24h --minimum-remaining-percent 10
usagent expiring-usage --providers chatgpt,claude-code --tiers high,extra-high --tags chat,codex
usagent expiring-usage --include-low-confidence --json
```

`usagent mcp` starts a stdio MCP server for coding agents. It exposes tools for current usage (`usage`) and likely expiring quota/tokens to burn (`tokens_to_burn`). Under the default `prefer-daemon` policy, tool calls prefer the running daemon and may fall back to the same local refresh/read path as the CLI when it is unavailable; configured client policy governs fallback. `require-daemon` fails closed, while `local-only` bypasses daemon access.

```sh
usagent mcp --config ~/.config/usagent/config.yaml
```

Example MCP client entry:

```json
{"mcpServers":{"usagent":{"command":"usagent","args":["mcp","--config","~/.config/usagent/config.yaml"]}}}
```

## Central daemon operation

A supported one-poller/many-reader deployment runs one daemon on a private host and makes every CLI and MCP reader require it. For example, Lattice can listen on its Tailnet interface while its own clients use the local listener:

```yaml
# Lattice: replace the illustrative address with its actual Tailnet IP.
server:
  host: "100.64.0.10"
  port: 8788
client:
  url: "http://100.64.0.10:8788"
  mode: "require-daemon"
```

`client.mode` controls client commands only; it does not disable `usagent serve`. Thus Lattice can run `usagent serve` and use `usagent usage` or `usagent mcp` against that same daemon with one configuration. Other private hosts, such as Overton, can require Lattice through Tailnet/MagicDNS:

```yaml
# Overton-style private reader
client:
  url: "http://lattice:8788"
  mode: "require-daemon"
providers:
  claudeOAuth: { enabled: false }
  chatgpt: { enabled: false }
  openai: { enabled: false }
  zAi: { enabled: false }
  custom: []
```

Disabling every provider on a pure client is defense in depth against accidentally running `serve`; `require-daemon` already prevents client commands from polling locally. Host-specific Nix composition, firewall rules, activation, and live deployment are deliberately deferred to a separate deployment change.

### Client modes and destination selection

- `prefer-daemon` (the default) tries the selected daemon first and retains the legacy alternate-user-config and local refresh fallback behavior.
- `require-daemon` fails closed: daemon connection, endpoint, or response errors never fall back to another daemon, local state/history, credentials, refresh locks, or provider APIs.
- `local-only` skips daemon lookup and uses the local refresh/read path.

Client destinations are selected in this order: explicit `--daemon-url`, explicitly supplied legacy `--host`/`--port`, `client.url`, then an HTTP origin derived from `server.host`/`server.port`. The legacy host and port flags remain compatible; supplying either selects legacy derivation wholesale, with any missing half taken from `server`. `--daemon-url` is an HTTP(S) origin override and conflicts with `--host`, `--port`, `--offline`, and `local-only`. It still requires a loadable config because that config supplies the invocation policy. In `prefer-daemon`, an explicit `--daemon-url` suppresses the alternate user-config daemon attempt, but a failure may still fall back locally. `--offline` is rejected by `require-daemon`; otherwise it selects intentional local operation where policy permits.

Treat the intended config file's presence as part of a fail-closed deployment contract and pass `--config` (or set `USAGENT_CONFIG`) explicitly. If neither is supplied and no XDG user config exists, the current fallback is the CWD-relative path `config.example.yaml`; a different working directory may therefore fail to load or load an unintended example file rather than the deployment configuration. MCP process startup intentionally tolerates a config-load failure for backward compatibility, so startup alone does not prove that the intended config loaded. Every MCP tool call reloads the config and returns a tool error if loading fails.

### Private-network security and credentials

This increment relies on a Tailnet or equivalent private network as its security boundary. `server.readAuth.mode` remains `none`-only: plain HTTP must remain private, HTTPS may be terminated by an external private proxy, and `usagent` must not be exposed to the public internet. No bearer authentication or built-in TLS listener is provided.

Keep `providers.chatgpt.allowResetConsume` and `providers.claudeOAuth.allowResetConsume` false on a broadly reachable central listener. Enabling either exposes a mutating endpoint that spends real reset credits and needs a later security design even though request confirmation is required.

The daemon rereads configured access-token files or environment sources when providers refresh, so externally refreshed access tokens can be picked up. For Claude Code credentials, a usage `401` triggers one refresh-token exchange, an atomic credential-file update, and one retry; the file and its directory must be writable. Other OAuth grants remain owned by Codex, Pi, or their configured credential source.

Upgrade the central daemon before require-daemon clients. During version skew, a client that requests an endpoint the older daemon lacks fails closed under `require-daemon`; it does not compensate by polling providers locally.

Finally, `usagent` observes account-scoped usage. It does not reserve quota, coordinate callers, or prevent simultaneous model requests from consuming the same account limits.

## Desktop reset notifications

Run `usagent notify` in your graphical session to get a notification when remaining
quota jumps up by **10 percentage points or more** between successful provider
refreshes. This observes replenishment (including manual resets), not merely a
scheduled reset time passing. First readings, small corrections, stale/error
items, changed limits/units, and banked reset-credit counts do not trigger alerts.

By default, desktop alerts show **weekly and monthly** replenishments at any remaining level.
**5-hour/session** replenishments alert only when the last observed remaining quota
was **below 20% before replenishment** (exactly 20% is silent). Other windows are
silent. For example, Claude 5h `64% → 100%` is skipped; `19% → 100%` alerts.
The daemon still records all replenishments; this filter applies only to desktop
notifications, including previously recorded events. Configure the local notifier's
YAML `notifications.weekly`, `notifications.monthly`, and
`notifications.sessionBelowPercent` settings (defaults: `true`, `true`, `20`). The
threshold accepts 0–100; `0` disables session alerts. Restart the notification
service after changing preferences. Events already skipped by this desktop are
not replayed when preferences change.

```sh
usagent notify --config ~/.config/usagent/config.yaml
# Or select a remote daemon:
usagent notify --config ~/.config/usagent/config.yaml --daemon-url http://lattice:8788
```

The daemon records events in `reset-events.json` next to its snapshot. Events and
comparison baselines survive daemon restarts. The desktop fetches the cached feed
every minute, without calling providers or falling back to another daemon/local
refresh. `client.mode: local-only` is rejected. Detection still follows normal
provider polling (at least 5 minutes for ChatGPT and 15 minutes for Claude).

**Click Mark read to clear alerts.** Delivery, popup expiry, and closing with the
window's close button are not acknowledgements: shells can also close popups
without user input. Unread popups return on the next desktop poll or login.
Missed events are grouped into one notification (up to 100 per batch); Mark read
acknowledges that batch. Further batches appear next. Acknowledgements are saved
locally under XDG state, separately for each daemon. Each desktop tracks its own
read state. Filtered-out events are skipped automatically without marking any
wanted alerts read, so silent batches cannot block later alerts. Only one watcher
may use a given acknowledgement file at a time.

Notifications request no expiry and remain eligible for desktop history. The
notification server must support actions. **In Noctalia, enable
`notifications.respectExpireTimeout = true`** so it honors the no-expiry request.
Shell popup limits/DND may still hide a popup; they never clear usagent's unread
state. Noctalia settings managed by Home Manager must be changed in their Nix
source, not by overwriting the generated settings file.

For startup at graphical login, the Home Manager module supports a separate
notification service, including on pure clients without a local daemon:

```nix
services.usagent = {
  notifications.enable = true;
  config = {
    notifications = {
      weekly = true;
      monthly = true;
      sessionBelowPercent = 20; # 0 disables 5-hour/session alerts
    };
    client = {
      url = "http://lattice:8788";
      mode = "require-daemon";
    };
  };
};
# If using Noctalia's Home Manager module:
programs.noctalia-shell.settings.notifications.respectExpireTimeout = true;
```

Upgrade/restart the daemon before enabling desktop notifications. The daemon must
remain running somewhere to observe resets while your desktop is offline. Events
are retained without automatic expiry, so missed alerts are not silently dropped;
the log can grow over time. Back up `reset-events.json` with the daemon snapshot.
A corrupt event log fails daemon startup rather than discarding alerts. Removing
it intentionally starts a new event stream, not a continuation of old IDs.

## Endpoints

- `GET /healthz`
- `GET /readyz`
- `GET /v1/usage`
- `GET /v1/usage/analysis`
- `GET /v1/expiring-usage`
- `GET /v1/recommendations/provider`
- `GET /v1/resets`
- `GET /v1/reset-events?stream=<streamId>&after=<eventId>` (observed replenishments; cached-only, 100 per page)
- `GET /v1/availability`
- `GET /v1/providers`
- `GET /v1/chatgpt/reset-credits`
- `POST /v1/chatgpt/reset-credits/consume`
- `GET /v1/chatgpt/reset-once`
- `POST /v1/chatgpt/reset-once/arm`
- `POST /v1/chatgpt/reset-once/cancel`
- `GET /v1/claude-code/reset-credits`
- `POST /v1/claude-code/reset-credits/consume`
- `GET /v1/claude-code/reset-once`
- `POST /v1/claude-code/reset-once/arm`
- `POST /v1/claude-code/reset-once/cancel`
- `GET /v1/reset-once/accounts` (loopback only, for the interactive picker)
- `GET /v1/cliproxy/reset-once?account=<name-or-index>`
- `POST /v1/cliproxy/reset-once/arm?account=<name-or-index>`
- `POST /v1/cliproxy/reset-once/cancel?account=<name-or-index>`

`/v1/config/raw` is intentionally not exposed. The usage/provider endpoints read the current cached snapshot; provider APIs are called only by the refresh coordinator. `GET /v1/usage/analysis` is cached-only: it derives per-item percent remaining, reset/window timing, inferred pace, pressure, projected exhaustion, confidence, and caveats from the current `/v1/usage` snapshot without refreshing providers. `GET /v1/expiring-usage` is also cached-only: it derives likely "use it or lose it" quota opportunities from the current `/v1/usage` snapshot and supports `within`/`withinMs`, `minimumRemainingPercent`, `providers`, `tiers`/`tier`, `tags`/`tag`, and `includeLowConfidence` query filters. Tier filters match provider or model tiers; tag filters use any matching provider/model tag. `GET /v1/recommendations/provider` supports the same cached-only `providers`, `tiers`/`tier`, `tags`/`tag`, `minimumRemainingPercent`, and `unit` filters. Expiring-usage responses separate raw reset-bound unused quota from actionable waste: `rawEstimatedWastedAmount`/`rawEstimatedWastedPercent` show the simple amount likely to reset unused, while `actionableWasteAmount`/`actionableWastePercent` are adjusted by history and overlapping parent windows. The legacy `estimatedWastedAmount` fields remain as raw estimated unused quota for compatibility, but opportunity scoring and CLI wording use actionable waste when available. For example, a 5h ChatGPT bucket may show 75% raw expiring unused, but only 18.75% actionable waste when a fresh weekly/monthly parent has enough future 5h resets to satisfy forecast demand. `GET /v1/resets` returns a reset calendar sorted by reset time, and `GET /v1/availability` returns conservative provider-level availability with blockers, constraints, and next likely improvement times. See [`docs/RATE_LIMITING.md`](docs/RATE_LIMITING.md) for provider polling minimums and retry-header handling, [`docs/CHATGPT_RESET_CREDITS.md`](docs/CHATGPT_RESET_CREDITS.md) for ChatGPT/Codex reset banking, and [`docs/CLAUDE_RESET_CREDITS.md`](docs/CLAUDE_RESET_CREDITS.md) for Claude Code banked resets.

## Config

See `config.example.yaml`. It is real YAML. Paths beginning with `~` are expanded at runtime, and `%STATE%` expands to `$XDG_STATE_HOME` or `~/.local/state`.

## Secrets

Secrets must be provided by runtime environment variables or secret files. Do not put tokens in config, Docker images, Nix store paths, or checked-in files.

Claude Code/Fable usage is fetched from the Claude Code OAuth usage endpoint using the local Claude Code credentials file path from config. The access token is read from `claudeAiOauth.accessToken` at refresh time and is never returned in HTTP responses. On `401`, usagent uses `claudeAiOauth.refreshToken`, coordinates with Claude Code's refresh locks, atomically persists rotated tokens, and retries once. Read-only credential mounts can still report cached usage but cannot auto-refresh. When the endpoint includes `extra_usage`, usagent exposes enabled Extra Credits as a monthly currency quota item, converting the API's cent values to dollars/euros/etc. Banked resets (`cedar_ember` in Claude Code 2.1.278+) appear in normal stats as `claude-code-rate-limit-reset-credits` (weekly resets) and `claude-code-fable-reset-credits` (Fable resets); detailed grant records are available from `GET /v1/claude-code/reset-credits`. See [`docs/CLAUDE_RESET_CREDITS.md`](docs/CLAUDE_RESET_CREDITS.md).

ChatGPT Pro/Codex subscription usage is fetched from ChatGPT's private `/backend-api/wham/usage` endpoint when `providers.chatgpt.enabled=true`. By default usagent reads the Codex CLI OAuth login from `~/.codex/auth.json`. The configured `authPath` also accepts Pi's `~/.pi/agent/auth.json` format and reads its `openai-codex` OAuth entry, so Pi users can point usagent at the credentials Pi automatically refreshes. Alternatively set `CHATGPT_ACCESS_TOKEN` and optionally `CHATGPT_ACCOUNT_ID`. ChatGPT Work/Codex spending credits appear in normal stats as `chatgpt-spending-credits` when the usage endpoint reports a finite balance; they are separate from subscription quota, banked resets, and OpenAI Platform/API spend. No initial grant, percent used, or expiry is inferred. See [`docs/CHATGPT_CREDITS.md`](docs/CHATGPT_CREDITS.md). Reset banking is represented in normal stats as `chatgpt-rate-limit-reset-credits`; detailed banked reset-credit records are available from `GET /v1/chatgpt/reset-credits`. See [`docs/CHATGPT_RESET_CREDITS.md`](docs/CHATGPT_RESET_CREDITS.md) for source references, response fields, service-to-service examples, and redemption safety notes.

Redeeming a reset credit is intentionally gated. It is disabled unless `providers.chatgpt.allowResetConsume=true`, and callers must use JSON, the confirmation header, and a confirmation body. Because enabling it exposes a mutating endpoint that spends a real credit, keep it false on a broadly reachable central listener until a later security design exists:

```sh
curl -fsS -X POST http://127.0.0.1:8788/v1/chatgpt/reset-credits/consume \
  -H 'content-type: application/json' \
  -H 'x-usagent-action: consume-chatgpt-reset-credit' \
  -d '{"creditId":"RateLimitResetCredit_...","confirm":"consume-chatgpt-reset-credit"}'
```

This endpoint calls OpenAI's `/backend-api/wham/rate-limit-reset-credits/consume` endpoint and spends a real banked reset credit.

Claude Code banked resets use the same safety model on `/v1/claude-code/reset-credits/consume` (`providers.claudeOAuth.allowResetConsume=true`, `x-usagent-action: consume-claude-code-reset-credit`). That POST calls Anthropic's `/api/organizations/{organizationUuid}/reset_rate_limits` with `program=cedar_ember`.

To spend one credit automatically when the account-wide weekly quota hits zero, arm a one-shot toggle instead of enabling `allowResetConsume`:

```sh
usagent reset-once arm
usagent reset-once arm --provider claude-code
```

The running daemon spends the earliest-expiring eligible credit when it confirms zero remaining weekly quota, then disarms. Claude arms also spend a credit that is [about to expire](#spend-before-a-reset-credit-expires). Add `--before-expiry` to do the same for ChatGPT. Reset control requires a direct loopback connection, but the daemon can still serve remote usage readers. If your client URL points to a remote-facing address, run locally on the daemon host with `usagent reset-once arm --daemon-url http://127.0.0.1:8788` (the listener must accept loopback connections). See [`docs/CHATGPT_RESET_CREDITS.md`](docs/CHATGPT_RESET_CREDITS.md) and [`docs/CLAUDE_RESET_CREDITS.md`](docs/CLAUDE_RESET_CREDITS.md).

OpenAI API spend is separate and optional. It is fetched from the Admin Costs API when `providers.openai.enabled=true`. This does **not** track ChatGPT Plus/Pro subscription quota. Provide an admin key in `OPENAI_ADMIN_KEY` (or the configured `apiKeyEnv`) and define USD budgets:

```yaml
providers:
  openai:
    enabled: true
    apiKeyEnv: "OPENAI_ADMIN_KEY"
    budgets:
      - id: "weekly-usd"
        unit: "usd"
        limit: 50
        window: { id: "week", label: "W", kind: "weekly" }
      - id: "monthly-usd"
        unit: "usd"
        limit: 200
        window: { id: "month", label: "M", kind: "monthly" }
```

Anthropic Console/API prepaid credits are separate from Claude subscription extra usage. Enable `providers.anthropic` only for a real Anthropic organization account with Admin API access; personal/individual Console organizations are not supported. It uses a configurable balance/cost checkpoint and a runtime `ANTHROPIC_ADMIN_KEY` (or `apiKeyFile`) to show spending since the checkpoint and **estimated remaining USD**, automatically adding itself to the usage view. No balance is assumed or hard-coded. See [`docs/ANTHROPIC_CREDITS.md`](docs/ANTHROPIC_CREDITS.md) for key setup, capturing the daily-UTC spending baseline without double-counting, and reconciling purchases or credit adjustments.

[CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) accounts are read with `providers.cliproxy.enabled=true`. usagent lists every enrolled credential through `GET /v8/management/credentials`. It then fetches each account's usage endpoint through `POST /v8/management/requests/api-call`, so CLIProxyAPI attaches and refreshes the account's own token. usagent never stores or refreshes those OAuth tokens. Supported account types:

- Claude: 5h, weekly, Fable weekly, extra credits, banked weekly and Fable resets
- Codex: 5h, weekly, per-model limits, spending credits, banked resets
- Antigravity: quota buckets
- Devin: daily and weekly
- Kimi
- Meta
- Grok/xAI: subscription billing only

Disabled credentials, API-key credentials and other provider types are skipped. A failing account appears as its own error row while the other accounts keep updating.

Items belong to the single `cliproxy` provider, which adds itself to the usage view. Account names are masked (`j***@example.com`) because the daemon has no read authentication; set a credential note in CLIProxyAPI to show a chosen name instead. Banked-reset items carry `expiresAt`, when the soonest reset expires; Codex accounts with banked resets need one extra credit-listing request for it. When CLIProxyAPI reports subscription billing deadlines on a credential (`subscription_ends_at`, `cancels_at`, `will_renew`, `subscription_renews_at`, `effective_deadline`), usagent propagates them onto that account's items (`subscriptionEndsAt`, `cancelsAt`, `willRenew`, `subscriptionRenewsAt`, `effectiveDeadline`, omitting absent fields) and honors active subscription deadlines in usage analysis and expiring-usage scoring. See [One reset per CLIProxy account](#one-reset-per-cliproxy-account) for Codex and Claude redemption.

The management key can read every CLIProxyAPI client key, so keep it in the runtime environment (`CLIPROXY_MANAGEMENT_KEY` by default) or a `managementKeyFile`. `baseUrl` must be HTTPS unless it is loopback. A rejected key backs off for an hour, because CLIProxyAPI bans clients after repeated failed logins.

```yaml
providers:
  cliproxy:
    enabled: true
    baseUrl: "http://127.0.0.1:8317"
    managementKeyEnv: "CLIPROXY_MANAGEMENT_KEY"
    # managementKeyFile: "${XDG_RUNTIME_DIR}/agenix/cliproxyapi-management-key"
```

### One reset per CLIProxy account

In a terminal, run `usagent reset-once arm`, `status`, or `cancel` to choose among the daemon’s accounts. Use **↑/↓** or **j/k** to move, **Enter** to select, and **Esc** or **q** to quit without changing anything. With only one eligible account the command proceeds immediately. Add `--provider cliproxy` to restrict the list to CLIProxy.

The picker shows cached quota left, reset credits, when the next one expires and the saved reset status. Below the table it says when the selected account's reset will be used, before you press Enter. A dash means no fresh value is available. The daemon checks live usage before spending. `arm` and `status` then print the plan:

```text
CLIProxy Claude Work reset-once: armed
One reset will be used when weekly quota hits 0% or soon after Fri Dec 25 08:39 CET, whichever comes first. It expires Fri Dec 25 08:59 CET.
```

A Claude account with banked Fable resets gets a second row, such as `Claude Work Fable`. It is armed on its own, spends only Fable resets and follows Fable quota instead of weekly quota. Its `--account` name is `Work Fable`.

To skip the picker, use the account name shown in `usagent usage` or the exact CLIProxy `auth_index`. CLIProxy commands require `--account` with `--json` or redirected input or output. Without a provider or account, noninteractive commands still default to ChatGPT. The `--account` option implies `--provider cliproxy`. The running daemon and CLI must both support this option. Only the CLIProxy provider needs to be enabled.

```sh
usagent reset-once arm --account Work
usagent reset-once arm --account Personal
usagent reset-once status --account Work
usagent reset-once cancel --account Personal
```

**Arming can spend a credit immediately**, including in scripts. The daemon checks live account-wide weekly usage twice before redeeming. It spends the earliest-expiring eligible reset at zero remaining weekly quota, or for Claude also [shortly before it expires](#spend-before-a-reset-credit-expires), and disarms. While waiting it stays armed across daemon restarts and checks on normal CLIProxy refreshes. A 5h limit or a model-specific limit cannot trigger redemption, except Fable's limit on a Fable arm. With no eligible credit the arm waits for the next one, even at zero remaining.

Each authorization is bound to the credential index and the ChatGPT account ID or Claude organization UUID. Ambiguous names are rejected. Repeated arms of an armed account recheck usage without stacking credits. `usagent usage` shows each saved status. Status and cancellation also work with the stored name or index while CLIProxy is offline.

After a timeout, check status before trying again. An `unknown` outcome blocks another spend. Verify the credit and quota with the provider before running `usagent reset-once cancel --account Work --acknowledge-unknown`. This clears the block without arming another reset.

The HTTP controls require a direct loopback connection and exactly one URL-encoded `account` parameter. For POST, send `Content-Type: application/json` and set both the `X-Usagent-Action` header and the JSON `confirm` field to `arm-cliproxy-reset-once` or `cancel-cliproxy-reset-once`. Cancellation accepts `acknowledgeUnknown: true` after manual verification.

### Spend before a reset credit expires

An armed Claude account spends **one** reset at whichever comes first, zero remaining weekly quota or the last **20 minutes** of an eligible credit's life. The second trigger can spend with weekly quota left. A Claude reset refills the week without moving its refill date, so using one is never worse than letting it expire. For Codex and ChatGPT accounts, add `--before-expiry` to get the second trigger. CLIProxy checks immediately when you arm, so either condition can spend a credit right away.

```sh
usagent reset-once arm --account Work --before-expiry
usagent reset-once status --account Work
usagent reset-once status --account Work --json
usagent reset-once cancel --account Work
```

The same options work with direct `--provider claude-code` and `--provider chatgpt` accounts. Direct accounts normally check on their next scheduled refresh. For a direct ChatGPT arm, `--now` also requests an immediate check. Saved arms keep their original trigger. Running `arm` again adds expiry to an arm that lacks it, by default for Claude and with `--before-expiry` for the others. Cancel an arm before changing its lead.

The daemon checks on normal polls, typically every 5 minutes for CLIProxy and ChatGPT and every 15 minutes for direct Claude. For example, a credit expiring at 08:59 CET becomes eligible from 08:39 CET with the default lead. Use `--before-expiry --expiry-lead 35m` for a 30-minute poll interval. Choose a positive duration longer than the poll interval, up to 24h. Downtime, backoff or a short lead can cause a missed window.

The daemon selects the earliest-expiring credit eligible for the current quota and checks it again before spending. Only the credit's own expiry sets the deadline. The weekly refill and subscription end have no effect on that deadline. Expired credits and credits without a valid expiry are skipped. Claude grants must be usable and clear the limit the arm follows. A credit requiring exhaustion can only be used at zero remaining. With quota left and no eligible early reset, the arm keeps waiting.

Status says when the reset will be used, going by the last check. In JSON, `message` holds that text, `limit` is `fable` on a Fable arm, `noCredit` means there is nothing usable yet, `expiryLeadMs` is the lead, `expiryTriggerAt` and `creditExpiresAt` are Unix milliseconds, and `triggeredBy` records `weekly-zero` or `credit-expiry` on a claim. A missing deadline can mean the first check is pending or no credit permits early use. Status never calls a provider. If redemption is uncertain, the arm stays `unknown` until manually reconciled. A credit can disappear simply by expiring.

On all three loopback arm endpoints, `expiryLeadMs` in the confirmed JSON body sets the lead, for example `1200000` for 20 minutes. Without it, Claude uses 20 minutes, and Codex and ChatGPT spend at zero remaining only. The daemon applies these defaults, so update it as well as the CLI.

### Other providers

z.ai usage is fetched from `GET https://api.z.ai/api/monitor/usage/quota/limit` when `providers.zAi.enabled=true`. Provide `ZAI_API_KEY` (fallback `GLM_API_KEY`) or override auth/header settings for compatible endpoints:

```yaml
providers:
  zAi:
    enabled: true
    tokenEnv: "ZAI_API_KEY"
    tokenEnvFallbacks: ["GLM_API_KEY"]
    excludeLimitTypes: ["TIME_LIMIT"] # hides web-search/TIME_LIMIT by default
```

Custom HTTP JSON providers can map local/proxy quota APIs into usagent quota items. Mapping strings are JSON dot paths by default; use `literal:<value>` for constants. Token values are read from env vars only:

```yaml
providers:
  custom:
    - id: "my-provider"
      label: "Mine"
      enabled: true
      endpoints:
        - id: "quota"
          url: "https://example.com/quota"
          auth: { type: "bearer", tokenEnv: "MINE_TOKEN" }
          itemsPath: "items"
          item:
            id: "id"
            label: "literal:Mine quota"
            window: { id: "window.id", label: "window.label", kind: "window.kind", resetAt: "resetAt", resetAtFormat: "unixMs" }
            unit: "unit"
            limit: "limit"
            used: "used"
            remaining: "remaining"
            percentUsed: "percentUsed"
            visible: true
usageView:
  providers: ["claude-code", "chatgpt", "z-ai", "my-provider"]
```

## Docker

```sh
docker build -t usagent .
docker run --rm -p 8787:8787 \
  -v "$PWD/config.example.yaml:/etc/usagent/config.yaml:ro" \
  -v "$HOME/.claude/.credentials.json:/home/usagent/.claude/.credentials.json:ro" \
  -v usagent-state:/var/lib/usagent \
  usagent
```

## Nix flake

```sh
nix build .#usagent
nix run .# -- --config config.example.yaml
nix build .#oci
```

The flake exposes:

- `packages.default` / `packages.usagent`
- `packages.oci`
- `packages.usagent-bar` (Darwin only; see [macOS menu bar app](#macos-menu-bar-app))
- `apps.default` / `apps.usagent`
- `nixosModules.usagent`
- `homeManagerModules.usagent`

## NixOS service

```nix
{
  inputs.usagent.url = "path:/path/to/usagent";

  outputs = { self, nixpkgs, usagent, ... }: {
    nixosConfigurations.host = nixpkgs.lib.nixosSystem {
      modules = [
        usagent.nixosModules.usagent
        {
          services.usagent = {
            enable = true;
            host = "127.0.0.1";
            port = 8787;
            config.providers.claudeOAuth = {
              enabled = true;
              credentialsPath = "/run/credentials/usagent/claude-credentials.json";
            };
          };
        }
      ];
    };
  };
}
```

The generated YAML lives in the Nix store and must not contain plaintext secrets. Point it at runtime credential files instead.

## Home Manager user service

```nix
{
  imports = [ inputs.usagent.homeManagerModules.usagent ];

  services.usagent = {
    enable = true;
    config.providers.claudeOAuth.enabled = true;
    # Defaults to ~/.claude/.credentials.json and XDG state for snapshots.
  };
}
```

## Target bar UI

```text
Usage: Claude S:100% W:50% F:24% [2h14m] · ChatGPT S:75% W:40% · z.ai S:90% W:97%
```

ChatGPT, OpenAI API costs, Anthropic API credit estimates, z.ai, and configured custom providers are real pull providers when enabled; disabled providers can still appear as metadata-only entries via `usageView.providers`.

## macOS menu bar app

`macos/` is a SwiftPM package for UsageBar, a native menu bar app. It shows the same compact bar and detail popup as the Noctalia widget, read from a usagent daemon over HTTP:

```text
AI: C·c 86% 6d · C·j 56% F40% 4d S 12%! 21m · X·j1 80% 5d · X·j2 15%! 30h · CUR M 81% 19d
```

```sh
nix build .#usagent-bar             # Darwin only: result/Applications/UsageBar.app
cd macos
swift test                          # needs Xcode's XCTest
swift build
.build/debug/UsageBar --dump        # fetch once, print the bar text and the popup, exit
```

- The menu bar item is coloured by account kind and severity. Clicking it opens the popover, which has Refresh and Quit buttons.
- The app polls `usageUrl` every 10 s with a 5 s timeout. It fetches the expiring-usage and reset-credit endpoints at most every `auxFetchIntervalMs`, after a successful poll.
- When a fetch fails, the bar keeps its last values and dims, and the popup shows the error.
- With `notifyResets`, it posts a notification when a used meter's window resets, for example `Claude j***@self.example: Weekly, Fable weekly`. Meters at 100% are skipped, and so is a reset that passed while the app was not running. macOS asks for permission on the first poll that has `notifyResets` set. An unbundled binary posts nothing.
- It runs as an accessory app (`LSUIElement`), so it has no Dock icon. It exits non-zero only on a crash, so launchd can restart it with `KeepAlive.SuccessfulExit = false`. Quit exits 0.
- `--dump` exits non-zero when the usage fetch fails.
- The Nix build runs the checks through the `UsageCoreChecks` executable, because nixpkgs' SwiftPM cannot run XCTest on Darwin. `swift test` runs the same checks.

Settings live in the `dev.jeprecated.usagent-bar` defaults domain. They use the Noctalia widget's setting names and defaults, except that `usageUrl` defaults to Lattice's daemon. The bar and notification settings at the end of the table are UsageBar's own. The app reads them again on every poll.

| Key | Type | Default |
|---|---|---|
| `usageUrl` | string | `http://lattice.tail6e682f.ts.net:8788/v1/usage` |
| `providers` | string array | `claude-code chatgpt openai z-ai` |
| `windows` | string array | `session weekly fableWeekly monthly resetCredits spendingCredits` |
| `excludeWindows` | string array | `web` |
| `showFableWeekly`, `hideUnavailable` | bool | `true` |
| `sessionBarThreshold` | number | `30` |
| `showExpiringUsage`, `expiringIncludeLowConfidence` | bool | `true` |
| `expiringUsageUrl` | string | derived from `usageUrl` |
| `expiringWithin` | string | `168h` |
| `maxExpiringItems`, `maxResetCredits` | number | `4` (`0` means unlimited) |
| `showChatGPTResetCredits` | bool | `true` |
| `chatGPTResetCreditsUrl` | string | derived from `usageUrl` |
| `auxFetchIntervalMs` | number | `300000` (at least `30000`) |
| `popoverWidth`, `popoverMaxHeight` | number | `540`, `520` |
| `colors` | dictionary of `#RRGGBB` / `#AARRGGBB` | the widget's palette |
| `barMode` | `accounts`, `kinds` or `worst` | `accounts` |
| `showBarTimes` | bool | `true` |
| `barPrefix` | string | `AI: ` |
| `notifyResets` | bool | `false` |

`barMode` sets how many accounts the bar shows. `accounts` shows each account. `kinds` shows only the tightest account of each kind (Claude, Codex, Cursor and so on), and `worst` shows only the tightest account overall. Tightest means the most severe, then the least remaining. Both of those modes label an account by its kind alone. With the CLIProxy example above, `kinds` with `showBarTimes` off and an empty `barPrefix` gives:

```text
C 56% F40% S 12%! · X 15%! · CUR M 81%
```

`showBarTimes` off drops the countdowns. Severity colours and the popup are the same in every mode.

```sh
defaults write dev.jeprecated.usagent-bar usageUrl -string http://lattice.tail6e682f.ts.net:8788/v1/usage
defaults write dev.jeprecated.usagent-bar providers -array cliproxy cursor
defaults write dev.jeprecated.usagent-bar barMode -string kinds
defaults write dev.jeprecated.usagent-bar showBarTimes -bool false
# One-off override without writing defaults (bools need plist syntax):
UsageBar --dump -providers '(cliproxy, cursor)' -barMode worst -showBarTimes '<false/>'
```

The bundle's `Info.plist` allows plain HTTP to `ts.net` hosts, because the daemon is reached over the tailnet without TLS. Other plain-HTTP hosts are subject to App Transport Security.
