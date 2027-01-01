# agent-quotas: design

This document is the contract the code follows. When the code and this document
disagree, one of them is a bug.

## Goal

One long-running helper owns every coding-agent account's quota (Claude Code
subscription profiles, Codex auth snapshots, Antigravity accounts, OpenCode
providers) and resumes
registered agent sessions when the account they are blocked on becomes usable
again. Every reader that used to fetch quota on its own (shell reports, status
pages, auto-continue watchers) becomes a client of this one helper.

Why one helper:

- **One poller per account.** The Claude usage endpoint answers repeated calls
  with HTTP 429 and recovers slowly. Several independent readers polling the
  same account were the main source of 429s. A single poller with a cache,
  per-account minimum intervals and back-off removes that.
- **Event-driven resumes.** The helper sees each account move between blocked
  and usable, so it can resume the sessions bound to that account at the moment
  of the transition, instead of one sleeping watcher per session that dies on
  reboot.
- **No shell in the path.** The helper is one static Go binary started by
  launchd. It runs no zsh, no Python and no BrishGarden, so nothing reachable
  over the network can make it run code.

## Vocabulary

- **Account**: one quota-bearing identity. Its **account id** is
  `<provider>:<name>`: `claude:default`, `claude:work`, `codex:<alias>`,
  `agy:<account>`, `opencode:<provider>`. Codex accounts in a second
  `CODEX_HOME` are named `codex:<home>/<alias>`. An OpenCode account is one
  provider OpenCode is configured with, named by OpenCode's provider id, the
  prefix of its models: `opencode:openrouter` serves
  `openrouter/z-ai/glm-5.4`.
- **Snapshot**: the latest reading of one account (normalized windows, verdict,
  provider-native detail, poll bookkeeping).
- **Verdict**: `usable`, `blocked`, `unknown` (no reading, or the reading cannot
  decide), `signed_out` (no credential at all; not an error).
- **Transition**: a change of an account's verdict, recorded with both readings.
- **Registration**: a session that asked to be resumed (Paseo agent or native
  terminal session).
- **Forced refresh** (`deus`): a read that bypasses the cache for exactly the
  requested accounts.
- **Floor**: the minimum time between two upstream reads of one account, even
  when forced.

## Layout

```
cmd/agent-quotas/        CLI and daemon entry point (one binary)
internal/model/          Snapshot, Window, Verdict, schema version, shared helpers
internal/config/         configuration file, defaults, paths
internal/claude/         Claude usage reader (token lookup, fetch, windows, credit)
internal/codex/          Codex reader (codex app-server JSON-RPC, rate-limit verdicts)
internal/agy/            Antigravity reader (statusline cache, slow `agy -p /usage`)
internal/openaiapi/      OpenAI API credit (organization costs, the entered balance)
internal/opencode/       OpenCode seats (OpenRouter key/credits API, OpenCode's turns, spend)
internal/alibaba/        Model Studio OpenAPI: V3 (ACS3-HMAC-SHA256) signing, Token Plan seat Credits
internal/creds/          Keychain secrets (written through security -i on stdin) and env lookups
internal/daemon/         store, pollers, coalescing, transitions, socket server
internal/client/         socket client used by every CLI subcommand
internal/render/         human renderers: agent-status, claude-code-usage, codex-status, agy-status
internal/paseo/          Paseo auto-continue engine (registrations, tick, transcripts)
internal/native/         native auto-continue engine (scopes, targets, delivery)
internal/keeper/         cache policy for idle Paseo agents (pings, compaction, /v1/agents)
internal/launchd/        plist template and install/uninstall
internal/procx/          running external commands with timeouts and process-group cleanup
```

Standard library only.

## Paths

- State: `${XDG_STATE_HOME:-~/.local/state}/agent-quotas/` (mode 0700): the
  socket `agent-quotas.sock` (0600), `snapshots.json` (last snapshot per account,
  so a restart serves the previous reading at once, marked stale), and
  `transitions.jsonl` (verdict transitions, capped at 10,000 lines, rotated to
  `.1`), `daemon.log`.
- Config: `${XDG_CONFIG_HOME:-~/.config}/agent-quotas/config.json`. Optional.
- Existing registrations stay where they are (see Auto-continue).

The daemon refuses to start if the state directory is not owned by the current
user or is group/world accessible, and creates the socket with umask 0177.

## Configuration

JSON, every key optional:

```json
{
  "claude": {
    "profiles": [
      {"name": "default", "config_dir": ""},
      {"name": "work", "config_dir": "~/.claude-work"}
    ],
    "user_agent": "claude-code/2.1.220",
    "limit_resets": false,
    "token_dir": "~/.keys",
    "min_interval_s": 300
  },
  "codex": {
    "homes": [{"name": "default", "codex_home": "~/.codex"}],
    "auth_backup_dir": "~/tmp/.codex-auths",
    "full_pct": 100,
    "min_interval_s": 300,
    "codex_binary": "codex",
    "prime": "all",
    "prime_model": "gpt-6-luna"
  },
  "agy": {
    "accounts": [
      {"name": "m", "gemini_dir": "~/.gemini"},
      {"name": "cave", "gemini_dir": "~/.agy-accounts/cave"}
    ],
    "statusline_max_age_s": -1,
    "min_interval_s": 60,
    "active_refresh_s": 300,
    "stale_refresh_s": 3600,
    "agy_binary": "agy"
  },
  "opencode": {
    "providers": [
      {"id": "alibaba-model-studio", "monthly_reset": "2026-11-17T08:00:00Z",
       "probe": true, "probe_model": ""}
    ],
    "openrouter_management_keychain": "agent-quotas.openrouter-management",
    "bl_binary": "bl",
    "discover": true,
    "config_dir": "", "data_dir": "",
    "min_interval_s": 300, "lookback_days": 40, "sqlite3_binary": "sqlite3"
  },
  "openai": {"admin_keychain": "agent-quotas.openai-admin", "base_url": "", "min_interval_s": 600},
  "poll": {"force_floor_s": 5, "backoff_max_s": 1800, "blocked_grace_s": 90, "saved_reset_s": 60},
  "paseo": {"homes": ["~/.paseo"], "registrations_dir": "", "send_behavior": "", "default_auto_continue": false,
            "transient_resumes": true},
  "keeper": {"enabled": false, "default_policy": "off", "ttl_seconds": {"claude": 3600, "codex": 1800},
             "lead_seconds": 300, "quiet_seconds": 60, "warm_hours": 6, "ping_text": "",
             "send_behavior": "steer", "compaction_timeout_seconds": 1200,
             "compaction_file": "~/.compaction.yaml"},
  "native": {"registrations_dir": "", "live_list_command": ["agent_session", "live-all"]},
  "notify": {"command": []}
}
```

Defaults when the file or a key is absent: Claude profile `default` (no config
dir, so `~/.claude.json` and the unsuffixed Keychain service); every directory
`~/.claude-*` that holds a `.claude.json` is **not** guessed, because a wrong
profile would report a real account under a wrong name. Codex home
`~/.codex`. Antigravity account `m` at `~/.gemini`. Paseo home `~/.paseo`.

`agent-quotas config init` writes a config from what it can find (the
directories above, `AGY_ACCOUNTS` and `AGY_ACCOUNT_DIR_*` from the calling
shell's environment) and prints it for review; it never overwrites an existing
file without `--force`. `agent-quotas config show` prints the effective config.

## Snapshot schema (version 1)

Every API document carries `"schema_version": 1`. Additive changes keep the
version; renaming or removing a field bumps it.

```json
{
  "schema_version": 1,
  "generated_at": 1789000000.5,
  "accounts": [ Snapshot, ... ]
}
```

Snapshot:

```json
{
  "id": "claude:work",
  "provider": "claude",            // claude | codex | agy | opencode
  "name": "work",
  "label": "work",                 // display name (Codex: workspace name when known)
  "verdict": "usable",             // usable | blocked | unknown | signed_out
  "blocked_reasons": ["5h at 100%"],
  "blocked_until": 1789003600,     // latest reset among blocking windows, or null
  "plan": "max",                   // or null
  "email": null,                   // only when the provider reports it
  "active": true,                  // Codex: this alias is the live auth.json; else null
  "windows": [Window, ...],
  "credit": {"currency": "USD", "total": 40.0, "used": 30.0, "remaining": 10.0,
             "spent_today": 1.25, "spent_week": 3.5, "spent_month": 7.75},
                                   // prepaid balance; OpenRouter and OpenAI only, else absent
  "notes": [{"severity": "info|warning|alarm", "text": "..."}],
  "saved_resets": 1,               // unused resets the provider reports; absent when none
  "resets": [{"id": "manual-1a2b3c4d", "title": "Full reset", "expires_at": 1789003600}], // entered by hand; absent when none
  "fetched_at": 1789000000.0,      // when the data was produced upstream, or null
  "source": "api",                 // api | api-cache | config-cache | app-server | statusline | slow | snapshot-file | opencode-turns | plan-usage | seat-api
  "stale": false,
  "stale_reason": null,
  "error": null,                   // why the latest attempt failed; data may still be present
  "native": { ... },               // the provider's legacy per-account JSON row (see Compatibility)
  "poll": {
    "last_attempt_at": 1789000000.0,
    "last_success_at": 1789000000.0,
    "next_poll_at": 1789000300.0,
    "backoff_until": null,
    "consecutive_failures": 0,
    "last_http_status": 200,
    "upstream_calls": 12            // since daemon start
  }
}
```

Window:

```json
{
  "key": "session",                // provider key: session, weekly_all, weekly_scoped, codex-300, gemini-5h, ...
  "family": "Claude",              // model family the window limits ("Claude", "Codex", "Gemini 4 Argon", ...)
  "window": "5h",                  // 5h | weekly | daily | <duration> | provider label
  "label": "5h session",           // provider's own label
  "used_percent": 52.0,            // 0..100, or null when unknown (never invented as 0)
  "resets_at": 1789003600,         // Unix seconds or null
  "window_minutes": 300,           // or null
  "scope": "account",              // account | model | reserve
  "blocking": false,               // at or above the full threshold
  "captured_at": 1789000000.0      // when this window was read; only where the reader knows it per window (Antigravity)
}
```

Verdict rules, one per provider, ported unchanged:

- **Claude**: blocked when an account-wide window (`session`, `five_hour`,
  `weekly_all`, `seven_day`) is at 100%. A model-scoped weekly window blocks only
  that family: `UsableFor(family)` adds the windows whose key is
  `weekly_scoped` or `seven_day_<family>` and whose label names the family
  (the rule of `quota_usable` in the old Paseo watcher). No applicable window or
  a window without a number means `unknown`, never usable.
- **Codex**: the `.quota.blocked` verdict of the regular allowance
  (`codex_rate_limits.py`): a window at or above `full_pct`, or an explicit
  signal (`ordinaryUsageAllowed: false`, `spendControlReached: true`, a non-null
  `rateLimitReachedType`). The Luna Reserve and per-model families never make a
  blocked account usable; an account reporting no windows is usable.
  `blocked_until` is the latest reset among blocking windows.
- **Antigravity**: per model pool. The account verdict is `blocked` only when
  every general pool (`gemini-*`, `3p-*`) is at 0% remaining; `UsableFor(model)`
  applies `agy-best`'s rule (every applicable pool, general and model-specific,
  has room). An empty pool whose reset time has passed counts as having room,
  as it stops blocking in the windows: only agy's own runs refresh the
  reading, so while every agent of the account waits on that pool, nothing
  else would show it come back. A missing or too-old cache gives `unknown`.

- **OpenCode**: see "OpenCode seats" below. An OpenCode agent's seat is
  the account of its model's provider prefix, read at each check, so a
  model switch mid-session moves the agent to the other seat.

## OpenCode seats

Discovery (on every poll round, unless `opencode.discover` is false): the
providers in OpenCode's config (`opencode.json`, `opencode.jsonc` or
`config.json` in `${XDG_CONFIG_HOME:-~/.config}/opencode`; OpenCode 1 calls
the map `provider`, OpenCode 2 `providers`) and the provider ids in its
`auth.json` (`${XDG_DATA_HOME:-~/.local/share}/opencode`). Entries in
`opencode.providers` override a discovered provider by id (`label`, `kind`,
`monthly_reset`, `probe`, `probe_model`), add one discovery cannot see, or drop one
(`disabled: true`). The label is the config's `name`, else a known name,
else the id.

Keys are read at each read, never stored in a snapshot or logged: the
provider's `auth.json` entry, then its config `apiKey` (with OpenCode's
`{env:VAR}` and `{file:path}` substitutions), then `<PROVIDER>_API_KEY`.

Two kinds of seat (`kind`; empty means `openrouter` for OpenRouter's id or
base URL, `turns` otherwise):

- **`openrouter`**: `GET /api/v1/key` and `GET /api/v1/credits`. OpenRouter
  documents `/credits` for management keys, but it answers an ordinary key
  too (checked 2026-12-05); a 401 or 403 there drops only the credit.
  Windows: `key-limit` (the
  key's own cap; reset at the next UTC boundary of `limit_reset`), one
  `budget-<scope>` per guardrail or workspace budget (`resets_at`), and
  `free-daily` (free-model requests, scope `model`, UTC midnight, never
  blocks the account). `credit` carries the balance and the key's
  `usage_daily|weekly|monthly`; the views show what is left and the spend,
  never the total ever bought (`total` stays in the JSON). Blocked when the credits are used up, the
  key limit or a budget is spent, or the newest OpenCode turn on this
  provider failed on a limit (below) and has not been cleared since: its
  `resets_at` passed, or the account's total credits rose above what they
  were when the failure was first seen (the snapshot keeps that figure in
  `native.failure_credits`, so a restart remembers it). The last case
  matters because OpenRouter refuses a request whose `max_tokens` the balance
  cannot cover (HTTP 402, "can only afford N tokens") while the balance is
  still positive.
- **`turns`**: for a provider with no usage API an API key can read.
  Alibaba's Token Plan is one: its usage is shown only to a console login
  (`bl usage token-plan`), not to the `sk-sp-` key; its quota is monthly and
  resets on the subscription's anniversary; an exhausted plan answers HTTP
  429 `insufficient_quota` ("Your token-plan quota has been exhausted.").
  The verdict is the newest OpenCode turn on this provider that says
  anything: a success is `usable`, a limit failure `blocked` until the reset
  the error gives (`metadata.resets_at`) or, when `monthly_reset` is set,
  the next monthly repetition of it after the failure; once that has passed
  the seat is presumed `usable` (with a warning note). Otherwise it stays
  `blocked` until a probe (below) or a later turn succeeds. No turn at all
  is `unknown`: numbers are never invented.

**Alibaba Token Plan usage.** The plan's quota is shown to a console login
and to Model Studio's OpenAPI, never to its `sk-sp-` key. Three sources, in
order; the first that answers sets the seat's windows and verdict, outranking
the turns and making probes unnecessary:

1. **The seat API (exact Credits).** With an AccessKey (`$ALIBABA_CLOUD_ACCESS_KEY_ID`
   and `$ALIBABA_CLOUD_ACCESS_KEY_SECRET`, else the Keychain items
   `alibaba_access_key_id_keychain` and `alibaba_access_key_secret_keychain`),
   each read calls `GetSubscriptionSeatDetails`
   ([docs](https://www.alibabacloud.com/help/en/model-studio/get-subscription-seat-details)):
   ModelStudio `2026-02-10` (`2023-09-30`, which Alibaba's error-code table
   names for seat operations, is refused with `InvalidVersion`), `GET /tokenplan/subscription/seat-detail?PageNo&PageSize` on
   `alibaba_endpoint` (default `https://modelstudio.ap-southeast-1.aliyuncs.com`),
   signed with the V3 signature, ACS3-HMAC-SHA256
   ([spec](https://www.alibabacloud.com/help/en/sdk/product-overview/v3-request-structure-and-signature);
   `internal/alibaba` passes the spec's own test vector). Each seat's
   `EquityList` entry of type `CREDITS` gives the cycle (`CycleStartTime`,
   `CycleEndTime`, Unix ms), `CycleTotalValue` and `CycleSurplusValue`. The
   seat shown is `alibaba_seat_id`, else the first `NORMAL` seat with Credits.
   It becomes the window `plan-credits` (`Token Plan monthly`, used share
   `(total - surplus) / total`, reset at the cycle's end), a note
   "N of M Credits used; renews …", and `blocked` once the surplus is 0, until
   the cycle ends. The RAM permission is
   `modelstudio:GetSubscriptionSeatDetails` (also in the system policy
   `AliyunTokenPlanReadOnlyAccess`, which allows much more). It covers **Team
   Edition** seats only. Checked 2026-12-05 with a valid key on an account
   with a Personal Edition plan: `Success`, `Total` 0, on both the Singapore
   and the Beijing endpoint, with or without `NamespaceId`, `QueryAssigned`
   or paging. None of ModelStudio's 38 OpenAPI actions reads a Personal plan
   (the read-only Token Plan ones, `GetSubscriptionStats`,
   `ListSubscriptionSharedPackages`, `GetTokenPlanAccountDetail` and
   `GetOrganizationMemberSeatStats`, are subscription or organization
   level), and Alibaba's Personal Edition pages name only the console's My
   Subscriptions page for its usage. `bl usage token-plan` itself reads a
   console API (`/tokenplan/personal/api/v2/usage`) through the console
   login, not the OpenAPI. So an empty answer is reported on the card ("the
   AccessKey works, but Alibaba lists no Token Plan Team seat") and the next
   source is used; the Connect check refuses such a key rather than saying
   "Works". `native._display_connect` names what the card should
   suggest, and `agent-status --json` passes it on as the account's
   `connect`: `alibaba-cli` while bl is signed out, nothing while bl reads
   the plan, and `alibaba-accesskey` only when there is no bl and no key.
2. **`bl` (percentages).** Alibaba's own CLI (npm `bailian-cli`) has a
   documented command, `bl usage token-plan --output json`
   ([docs](https://www.alibabacloud.com/help/en/model-studio/cli/usage-quota)),
   which prints, per quota window, `per<N><Hour|Day|Week|Month>Percentage`
   (the used share, 0 to 1) and `...ResetTime` (Unix ms), plus
   `hasQuotaData`. When `bl_binary` is on the daemon's PATH, each read runs it
   and its windows become the seat's (blocked while one is used up, until its
   reset). It reads the plan of whoever signed it in on that machine
   (`bl auth login --oauth --console-site international`). If it fails, the
   turns decide, with a warning note. When bl says it has no login (its
   auth exit code, 3), the seat also carries `login: "alibaba-cli"`, and
   agent-desk's Spend tile offers a Sign in button that runs that login.
3. **OpenCode's turns and probes**, as above and below.

No Credit figure is ever estimated: Alibaba publishes no per-model Credit
prices.

**Credentials.** The daemon keeps the optional secrets (the OpenRouter
management key, the Alibaba AccessKey) as Keychain generic passwords, account
`$USER`. A write runs `/usr/bin/security -i` with the
`add-generic-password -U ...` command on stdin, so the secret never appears in
a command's arguments, then reads the item back. Secrets are limited to
letters, digits and `. _ ~ + / = -` (8 to 512 characters), which keeps the
stdin line from being split. They are never logged, and the API answers with
their last four characters only. See the API below.

**Probes.** While a `turns` seat is blocked by a quota failure, and only
then, agent-quotas asks it one minimal question to learn whether its quota
is back: a one-word prompt with `max_tokens` 1, no tools and no system
prompt, to the model `probe_model` names, else the configured model whose
name sounds lightest (`flash`, then `lite`, `mini`, `nano`, `turbo`,
`small`, `haiku`, `air`; then the shortest name). It posts to
`<baseURL>/chat/completions` (OpenAI-compatible), or `<baseURL>/messages`
when the provider's package is an Anthropic one. Schedule: the first probe
15 minutes after the failed turn, the second 30 minutes after the first,
then one an hour, at most one in flight per seat; since a seat is read every
`min_interval_s` (300 s), a probe goes out within that of its due time. The
schedule is kept in the snapshot (`native.probe`: the failed turn's id, the
count, the last probe's time, outcome and model), so a restart neither
repeats nor forgets it, and a new failure starts a new schedule. Outcomes:
a success (any 2xx) makes the seat `usable`, which auto-continue sees as it
sees any recovery; a quota refusal (HTTP 402, or a body saying
`insufficient_quota`, "quota has been exhausted", "exceeded your current
quota" and the like; a plain 429 rate limit is not one) keeps it `blocked`;
any other error keeps it `blocked`, is logged, and shows as a warning note.
Probing is on for every `turns` seat; `"probe": false` on a provider turns
it off. What a probe costs on Alibaba's Token Plan: a refused call is
blocked, not billed ("calls that consume Credits are blocked and are not
automatically converted to pay-as-you-go billing", [Token Plan usage
quota](https://www.alibabacloud.com/help/en/model-studio/token-plan-usage-quota));
a successful one draws a few input tokens and one output token's worth of
plan Credits, no money.

OpenCode's turns come from its database (`opencode.db`, table
`session_message`), read with the `sqlite3` command (the module uses the
standard library only) with `-readonly`, over the last `lookback_days`. A
turn failed on a limit when OpenCode 2 classed its error as
`provider.quota`, `provider.free-limit`, `provider.budget-limit`,
`provider.model-budget-limit`, `provider.go-limit`, `provider.chatgpt-limit`
or `provider.chatgpt-workspace-limit`, or its response body says
`insufficient_quota`. `provider.rate-limit` (a per-minute limit OpenCode
retries itself), aborted turns and other errors are no evidence either way.

## OpenAI API credit

`openai:api` is the API account (platform.openai.com), not a ChatGPT plan. It
exists while an admin key is found: `$OPENAI_ADMIN_KEY`, else the Keychain
item `openai.admin_keychain`. Read every 10 minutes, with GET requests only.

OpenAI documents no endpoint for the prepaid balance (checked 2026-12-25). Two
readings, in order:

1. **`GET /v1/dashboard/billing/credit_grants`**, the undocumented endpoint
   behind the billing page. Reports differ on which keys it accepts, so it is
   asked once per key and process; a refusal, or an answer of another shape,
   moves on to 2. Source `openai-credit-grants`; at $0 the verdict is `blocked`.
2. **The entered balance less the billed costs.** The owner enters the balance
   once (`POST /v1/credentials/openai-balance`); it is kept in
   `openai-balance.json` (0600) with its time and that UTC day's cost so far.
   What is left is the amount less `GET /v1/organization/costs` (daily UTC
   buckets) from that day on, plus that first cost. Source `openai-costs`. A
   top-up or an expiry is not reported, so at $0 the verdict is `unknown`, with
   a note to enter the new balance. Costs billed late for calls made before the
   entry are taken off too, so the figure errs low.

Until a balance is known there is no `credit`; `native._display_spend`, and
`spend` in `GET /v1/spend` and `agent-status --json`, give the spend alone
(`currency`, `spent_today`, `spent_week`, `spent_month`), and the dial shows the
month's.

The seat routes no agent. `agent-status` draws it as a prepaid dial and leaves
the section out, even when named, while no key is connected; `GET /v1/spend`
always lists it (`openai-api`), so that the dashboard can offer the key.

## Polling and back-off

One goroutine per account. The next poll is the earliest of:

- `last_success + min_interval` (per provider, configurable);
- for a blocked account, `blocked_until + grace` (grace 90 s), so a reset is
  seen within about a minute and auto-continue fires on time (this replaces the
  sleeping one-shot jobs of the old engines);
- for a blocked account that holds an unused reset (`saved_resets`, Codex's
  "Full reset" grants), `last_attempt + saved_reset_s` (60 s): the owner can
  spend the reset at any moment, and nothing announces it;
- a wake-up: a forced refresh, a hook kick, or a registration change.

Back-off: on HTTP 429 or a transport error the account waits
`max(Retry-After, 60 s * 2^(failures-1))`, capped at `backoff_max_s` (1800 s).
During back-off, readers get the cached snapshot with `stale: true` and the
reason; forced refreshes are refused with the back-off deadline instead of
reaching upstream. A Codex read that times out keeps the last windows the
same way, and `agent-status` says how old they are. A 401 or missing credential is not retried faster than
`min_interval`.

Antigravity's statusline cache is a local file written by agy's own hook, so
polling it costs nothing upstream; it is read every `min_interval` (60 s). The
slow path (`agy -p /usage`, 2 to 15 s, a full CLI start-up) is never scheduled;
it runs only on a forced refresh of that account or when the cache has nothing
for it and the account is signed in, at most once per `min_interval`.

An Antigravity account is signed in when its
`antigravity-cli/antigravity-oauth-token` is a non-empty file. On macOS, the
account in the default `~/.gemini` (normally `m`) also counts as signed in
when agy's keychain item exists. agy 1.5 tries the token file first and then
the keychain, even in file mode, so m keeps working after a keychain-mode run
has removed its file. The check runs `security find-generic-password -s gemini
-a antigravity` without `-w` or `-g`, so it never reads the secret. The item
is one per macOS user, not one per Gemini root, so other accounts ignore it.
Neither check opens a credential. Only exit 44 (no such item) means no
keychain sign-in; a lookup that times out (5 s, which a swapping Mac exceeds)
or fails otherwise leaves the sign-in `unknown`, and the read goes on to the
quota check rather than reporting the account signed out.

`agent-quotas agy-auth ACCOUNT` (or `--dir GEMINI_ROOT`) prints where that
sign-in is stored, `file-present`, `keychain`, `missing` or `unknown`, and
exits 0, 0, 1 or 1. It reads only local state and needs no daemon. The shell's agy helpers
(`agy-best`, `agy-acc-login`, the `agy-status` fallback) ask it, passing the
root they resolved, so this rule is written only in `agy.StoredAuth`. Where the
binary is missing or too old to know the command (exit 2), they fall back to
the token file alone.

Codex starts `codex app-server` per auth snapshot and asks for rate limits over
JSON-RPC, as `codex_status.py` does, including the refresh-token recovery from
`auth_backup_dir`. Account discovery (which `auth_<alias>.json` files exist,
which one `auth.json` matches) runs before every poll round of a Codex home.

A token the app-server refreshes inside its isolated copy is saved back
(`saveRefreshed`): a Codex refresh token works once, so dropping the refreshed
copy would leave the stored login holding a spent token, and the next process
to refresh from it would fail with "refresh token was already used". The copy
replaces the snapshot, and the live `auth.json` when it is the same login,
only where the file still holds the bytes the copy started from and both
name the same account.

**Priming** (`codex/prime.go`, daemon only). A Codex usage window starts its
clock at the account's first request after the previous one ended; until
then each read shows it at 0% with its reset a full window away, so an idle
account's reset keeps sliding later. After a read that shows such a window
(an account-wide `codex-*` window at 0% whose reset is within 3 minutes of a
full window away), the daemon sends the account one request ("Reply with OK",
`prime_model`, low effort) through `codex exec` in a temporary CODEX_HOME
holding only its login, saves any token refresh as above, and appends the
attempt and its tokens to `codex-primes.jsonl` in the state directory. An
account is primed at most every 30 minutes (2 hours after a failure).
`prime` is `all` (5h and weekly windows), `weekly` or `off`.
`agent-quotas codex-primes [--days N]` sums the log, splitting primes of the
5h window alone from those that started a weekly window. Priming never
delays a reset; measured on 2026-12-13, one prime cost 18,225 input and
5 output gpt-6-luna tokens and showed as 0% of the account's windows.

## Forced refresh (`deus`)

- API: `?refresh=1` on a read, or `POST /v1/refresh`. Only the accounts the
  request names are refreshed; a read of all accounts with `refresh=1`
  refreshes all.
- CLI: `--refresh`, or the environment variable `deusvult` being non-empty,
  which is what the shell's `deus` alias sets. So `deus agent-quotas status
  claude:work` refreshes exactly `claude:work`.
- Coalescing: concurrent forced refreshes of one account share one upstream
  call; the second caller waits for the first one's result.
- Floor: a forced refresh within `force_floor_s` (5 s) of the previous upstream
  attempt returns that attempt's result instead of calling again. A loop calling
  `deus` therefore reaches upstream at most once per floor.
- Back-off wins over force: a 429-backed-off account is not called early.
- Antigravity: a forced refresh runs the slow path, as `isDeus` did in
  `agy-status`.

## Socket API

HTTP/1.1 over the unix socket, JSON bodies. Nothing listens on TCP. The socket
file is 0600 inside a 0700 directory, so only the owner can connect; the
daemon also rejects a peer whose uid differs (`LOCAL_PEERCRED` on macOS,
`SO_PEERCRED` on Linux) where the platform allows reading it with the standard
library, and otherwise relies on the file modes.

Read endpoints:

- `GET /v1/health` → `{schema_version, pid, started_at, version, accounts: N}`
- `GET /v1/accounts[?id=ID&id=ID][&refresh=1][&provider=claude]` → document above
- `GET /v1/accounts/{id}[?refresh=1]` → `{schema_version, generated_at, account: Snapshot}`
- `GET /v1/transitions?since=EPOCH` → `{schema_version, transitions: [...]}`
- `GET /v1/continue` → every registration, Paseo and native, with its status;
  a Paseo registration whose agent failed on a temporary error also carries
  `transient: {message, resumes, cap, next_at?, stopped?}`
- `GET /v1/spend[?days=N]` (1 to 120, default 30) →
  `{schema_version, generated_at, days, since, timezone, source, error?,
  rows: [{date, provider, model, calls, cost, input_tokens, output_tokens,
  reasoning_tokens, cache_read_tokens, cache_write_tokens}], seats: [{id,
  name, label, verdict, credit, quota?, credentials?}]}`: OpenCode's calls
  summed per local day (`since` is the first), provider and model, from
  OpenCode's database (cached a minute), and every OpenCode seat's current
  credit. A seat's `quota` is its fullest plan window (`{label,
  used_percent, resets_at, text, source}`, `text` being the exact Credits
  when the seat API read them); `credentials` names the optional keys that
  show more of it (`openrouter-management`, `alibaba-accesskey`). `cost` is
  what OpenCode recorded per call: for OpenRouter the cost the API reported
  (it matches the key's `usage_daily`), 0 for a flat-rate plan, whose tokens
  are then the measure. Calls made outside OpenCode on this machine are not
  in it; the seats' `credit.spent_*` are account-wide. `sources: [{provider,
  source, from?, through?, note?}]` says where each provider's rows come
  from: `opencode-db`, or `openrouter-activity` when an OpenRouter management
  key is stored. Then OpenRouter's rows on the completed UTC days that
  `GET /api/v1/activity` covers (the last 30, `from` to `through`) are the
  whole account's, per model (its endpoints summed; `prompt_tokens` less
  `cached_tokens` as input, `completion_tokens` less `reasoning_tokens` as
  output); today and older days still come from OpenCode's records. The
  activity is cached 15 minutes; a failure to read it leaves OpenCode's rows
  and says why in `note`. The key is `$OPENROUTER_MANAGEMENT_KEY`, else the
  macOS Keychain generic password named by
  `opencode.openrouter_management_keychain` (default
  `agent-quotas.openrouter-management`; `-` reads none), read at each
  fetch and never logged. The daemon runs under launchd, which does not
  pass the shell's environment, so on a Mac the Keychain is the place.

Acting endpoints:

- `GET /v1/credentials` → `{schema_version, credentials: [{name, label,
  present, source: keychain|env, last4, keychain, fields: [{key, label,
  keychain_service, env}]}]}`: `openrouter-management` (field `key`) and
  `alibaba-accesskey` (fields `id`, `secret`). `keychain` is false off macOS:
  set the fields' `env` variables there.
- `POST /v1/credentials/{name}` `{"values": {"key": "…"}}` checks the secret
  with one read-only call (OpenRouter `GET /api/v1/activity`; Alibaba
  `GetSubscriptionSeatDetails`, which must list a seat with Credits) and
  stores it only if that succeeds, then
  re-reads the OpenCode seats and drops the cached activity → `{ok, message,
  credential}`. Refusals: 422 `invalid_key` (not a key's shape), 422
  `check_failed` (the provider's error, prefixed "Not saved:"), 501
  `no_keychain` (naming the environment variable to set instead).
- `DELETE /v1/credentials/{name}` removes the Keychain items → `{ok, credential}`.
  `openai-balance` is a setting behind the same three calls, so that a desk
  hands it to its hub like a key: its field is `plain`, its status carries the
  `value`, and it is kept in the state directory, not the Keychain.
- `POST /v1/refresh` `{"ids": ["claude:work"]}`
- `POST /v1/continue/check` `{"kind": "native", "scope": "claude-work"}` or
  `{"kind": "paseo", "path": "<registration file>"}` (empty: all): queue a check now
- `PUT /v1/holds` `{"holds": [{"account": "codex:cis", "until": "RFC 3339", "why": "..."}]}`
  replaces the set of held accounts (`until` omitted: held until the next
  set) → the set as `GET /v1/holds` returns it, with its `expires`. The
  Paseo engine treats a held account as having no room (step 7 below)
  though its verdict stays `usable`; native sessions, the keeper and every
  listing ignore holds, since they are the user's own sessions and views.
  A set lapses 5 minutes after it was sent, so a sender that stops releases
  its holds; an account a new set drops is checked at once. The accounts past
  their quota reserve (below) are held too, and listed with the others.
- `PUT /v1/reserve` `{"entries": [{"account": "codex:cis", "window": "weekly", "percent": 20, "until": "RFC 3339"}]}`
  replaces the quota reserve (see [Quota reserve](#quota-reserve)) → the
  document `GET /v1/reserve` returns: `entries`, `sent`, and `reached`, the
  accounts past their reserve with `why` and `until`.

The CLI implements `continue on|off` and hook marking locally,
so it has the caller's environment (session ids, `TMUX_PANE`). It writes the
registration files and then asks the daemon to check. Paseo also accepts
explicit agent IDs through `POST /v1/agents/{id}/auto-continue`. A daemon that is
down finds the registrations when it starts. There is no config-reload
endpoint: after editing the config, `agent-quotas restart`. It registers
the launchd job again rather than using `launchctl kickstart`: launchd keeps the
signature of the binary it registered and refuses an updated one (exit 78,
"spawn scheduled").

Errors are `{"error": "...", "code": "..."}` with a 4xx/5xx status.

## Compatibility outputs

The CLI keeps the old readers' outputs so consumers can switch by changing a
command name only:

- `agent-quotas claude-code-usage [--json] [--all] [--profile-label L] [--cloud-credit]`:
  the `build_json` object (or array with `--all`) of `claude_code_usage.py`, and
  its human report.
- `agent-quotas codex-status [--json] [--all|--no-all] [--full-pct N]`: the
  `codex_status.py` document (`authFiles`, `averageUsage` with
  `firstTimeToReset`) and its human report.
- `agent-quotas agy-status [--json] [--account A]`: the `agy-status --json`
  array and its human report. The shell's `agy-status` is a thin wrapper over
  it, so it also has what only the old zsh engine had:
  - `--flat`: one account's flat bucket array (`agy_status_json_p=y`), the
    account from `--account`, else `$AGY_ACCOUNT_ID`, else `m`. The reading's
    notes go to stderr; an account with an error, no sign-in or no buckets
    exits 1, since the array cannot say so.
  - `--cache-only`: reads the statusline caches in this process and never
    starts agy, even under `deus`; a missing cache, or one with nothing
    younger than `--max-age` seconds, is that account's error. The quota
    watchers use it with `--max-age 3600`. `--max-age` also works with
    `--direct`; the daemon always uses `statusline_max_age_s`.
  - `--credits`: after the human report, each signed-in account's
    pay-as-you-go balance from `agy -p /credits`. It has no cache, so it costs
    an agy start-up per account (in parallel), though no quota.
- `agent-quotas agy-auth ACCOUNT | --dir GEMINI_ROOT`: not a report but the
  sign-in check the shell's agy helpers share (see the Antigravity reader).
- `agent-quotas agent-status [--json] [--style radial|bars] [--graphics auto|yes|no] [claude codex agy opencode]`: the combined
  document `{generated_at, providers: [{agent, title, error, accounts}]}` that
  the control page reads, and the terminal report. The report's radial style
  (the default, `$agent_status_style`) draws a dial per account like the
  control page's (`internal/render/radial.go`): kitty images through Unicode
  placeholders where the terminal is kitty or Ghostty, or tmux in one with
  allow-passthrough on (`kitty.go`; `--graphics yes` when stdout is a pipe
  that reaches the terminal), Braille otherwise. Radial sections are as wide
  as their dials and packed side by side into rows as wide as the terminal
  (`packShelves` in `agentstatus.go`); with `--rows` (or `$agent_status_rows`,
  `$LINES`) the blank lines between rows go when the report would not
  otherwise leave a line for the next prompt. A golden dot in a dial's corner
  is an unused reset, the figure in it the full days until it expires, up to
  four, soonest first (`dots.go`). With no providers named it shows
  claude, codex, agy and opencode. The bars style ticks each bar
  at how much of its window has passed. An account is `{account,
  name, state, tier, source, email, error, login, windows, notes}`, plus
  `credit` (`{currency, total, used, remaining, spent_today, spent_week,
  spent_month}`) for a prepaid balance such as an OpenRouter seat's, which is
  then shown once, as that figure, rather than as a tier, a credits window and
  a note. A native row may name itself with `_display_name` (an OpenCode
  seat's label, "OpenRouter"); otherwise a label that differs from the
  account id gets an `[account]` suffix.

Each provider reader stores its legacy per-account row as the snapshot's
`native` field, so these subcommands assemble documents from snapshots without
re-reading upstream. Aggregates (Codex `averageUsage`) are computed in the
client from the rows. Golden tests compare each output to captured output of the
old tools on synthetic data.

When the daemon is not running, every read subcommand exits 3 with
`agent-quotas: daemon not running (start it with: agent-quotas install, or agent-quotas serve)`.
`--direct` performs a one-off in-process read instead (no cache, no
coalescing; meant for debugging and for the first run).

## Auto-continue

Two engines, both inside the daemon, both triggered the same way. Each has
a switch: `paseo.enabled` (default on; safe beside the old Python workers,
which take the same lock and record the same claim) and `native.enabled`
(default off, because the old armed tmux jobs would type a second
`Continue.`; turning it on is part of the cutover).

- an account transition from `blocked` (or `unknown` after `blocked`) to
  `usable`: check every registration bound to that account;
- daemon start-up: check every registration;
- a safety tick per registration (its `poll`, default 300 s, minimum 30 s);
- for an Antigravity agent waiting for quota, its registration's `wake_at`
  (see "Antigravity agents"); for an agent waiting to be resumed after a
  temporary provider error, the same `wake_at` at its resume's due time
  (see "Transient failures");
- an explicit check or a hook kick.

A check never blocks a quota poller. Paseo checks run independently, with
one check in flight per registration and the per-registration lock. All Paseo
CLI calls in the daemon, including keeper and HTTP calls, share a limit of
two running commands per resolved Paseo home.

### Paseo engine (port of `paseo_auto_continue.py`)

Registrations stay in
`${XDG_STATE_HOME:-~/.local/state}/agent-sessions/auto-continue-paseo/<hash16(home)>-<agent>.json`
with the same JSON fields (`version`, `enabled`, `home`, `agent_id`,
`binding`, `poll`, `status`, `registered_at`, `claimed_failure`) plus
`set_by` (`cli`, `api` or `default`). They use the same
`.lock` files taken with `flock`. Because both the old Python workers and the
daemon take that lock and record `claimed_failure` before sending, running both
during the cutover cannot send twice for one failed turn.

`paseo.default_auto_continue` (false by default) uses the periodic Paseo
listing to enable agents with real activity in the last 24 hours. Where
agent-desk applies its own inherited defaults (through the API above), leave
this off: it enables main agents whatever the desk's setting says. It skips
archived, internal and child agents and requires a supported seat. A default
decision can only be written once. It never overwrites a prior decision,
including `off` recorded before an agent was ever enabled. New cache-only
files have `set_by: null` for an undecided auto-continue policy. Older files
without `set_by` may represent an explicit opt-out, so the default leaves all
such files alone. Cache policy and auto-continue defaults are independent.

Scheduled checks read the exact agent's persisted JSON first and retry a
decode error once. A known running agent or a known state with no new quota
failure needs no CLI call. When a record cannot provide a status, a round
lazily shares one `paseo ls -g --json` per home to identify agents still
running. An absent row is inconclusive because global listings omit
archived and background agents. An apparent binding change, archival, or
new quota failure goes through the live check before changing the
registration or sending.

A timed-out check is retried after 20 s, then 40 s, doubling up to its normal
poll interval. The scheduler checks retry deadlines every five seconds.
It logs the first timeout in a streak. The same backoff applies when
Paseo cannot be started. The send path keeps its separate handling for
uncertain outcomes.

The live check retains the following guarantees:

1. Disabled registration: nothing.
2. Agent gone or archived: disable (`agent unavailable`).
3. Binding changed (provider resolves to another agent, profile, native home or
   launch configuration hash): disable (`provider changed; re-arm explicitly`).
4. Failure identity: `lastStatus` `error`/`closed` with a quota error text in
   `lastError` (digest of error, `lastUserMessageAt`, `attentionTimestamp`); or,
   for Claude and Codex agents that are `idle`/`closed`, the last turn in the
   provider transcript (Claude: last user/assistant entry is
   `isApiErrorMessage` with `error: "rate_limit"` or quota text, passing over a
   background task's `<task-notification>` that no `api-request` entry
   follows, which Claude Code files at the limit without starting a turn, and
   over a command that made no request (`/usage`);
   Codex: last root
   `task_complete` with a usage-limit error, rollout found through the UUIDv7
   day). Digests are byte-compatible with the Python ones, so an existing
   `claimed_failure` stays claimed. For Antigravity agents, see "Antigravity
   agents" below.
5. Pending permission, or no failure while not in error: waiting.
6. Failure already claimed: waiting for a new one. A keeper ping that fails
   on quota is marked handled without a resume.
7. Quota for that agent's own binding (Claude profile + model family; Codex
   active auth of that `CODEX_HOME`; Antigravity account + model, by
   `agy-best`'s rule over its pools) is read from the daemon store with a
   refresh if the snapshot is older than 60 s (subject to the floor and
   back-off). An account held through `PUT /v1/holds` counts as not
   usable. Not usable: waiting for quota recovery. Unknown (a failed or
   stale reading): the check is postponed and the registration left as it
   is, except for a Claude agent on an account that is not held whose own
   limit message gives a reset time ("resets 4:30pm (Europe/Berlin)") that
   passed at least 2 minutes ago: that counts as usable. A retry that still
   finds no room fails with a new message and a later time, so a wrong guess
   costs one request.
8. Re-inspect and re-read the stored record; if anything changed (status,
   permission, binding, failure identity), skip.
9. Record `claimed_failure` (atomic write, fsync) **before** sending.
10. `paseo send <id> <prompt> --behavior <PASEO_SEND_BEHAVIOR|steer> --home <home> --no-wait --json`,
    with Paseo marker variables removed from the environment. The prompt is
    `Continue.` for a main agent. A subagent (its record has
    `parentAgentId` or the `paseo.parent-agent-id` label) is told to
    re-coordinate first: message its parent with where it stopped and what it
    would do next, then wait for the answer. While it was stopped, the parent
    may have given its task to a replacement, done it itself or changed plans,
    and a child that simply continued would duplicate or undo that work. The
    parent is looked up in the same home first: when it is archived or has no
    record (deleted, or another daemon's agent), the child is told not to
    message it, since Paseo unarchives an agent a prompt is sent to, and to
    stop unless the work is clearly still wanted, telling the user either way.
    A Paseo agent started by an agent outside Paseo records no parent and is
    resumed as a main agent.
11. A failed or timed-out send disables the registration
    (`send uncertain; inspect agent and re-arm explicitly`).

A successfully completed turn needs no cleanup of its registration. The legacy
Python fallback checks quota failures too, but lacks the keeper-ping filter.

`stopped` and `stopped --usable` (the pickers' listing) are ported too, with
Antigravity quota read from the store instead of `agy-status`.

#### Antigravity agents

A provider whose `extends` chain reaches neither `claude` nor `codex` is an
Antigravity provider when its command is `agy` (or it is Paseo's
`antigravity`); its identity is agent `agy`, profile the account
(`AGY_ACCOUNT_ID`, default `m`) and native home agy's app data directory
(`--app_data_dir`, relative to `--gemini_dir`; else `<gemini dir>/antigravity-cli`).
Any other provider is still refused, except OpenCode's (next section).

#### OpenCode agents

A provider whose `extends` chain reaches Paseo's `opencode`, or whose command
is named `opencode…`, is an OpenCode provider: identity agent `opencode`,
profile `opencode`, native home OpenCode's data directory (the provider's
`XDG_DATA_HOME`/opencode, else `opencode.data_dir`). The binding hash leaves
out `shownModels` and `enabled`, so editing the model list does not disarm
agents. The seat is not part of the identity: it is the provider prefix of
the agent's model at each check (`quota` asks `opencode:<prefix>`).

OpenCode 2 ends a turn that hits a limit with an `idle` record whose
`outcome` is `failed` and whose error is one of the limit types above; Paseo
records the agent `idle` with no `lastError`. So for an idle or closed
OpenCode agent the engine reads the session Paseo persisted
(`persistence.sessionId`, checked against `^ses_[A-Za-z0-9]+$` before it
reaches SQL) from OpenCode's database: the newest `idle` or `assistant`
record, unless a newer `user` record shows a turn has started since. The
failure identity is a digest of the session, that record's id and the error
message.

agy-acp ends a turn that hits the account's quota with an ordinary reply,
`⚠ Individual quota reached. Please upgrade your subscription to increase your
limits. Resets in 2h19m26s.`, so Paseo records the agent `idle` with no
`lastError`, and agy's own transcript does not contain the notice either. The
failure is read from the end of Paseo's timeline instead (`paseo logs <id>
--tail 30 --json`): the last model output (a reply, reasoning, or a tool call
of the agent's own) is a reply whose first line opens with `⚠` and matches the
quota pattern. Messages sent to the agent after it are skipped, since a turn
one of them started hit the limit again or is still running. The identity is a
digest of the agent and the notice's `messageId`. "Resets in" plus the record's
`lastActivityAt` estimates the reset.

No account transition announces that reset: agy's account reading changes
only while some agy agent runs, and the account as a whole often stays usable
(other pools have room) while the agent's model is blocked. So a check that
finds the agent waiting for quota stores `wake_at`, the notice's reset plus
10 s, in the registration, and the scheduler checks it once at that time
rather than up to a safety tick later.

The answer is cached in `<registrations dir>/agy-stops.cache`, keyed by the
record's `lastActivityAt`: any new turn moves it, while Paseo closing an idle
agent does not. A `closed` agent gets only the cached answer, because reading
its timeline makes Paseo load the agent again, which starts agy (about 4 s, and
an error for an old session).

#### Transient failures

Besides quota failures, the Paseo engine resumes a turn that failed on a
temporary provider error, for every provider. `paseo.transient_resumes`
(default on) turns this off globally; a registration's own switch
(`continue off`) turns it off for the agent, as for quota resumes.

The message decides, not the status code: Alibaba Model Studio sends a
temporary download timeout as HTTP 400 `invalid_request_error`
(`An error occurred in model serving, error message is: [Temporary multimodal
download failure: timeout]`). `Transient(kind, text)` in
`internal/paseo/failure.go` says yes when the text matches `TransientError`
(model-serving errors, "temporary", timeouts, "overloaded", 529, "at
capacity", 500/502/503/504, "internal server error", "service unavailable",
"bad gateway", dropped streams, `ECONNRESET`, `ENOTFOUND`, "socket hang up",
"can't reach the API", "no response from API") or the provider's error kind is
a server one (Claude Code's `server_error`, `overloaded_error`, `api_error`;
Codex's `server_overloaded`). It says no for quota errors (their own path) and
whenever the text matches `NeverTransient`: authentication and login errors,
401/403, API keys, context too long, invalid parameters, unsupported content,
content policy refusals and flags, and a turn the user interrupted or
cancelled. The tests hold the real wordings each provider has produced.

Where a failure is read:

- Paseo's `lastError` on an `error` or `closed` agent, for every provider
  (Antigravity's only source). Identity: a digest of the text,
  `lastUserMessageAt` and `attentionTimestamp`.
- For an idle or closed Claude agent, the last user/assistant entry of its
  transcript when it is an API error entry (the same scan as the limit check).
- For Codex, the error of the last root `task_complete`.
- For OpenCode, the session's last turn when it `failed` with any error that
  is not a limit (an `aborted` turn is `interrupted`, never transient).

The count lives in the registration under `transient`: the failure's
identity, its short text, `resumes`, `failed_at`, `next_at` and the last
resume's `sent_at`, so a restart keeps it. A failure is resumed
`TransientBackoff` after the failed turn's `lastActivityAt` (1, 5, then 15
minutes for the first, second and third resume), with the prompt
`Continue. (The last turn failed on a temporary provider error: <first line,
at most 160 characters>.)`. A new failure on the turn a resume started (no
message reached the agent more than 120 s after the resume) continues the
count; a failure on a turn anything else started begins a new one. After
three resumes the agent is left stopped (status `temporary provider error
persisted after 3 resumes; left stopped`), so the desk shows it as stopped by
an error. An idle agent with no failed turn clears the count.

A failure older than six hours when the engine first sees it is not resumed
(the work may have moved on), and a failed keeper ping is not resumed. Before
sending, the engine inspects the agent again and gives up the round if its
status, binding or failure changed. As on the quota path, the claim is written
before the send, and a send that fails disables the registration. Until a
resume is due, the file-first screen answers polls without the Paseo CLI.

### Native engine (port of `agent-auto-continue.zsh` and the armed-job engine)

Registrations stay in `<agent-sessions>/auto-continue/<scope>/<agent>-<id>`
(tab-separated: agent, id, transcript, targets, registered-at) with the
`.blocked_at`, `.blocked-<agent>-<id>`, `.kicked` and `.fn_ran` dotfiles,
so existing registrations need no re-arming.

The old design armed a one-shot tmux job for the reset time and trusted it.
The daemon instead acts on the observed transition:

- Scope → account: `claude-<profile>` → `claude:<profile>`; `codex-<alias>` →
  `codex:<alias>`; `agy` → the first configured Antigravity account.
- Each check prunes registrations whose session is no longer live (from
  `live_list_command`, the `agent_session live-all` listing), as the watcher did.
- Blocked: the first blocked check writes `.blocked_at` (the activity
  reference). For Claude, which families are blocked is remembered per check.
- Usable after blocked, plus the continue grace (default 120 s after the
  observed reset, as `agent_usage_continue_grace_s`): the eligible
  registrations (activity gate: transcript modified within poll + slack before
  `.blocked_at`, or a hook mark, or no transcript to ask) of the families that
  were blocked are resumed, then `.blocked_at` and marks are cleared.
- Delivery per target kind, with the same re-checks: `tmux:<pane>` (pane alive,
  not dead, still hosting a live agent; `send-keys -l` text then `Enter`),
  `kitty:<id>` (window present in `kitty @ ls`; `send-text`), `codex:<thread>`
  (`codex queue --thread`), `claude-bg:<id>` (scratch tmux attach), and
  `frontmost` (Hammerspoon; only when idle and unlocked).
- Idle gate per target kind (`idle_min_s` per kind; default 0 except
  `frontmost` 600); an unreadable idle time holds back the targets that need it.
- Every unreachable or held-back target produces a notification naming it, and
  every delivery appends a line to the log.
- The configurable resume prompt asks for a brief reply if the work is already
  complete. Native delivery can reach a finished session because the activity
  gate uses transcript recency as well as any per-session hook mark.

Registration commands (`agent-quotas continue on|off|status|list`) inside a
Paseo agent register that agent with the Paseo engine. The agent is
`PASEO_AGENT_ID`, or, in an OpenCode agent's shell, which has none (Paseo
runs one OpenCode server for all of them), what `agent-desk whoami
--paseo-id` prints: agent-desk maps `OPENCODE_SESSION_ID` to the agent
through Paseo's records, and is the only place that lookup lives. Outside
Paseo they
register the native session from the same environment variables
the shell used (`CLAUDE_CODE_SESSION_ID`, `CLAUDE_CONFIG_DIR`, `CODEX_THREAD_ID`,
`CODEX_HOME`, `ANTIGRAVITY_CONVERSATION_ID`, `TMUX_PANE`). `agent-quotas hook
claude|agy [PANE]` reads the hook payload on stdin and kicks the daemon.

## Paused agents

A **paused** Paseo agent was stopped on purpose and is left alone until its
pause ends: the keeper neither pings nor compacts it (`plan` and `sendable`
answer "paused"), and the Paseo engine neither continues nor retries it
(status `paused; resumed when its pause ends`). This daemon runs every
automatic stop and resume of an agent; agent-desk shows pauses and starts
them on the user's behalf.

- **Store:** `<state dir>/pauses.json` (`internal/pause`), one record per
  agent: why (`user`, or `reserve` for the quota reserve), when, its seat,
  whether pausing interrupted a turn, and what ends it, exactly one of: a
  usage window's reset (`weekly` or `5h`, with the reset time it was due at),
  a fixed time, or (reserve) the account being clear again. The last 50
  ended pauses are kept with how they ended (`resumed`, `released`, `woken`,
  `gone`).
- **API:** `GET /v1/pauses`; `POST /v1/pauses` records the pause, then
  interrupts a running turn (`paseo agent stop`) unless `no_stop`; for an
  agent already paused it changes the end and keeps since when;
  `DELETE /v1/pauses/<id>` ends it, with `?resume=1` sending the resume
  prompt first.
- **CLI:** `agent-quotas pause AGENT_ID --window weekly|5h | --at TIME`,
  `unpause AGENT_ID [--no-resume]`, `pauses [--json]`.
- **End, checked every minute** (`cmd/agent-quotas/pausewatch.go`):
  - a person's message after the pause began, or a turn that is running when
    its time comes: `woken`, no prompt. A child's finish notice is not
    recorded as such a message, so an agent that got only that is resumed;
  - archived or deleted: `gone`;
  - the fixed time has passed: `resumed`;
  - the window reset: `resumed`, once the account has room for the agent's
    model (after 15 minutes also when its quota cannot be read). The reset is
    the reset time noted at the start passing, or that time jumping half an
    hour or more later with the window less full (an early reset). A pause
    that began while the quota could not be read gets its reset time from the
    next reading, and counts as reset when the window read then began after
    it. A `window` the account does not have is refused at the start.
  - `clear` (the reserve): the account the agent is on now has room, its
    reserve included, and auto-continue is on for the agent: `resumed`. With
    auto-continue off it stays paused, marked `waiting`, until someone
    resumes it.
  Until then, an agent that something other than a person woke (a child's
  finish notice, a schedule) is interrupted again once two checks in a row
  find its turn running; what woke it is in its conversation when it
  resumes. A turn left running with `no_stop` may finish first.
  A Codex agent whose login moved to another account since it was paused is
  restarted first (`paseo agent reload`), so that its process loads it.
  A resume prompt that could not be sent is tried again, after 20 s to 10
  minutes, unless the agent's record shows that it arrived.
- **Resume prompt:** with `paseo.desk_command` set (for example
  `agent-desk`), what `<desk_command> prompt resume <id> --why <why> --since
  <time> [--detail TEXT] [--because TEXT]` prints (the reserve's reason, and
  what ended the pause when nobody did by hand), which names the agent's desk nodes and parent; otherwise
  `Continue.` with when the pause was set and what ended it. A failing desk
  command sends nothing.

### Quota reserve

The last share of some accounts' quota, kept free for the user's own
sessions, which do not run through Paseo. The setting is agent-desk's
(`quota.reserve`); it sends the entries that count on this machine, and this
daemon acts on them (`cmd/agent-quotas/reserve.go`), once a minute and at once
when they change:

- **Entries.** `percent` (0 to 50) of an account's `window` is kept, of every
  window without one, until `until`. `<provider>:all` is every account of a
  provider. The first entry that matches counts, so the sender lists the most
  specific first. They are kept in `<state dir>/reserve.json`, so a restart
  of either program does not release the reserve, and lapse a day after the
  desk last sent them.
- **Reached.** An account-wide window used at least 100 minus its share,
  and not reset since the reading. An account within 5 points of its line is
  read again every minute, so a busy agent overshoots by little.
- **Past it,** the account is held, as by `PUT /v1/holds`, and the Paseo
  agents running on it are interrupted and paused (`why: reserve`, until
  `clear`). An agent the user paused that something woke is stopped again and
  keeps the user's pause.
- **CLI:** `agent-quotas reserve [--json]`.

## Unused resets

Codex and Claude sometimes grant a limit reset that the owner can spend when
they like. `agent-status` shows each as a golden dot, and `agent-quotas resets`
lists them.

- **Codex** reports its own (`rateLimitResetCredits`), and its app-server can
  spend one: `account/rateLimitResetCredit/consume`, wrapped by
  `codex.Reader.UseReset`. It cannot be undone, so it needs the reset's id
  (never "the next one") and runs only when the reading in the same session
  lists that id as available. The attempt's idempotency key is kept while its
  outcome is unknown, so a retry repeats the attempt. The account is read again
  afterwards, which lets rotation and auto-continue act on it.
- **Claude** shows and spends resets on claude.ai (Settings, Usage) and in
  Claude Code (`/limit-reset`). There is no documented call, and Anthropic
  answers the ones Claude Code uses only to Claude Code: any other caller reads
  `eligible: false`, reason `surface`. So `claude.limit_resets` is **off** by
  default. Turning it on is the owner's choice, because the reader then names
  itself Claude Code (`claude-cli/<the version in ~/.local/bin/claude>`), which
  can stop working and which Anthropic may object to. With it on:
  - the usage endpoint is asked with `?cedar_ember=1`, in the same request as
    ever, and the account's `resets` are what it lists (`resets_listed`), each
    with what it refills (`clears`: `session`, `weekly_all`, `weekly_scoped`,
    and `weekly_scoped_share` when the weekly window gets back only what that
    model family used, as with a Fable reset);
  - `claude.Reader.UseReset` reads the list again, and only if the reset is
    still there asks `GET /api/oauth/profile` for the organization and then
    `POST /api/organizations/<org>/reset_rate_limits` with the program, the
    reset's id and the attempt key as `request_id`. An answer it does not know,
    an error after sending, or `unavailable` counts as "may or may not have been
    used", and the retry repeats the same attempt.

  With it off, or while the endpoint lists nothing for the account, the owner
  enters one with `resets add claude:default --expires TIME`. It goes when it
  expires, on `resets remove ID`, or when a reading shows it was used: the
  weekly window empties while its reset time stays (`resets.Used`; a reset
  leaves the weekly day and time alone).
- **Files** in the state directory: `resets.json` (entered ones) and
  `resets-used.jsonl` (every attempt to use one: account, id, who asked,
  outcome).
- **Socket:** `GET /v1/resets` (`entered` ones, and `unused`: every
  account's, reported or entered), `POST /v1/resets` (`{account, title,
  expires_at}`), `DELETE /v1/resets/{id}`, `POST /v1/resets/use` (`{account,
  reset, by}`, answered with `{used, outcome, message}`). An account's snapshot
  has the entered ones as `resets`.
- **Who may use one:** `resets use` needs `--yes` and refuses to run in a
  coding agent's session. That stops an agent from doing it by mistake; it is
  no wall against a program running as the owner, which could call Codex itself.

## Keeper: cache policy for idle Paseo agents

The daemon is the one per-machine process that sends timed prompts to idle
agents: auto-continue, keepalive pings, and compaction before the prompt cache
expires. agent-desk shows and toggles the policy through this API and keeps the
history; it stores no policy of its own. The keeper ships **disabled**
(`keeper.enabled: false`): the read API still answers and cache operations refuse with `keeper_disabled`.
The Paseo auto-continue engine and its registration endpoint are independent
of the cache keeper switch.

Terms:

- **cache policy**, per Paseo agent: `off` (default), `compact` (compact once,
  shortly before the cache expires, if the context is big) or `warm` (keep the
  cache alive with pings while idle, up to the warm ceiling, then behave as
  `compact`).
- **keeper prompt**: a prompt the keeper sends: a ping (it starts with the
  marker below) or the raw `/compact`. A **keeper turn** is a turn started by
  a keeper prompt.
- **real activity**: the last model response of a turn that is not a keeper
  turn, or the last prompt of one if it has no response yet. Read from the
  provider transcript (Claude: the timestamp of the last assistant entry that
  is a real model call; Codex: the last `token_count` event of a root turn),
  attributing each response to the latest prompt before it. Without a readable
  transcript: Paseo's `lastActivityAt`, ignored when the last user message is
  one of the keeper's own sends (within 15 s of it); then the value the keeper
  last recorded (`cache.activity_at`). The source is exposed as
  `last_activity_source: transcript|paseo`. Paseo `updatedAt` is never used: it
  moves for titles, labels and attention.
- **cache activity**: the last model call of any kind (keeper turns included),
  a successful ping's send time, or a completed compaction, whichever is
  latest. Keeper pings and their replies count here, not as real activity.
- **TTL**: the provider's prompt-cache lifetime, from config
  (`keeper.ttl_seconds`, default `{"claude": 3600, "codex": 1800, "agy": 3600}`), with one
  exception: a Claude seat on **overage** (an account-wide window is at 100%
  while `extra_usage` is enabled and its spend limit is not reached) uses 300 s,
  Claude's cache lifetime on extra usage. Exposed as `ttl_reason: config|overage`.
  The 1 h Claude TTL for subscription seats is an assumption (Claude Code
  requests the 1 h cache on subscriptions); change `ttl_seconds` if that stops
  holding. Gemini's cache under agy is best effort: measured on agy
  transcripts, nearly every model call within 5 minutes of the previous one
  read the context from cache, about half after a 5 to 60 minute pause, and
  almost none after an hour. So `agy` uses 1 h for timing compaction, and the
  keeper refuses `warm` for agy agents: a ping is a full turn on the account's
  quota and would not keep that cache. OpenCode agents get no `warm` either: each ping is a full turn billed on a
pay-per-token or plan seat, and upstream cache lifetimes are
provider-specific, often minutes. Overage is informational in practice: an overage seat's verdict is
  `blocked`, so the keeper does not send to it.
- **cache expiry**: cache activity + TTL.
- **lead**: how long before expiry the keeper acts (`keeper.lead_seconds`,
  default 300).
- **big**: the context, read from the transcript (Claude: the last real model
  call's `input_tokens + cache_creation_input_tokens + cache_read_input_tokens`;
  Codex: the last `token_count`'s `last_token_usage.input_tokens`; agy: the
  last `PLANNER_RESPONSE`'s `input_tokens + cache_read_tokens` in
  `brain/<session>/.system_generated/logs/transcript_full.jsonl`), is at least
  `min_context_tokens` from `~/.compaction.yaml` (default 128000 when the file
  or key is absent). Unknown (no transcript, or a compaction since the last
  model call) means not big.
- **idle stretch**: the time from one real activity to the next.
- **warm ceiling**: `warm_until` = start of the idle stretch + `warm_hours`,
  where the start is the later of the real activity and the time `warm` was
  set. Every real turn re-arms it.
- **sendable**: Paseo status `idle` (not `running`, not `error`), no pending
  permission, not archived, the agent's seat not `blocked` in the store (an
  `unknown` seat is sendable: a ping that fails costs nothing and is not
  continued), no account-wide window at 98% or more (unless a Claude seat
  runs on extra usage: a send there would fail on the quota, and a failed
  compaction leaves the context as big as it was), no unclaimed quota-failed
  turn (that one belongs to auto-continue), no claimed one either unless the
  seat reads `usable`, and quiet: the agent's lock was not held by anyone else in
  the last `keeper.quiet_seconds` (60) and Paseo's `lastUserMessageAt` is not
  within that window. An agent Paseo has unloaded (`closed`) is not sendable
  for pings (reloading it to keep a cache warm costs more than it saves); it is
  for compaction.

### Phase

GET reports `cache.phase`, derived, never stored:

- `off`: policy `off`.
- `compact`: policy `compact`, set directly.
- `standby`: policy `compact`, set by standby.
- `warming`: policy `warm`, before `warm_until`.
- `dormant`: policy `warm`, at or after `warm_until`: behaves as `compact`
  until the next real turn re-arms warming. The policy is not rewritten.

### Storage

One file per agent per machine, the existing Paseo registration file
(`agent-sessions/auto-continue-paseo/<hash16(home)>-<agent>.json`), gains an
optional `cache` object. An agent with a cache policy but no auto-continue gets
a policy-only file with `"enabled": false`, `"set_by": null` and its
`binding`. `continue on|off` never removes `cache`; `keep set --cache off`
never touches auto-continue. Every write is under the same `.lock` (flock) as
auto-continue checks and sends.

```json
"cache": {
  "policy": "warm",
  "warm_hours": 6,
  "set_at": 1795028400, "set_by": "agent|desk|cli|default",
  "standby_at": null,
  "activity_at": 1795032000,
  "pings": {"since": 1795032000, "count": 2},
  "last_ping": {"at": 1795032000, "ok": true, "error": ""},
  "compaction": {
    "id": "c-7f3a2b", "reason": "policy|standby|manual",
    "state": "queued|sent|completed|failed|canceled",
    "requested_at": 0, "sent_at": 0, "finished_at": 0,
    "tokens_before": 210000, "tokens_after": 31000, "error": ""
  }
}
```

`activity_at` is the last real activity the keeper saw (the fallback above).
`pings.count` counts keeper pings since the real activity `pings.since`; it
restarts at 0 when real activity moves. `compaction` is the latest one only;
earlier ones are in the daemon log and the desk's history. `tokens_after` is
the context of the first real model call after the compaction, null until one
exists.

Only agents with a file are keeper targets (and so the only ones whose
`lock_path` exists).

### Scheduling

Each agent with a policy other than `off` has one **next action** and a time,
recomputed after every observation, policy change and send. Let `due` = cache
expiry − lead, and the **mode** at `due` be `warm` when the phase is `warming`
and `due` is before `warm_until`, else `compact`:

- mode `compact`: at `due`, if big and not compacted in this idle stretch:
  compact. Otherwise nothing (the cache is allowed to go cold).
- mode `warm`: at `due`, if big and not compacted in this idle stretch:
  compact (that also refreshes the cache); otherwise ping. So a big agent is
  compacted once, then pinged.
- A queued compaction is due at once.
- A real turn starts a new idle stretch: `warm_until`, "compacted in this
  stretch" and `pings_since_activity` all follow it.

The keeper observes each registered agent every 60 s from its Paseo record,
transcript and the quota store. A due action that passes the file checks also
needs a live `paseo inspect` under the registration lock. The keeper
recomputes the action and every send gate under the lock. A busy agent is
observed again at the next scheduled check. Once the cache expires, the
keeper skips that ping.

Compactions in flight are followed every 10 s. A record showing a running
turn postpones the CLI check until its status changes or the compaction
timeout expires. When multiple compactions for a home need checking, they
share one global listing for live status. Agents absent from that list may
need an individual inspect. An idle or closed agent's timeline still comes
from `paseo logs`. The keeper refreshes its agent directory and applies
configured defaults on startup and every five minutes, with one listing per
home.

Keeper observations run independently on a pool of eight workers. CLI
observation calls have a 30 s deadline, with 60 s for a listing. Timeout
streaks are logged once per agent check or per home listing. A retry starts
at 20 s and doubles up to the usual interval, which remains 10 s for
in-flight compactions. A send retains the CLI's 60 s timeout and the
handling for uncertain delivery.

### Sending and the marker

- Every ping starts with the marker **`[agent-quotas keepalive]`**. The marker
  is part of the API: agent-desk's prompt hook drops prompts that start with
  it (and the raw `/compact`) from its instruction log, and auto-continue keys
  on it. `keeper.ping_text` is configurable, one line; text without the marker
  gets the marker and a space prefixed. Default:
  `[agent-quotas keepalive] Automatic cache keepalive from agent-quotas, not the user: reply with one word and make no tool calls.`
- Ping: `paseo send <id> <ping text> --behavior steer --no-wait --json --home
  <home>`, Paseo marker variables removed. The agent is idle when it is sent,
  so the behaviour only matters in the race noted below
  (`keeper.send_behavior` overrides it; `queue` would turn the race into a
  separate turn after the running one).
- Compaction: `paseo send <id> /compact ...` the same way, the text unchanged.
- Residual race: Paseo has no "send only if idle". A turn that starts between
  the recheck and the send would receive the ping as a steer. Every sender that
  takes the lock (below) closes this; only senders that do not remain.
- **Pings and auto-continue:** a ping turn that fails on the quota is not a
  failed turn worth continuing. The Paseo engine recognises it from the
  transcript (the failed turn's prompt starts with the marker) or, without a
  transcript, from `cache.last_ping.at` within 15 s of the record's
  `lastUserMessageAt`, and marks it claimed without sending `Continue.`
  (status `keeper ping failed on quota; not continued`).

### Standby

`standby` ends warming at once and sticks: the policy becomes **`compact`**
(`set_by` the caller: `agent`, `desk` or `cli`; `standby_at` recorded), so a
big agent is compacted at its next expiry and nothing is sent after that.
Setting `warm` again leaves standby and starts a new ceiling from that moment.

### Compaction state

`state` moves `queued` → `sent` → `completed`, or ends `failed` / `canceled`:

- `queued`: requested, waiting until the agent is sendable.
- `sent`: recorded before `/compact` is sent (at most one send per request).
- `completed`: the agent is idle again and Paseo's timeline (`paseo logs
  --json --since <sent_at>`) shows a `compaction` item with status
  `completed`, or the transcript has a compaction since `sent_at` (agy writes
  only a `CHECKPOINT` entry; Paseo's ACP timeline shows nothing).
- `failed`: the send failed (`error`: the CLI's error), or no completion within
  `keeper.compaction_timeout_seconds` (1200) of `sent_at` (`error:
  "timeout"`), or the agent was archived (`error: "archived"`).
- `canceled`: the agent is idle again, the timeline since `sent_at` shows the
  turn happened, and no completed compaction (Claude's "Compaction canceled.",
  an interrupt, a Stop); or a newer request replaced a `queued` one (`error`
  names the newer id).

A compaction request while one is `sent` returns that one. A manual compaction
(`POST .../compact`) ignores `big`: the desk asked for it. A `queued`
compaction waits for the agent to become sendable for up to the same timeout,
then fails with `error: "not idle"`.

### API

Read (answered with the keeper disabled too, always from memory; see
"Serving reads from memory" below):

- `GET /v1/agents[?policy=warm|compact|off|any][&all=1][&home=DIR]` →
  `{schema_version, generated_at, keeper_enabled, [listed_at,] agents:
  [Agent]}`: every agent with a file (`policy` filters; `any` means not
  `off`), plus, with `all=1`, every agent the last `paseo ls` of that home
  listed, with the background agents and those in background workspaces
  (`--background`); the default cache policy and the default auto-continue
  apply only to what a plain `paseo ls` shows; `listed_at` (only with `all=1`) is when that listing ran, absent
  before the first.
- `GET /v1/agents/{id}[?home=DIR]` → `{schema_version, generated_at, agent: Agent}`.
  Returns 404 when Paseo does not know the agent.
- **Long-poll:** `GET /v1/agents/{id}?wait_compaction=<compaction id>&timeout=60`
  answers when that compaction is terminal (`completed|failed|canceled`) or on
  timeout (capped at 120 s), with the same document. Polling GET stays the
  fallback.

```json
{
  "id": "…", "home": "~/.paseo", "title": "…", "provider": "claude",
  "keeper_enabled": true, "auto_continue_engine_enabled": true,
  "status": "idle", "pending_permission": false, "archived": false,
  "last_activity_at": 1795032000, "last_activity_source": "transcript",
  "cache_activity_at": 1795032000,
  "context_tokens": 210000, "min_context_tokens": 128000, "big": true,
  "ttl_seconds": 3600, "ttl_reason": "config", "cache_expires_at": 1795035600,
  "seat": {"account": "claude:work", "verdict": "usable", "overage": false},
  "cache": { …the stored object…, "phase": "warming" },
  "warm_until": 1795053600,
  "pings_since_activity": 2,
  "sendable": {"ok": true, "reason": ""},
  "next_action": {"kind": "ping|compact|none", "at": 1795035300, "reason": "…"},
  "auto_continue": {"enabled": true, "status": "waiting for a quota-failed turn", "set_by": "cli"},
  "lock_path": "…/<hash16>-<agent>.lock",
  "observed_at": 1795035240
}
```

`observed_at` is when the data behind the document was read (null for an
agent known only from a registration or a listing and not observed yet).

`seat` is the account's verdict for Claude and Codex agents. For an
Antigravity agent (`agy:<account>`) it is the verdict for the agent's model,
by `agy-best`'s rule, and a blocked one carries `available_at`, the latest
reset among that model's empty pools; the account's own verdict can be usable
while a Gemini pool is empty, because the Claude/GPT pools still have room.

`cache_expires_at` is the keeper's estimate. The desk's cold-cache dialog can
show "idle longer than the TTL and big" from `cache_expires_at < now && big`.
Times are Unix seconds; unknown values are null.

Act:

- `POST /v1/agents/{id}/auto-continue[?home=DIR]` `{"enabled": true}` or
  `{"enabled": false}` records an API decision and returns the same envelope
  as `GET /v1/agents/{id}`. It preserves cache state and, for a repeated on
  with the same binding, preserves the claimed turn. Older registrations
  with no recorded source omit `auto_continue.set_by`. `"set_by"` names who
  decided (`api` when absent, or `agent`, `desk`, `cli`). `"set_by":
  "default"` records a default instead, such as agent-desk's inherited
  setting: it replaces only no decision or an earlier default, so it can
  follow a setting that changed, while a decision made for the agent stands;
  with `"reset": true` it replaces that decision too, and the agent follows
  the default again. A default that would change nothing, or turn off an
  agent with no registration, writes nothing.

Cache actions return 503 `keeper_disabled` while the keeper is disabled.

- `POST /v1/agents/{id}/policy` `{"cache": "off|compact|warm", "warm_hours": 6,
  "set_by": "agent|desk|cli"}` (`set_by` defaults to `desk`; `default` is
  reserved for the keeper) → the Agent.
  Creates a policy-only file when needed. 404 when Paseo does not know the
  agent.
- `POST /v1/agents/{id}/standby` `{"set_by": …}` → the Agent (policy
  `compact`).

  Both answer with the same envelope as `GET /v1/agents/{id}`, the agent
  observed right after the write (reusing the `paseo inspect` the request
  made to check the agent):

  ```json
  {"schema_version": 1, "generated_at": 1795035300.2,
   "agent": {"id": "…", "cache": {"policy": "compact", "standby_at": 1795035300.1,
             "phase": "standby", …}, "observed_at": 1795035300.2, …}}
  ```
- `POST /v1/agents/{id}/compact` → `{"compaction_id": "c-…", "state":
  "queued|sent|failed"}` (`failed` when the immediate send failed). An agent
  without a file gets one (policy `off`, `set_at` 0) to hold the compaction. The desk long-polls (or polls) `GET /v1/agents/{id}` until
  `cache.compaction.id` matches and `state` is terminal, then delivers. On
  `failed`/`canceled` the desk should still deliver (the message matters more
  than the compaction) and say so.

CLI (same calls, daemon required; the id defaults to this session's Paseo
agent, found as for `continue` above, and
`set_by` is `agent` then, else `cli`; `keep status` with no id at all lists
the agents with a file):
`agent-quotas keep status [id] [--all] [--json]`,
`keep set [id] --cache off|compact|warm [--warm-hours N]`,
`keep standby [id]`, `keep compact [id] [--wait]`.

Config (`keeper`): `enabled` (default **false** until the owner turns it on),
`default_policy` (default `off`; applied once, with `set_by: "default"`, to
agents whose policy was never set (no file, no `cache` object, or one created
only to hold a manual compaction, `set_at` 0), when the daemon first sees them,
and only to main agents that are not archived and had real activity in the
last 24 h; a subagent, one whose Paseo record has a `parentAgentId` or the
`paseo.parent-agent-id` label, is left to its parent, which sets its policy
explicitly if it wants one), `ttl_seconds`, `lead_seconds`, `quiet_seconds`,
`warm_hours`, `ping_text`, `send_behavior`, `compaction_timeout_seconds`.

### Serving reads from memory

Every GET answers from the keeper's memory, never from a per-request
recomputation: no `paseo inspect`, `paseo ls` or transcript scan runs inside a
GET. Measured on mb2 before this (23 agents with a file, about 380 Paseo
agents, a heavily loaded machine): `paseo inspect` took about 3 s per agent
and `paseo ls` about 4 s, so one agent's GET took 8 to 45 s and `all=1` up to
two minutes. From memory, a GET of 200 synthetic agents takes about 2 ms.

- **What is kept:** per agent, its last **observation** (the registration
  file, Paseo's stored record and, when one was made, `paseo inspect`, the
  transcript activity, the seat and the quota-failure check) and when it was
  made (`observed_at`); per Paseo home, the last `paseo ls`.
- **When it changes:** each observation (the 60 s rounds, the 10 s rounds for
  compactions in flight, the inspect before an action), each write the keeper
  makes (policy, standby, compaction request, ping and compaction records,
  bookkeeping), each listing (agents listed without a file are observed then,
  from files only; agents no longer listed and without a file are dropped).
  A registration that disappears leaves the file list at the next 10 s round.
- **What a read computes:** the derived fields only (phase, `warm_until`,
  `next_action`, `sendable`, `cache_expires_at`), from the kept observation
  and the time of the answer, with no I/O. So `next_action` and `phase` are
  current while the data behind them is as old as `observed_at` (at most about
  60 s for an agent with a file, 5 minutes for one only listed).
- **Start:** the daemon observes every registration from files before the
  first read is answered; reads wait for that at most 5 s, then answer with
  what is there (agents with a file not yet observed appear with
  `observed_at` null and no cache data, and only when no `policy` filter is
  given). `all=1` adds nothing until the first listing ends.
- **An agent never observed** (created since the last listing): its GET
  observes it once from its files (no external command) and keeps the result.
  When that takes more than 2 s the answer is 503 `not_observed`; ask again.
- **Long-poll** (`wait_compaction`) wakes on every keeper write, which
  updates memory first, and re-reads memory every 5 s otherwise.

### Other senders and the lock

The lock path is stable and documented: the registration file's path with
`.json` replaced by `.lock`, where `hash16(home)` is the first 16 hex digits of
SHA-256 of the JSON string of the Paseo home's absolute path (as today). It is
returned as `lock_path`, so callers need not compute it. Only agents with a
file are keeper targets, so a sender takes `lock_path` only when that file
exists; with no file there is nothing to race. Any process that sends to such
an agent (the desk's deliveries in particular) should take it with `flock`
(exclusive, short: only around the `paseo send`, which uses `--no-wait`). The
keeper takes the lock without waiting; finding it held counts as someone
else's send. It rechecks the agent under the lock and stays quiet for
`quiet_seconds` after anyone else's hold or send, so a ping or `/compact`
never lands right after a user message. That recheck re-reads the seat's
quota when the stored reading is more than a minute old, since a reading from
a few minutes ago can still say usable after the account has run out.

## launchd

`agent-quotas install` writes `~/Library/LaunchAgents/<label>.plist`
(label `io.github.nightmachinery.agent-quotas`; `RunAtLoad`, `KeepAlive`,
stdout/stderr to the state directory, `PATH` set to
include the directories of the binaries it calls) and bootstraps it with
`launchctl bootstrap gui/<uid>`. A LaunchAgent runs in the user's GUI session,
so the Keychain reads that failed over ssh succeed here, and ssh clients get
the answer from the socket. `agent-quotas uninstall` boots it out and removes
the plist. `--print` prints the plist instead.

With nobody logged in at the screen (a crash of the window server logs the
user out) launchd has no GUI domain. `install` then runs a copy of the job,
marked for background sessions, in `user/<uid>`; the job of the next login
stops that copy and takes over. The copy has a label of its own
(`...agent-quotas.background`): launchd does not load a login's job when the
background domain already has one of that label. The Keychain may be locked until then, so
Claude's readings can fail while Codex's work.

## Deviations recorded during the port

Each package's ported behaviour matches the old tool (golden tests compare
outputs byte for byte on synthetic data); the places where it deliberately
differs:

- Claude: the legacy row carries one extra key, `token_expires_at` (the human
  report's "token expired" line needs it). No relogin, no old response cache
  (`~/tmp/.claude-usage`): the daemon caches. HTTP 401/403 are plain errors,
  retried at the normal interval, not backed off like 429.
- Codex: `swap` is not ported (it rewrites `auth.json`; it stays in the old
  tool). Single-auth `--no-all` output names the active snapshot instead of
  `active`/`auth.json`. Tokens the app-server refreshes inside the isolated
  temporary home are saved back (see Codex above); the Python discarded them.
- Antigravity: the slow path runs unforced at most once per `slow_fallback_s`
  (an hour) for an account whose cache has nothing; a cached window whose reset
  has passed no longer blocks and marks the reading stale. Only agy's TUI
  writes the statusline cache, so agy run any other way (Paseo's `agy acp`,
  `agy -p`) spends quota while the cache stands still. When the account's
  `antigravity-cli/conversations` or `conversation_summaries.db` is newer than
  the cache's newest capture, a normal read takes the slow path instead, at
  most once per `active_refresh_s` (300 s; -1 turns it off). The slow path
  rewrites the cache, so that capture time spaces the runs; a failed run
  serves the old cache. `agy -p /usage` itself touches `conversations` while
  it runs, so the slow path stamps its reading when the run ends; stamped at
  the start, every run would look like use and start the next one. A slow read
  keeps each cached pool the run did not print, as a `cache` row, where the
  old tool showed only the run's rows, with one exception: /usage lists a
  model's own pool (Gemini 4 Argon) only while that model is in use, so a
  model pool an earlier run printed and this one leaves out is retired, from
  the cache and the report. The general pools, and pools only the statusline
  hook reports, are never retired. The daemon (never a command run by
  hand) also re-reads an account nobody uses: when its newest reading is
  older than `stale_refresh_s` (an hour; -1 turns it off), or a pool's reset
  has passed since that pool was read (one run, `blocked_grace_s` after the
  reset). A failed run waits a full interval. An account's `fetched_at`,
  and the age its report header shows, is its newest reading (the old tool
  showed the oldest); a window read over an hour before that newest one shows its own
  age on its line ("read 2d 14h ago"), in `status` and in `agy-status`. The
  old flat bucket array (`agy_status_json_p=y`) is not ported.
- Native engine: one extra dotfile, `.blocked-state` (the blocked groups and
  their resets, for per-family grace); an unreadable idle time or a failed
  live listing holds back rather than acts; scopes of a second Codex home are
  not modelled. Pickers, `agent-usage-auto-continue-at` and
  `agent-usage-reset-wait` stay in the shell.

## Migration

Per consumer, the exact change and the order are in the run's cutover plan
(outside this repository). In short: install the daemon, write the config,
verify `agent-quotas status` against the old readers, then switch the control
page command, then the shell readers to thin wrappers, then the auto-continue
entry points, and only then stop the old tmux watchers.
