# Claude Code banked reset credits

`usagent` can show and optionally redeem Claude Code banked rate-limit resets.

Anthropic announced these alongside Opus 5.5 as a banked reset. Claude Code 2.1.278 implements them as the `cedar_ember` program: `/limit-reset` in the CLI, and a `cedar_ember` block on the OAuth usage API.

## Sources and stability

This integration is based on observed Claude Code CLI behavior, not a published stable Anthropic API:

- Status lives on `GET /api/oauth/usage?cedar_ember=1` as `cedar_ember`.
- Redemption is `POST /api/organizations/{organizationUuid}/reset_rate_limits` with `program=cedar_ember`.
- Claude Code's `/limit-reset` command is the official user-facing surface.

Because these endpoints are undocumented, their shape or availability may change without notice. `usagent` keeps redemption explicit and opt-in.

## Credentials

Reset APIs use the same Claude Code OAuth credentials as normal quota tracking:

```text
~/.claude/.credentials.json
```

`usagent` reads `claudeAiOauth.accessToken`. Organization identity for consume comes from Claude Code's account file:

```text
~/.claude.json
```

`usagent` reads `oauthAccount.organizationUuid`. If that file is missing the UUID, it falls back to `GET /api/oauth/profile`.

## Provider configuration

Read-only reset counting is available whenever `providers.claudeOAuth.enabled=true` and the usage payload includes `cedar_ember`.

```yaml
providers:
  claudeOAuth:
    enabled: true
    credentialsPath: "~/.claude/.credentials.json"
    accountPath: "~/.claude.json"
    endpointUrl: "https://api.anthropic.com/api/oauth/usage"
    userAgent: "claude-cli/2.1.287 (external, cli)"
    profileEndpointUrl: "https://api.anthropic.com/api/oauth/profile"
    resetConsumeEndpointUrl: "https://api.anthropic.com/api/organizations/{organizationUuid}/reset_rate_limits"
    allowResetConsume: false
```

`allowResetConsume` defaults to `false`. Set it to `true` only if trusted local callers should be able to spend a real banked reset via the `usagent` HTTP API.

## Reset kinds

Anthropic grants two kinds of banked reset, which `usagent` tells apart by the limits a grant `clears`:

- **Weekly reset** (`kind: "weekly"`): clears the account-wide weekly limit (`seven_day`).
- **Fable reset** (`kind: "fable"`): clears only `seven_day_overage_included`. It refills the Fable allowance and gives back what Fable used of the weekly limit, but does not reset the whole week.

The grant's own `type` field is not used: Fable grants report `"full"`.

## Normal usage stats

`GET /v1/usage` includes one quota item per kind, counted from `cedar_ember.grants[].resets_left`:

```json
{
  "id": "claude-code-rate-limit-reset-credits",
  "provider": "claude-code",
  "label": "Claude weekly resets",
  "window": { "id": "resetCredits", "label": "Weekly resets", "kind": "credit" },
  "unit": "credits",
  "remaining": 1,
  "expiresAt": 1796940000000
}
```

Fable resets use the ID `claude-code-fable-reset-credits`, the label `Claude Fable resets` and the window label `Fable resets`. Both items share the `resetCredits` window, so clients treat them as reset credits and show the window label.

`expiresAt` is when the soonest grant of that kind with resets left ends (`ends_at`), in Unix milliseconds. It is omitted when no such grant has a future end time.

The weekly item is always present when `cedar_ember` is, even at zero; the Fable item appears only when Fable resets are left. Both are omitted when `cedar_ember` is absent or reports `ineligible_reason: "surface"`. Missing or surface-rejected blocks are not treated as zero balances. The detailed reset-credit endpoint returns an error for a surface rejection.

Anthropic gates reset visibility on the request's User-Agent. The default uses the Claude Code CLI format (`claude-cli/... (external, cli)`); the old `claude-code/2.0` value yields a surface rejection even when a reset is banked. If your configuration explicitly sets that old value, remove the override or update it to the value above.

## Listing banked credits

```sh
curl -fsS http://127.0.0.1:8788/v1/claude-code/reset-credits | jq
```

Example response:

```json
{
  "provider": "claude-code",
  "availableCount": 1,
  "eligible": true,
  "nextGrantId": "grant_abc",
  "credits": [
    {
      "id": "grant_abc",
      "kind": "weekly",
      "status": "available",
      "title": "Full reset",
      "grantedAt": "2026-09-22T00:00:00Z",
      "expiresAt": "2026-10-22T00:00:00Z",
      "resetsLeft": 1,
      "clears": ["seven_day", "seven_day_overage_included"]
    }
  ],
  "fetchedAt": 1783410000000
}
```

This calls:

```text
GET https://api.anthropic.com/api/oauth/usage?cedar_ember=1
Authorization: Bearer <access token>
anthropic-beta: oauth-2025-04-20
```

A grant is `available` when it still has `resets_left`, is `usable_now`, is not paused, and has not expired.

## Redeeming a reset credit

Redeeming is mutating and spends a real banked reset. It is disabled unless:

```yaml
providers:
  claudeOAuth:
    allowResetConsume: true
```

```sh
curl -fsS -X POST http://127.0.0.1:8788/v1/claude-code/reset-credits/consume \
  -H 'content-type: application/json' \
  -H 'x-usagent-action: consume-claude-code-reset-credit' \
  -d '{
    "creditId": "grant_abc",
    "confirm": "consume-claude-code-reset-credit"
  }'
```

This calls:

```text
POST https://api.anthropic.com/api/organizations/{organizationUuid}/reset_rate_limits
Authorization: Bearer <access token>
Content-Type: application/json

{"program":"cedar_ember","grant_id":"...","request_id":"..."}
```

Confirmed success results are `reset` and `already_used` (idempotent). Other results such as `not_limited`, `cooldown`, `ineligible` or an unreadable 2xx body leave reset-once `unknown`. The daemon never retries the POST automatically.

After a successful consume, `usagent` refreshes the Claude provider so `/v1/usage` reflects the reset windows/count as soon as possible.

## One-shot automatic redemption

`reset-once` authorizes the running daemon to spend **at most one** banked reset, at zero remaining quota in a fresh account-wide weekly window or in the last 20 minutes before the reset expires, whichever comes first. A reset refills the week without moving its refill date, so using one is never worse than letting it expire. The 5h/session window and Fable-scoped weekly windows never trigger it.

```sh
usagent reset-once arm --provider claude-code
usagent reset-once status --provider claude-code
usagent reset-once cancel --provider claude-code
```

The daemon checks on its normal refreshes, usually every 15 minutes. The lead counts back from the grant's `ends_at`. Change it with `--before-expiry --expiry-lead 30m`, or with `expiryLeadMs` in the loopback arm body. An arm saved before expiry was the default stays zero-only until you run `arm` again. See [Spend before a reset credit expires](../README.md#spend-before-a-reset-credit-expires).

Only usable, unpaused weekly grants with resets left can be spent. Grants with `use_requires_limit: true` wait for zero remaining weekly quota. An earlier restricted grant cannot trigger a different grant early. Both direct Claude and CLIProxy recheck the selected grant and its expiry against fresh usage before sending a claim.

The ChatGPT toggle is independent and remains the default for scripts when `--provider` and `--account` are omitted. Authorization is stored next to the snapshot as `snapshot.json.claude-reset-once.json`.

Selection rule: the available, unexpired weekly grant with the earliest `expiresAt`. A weekly arm never spends Fable resets, because they do not clear the weekly limit. On CLIProxy accounts, Fable resets can be [armed on their own](../README.md#one-reset-per-cliproxy-account). Grants with missing or invalid expiry are skipped. The selected grant ID and a request ID are persisted **before** the consume POST.

`allowResetConsume` is **not** required for `reset-once`. Manual consume still requires that config flag.

Local control API (loopback peer, no `Origin`, no forwarded-client headers, explicit action header + JSON confirm):

- `GET /v1/claude-code/reset-once`
- `POST /v1/claude-code/reset-once/arm` with `x-usagent-action: arm-claude-code-reset-once`
- `POST /v1/claude-code/reset-once/cancel` with `x-usagent-action: cancel-claude-code-reset-once`
