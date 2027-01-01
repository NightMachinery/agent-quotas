# agent-quotas

One small daemon that knows how much quota every coding-agent account has
left (Claude Code subscription profiles, Codex auth snapshots, Antigravity
accounts, and the providers OpenCode uses, such as OpenRouter credits and
Alibaba's Token Plan), and resumes your agent sessions when the account they
were blocked on comes back.

Why you might want it:

- **One poller per account.** Status bars, shell reports, web panels and
  watchers all ask the daemon instead of the provider, so the Claude usage
  endpoint stops answering with HTTP 429.
- **Resumes on the event.** When an account goes from blocked to usable, the
  sessions registered on it get `Continue.`, once per failed turn, through
  Paseo, tmux, kitty or `codex queue`. Nothing per-session sleeps in tmux, so a
  reboot loses nothing: launchd starts the daemon again.
- **Pauses until a reset.** `agent-quotas pause AGENT_ID --window weekly`
  interrupts a Paseo agent and leaves it alone until its account's window
  resets (or until a time); then it is told to carry on.
- **No shell in the path.** One static Go binary, standard library only,
  reachable only through a 0600 unix socket. Nothing listens on TCP.

## Try it

```sh
go install github.com/NightMachinery/agent-quotas/cmd/agent-quotas@latest
agent-quotas config init        # proposes ~/.config/agent-quotas/config.json; review it
agent-quotas status --direct    # a one-off read without the daemon
agent-quotas install            # launchd agent (macOS): starts now and at login
agent-quotas status             # from the daemon's cache
deus agent-quotas status claude:work   # deusvult=y: force a fresh read of that account only
```

`agent-quotas spend` sums what OpenCode's calls cost per day, provider and
model (from OpenCode's own database; `--json` for the dashboard's plots).

Three optional keys show more. The easy way is the agent-desk dashboard: its
Spend page has a Connect button for each, which opens the page that creates
the key, has agent-quotas check it with one read-only call, and stores it in
the Keychain of the hub desk's machine, whichever desk you use (desks in
sync forward it there; with no hub, the desk's own machine). By hand, `-w` last with no value makes `security` prompt for
the secret, so it stays out of shell history and `ps`:

- **OpenRouter management key** (create one at
  openrouter.ai/settings/management-keys): OpenRouter's spend history covers
  the whole account, not only OpenCode's calls.

  ```sh
  security add-generic-password -U -s agent-quotas.openrouter-management -a "$USER" -w
  ```

- **Alibaba Cloud AccessKey** of a RAM user allowed only to read Token Plan
  seats: a Token Plan **Team Edition** seat shows its exact Credits (used,
  total, renewal). A Personal Edition plan has no AccessKey API (Alibaba
  shows its usage only in the console), so for it use the `bl` CLI below.
  In the international RAM console (ram.console.alibabacloud.com), create a
  user with OpenAPI access only and save its AccessKey; create a policy (JSON)
  allowing `modelstudio:GetSubscriptionSeatDetails` on `*` and grant it to the
  user. Then:

  ```sh
  security add-generic-password -U -s agent-quotas.alibaba-access-key-id -a "$USER" -w
  security add-generic-password -U -s agent-quotas.alibaba-access-key-secret -a "$USER" -w
  ```

  Without it, the plan's usage percentages come from Alibaba's CLI when it is
  installed and signed in (`npm install -g bailian-cli`, then
  `bl auth login --oauth --console-site international`, or the Sign in
  button on agent-desk's Spend page), and without that, a
  blocked plan is probed with a one-token request now and then until its quota
  is back.

- **OpenAI admin key** (an organization owner creates one at
  platform.openai.com/settings/organization/admin-keys; narrow it to reading
  usage where the page allows that): the seat `openai:api` shows the API
  credit left and the spend today, this week and this month. OpenAI documents
  no way to read the balance, so unless its billing endpoint accepts the key,
  enter the balance once ("Enter the balance" on agent-desk's Spend page) and
  again after a top-up; agent-quotas takes off what OpenAI bills from then on.

  ```sh
  security add-generic-password -U -s agent-quotas.openai-admin -a "$USER" -w
  ```

Off macOS there is no Keychain: set `OPENROUTER_MANAGEMENT_KEY`, `OPENAI_ADMIN_KEY`, or
`ALIBABA_CLOUD_ACCESS_KEY_ID` and `ALIBABA_CLOUD_ACCESS_KEY_SECRET`, in the
daemon's environment. Details: [docs/design.md](docs/design.md), "OpenCode
seats".

`agent-quotas status --json` is the versioned document other programs should
read. The old reports keep their shapes as subcommands, so a caller can switch
by changing the command name: `claude-code-usage`, `codex-status`,
`agy-status` and `agent-status` (each with `--json`).

`agent-quotas resets` lists the unused limit resets your accounts hold. Codex
reports its own; enter a Claude one with `agent-quotas resets add
claude:default --expires '2026-01-31 09:00'` to see it in `agent-status`.

Auto-continue:

```sh
agent-quotas continue on            # inside a Paseo agent or a Claude/Codex/agy session
agent-quotas continue status
agent-quotas continue list
agent-quotas continue off
agent-quotas continue stopped --usable   # Paseo agents stopped at a limit whose seat has room now
```

The Paseo engine is on by default; the native one (tmux, kitty, `codex queue`
delivery) is off until you set `"native": {"enabled": true}` in the config,
because it replaces the shell's armed jobs and both would type. Agent hooks
call `agent-quotas hook claude|codex|agy "$TMUX_PANE"` so a limit is noticed at
once rather than at the next poll.

With `"paseo": {"default_auto_continue": true}` in the config, the daemon enables
auto-continue for recently active main agents that have never had a decision.
This setting ships off. An explicit `continue off` opts the agent out. Leave it
on after finishing work. The Paseo engine resumes only the agent's own failed
turn and skips keeper pings.

It resumes two kinds of failed turn: a turn stopped by a usage limit, once the
agent's seat has room again, and a turn that failed on a temporary provider
error (a model-serving timeout, an overload, a 5xx, a dropped stream). It
resumes a temporary failure after 1, 5 and 15 minutes, at most three times,
then leaves the agent stopped. Login errors, a context that is too long,
refused requests and turns the user interrupted are never resumed.
`"paseo": {"transient_resumes": false}` turns the second kind off for every
agent; `continue off` turns both off for one. Native terminal resumes use recent
activity and can occasionally reach a session that already finished.

Keeper (cache policy for idle Paseo agents; ships disabled, turn it on with
`"keeper": {"enabled": true}` and `agent-quotas restart`):

```sh
agent-quotas keep status                 # this Paseo agent, or every agent with a file
agent-quotas keep set --cache warm       # ping while idle (up to warm_hours), compact big contexts
agent-quotas keep standby                # stop warming; compact once before the cache expires
agent-quotas keep compact --wait         # /compact now, wait for the result
```

Keepalive pings start with `[agent-quotas keepalive]`, so hooks and logs can
drop them, and a ping that fails on the quota is never auto-continued.

## Paseo plugin

On the host running agent-quotas, install the plugin from a checkout with
Paseo 0.15.4 or later. Enable plugins in Paseo first.

```sh
paseo plugin install /absolute/path/to/agent-quotas/paseo-plugin
```

Open an agent, then choose **Agent quotas** in the Command Center. The agent
panel shows the seat verdict, auto-continue status, cache phase and next
action. It also sets auto-continue and cache policy, puts the agent on
standby, or requests immediate compaction. Cache controls require the keeper.

The plugin reads the local Unix socket on the Paseo daemon host. For a custom
Paseo home, set `PASEO_HOME` in that daemon's environment. The socket follows
`AGENT_QUOTAS_SOCKET`, `AGENT_QUOTAS_STATE_DIR` and `XDG_STATE_HOME`.

## More

- [docs/design.md](docs/design.md): architecture, the socket API and JSON
  schema, polling and back-off, forced refresh, the auto-continue guarantees,
  the keeper's scheduling, marker and `/v1/agents` API, and how OpenCode seats
  are read (OpenRouter's API; for plans without a usage API, such as Alibaba's
  Token Plan, the outcomes of OpenCode's own turns).
