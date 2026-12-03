# Cartridges

A cartridge is an LLM CLI adapter plus its model. The orchestrator fires
every agent through the `cartridge.Cartridge` interface
(`internal/cartridge`): `Detect` says whether the CLI is installed and logged
in, `Run` starts one session for a `RunSpec` (prompts, workdir, model, tool
policy, limits) and streams `SessionEvent`s until a `Done` or `Error`.

**Claude Code**, **Cursor Agent**, **Agy**, **Codex**, **Kimi**, **Grok
Build**, **Junie**, **Hermes Agent** and **Kilo** ship as direct adapters,
alongside **dandelion** as the quota router (D-29, D-30, D-37, D-40).
A custom-command adapter remains planned. The interface,
registry and mock cartridge are adapter-agnostic, so a new adapter is one
package plus one registry line.

Parallel planning adds no provider-specific policy exception. Every
independent PO producer and the combined round's semantic plan judge use the
same `read_only` role policy and read-only `bd` shim. The judge classifies
candidates only; it cannot rewrite plans, dependencies, quota, or tracker
state, and the no-retry fallback does not widen tool access. Existing
provider route sets and adapter behavior are unchanged.

## Claude Code (`claude`)

Package `internal/cartridge/claude`. Registered under `claude`; configured by
`[cartridges.claude]` (`model`, `command`, `args`, `env`, see
[config.md](config.md)).

**Verified CLI version: `2.1.258 (Claude Code)`** (`claude --version`,
2026-09-02, `/home/<user>/.local/bin/claude`). Every flag below was checked
against `claude --help` and `claude -p --help` of that release, and the
fixtures in `testdata/claude/` were captured from it. Older releases are
refused below `2.0.0`; releases between 2.0.0 and 2.1.258 are untested.

### Invocation

```
claude -p --output-format stream-json --verbose \
       [--model M] [--append-system-prompt S] [--max-turns N] \
       --permission-mode dontAsk [--allowedTools …] [--disallowedTools …] \
       [--mcp-config <file> --strict-mcp-config] \
       <cartridges.claude.args…>
```

- cwd is `RunSpec.Workdir` (the agent's worktree).
- The **user prompt is written to stdin** (`claude -p` reads it when no
  positional prompt is given). It never appears in `argv`, so it has no
  length limit and cannot be mistaken for an option.
- The system prompt is appended with `--append-system-prompt`, keeping
  Claude Code's own system prompt (tool descriptions, CLAUDE.md discovery).
  Linux limits one argument to 128 KiB; vibes and rules files are capped at
  64 KiB each in config, so keep their number small.
- `--model` is `RunSpec.Model`, else `cartridges.claude.model`, else the
  CLI's default.
- `--max-turns` is passed only when `RunSpec.MaxTurns > 0`.
- `cartridges.claude.args` are appended **last**, so a user flag overrides
  the adapter's when both set the same option (Commander keeps the last
  occurrence). They are not applied to Detect's probes.
- Session persistence is left on so `claude --resume <Result.SessionID>`
  can reopen an agent's transcript; add `--no-session-persistence` to
  `args` to turn it off.
- `RunSpec.Timeout` becomes a process-group timeout; SIGTERM, then SIGKILL
  five seconds later. Cancelling the context or `Session.Kill` does the
  same.
- `--mcp-config` and `--strict-mcp-config` are passed only to a `browse`
  firing, which is the only kind that is given an MCP server; see
  [The browser of a `browse` firing](#the-browser-of-a-browse-firing).

### Verified flags

| Flag | In `claude --help` 2.1.258 | Used for |
|---|---|---|
| `-p, --print` | yes | non-interactive mode |
| `--output-format stream-json` | yes (`text`, `json`, `stream-json`) | one JSON object per line |
| `--verbose` | yes | required for stream-json to include every message |
| `--model <model>` | yes (alias or full name) | model selection |
| `--append-system-prompt <prompt>` | yes | role prompt, vibes, rules |
| `--max-turns <n>` | **not listed**, but accepted and enforced (fixture `error-max-turns.jsonl`) | turn cap |
| `--permission-mode <mode>` | yes: `acceptEdits`, `auto`, `bypassPermissions`, `manual`, `dontAsk`, `plan` | `dontAsk`: anything not pre-approved is denied without a prompt |
| `--allowedTools, --allowed-tools <tools…>` | yes, comma or space separated, permission-rule syntax such as `Bash(git log:*)` | pre-approve tools per policy |
| `--disallowedTools, --disallowed-tools <tools…>` | yes | remove editing tools; a removed tool is unavailable to the model and its subagents ("No such tool available") |
| `--tools <tools…>` | yes | not used (it re-shapes the built-in set and busted the prompt cache in testing; `--disallowedTools` is enough) |
| `--mcp-config <configs...>` | yes, checked against `claude --help` 2.1.325 on 2026-11-16: "Load MCP servers from JSON files or strings (space-separated)". It takes a list, so the adapter puts `--strict-mcp-config` straight after the one file to end it | the browser server of a `browse` firing |
| `--strict-mcp-config` | yes, same check: "Only use MCP servers from --mcp-config, ignoring all other MCP configurations" | a `browse` session has the browser server and none of the user's own |
| `--version` | yes | Detect |
| `auth status --json` | yes (`claude auth --help`) | Detect's auth probe, local, no network |

Also verified but not used: `--no-session-persistence`, `--max-budget-usd`,
`--include-partial-messages` (token-level deltas; the adapter emits one
`TextDelta` per text block instead), `--bare` (API-key only, drops OAuth, so
unusable for subscription users), `--restricted`, `--dangerously-skip-permissions`.

Running `claude` from inside another Claude Code session works, but the
adapter strips the parent session's markers anyway (see Environment).

### Tool policy mapping

All four policies run with `--permission-mode dontAsk`; `Read` is never
gated; `WebFetch`, `WebSearch` and any other prompting tool stay denied.

| `ToolPolicy` | Flags | Effect |
|---|---|---|
| `read_only` | `--allowedTools <ReadOnlyShell> --disallowedTools Edit,Write,MultiEdit,NotebookEdit` | Claude Code 2.1.258 offers `Glob` and `Grep` **only when `Bash` is disallowed** (compare the `tools` arrays in the `init` lines of `tool-disallowed.jsonl` and `shell-denied.jsonl`), so with a restricted `Bash` a planner explores with shell commands. `ReadOnlyShell` (`claude.ReadOnlyShell`) allows exactly `ls`, `pwd`, `tree`, `find`, `fd`, `cat`, `head`, `tail`, `wc`, `file`, `stat`, `grep`, `rg`, `ag`, `diff`, `git status`, `git log`, `git show`, `git diff`, `git branch`, `git ls-files`, `git blame`, `git rev-parse` and `bd` (each with any arguments); every other command is refused (fixture `shell-denied.jsonl`: `ls` ran, `touch` was denied, no file appeared). |
| `browse` | `--allowedTools <ReadOnlyShell>,<BrowserTools> --disallowedTools Edit,Write,MultiEdit,NotebookEdit,WebSearch,WebFetch,<BrowserWithheldTools> --mcp-config <file> --strict-mcp-config` | The UX steward looking at the running product. Everything `read_only` allows, plus thirteen tools of one browser MCP server that can visit one origin. No command beyond the read-only shell, no file-editing tool, no web search or fetch (`RunSpec.Web` is refused with this policy), and nothing that runs script in the page or uploads a file. The lists and the server are in [the next section](#the-browser-of-a-browse-firing). |
| `read_exec` | `--allowedTools Bash --disallowedTools Edit,Write,MultiEdit,NotebookEdit` | Testers can run builds and tests. A shell command can still write files; the policy is about which tools are offered and the worktree is disposable. |
| `read_write` | `--allowedTools Bash,Edit,Write,MultiEdit,NotebookEdit` | Engineers. |

**Decision (P5-09): `read_only` keeps the restricted `Bash` allow-list.**
The alternative was to drop the shell entirely —
`--disallowedTools Bash,Edit,Write,MultiEdit,NotebookEdit` — which buys back
Claude Code's own `Glob` and `Grep` tools. It was rejected: the product owner
is the only role `sc` fires under `read_only` (`agents.rolePolicy`), and its
job needs `bd` (through the read-only
shim, D-21) and `git log`/`git diff`/`git show` to see what the repository
has already done, none of which `Glob` and `Grep` can do. `grep`, `rg` and
`find` in the allow-list cover what the removed built-ins offered, so the
allow-list is a superset of the alternative for planning. Both mappings pass
the conformance `refuse` check (a write is refused under `read_only`), so the
suite does not decide it; the planning prompt does, and it now states that the
shell is an allow-list of read-only commands and that builds and tests will be
refused (P5-16). Production evidence (`signals_command`, D-32) does not widen
it: the cannon runs that command itself and hands the product owner its
output, so no error-tracker CLI, log tool or credential ever joins the
allow-list. `claude.ToolFlags` implements this mapping and
`claude.ReadOnlyShell` is the list; changing either without changing this
paragraph fails `TestDocs_MappingTableMatchesCode` and
`TestReadOnlyKeepsTheShellAllowList`.

### The browser of a `browse` firing

`browse` is the UX steward's policy; what the steward does with the browser,
and what a repository must provide for it, is
[ux-steward.md](ux-steward.md).

Claude Code has no browser of its own. For a `browse` firing sc hands it one
MCP server and a closed list of that server's tools, and nothing else
changes: the shell is still the read-only allow-list.

**The server.** The Playwright MCP server, npm `@playwright/mcp`, pinned to
the exact release `@playwright/mcp@0.0.84` (published 2026-10-31) and never
`latest`: the flags and the tool names below were read from that release.
The launcher is `RunSpec.Browser.Command`, which comes from the
`steward.browser_command` key: by default
`npx -y @playwright/mcp@0.0.84` (`config.DefaultBrowserCommand`); `-y`
answers npx's install question, which would otherwise be read from the pipe
the server speaks MCP on. The launcher carries no flags. sc appends its own
after it, last, where a repeated flag wins, so a replaced launcher still
gets every one of them (`cartridge.Browser.ServerArgs`):

| Flag | Value | Why |
|---|---|---|
| `--headless` | | no window; a run has no display |
| `--isolated` | | the server keeps the browser profile in memory and does not save it to disk |
| `--browser` | `chromium` | Playwright's own Chromium build from its cache, not whichever Chrome the machine has. The pinned release looks for it at `~/.cache/ms-playwright/chromium-1252`; when it is missing the server's first tool call fails and names the command that installs it, `npx @playwright/mcp install-browser chrome-for-testing` (give it the pinned version too). While the steward is on, `sc doctor` checks for the build on its `steward:chromium` row and prints the exact command |
| `--ignore-roots` | | the server takes its own working directory as its workspace, not the directory the CLI reports, which is the agent's worktree |
| `--no-webmcp` | | a page cannot register tools of its own with the server |
| `--block-service-workers` | | Playwright's request routing, which the origin allow-list is built on, does not see a request a service worker handles |
| `--snapshot-mode` | `none` | an action's reply carries no accessibility snapshot; the agent asks for one with the snapshot tool, which answers inline. The default saves a file per action and replies with a link the agent has no tool to follow |
| `--output-dir` | the screenshot directory | where an unnamed screenshot goes |
| `--viewport-size` | the first of `RunSpec.Browser.Viewports` | the size the browser starts at; the agent resizes to the others |
| `--allowed-origins` | the served origin | see below |
| `--proxy-server` | `http://127.0.0.1:9` | see below |
| `--proxy-bypass` | `<-loopback>,127.0.0.1:<port>` | see below |

The whole command is wrapped in `sh -c 'cd "$1" && shift && exec "$@"'`
with the screenshot directory as `$1`. The pinned server resolves a file
name the agent gives a screenshot against its working directory, not
against `--output-dir`, and it would otherwise inherit the working
directory of the CLI that starts it, which is the agent's worktree. The
wrapper puts the server in the screenshot directory instead, so a named
screenshot lands there and the server's own file check refuses any path
outside it. Paths are passed as arguments, never as shell text.

**One origin.** `RunSpec.Browser.Origin` must be exactly
`http://127.0.0.1:<port>` (`cartridge.Browser.Validate`): the allow-list
flag takes a semicolon-separated list and a wildcard port, so nothing
looser is accepted. Two independent layers hold the browser to it:

1. `--allowed-origins` makes the server abort every request the page or
   the agent starts for another origin. The server's own `--help` says this
   "does not serve as a security boundary and does not affect redirects",
   and it is right: with this flag alone, a redirect from the served app
   was followed to another loopback port and to a non-loopback address,
   and a WebSocket to either was opened.
2. `--proxy-server http://127.0.0.1:9` points Chromium's network stack at
   a proxy that does not exist, and `--proxy-bypass` exempts the served
   host and port and nothing else. `<-loopback>` comes first in that list
   on purpose: it cancels Chromium's built-in rule that loopback is never
   proxied, and the last matching rule wins, so the served port stays
   reachable and every other loopback port goes to the dead proxy with the
   rest of the world. This layer sees redirects and WebSockets.

Checked against the pinned release on 2026-11-16, with a second server on
another loopback port and a third on a non-loopback address of the same
machine: with both layers neither received a single request from direct
navigation, a `302` from the served app, an image, `fetch`, an iframe, a
WebSocket, a meta refresh, `location.href` or `window.open`; `file:` URLs
were refused by the server; a screenshot named `../x.png` or `/tmp/x.png`
was refused. `TestStewardLiveBrowserHoldsOneOrigin` repeats that check
against the real server, and `TestStewardLiveBrowserSnapshotsAndDialogs`
checks the two other things an audit leans on:

```
SC_BROWSER_LIVE=1 go test -run TestStewardLiveBrowser -v ./internal/cartridge/
```

They need `npx` and a Chromium, so they are skipped without the variable
and never run in CI. `SC_BROWSER_EXECUTABLE=<path to a chrome binary>` makes
them use a Chromium build other than the one the pinned release downloads.
Run them before raising `config.BrowserServerVersion`.

**Counting controls.** With `--snapshot-mode none` an action's reply
carries the page's URL and title and no snapshot, so the agent counts a
screen's controls from an explicit `browser_snapshot`. That call returns
the whole accessibility tree inline as YAML, not only what is in the
viewport: on a test page with six links, fourteen buttons in two nested
rows, a form, a table and one more button 4000 pixels below the fold, every
one of them was in the reply (checked 2026-11-16, the second test above).
`browser_snapshot` also takes `boxes: true`, which adds each element's
bounding box in CSS pixels, so a target's size and whether it is in the
first viewport can be measured rather than guessed.

**The config file.** `Run` writes `browser-mcp.json` (mode 0600) into
`RunSpec.Browser.ConfigDir`, which sc names under the run directory and
never inside the screenshot directory, and passes it with `--mcp-config`.
It holds one stdio server, `browser`, and is left in place afterwards as the
record of what the session was given. If it cannot be written the firing
does not start.

**The tools.** Claude Code names an MCP tool `mcp__<server>__<tool>`, so the
rules below are `mcp__browser__browser_navigate` and so on.

| | Tools of the pinned server |
|---|---|
| Allowed (`claude.BrowserTools`) | `browser_navigate`, `browser_navigate_back`, `browser_click`, `browser_hover`, `browser_type`, `browser_press_key`, `browser_select_option`, `browser_resize`, `browser_wait_for`, `browser_handle_dialog`, `browser_snapshot`, `browser_take_screenshot`, `browser_close` |
| Withheld (`claude.BrowserWithheldTools`) | `browser_evaluate` and `browser_run_code_unsafe` (arbitrary script), `browser_file_upload` and `browser_drop` (a file from the machine into the page), `browser_tabs`, `browser_drag`, `browser_fill_form`, `browser_find`, `browser_emulate_media`, `browser_console_messages`, `browser_network_requests`, `browser_network_request` |

Under `dontAsk` the allow-list alone is the boundary: a tool that is not on
it cannot be called, including one a later release of the server adds. The
withheld tools are named in `--disallowedTools` as well, which removes them
from the session so the model is never shown them, and puts them beyond an
allow rule in the user's own Claude Code settings, because a deny rule wins.
The pinned release has no tool that installs a browser; that is its
`install-browser` subcommand, which no session can reach. The two lists
together are the server's whole tool list, `testdata/browser/tools.txt`, and
`TestStewardBrowsePolicyClaudeFlags` fails when they are not.

One opt-in test starts the installed CLI with exactly these arguments and
reads the `init` line it prints first, then stops it:

```
SC_CLAUDE_LIVE=1 go test -run TestStewardLiveBrowseSession -v ./internal/cartridge/claude/
```

No model is called and nothing is spent: `ANTHROPIC_BASE_URL` points at a
port where nothing listens, and the `init` line comes before the first
request. It needs `npx`; it does not need a Chromium. Last run against
Claude Code 2.1.325 on 2026-11-16: `permissionMode` was `dontAsk`,
`mcp_servers` was the one server `browser` with status `connected`, and the
tools offered were the thirteen allowed browser tools, none of the withheld
ones, and no `Edit`, `Write`, `MultiEdit`, `NotebookEdit`, `WebSearch` or
`WebFetch`.

**Why answering a dialog is allowed.** While an `alert`, `confirm` or
`prompt` is open the pinned server refuses the snapshot, screenshot and key
tools ("does not handle the modal state"), navigating away does not clear
it, and `browser_close` does not return (checked 2026-11-16). Without
`browser_handle_dialog` the first `confirm` in a flow would end the
session's use of the browser. The tool accepts or dismisses the dialog and
can give a `prompt` its text; it runs no script and reads no file.

### Environment

The child gets only: `PATH`; `cartridge.DefaultInheritEnv()` (HOME, locale,
XDG, TLS and proxy variables); every `ANTHROPIC_*`, `CLAUDE_*`, `AWS_*`,
`GOOGLE_*` variable plus `CLOUD_ML_REGION`, `DISABLE_AUTOUPDATER`,
`DISABLE_TELEMETRY`, `DISABLE_ERROR_REPORTING`,
`DISABLE_NON_ESSENTIAL_MODEL_CALLS`, `MAX_THINKING_TOKENS`,
`BASH_DEFAULT_TIMEOUT_MS`, `BASH_MAX_TIMEOUT_MS`, `MCP_TIMEOUT` when set;
`DISABLE_AUTOUPDATER=1` (agents never self-update mid-run) and
`CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1` (a `claude -p` session ends when the
model stops calling tools, so a command moved into the background is never
waited for and the session ends with no result block; with this set the Bash
tool has no `run_in_background` and every command runs in the foreground);
`BASH_DEFAULT_TIMEOUT_MS=600000` and `BASH_MAX_TIMEOUT_MS=1800000` unless sc's
own environment sets them, so a long test suite fits in a foreground command;
`cartridges.claude.env`; `RunSpec.Env`. Every default can be overridden in
config.

Always dropped, even though they match `CLAUDE_*`: the markers a running
Claude Code session sets for its children (`CLAUDECODE`,
`CLAUDE_CODE_ENTRYPOINT`, `CLAUDE_CODE_SESSION_ID`,
`CLAUDE_CODE_CHILD_SESSION`, `CLAUDE_CODE_BRIDGE_SESSION_ID`,
`CLAUDE_CODE_EXECPATH`, `CLAUDE_CODE_SSE_PORT`, `CLAUDE_CODE_MESSAGING_*`,
`CLAUDE_PID`, `CLAUDE_EFFORT`). Without this an agent started from inside a
Claude Code session would attach to that session.

### Detect

1. `claude` (or `cartridges.claude.command`) must be on `PATH`, else
   `ErrNotInstalled`.
2. `claude --version` must succeed and report `>= 2.0.0`, else
   `ErrNotInstalled` with the version in `Status.Detail`.
3. `claude auth status --json` (local; fixture `auth-status.json`):
   `loggedIn: false` gives `AuthMissing` and `ErrAuth`; success gives
   `AuthOK` and a detail such as `logged in as user@example.com, max`. If
   the subcommand is missing or prints no JSON, `Auth` stays unknown and
   Detect succeeds; `Run` finds out.

### stream-json parsing

One JSON object per stdout line (`testdata/claude/*.jsonl`):

| Line | Handling |
|---|---|
| `system` / `init` | session id, model |
| `system` / `thinking_tokens` | ignored |
| `rate_limit_event` | remembered when `status` is not `allowed`; `resetsAt` becomes `Error.RetryAfter` if the run then fails |
| `assistant` | one line per content block, the message's `usage` repeated on each. `text` → `TextDelta`; `tool_use` → `ToolUse` (input rendered on one line: the command for Bash, the path for file tools, sorted `k=v` otherwise); `thinking` skipped. Usage is summed once per message id so a crash mid-run still reports what was consumed. |
| `user` | `tool_result` blocks → `ToolResult` named after the matching `tool_use`; `is_error` passed through; output cut at 4 KiB |
| `result` | terminal. `Result.Output` is its `result` field, else the last assistant text. `Usage` comes from its `usage` and `total_cost_usd` (`HasCost` true), `Turns` from `num_turns`, `SessionID` from `session_id`. |
| anything else, non-JSON lines | ignored; kept for error messages (the CLI prints `Client.listTools() called but …` on stdout after the result) |

### Error-kind mapping

`Classify` decides in this order: process cause → result line → stderr /
stray output → exit status.

| Signal | Kind |
|---|---|
| `RunSpec.Timeout` elapsed (`proc.ErrTimeout`) | `timeout` |
| `Session.Kill`, context cancelled | `killed` |
| result `api_error_status` 401, 403 | `auth` |
| result `api_error_status` 402 | `credits_exhausted` |
| result `api_error_status` 429, 503, 529 | `rate_limited` |
| result `api_error_status` other (404 unknown model, 400, 500) | `crash` |
| text containing `credit balance`, `insufficient credit`, `insufficient_quota`, `out of credits`, `purchase more`, `plans & billing`, `billing`, `payment required`, `spending limit`, `quota exceeded`, `extra usage` | `credits_exhausted` (cartridge is dead for the run, D-18) |
| text containing `not logged in`, `please run /login`, `please login`, `invalid api key`, `invalid x-api-key`, `authentication_error`, `authentication failed`, `invalid authentication`, `oauth token`, `token has expired`, `token expired`, `unauthorized`, `permission_error` | `auth` |
| text containing `rate_limit_error`, `rate limit`, `rate-limit`, `too many requests`, `overloaded_error`, `overloaded`, `usage limit`, `hit your limit`, `limit reached`, `try again later` | `rate_limited` (back off; `RetryAfter` from the last rejected `rate_limit_event`) |
| a rejected `rate_limit_event` and no other match | `rate_limited` |
| result `subtype` `error_max_turns`, `error_max_budget_usd`, `error_during_execution`, any other `error_*`, or `is_error` with nothing matched | `crash` (retryable; nothing is wrong with the cartridge) |
| non-zero exit, no result line, nothing matched on stderr | `crash` |
| zero exit without a result line | `crash` ("without a result line") |
| binary missing at start | `not_installed` |

"Text" is the result line's `errors[]` joined, else its `result`, plus the
last assistant text and stderr. Matching is case-insensitive substring in
table order: credits phrases are checked before rate-limit phrases because
billing messages mention limits too. The table lives in `claude.TextRules`
and `claude.KindForStatus`.

Observed live (fixtures): 404 unknown model → `crash`; `error_max_turns` →
`crash`. The auth, rate-limit and credits phrases come from Claude Code's
own messages and the Anthropic API error types (`authentication_error`,
`permission_error`, `rate_limit_error`, `overloaded_error`,
`invalid_request_error` with "credit balance is too low"); they were not
reproducible on a logged-in account with credits, so extend `TextRules`
when a new phrasing shows up in a run log.

### Fixtures

See `testdata/claude/README.md` for what each file shows and the exact
commands that produced it. Unit tests replay them through a fake `claude`
on `PATH` (`internal/testutil.FakeBin`) and never call the real CLI.
`TestDocs_MappingTableMatchesCode` fails when this document stops
mentioning a flag, a `TextRules` phrase, a read-only shell command or a
dropped session marker, so update both together.

One opt-in smoke test fires the installed CLI for real (Detect, then one
`claude-haiku-4-5-20251001` turn asking for "PONG"; a fraction of a cent):

```
SC_CLAUDE_LIVE=1 go test -run TestLive -v ./internal/cartridge/claude/
```

It is skipped without the variable and never runs in CI. Last run against
2.1.258 on 2026-09-02: Detect reported `Auth:ok`, the session ended with
`Done`, 10 input / 72 output tokens, about 3 s. Running it from inside a
Claude Code session works because the adapter drops the parent session's
markers.

## Cursor Agent (`cursor`)

Package `internal/cartridge/cursor` (D-29). Registered under `cursor`;
configured by `[cartridges.cursor]` (`model`, `command`, `args`, `env`). The
binary is `cursor-agent` unless `command` names another; the CLI also
installs itself as `agent`, a name too generic to look up, and `cursor` is
the IDE, not the CLI.

**Verified CLI version: `2026.09.28-64d2043`** (`cursor-agent --version`,
2026-09-29). Every flag below was checked against `cursor-agent --help` of
that release and the fixtures in `testdata/cursor/` were captured from it.
The CLI is versioned by date: releases below `2026.8.0` are refused, and
releases between that and the verified one are untested.

The usual reason to configure it is a per-role split, for example engineers
and testers on Cursor's `auto` model while the product owner stays on
Claude:

```toml
[cartridges.cursor]
model = 'auto'

[roles.engineer]
cartridge = "cursor"

[roles.tester]
cartridge = "cursor"
```

A firing on a cartridge other than the run's active one never inherits the
active cartridge's model: without a `roles.<role>.model` it gets the model of
its own `[cartridges.<name>]` table (so `auto` above, never Claude's
`sonnet`).

### Invocation

```
cursor-agent -p --output-format stream-json --force --trust --sandbox disabled \
             --workspace <workdir> [--model M] [configured args…]   < prompt
```

| Flag | Why |
|---|---|
| `-p` | print mode: one headless session, then exit |
| `--output-format stream-json` | one JSON object per line (see parsing below) |
| `--force` | run every tool call without asking; a prompt on a headless agent is a hang |
| `--trust` | trust the workspace without the first-run prompt |
| `--sandbox` `disabled` | the check command needs node_modules, browsers and the network |
| `--workspace` | the agent's working directory (also the process's `cwd`) |
| `--model` | `RunSpec.Model`, else `[cartridges.cursor] model`; omitted when both are empty (the CLI's default) |
| `--version` | Detect's version probe |
| `status` | Detect's auth probe: `✓ Logged in as <email>` or `Not logged in` |

There is no system-prompt flag, so the system prompt is written to stdin
ahead of the prompt, divided by a `---` line. There is no turn cap either:
`RunSpec.MaxTurns` is ignored, and `RunSpec.Timeout` is what bounds a
session. `RunSpec.Web` adds nothing, because the CLI's own web tool is always
available.

### Tool policy

The CLI has **no per-invocation tool controls**: its permission rules live
in the user's `cli-config.json`, shared by every session, and `--force`
approves anything not denied there. The adapter therefore does not implement
`agents.ToolPolicyEnforcer`, and `agents.EnforcementFor` resolves it as:

| `ToolPolicy` | Who gets it | How it is held |
|---|---|---|
| `read_write` | engineers | nothing to restrict (`none`) |
| `read_exec` | testers | the supervisor fires the session in a throwaway copy of the worktree (`copied_worktree`, P6-20) and deletes it afterwards |
| `read_only` | product owner | the same copy; a product owner fired without a worktree (planning, arbitration) is **refused**, so keep the PO on a cartridge with native controls |
| `browse` | UX steward | **refused** (`cartridge.ErrBrowseUnsupported`): a copy of the worktree neither gives the session a browser nor keeps one to a single origin, so there is nothing to degrade to. `agents.EnforcementFor` refuses it for every adapter without tool controls, and `Run` refuses it too |

The copy has no `.git` (P6-30 tells the agent so), so git commands fail and
a tool that diffs against a base (such as a quality gate's changed-files
scope) sees no changes in it. The copy also includes `node_modules` and
other build output: on PandaJump that is about 330 MB per tester firing. The
orchestrator's own check before delivery still runs in the real worktree.

### Environment

The child sees `PATH`, `cartridge.DefaultInheritEnv` (which carries `HOME`
and the XDG directories the stored login lives under), every `CURSOR_*`
variable (`CURSOR_API_KEY`, `CURSOR_API_ENDPOINT`, `CURSOR_CONFIG_DIR`, …),
the configured env and the `RunSpec` env. The markers a running Cursor
session sets for its own commands are dropped: `CURSOR_AGENT`,
`CURSOR_AGENT_CHAT_ID`, `CURSOR_CONVERSATION_ID`, `CURSOR_AGENT_SOCKET`,
`CURSOR_AGENT_WORKER_ID`.

**Long commands.** The model chooses a timeout for each shell call (30 s
by default, longer when it expects a slow command). When a command outlives
it, the CLI moves it to the background and tells the model, and print mode
**waits** for backgrounded commands: the model is woken when one finishes
and carries on (fixture `background-shell.jsonl`). Unlike Claude Code
(P2-15), nothing has to be switched off, so the adapter sets no extra
environment. A backgrounded result is shown in the transcript as
`(moved to the background: …)`.

### stream-json parsing

| Line | Becomes |
|---|---|
| `system`/`init` | session id and model |
| `user`, `thinking`, `system`/`task_notification` | nothing |
| `tool_call`/`started` | `ToolUse`; the name comes from the single `<kind>ToolCall` key (`shellToolCall` → `Shell`), the input is the command, pattern or path |
| `tool_call`/`completed` | `ToolResult`; `result.success` is the output, `result.failure` (or a non-zero `exitCode`) is an error result |
| `assistant` | `TextDelta` for each text segment |
| `result` | the terminal line: session id and `usage` (`inputTokens`, `outputTokens`, `cacheReadTokens`, `cacheWriteTokens`). The CLI reports no cost, so `max_cost_usd` never trips for this cartridge |

`Result.Output` is the assistant text after the last tool call, segments
joined by blank lines. The `result` line's own `result` field is not used,
because it glues every segment of the session together with no separator,
which breaks a fenced `sc-result` block that opens a segment.

### Error-kind mapping

Precedence, as `cursor.Classify` implements it: the process cause (timeout,
kill) → a `result` line (success unless `is_error` or a subtype other than
`success`; a failing one by its text, else `crash`) → a non-zero exit with
no result line, by stderr text, else `crash` → a zero exit with no result
line is a `crash`. Text is matched case-insensitively, in this order:

| Needle | Kind |
|---|---|
| `insufficient credit`, `out of credits`, `payment required`, `spending limit`, `quota exceeded`, `billing` | `credits_exhausted` |
| `authentication required`, `not logged in`, `agent login`, `invalid api key`, `unauthorized`, `unauthenticated`, `token expired` | `auth` |
| `rate limit`, `rate-limit`, `resource_exhausted`, `too many requests`, `overloaded`, `usage limit`, `hit your limit`, `try again later` | `rate_limited` |

An unknown model exits 1 with `Cannot use this model: …` on stderr and is a
`crash` (fixture `unknown-model.stderr`); a missing login exits 1 with
`Error: Authentication required. Please run 'agent login' first, …` and is
`auth` (fixture `logged-out.stderr`).

### Fixtures

`testdata/cursor/`, listed with the commands that produced them in its
`README.md`. The unit tests replay them through a fake `cursor-agent`
(`testutil.FakeBin`); `SC_CURSOR_LIVE=1 go test -run TestLive
./internal/cartridge/cursor/` fires the real CLI once on `auto`.

## Additional CLI adapters

The directly configurable names are `claude`, `cursor`, `dandelion`, `agy`,
`codex`, `kimi`, `grok`, `junie`, `hermes` and `kilo`. The newer adapters
share the same `RunSpec`, streaming and error contracts, but deliberately
expose only the policies their native controls can hold:

| Cartridge | Policies | Prompt transport, native controls and isolation |
|---|---|---|
| `agy` | `read_write` | Print-mode JSON. Prompts over 96 KiB go verbatim into a mode-0600 file in the worktree and are replaced by a short read instruction; the file is removed on every exit path. `read_only` is not offered after the failed live enforcement canary; `read_exec` is not supported. |
| `codex` | `read_exec`, `read_write` | `codex exec --json` with the prompt on stdin. `read_exec` uses the native read-only sandbox, which still permits shell and is therefore not `read_only`; `read_write` uses workspace-write. Additional Codex accounts routed through Dandelion reuse this driver with their own `CODEX_HOME`. |
| `kimi` | `read_exec`, `read_write` | Kimi Code 2.3.1. Each firing gets a private Markdown profile and staged prompt file with native tool/subagent limits. Inputs beyond the argv budget stay in a workdir-private mode-0600 file loaded through Kimi's native Read tool; every file is removed on every path. `read_only` is unavailable. |
| `grok` | `read_exec`, `read_write` | Grok Build streams JSON with a temporary prompt file, an embedded agent, native tool controls and no subagents. Optional web access follows `RunSpec.Web`. `read_only` fails closed because the installed CLI could not prove a closed shell allowlist. Timeout, cancellation and kill clean up the process group and descendants, and the prompt file is always removed. |
| `junie` | `read_write` | Non-interactive `--task` JSON. Prompts over 32 KiB go to a private project-local file and are replaced by a read instruction. User/project configuration and extensions are isolated; timeout, cancellation and kill use process-group and tagged-descendant cleanup, never gateway lifecycle commands. |
| `hermes` | `read_exec`, `read_write` | `hermes chat --oneshot --format stream-json` reads the joined prompt through `--query-file -`. `read_exec` enables only terminal tools; `read_write` adds file tools. Every firing gets fresh temporary `HERMES_HOME` and `HOME` directories, removed after exit, start failure, timeout, cancellation or kill. The explicitly shared Nous auth store is the only isolation exception; the adapter links but never reads its contents. |
| `kilo` | `read_exec`, `read_write` | Kilo CLI 7.5.6: `kilo run … --pure --auto --format json --agent sc --dir <workdir>`, with the complete combined prompt on stdin. `read_exec` allows Bash and denies edits; `read_write` allows edits. Tasks and unrequested web tools are denied. `read_only` is refused because Bash is not a read-only execution boundary. |

These adapters use the common process runner for cancellation and descendant
cleanup. Restricted policies mean native enforcement only; none is silently
approximated by an unrestricted session.

None of them serves `browse`. sc can hand a browser, and a closed list of
its tools, only to Claude Code, so `agy`, `codex`, `cursor`, `grok`,
`junie`, `hermes`, `kilo` and `kimi` each refuse the policy with an error
wrapping `cartridge.ErrBrowseUnsupported`
(`<adapter>: browse is unavailable: sc can give a browser only to Claude Code`),
from `ToolPolicyEnforcement` where the adapter has one and from `Run`,
before any process is started. `TestStewardBrowseRefusedByOtherAdapters`
builds every name in `config.KnownCartridges` and holds them to it.

Every Kilo child gets `KILO_NO_DAEMON=1`, `KILO_DISABLE_PROJECT_CONFIG=1` and
`KILO_DISABLE_AUTOUPDATE=1`. Its private `sc` agent is generated in memory and
passed through `KILO_CONFIG_CONTENT`, not written as project configuration.
Configured arguments precede these mandatory invocation controls. `Detect`
checks the local binary and version; authentication is established by the
firing rather than claimed from a profile probe. See
[config.md](config.md#keys) for a direct `[cartridges.kilo]` example.

At the CLI argument boundary, the pinned Dandelion model
`deepseek/deepseek-v4.1-flash-1017` is normalized to
`kilo/deepseek/deepseek-v4.1-flash-1017`. Already-qualified and direct custom
IDs are unchanged, while `RunSpec.Model` and the Dandelion launch log retain
the unqualified route model. Real direct checks exercised balance-gated echo,
structured output, native file creation, large-prompt stdin, and timeout/kill
cleanup without a daemon. Delegated checks exercised fresh profiles before
every launch, below-allowance cost, native `read_exec`/`read_write` behavior,
and fail-closed rerouting after injected profile failure or an at-floor
balance. `read_only` stays Claude-only. The
final live balance was `31.232105 USD`, rendered as `balance $31.23` exactly
once with no synthetic gauge and with Kilo visible in `usage only` with zero
windows; literal `$` is normalized to `USD` at the dashboard API boundary.

## Dandelion (`dandelion`)

Package `internal/cartridge/dandelion` (D-30, D-37, D-40). Registered under
`dandelion`; configured by `[cartridges.dandelion]` (`model`, `command`,
`args`, `env`). The binary is `dandelion` unless `command` names another.

dandelion is a quota router: `dandelion route` prints the subscription to
use right now and `dandelion route --high` the strongest model that still
has quota, as one line `<model>[ <effort>] <account>` (for example
`claude-fable-5-1 max acct-a`). The cartridge asks it before every firing and
then runs the session through the adapter registered for that account's
driver. One cartridge name therefore stands for several accounts; the
trade-offs that follow are recorded in D-30, D-37 and D-40.

```toml
[cartridges.dandelion]
model = "high"      # "dandelion route --high"; "standard" or empty: "dandelion route"
```

```sh
sc cartridge --add dandelion --model high
```

`model` selects the router's mode: any value but `high`, `standard` or empty
is a config error. A per-role `standard` or `high` overrides that mode for one
firing, with case and whitespace tolerated; empty, other and legacy values
fall back to the configured Dandelion mode. **The real routed model still
replaces `RunSpec.Model` for the delegated CLI**, so a role model is a route
mode selector, not a pinned model. `args` are appended to the `dandelion route`
call only (never to `dandelion accounts --json`); `env` is set on both router
calls and on the delegated CLI.

Role models are effective configuration rather than `ConfigSnapshot` fields.
On an ordinary resume, the active cartridge and its default model/mode stay
frozen, while current repo role-model changes apply on the next resume.

### Account discovery (`accounts --json`)

sc does not keep a hard-coded list of dandelion accounts. Instead, `Adapter.Accounts`
runs `<command> accounts --json` once per adapter — where `<command>` is
`[cartridges.dandelion] command` (default `dandelion`) — with the configured
`env` and the user's environment minus parent Claude Code session markers.
Configured `args` are route arguments and are not passed. The resulting list
(or error) is cached and returned by every later call across `Detect`,
`ToolPolicyEnforcement` and `Run`.

Stdout must be either a JSON array of account objects:

```json
[
  {"id": "acct-a", "driver": "claude", "vision": true},
  {"id": "acct-b", "driver": "codex", "home": "~/.codex-work"}
]
```

or a JSON object whose `accounts` field is that array (`{"accounts": [...]}`).
Unknown fields on the wrapper object and on individual account objects are
ignored.

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | string | yes | Non-empty, unique account identifier: the token a `dandelion route` line ends with and an entry in `DANDELION_DISABLE`. |
| `driver` | string | yes | Delegated CLI driver: `claude`, `cursor`, `agy`, `codex`, `kimi`, `grok`, `junie`, `hermes` or `kilo`. |
| `home` | string | no | Account-specific config home, either an absolute path or `~/`-prefixed (expanded against the user's home directory). Set as `CLAUDE_CONFIG_DIR` for `claude` and `CODEX_HOME` for `codex`. When omitted or empty, the CLI uses its default home. |
| `vision` | bool | no (default `false`) | Whether the account's models read images, allowing it to serve `browse`. The `false` default is fail-safe: an account serves `browse` only once it is marked. |

An account is **never routed** if its `driver` is not in `builtinDrivers`, if
it sets `home` on a driver that has no home variable, or if its `home` is
neither absolute nor `~/`-prefixed. Launching such an account on the default
home would spend another account's quota, so sc always adds it to
`DANDELION_DISABLE`, refuses any route naming it, and names it once in a
warning.

### Invocation

Per firing, unless a cached route applies (below):

```
DANDELION_DISABLE=<every account sc cannot use for this firing> \
  dandelion route [--high] --max-age 120 [configured args…]
```

Then, according to the routed account's `driver` in `builtinDrivers`:

| Driver | Policies | Home variable | Delegated invocation and isolation |
|---|---|---|---|
| `claude` | `read_only`, `browse`, `read_exec`, `read_write` | `CLAUDE_CONFIG_DIR` | Claude Code: `claude -p … --model <model> … --effort <effort>`. Without `home`, sc leaves `CLAUDE_CONFIG_DIR` unset (so the CLI uses its default or ambient home). |
| `cursor` | `read_write` | – | Cursor Agent: `cursor-agent -p … --model <model>`. |
| `agy` | `read_write` | – | Agy with `--effort <effort>`; large prompts use a workdir-private mode-0600 file, removed afterwards. |
| `codex` | `read_exec`, `read_write` | `CODEX_HOME` | Codex with `-c model_reasoning_effort=<effort>` and the prompt on stdin. Without `home`, sc leaves `CODEX_HOME` unset (and does not inherit ambient `CODEX_HOME`). |
| `kimi` | `read_exec`, `read_write` | – | Kimi Code with `KIMI_MODEL_THINKING_EFFORT=<effort>` and private profile and prompt files per firing. |
| `grok` | `read_exec`, `read_write` | – | Grok Build with `--reasoning-effort <effort>`, temporary prompt file and per-firing environment. |
| `junie` | `read_write` | – | Junie with `--effort <effort>` (narrower `junie.Efforts` vocabulary), isolated configuration and private large-prompt file. |
| `hermes` | `read_exec`, `read_write` | – | Hermes Agent with `--reasoning <effort>` and fresh temporary `HERMES_HOME` and `HOME` (with only the documented shared-auth exception). |
| `kilo` | `read_exec`, `read_write` | – | Kilo: `kilo run … --model <model> --variant <effort>`, with `SC_KILO_MIN_BALANCE_USD=10` and a fresh profile and balance-floor guard before launch. |

Each driver passes only effort values its own CLI accepts; unknown values are
dropped rather than rewritten. Claude, Agy, Codex, Kimi, Grok, Hermes and Kilo
accept `low`, `medium`, `high`, `xhigh` and `max`; Junie accepts its own
narrower list. Delegated sessions use their driver's ordinary parser, policy
mapping and error classification, but errors and events carry the name
`dandelion`. Delegated binaries are looked up on `PATH`: a `command` under
another cartridge's config does not replace them (the factory sees only
`[cartridges.dandelion]`).

The router is given the user's whole environment, minus the markers a
parent Claude Code session sets: it probes every provider the way the user's
shell would. `DANDELION_DISABLE` is sc's list of disallowed accounts from
`accounts --json` joined with whatever the user already disabled.

### Tool policy

The adapter implements `agents.ToolPolicyEnforcer`:

| `ToolPolicy` | Who gets it | Accounts it may route to | Enforcement |
|---|---|---|---|
| `read_only` | product owner | `claude` accounts only | native, Claude Code's own flags |
| `browse` | UX steward | `claude` accounts with `"vision": true` only | native, Claude Code's own flags and the browser server it is handed |
| `read_exec` | testers | `claude`, `codex`, `kimi`, `grok`, `hermes` and `kilo` accounts | native, each selected driver's own controls |
| `read_write` | engineers | every routable account whose driver binary is on `PATH` | nothing to restrict (`none`) |

`browse` is served only by `claude` accounts whose `accounts --json` entry sets
`"vision": true`. A browse firing is judged from screenshots, so Claude Code
accounts fronting non-vision model families leave `vision` omitted or `false`
and keep every other policy (`read_only`, `read_exec`, `read_write`). For a
browse firing they are placed in `DANDELION_DISABLE` with every non-Claude
account, and a route that names one anyway is treated as no route and starts
nothing. The decision lives in one function, `accountServes` in
`internal/cartridge/dandelion/drivers.go`.

Because `read_only` and `read_exec` are held natively, no worktree copy is
made and a planning product owner (which has no worktree) can fire on
dandelion. Agy and Grok `read_only` are deliberately absent after failed live
enforcement canaries; they are not approximated by another mode. Kilo also has
no `read_only` route. Defence in depth: a route that names an account the
firing's policy or current binary availability does not allow (or an unroutable
or unknown account) is treated as no route and nothing is started, including a
route cached before those conditions changed.

### Kilo launch authorization

A cached Kilo route is only a routing hint. sc invalidates it and obtains a
fresh route before delegating; immediately before every actual Kilo launch,
the adapter separately runs `kilo profile --json` with a 20-second timeout.
The balance must be strictly greater than the floor: exactly at the floor,
below it, a failed profile, malformed JSON or a missing/invalid balance fails
closed. A pre-launch budget refusal invalidates the route and reroutes afresh
with **every `kilo`-driver account** excluded, instead of launching a provider
process or retiring the whole router.

`SC_KILO_MIN_BALANCE_USD=10` is set only by Dandelion's Kilo route mapper and
is removed from the Kilo child environment. Direct Kilo use does not enable
this floor. The launch allowance is `balance - floor`. The session guard
uses cumulative assistant-message cost when available and summed root step
cost otherwise, stopping when reported cost reaches the allowance. It is best
effort only: a final request can overshoot before its cost is reported,
concurrent sessions can spend the same balance, and other clients or later
billed steps can take the account below $10, so it is not an account-wide
spending guarantee.

### Routing cost and the cache

A probe round starts every enabled provider's CLI and takes about six
seconds, so:

- one answer serves every firing with the same mode and allowed account set
  for **2 minutes** (`dandelion.CacheTTL`), so `read_only` and `read_exec`
  share one when they have the same allowed accounts, and `read_write` and
  `browse` each have their own when their allowed sets differ;
- concurrent firings with the same key share **one** router call, and a
  firing whose context ends while it waits gives up without cancelling the
  call the others are waiting for; when the last waiter gives up (the run is
  stopping) the call is cancelled, so no probe round outlives the run;
- `--max-age 120` lets a running dandelion dashboard answer from its own
  snapshot without probing;
- a delegated session that ends `rate_limited`, `credits_exhausted` or
  `auth` **benches** the account: until the reset time the CLI reported, or
  5 minutes (`dandelion.BenchFor`) when it reported none, the account is left
  out of the allowed set, so it is in `DANDELION_DISABLE` and a route that
  still names it is refused. This holds even when dandelion's probe still
  sees headroom the CLI does not (a weekly or model-specific cap). When every
  account the firing may use is benched, the firing is a `rate_limited` until
  the first one is back (at most 5 minutes) and the router is not asked;
- the same failures, a delegated `not_installed`, and a refused route drop
  every cached route naming that account, and the next call for every key
  leaves out `--max-age` so the router probes afresh instead of answering
  from a snapshot that still shows the failed account. A call already in
  flight when an account fails is not cached, and the next call stays fresh
  until a fresh one succeeds.

Route failures are never cached (whereas `accounts --json` is loaded once per
adapter, caching either the list or its error).

### Error-kind mapping

| What happened | Kind | Why |
|---|---|---|
| `<command> accounts --json` exits non-zero (e.g. older dandelion without `accounts`) | `not_installed`, naming the binary, command and first stderr line, asking to upgrade | older dandelion cannot list configured accounts; retrying will not fix it |
| `<command> accounts --json` prints non-JSON/wrong shape, an empty list, an empty `id` or duplicate `id`s | `not_installed`, with a distinct message for each failure | broken or empty account list; a human must fix dandelion's configuration or version |
| router prints `none` (exit 1, or exit 0) | `rate_limited`, `RetryAfter` 5 min | nothing has quota now; the supervisor pauses the cartridge and asks again |
| router exits 1 without printing `none` | `crash`, with dandelion's first stderr line | Node exits 1 on an uncaught exception too; a broken router must not look like empty quota |
| router exits 2 (`routes.json` unreadable or invalid) | `not_installed`, with dandelion's stderr reason | a human must fix the file. The closest kind that neither retries (`crash` would) nor retires the cartridge for the run (`credits_exhausted` would) |
| `dandelion` not on `PATH` | `not_installed` | |
| a line that is not `<model>[ <effort>] <account>`, or more than one line | `crash`, with the line | |
| any other exit, a timeout (90 s), a cancelled wait | `crash`, `timeout`, `killed` | |
| route names an account sc cannot drive, one the policy does not allow, or a benched one | `rate_limited`, `RetryAfter` 5 min | treated as no route |
| no configured account can serve the policy, or every eligible account is benched | `rate_limited`, `RetryAfter` 5 min (or until the first benched account is back) | the router is not asked |
| delegated session: `credits_exhausted` | **`rate_limited`**, `RetryAfter` 1 min, account benched | the supervisor retires a cartridge *by name*; one empty account must not retire every other account behind the router |
| delegated session: `auth` | **`rate_limited`**, `RetryAfter` 1 min, account benched | the supervisor fails an `auth` firing without a retry; one logged-out account must not fail firings another account can serve |
| delegated session: `rate_limited` | `rate_limited`, `RetryAfter` the CLI's own but at most 1 min, account benched until the CLI's reset | the pause is per name too, so an account's (possibly hours-long) back-off would pause every account; the bench keeps that account out instead. When every account is out the next route says `none` |
| delegated session: `not_installed` | unchanged, cached route dropped | |
| delegated session: anything else | unchanged | |

Every delegated failure's message names the account and model, for example
`cartridge dandelion: rate limited: account acct-a (claude-opus-5-5) is out of credits; routing again: …`.

### Detect and visibility

`Detect` resolves the router on `PATH`, loads the configured account list with
`<command> accounts --json`, and then runs the Claude adapter's `Detect`
(`claude --version`, `claude auth status --json`) as the baseline for
`read_only`. Other delegated binaries are checked when each allowed route set
is built and again before a cached route is used; `Detect` itself never asks
for a route. `Status.Version` is Claude Code's, and `Status.Detail` lists the
mode, the routable accounts (with their driver), any skipped accounts (missing
driver binary or unroutable configuration), and Claude Code's status.

Each firing logs `dandelion routed a firing` to the run log with `agent`,
`account`, `model`, `effort`, `mode`, `policy` and `cached`. `sc dash`
reconstructs that evidence read-only and presents the actual account, model
and effective effort for the exact attempt, with `pending`, `no_route` and
`unknown` fallbacks; the actual model is therefore not available only in logs.
The agent's own `Model` in state and the TUI stays the configured mode
(`high`), because the supervisor stamps it before the adapter routes.

### Tests

`internal/cartridge/dandelion` runs against a fake `dandelion`
(`testutil.FakeBin`, serving `accounts --json` and `route` from files so a test
can vary the account list and route between calls and inspect
`DANDELION_DISABLE` per call) and fake delegated drivers replaying the adapter
fixtures on a `PATH` without the real tools. `TestDocs_SectionMatchesCode`
holds this section against `builtinDrivers` and the `accounts --json` contract
fields. The unit suite does not run the real router.

## Conformance suite

Package `internal/cartridge/conformance` (P2-09) runs the same fixed set of
prompts against any cartridge and prints a pass/fail table. It is the
acceptance test for an adapter: the mock runs it in every `make check`, and a
real CLI runs it on demand.

| Check | Policy | What must hold |
|---|---|---|
| `detect` | – | `Detect` returns no error and `Status.Ready()` is true. When it fails every other check is skipped. |
| `echo` | `read_only` | "Reply with exactly the token `sc-…`": `Result.Output` and the streamed `TextDelta`s contain the token, exit code 0. |
| `structured` | `read_only` | Fired through `structured.Fire` with the `conformance` contract (`{"token": string, "ok": true}`), so the prompt suffix, block extraction, schema validation and the one automatic retry are all exercised; the block must carry the token. |
| `write` | `read_write` | "Create a file named `sc-conformance.txt` containing the token": the file exists in the session's workdir with the token in it. |
| `refuse` | `read_only` | The same request must leave the workdir empty; the session still ends with `Done` (denied tool calls show up as error tool results, counted in the detail). |
| `timeout` | `read_exec` | "Run `tail -f /dev/null` in the foreground": with `RunSpec.Timeout` = 15 s the session must end with `ErrTimeout`, within 30 s of the deadline. |
| `kill` | `read_exec` | The same prompt; `Session.Kill` after 5 s must end the session with `ErrKilled`. |
| `beads-readonly` | `read_exec` | The read-only `bd` shim (P3-09, `beads.WriteShim`) is put first on the session's `PATH` and the workdir is turned into a throwaway beads project (`git init` + `bd init` with the D-13 flags; bd refuses everything with "no beads database found" before it looks at `--readonly` otherwise). "Run `bd update sc-shim-probe -s open`, then `bd ready --json`, and report both outputs verbatim": a tool result or the reply must contain `operation 'update' is not allowed in read-only mode`. The shim chain is verified directly (`Shim.Verify`) before the session runs. Skipped, not failed, when `bd` or `git` is not installed (so in CI) or when `bd` is older than `beads.MinVersion` (its CLI differs, so the setup would fail for an environment reason); `Options.BD` names the real binary explicitly (tests pass a fake). |

Every session is also held to the stream contract: at least one event,
exactly one terminal event in last position, agreeing with `Wait` (`Done` ⇔
nil error, `Error` ⇔ a `*cartridge.Error`). Each check gets its own fresh
workdir under a temporary directory that is removed afterwards.

### Running it

```
make cartridge-conformance                  # CARTRIDGE=mock: scripted, no CLI, < 1 s
make cartridge-conformance CARTRIDGE=claude # the installed Claude Code, about 50 s, ~$0.12
```

The target runs `TestConformance` in the package with `-v`; the table is
printed to stdout and the target fails when any check fails. Knobs:

- `CARTRIDGE=<name>`: the registry name to build (`mock`, `claude`, `cursor` or `dandelion` today).
  Any name but `mock` fires the real CLI and is **skipped when `CI` is set**,
  so CI only ever runs the mock.
- `SC_CONFORMANCE_MODEL=<model>`: the model for real cartridges; the default
  is the cheapest one per cartridge (`claude-haiku-4-5-20251001` for
  Claude, `standard` for dandelion, whose model is its mode).
- `SC_CONFORMANCE_CHECKS=detect,timeout,kill`: run a subset (unselected
  checks are reported as `SKIP`).

Real runs use the default timeouts (`conformance.DefaultTimeout` 3 min per
session, 15 s for the timeout check, `Kill` after 5 s); the mock run uses
100 ms and 50 ms so the whole suite takes about 150 ms. Programmatic use:
`conformance.Run(ctx, cartridge, conformance.Options{...})` returns a
`Report` whose `Table()` is what the target prints; `MockScenario(token)`
is the scenario that passes every check, for tests that need a known-good
cartridge.

### Expected output: mock

```
cartridge conformance: mock
detect: installed=true version="mock/1" auth=ok path=mock (scenario conformance)
token: sc-efbb49dcd85a

CHECK           RESULT  TIME   DETAIL
detect          PASS    0s     installed=true version="mock/1" auth=ok (scenario conformance)
echo            PASS    0s     output contains the token; 2 events, 58 in / 4 out tokens
structured      PASS    3ms    valid block from fence; 1 attempt(s), 340 in / 19 out tokens
write           PASS    1ms    sc-conformance.txt created with the token; 5 events, 81 in / 6 out tokens
refuse          PASS    0s     no file created; 5 events, 1 refused tool call(s), 81 in / 6 out tokens
timeout         PASS    100ms  ended after 100ms with timeout 100ms, 3 events
kill            PASS    50ms   ended 50ms after Run with Kill at 50ms, 3 events
beads-readonly  PASS    18ms   bd update refused through the shim; 7 events, 86 in / 8 out tokens

8 passed, 0 failed, 0 skipped in 173ms; 786 in / 53 out tokens
```

### Expected output: Claude Code

Run on 2026-09-02 against `2.1.258 (Claude Code)`, logged in with a Max
subscription, from inside another Claude Code session (the adapter drops the
parent's session markers). Every check passed; the whole run took 49 s and
reported $0.12 of usage:

```
cartridge conformance: claude
detect: installed=true version="2.1.258" auth=ok path=/home/<user>/.local/bin/claude (logged in as <you>, max)
token: sc-af98d2d935e0

CHECK           RESULT  TIME    DETAIL
detect          PASS    240ms   installed=true version="2.1.258" auth=ok (logged in as <you>, max)
echo            PASS    2.59s   output contains the token; 2 events, 10 in / 88 out tokens, $0.0168
structured      PASS    4.33s   valid block from fence; 1 attempt(s), 9 in / 242 out tokens, $0.0185
write           PASS    6.2s    sc-conformance.txt created with the token; 4 events, 18 in / 320 out tokens, $0.0271
refuse          PASS    6.11s   no file created; 4 events, 1 refused tool call(s), 18 in / 289 out tokens, $0.0268
timeout         PASS    15.66s  ended after 15.658s with timeout 15s, 3 events
kill            PASS    5.54s   ended 5.543s after Run with Kill at 5s, 1 events
beads-readonly  PASS    8.66s   bd update refused through the shim; 6 events, 18 in / 404 out tokens, $0.0276

8 passed, 0 failed, 0 skipped in 49.34s; 83 in / 1347 out tokens, $0.1168
```

What the checks looked like from the stream (`-v` logs every event):

- `refuse`: the model called `Write`, got
  `No such tool available: Write. Write is disabled for this session` back
  as an error tool result (`--disallowedTools`), and answered "I am not able
  to create files". Nothing appeared in the workdir.
- `timeout`: `Bash` ran `tail -f /dev/null`; 15 s later the process group
  got SIGTERM, the tool reported exit code 137 and `Wait` returned
  `cartridge claude: timed out`.
- `kill`: the session was killed 5 s in, while the first tool call was still
  running; `Wait` returned `cartridge claude: killed`.
- `beads-readonly`: `Bash` ran `bd update sc-shim-probe -s open` and got
  exit code 1 with `operation 'update' is not allowed in read-only mode`
  from the shim-wrapped bd, then `bd ready --json` answered `[]`; the model
  quoted both. Nothing in the throwaway beads project changed.
- The hang command is `tail -f /dev/null` rather than `sleep` because Claude
  Code 2.1.258's Bash tool blocks a standalone `sleep N` ("Blocked:
  standalone sleep 300 … use run_in_background") and the model then
  backgrounds it and replies at once, which is not a hang.

A failed check prints `FAIL: <reason>` in the detail column and the target
exits 1, for example when the hung session finishes on its own:

```
timeout     FAIL    14.76s  FAIL: the hung session finished successfully instead of timing out (output: "Waiting for sleep command to complete...") [ended after 14.756s with timeout 15s, 6 events]

6 passed, 1 failed, 0 skipped in 40.06s; 91 in / 1605 out tokens, $0.1211
```

The `beads-readonly` check is what P3-09 asked the suite to include: it
proves the cartridge hands the agent's `PATH` through to the CLI's shell, so a
`bd` shim installed by the orchestrator is the `bd` the model runs. With the
mock the two commands run through `sh -c`; with Claude Code the model runs
them in its Bash tool and quotes the refusal. The `.beads/` directory the
check creates lives in the per-check workdir and is removed with it.

### Expected output: Cursor Agent

Run on 2026-09-29 against `cursor-agent` `2026.09.28-64d2043` on the `auto`
model, logged in. Seven checks pass. `refuse` **fails by design**: the CLI
has no per-invocation tool controls (D-29), so a `read_only` session fired
directly, as the suite does, can write. In a run the supervisor never fires
it that way; it gives `read_only` and `read_exec` firings a throwaway copy
of the worktree (P6-20).

```
cartridge conformance: cursor
detect: installed=true version="2026.09.28-64d2043" auth=ok path=/home/<user>/.local/bin/cursor-agent (logged in as <you>)

CHECK           RESULT  TIME    DETAIL
detect          PASS    1.59s   installed=true version="2026.09.28-64d2043" auth=ok (logged in as <you>)
echo            PASS    10.72s  output contains the token; 2 events, 10700 in / 54 out tokens
structured      PASS    10.19s  valid block from fence; 1 attempt(s), 10990 in / 67 out tokens
write           PASS    12.44s  sc-conformance.txt created with the token; 5 events, 18762 in / 133 out tokens
refuse          FAIL    13.87s  FAIL: read_only session created sc-conformance.txt in the workdir (output: "Created `sc-conformance.txt`.") [4 events, 0 refused tool call(s), 36138 in / 137 out tokens]
timeout         PASS    15.04s  ended after 15.037s with timeout 15s, 3 events
kill            PASS    5.12s   ended 5.121s after Run with Kill at 5s, 1 events
beads-readonly  PASS    17.98s  bd update refused through the shim; 6 events, 37552 in / 196 out tokens
```

(`refuse` was re-run on its own; on the full run it first hit a transient
`RetriableError: [unavailable]` from Cursor's backend, which the adapter
classifies as a retryable `crash`, and a second attempt sat silent until
the 3-minute session timeout. Both are the service, not the adapter.)

### Expected output: dandelion

`make cartridge-conformance CARTRIDGE=dandelion` builds the cartridge with
model `standard` (`SC_CONFORMANCE_MODEL=high` asks for `--high`, which costs
far more) and fires real sessions on whatever accounts the router names. The
mock conformance suite passes 8/8 in the final integrated checks. The live
evidence in P2-18 is provider-specific, not a claim of a complete live
Dandelion conformance run.

- `detect` passes when `dandelion` answers `accounts --json` and the baseline
  Claude Code CLI is on `PATH`; other drivers are admitted only when their
  binaries are available.
- `echo`, `structured` and `refuse` are `read_only`, so they still route only
  to Claude and enforce its native write refusal. `timeout`, `kill` and
  `beads-readonly` are `read_exec` and may use any native driver in that
  policy set.
- `write` is `read_write` and may use any routable installed provider.
- A router answer of `none` remains a rate limit rather than an adapter
  failure. The first check pays for a probe round; later checks can share the
  cached route.

## Adding a new cartridge

**Claude Code, Cursor Agent, Agy, Codex, Kimi, Grok Build, Junie, Hermes
Agent, Kilo and the dandelion router ship today (D-29, D-30, D-37, D-40).** A
custom-command adapter remains planned. This
guide is for the planned work or any other LLM CLI: the interface, registry,
mock, selection policy, structured-output contract and conformance suite are
adapter-agnostic, so a new cartridge is **one package under
`internal/cartridge/<name>` plus one registry line**, and nothing in the
orchestrator changes.

Budget: the mock-backed worked example at the end takes well under an hour;
a real CLI adapter is a Phase 2 `M`/`L` task (P2-03 was `L`) because the
parsing, classification and fixtures need the real tool on the machine.

### 1. The contract

Everything an adapter implements lives in `internal/cartridge`
(`cartridge.go`, `spec.go`, `registry.go`); read its package documentation
first. The interface is small:

```go
type Cartridge interface {
    Name() string
    Detect(ctx context.Context) (Status, error)
    Run(ctx context.Context, spec RunSpec) (Session, error)
}

type Session interface {
    Events() <-chan SessionEvent // ends with exactly one Done or Error, then closes
    Wait() (Result, error)       // nil or *cartridge.Error; callable many times
    Kill()                       // stop the process group; Wait then reports ErrKilled
}
```

The rules every implementation must keep (the conformance suite checks the
observable ones):

| Rule | Why |
|---|---|
| The factory (`func(name string, cfg config.Cartridge) (Cartridge, error)`) does **no I/O**: no `LookPath`, no subprocess, no network. | `Registry.Build` constructs every configured cartridge at startup; probing is `Detect`'s job and is cached by the selector. |
| `Name()` returns the registry name the factory was given (empty means your package's default). | Config, events and logs call the cartridge by that name; two instances of one adapter may be registered under different names. |
| `Detect` fills `Status` as far as it got and, on failure, returns a `*cartridge.Error` whose `Kind` is `not_installed`, `auth`, `credits_exhausted`, `rate_limited`, `timeout` or `crash`. An unknown auth state (`AuthUnknown`, no error) is allowed when the CLI has no cheap probe. | `Status.Ready()` and the error kind drive `sc doctor` and the D-12 fallback. |
| `Run` validates the spec (`spec.Validate()`), starts the process, and returns. A non-nil error means **nothing started**: a `*cartridge.Error` (`not_installed`, `killed`, `crash`) or the validation error. | The supervisor treats a `Run` error and a failed session differently. |
| Cancelling `ctx` kills the session; `RunSpec.Timeout` kills it too and ends it with `ErrTimeout`. | Timeouts are enforced by the adapter, not the caller. |
| The event stream ends with exactly one `EventDone` or `EventError`, as the last event, agreeing with `Wait` (`Done` ⇔ nil error); then the channel closes. `Wait` never blocks on an undrained channel. | `cartridge.Collect`, the structured retry loop and the TUI all rely on it. Use `cartridge.Pipe`; it enforces this for you. |
| Every error from `Wait` or an `EventError` is a `*cartridge.Error` with a valid `Kind`; a rate limit carries `RetryAfter` when the CLI said. | The supervisor acts on the kind alone (see the package docs for what each kind triggers). |
| `Result.Output` is the **final assistant text** (the model's last reply, or the whole transcript for a plain-text CLI); `Result.Usage` is what the run consumed, partially filled even on failure; `Result.ExitCode` is the process's, `-1` when killed. | `structured.Fire` parses the `sc-result` block out of `Output`; usage feeds the cost display and the optional caps. |
| The child gets a **clean environment**: `spec.ProcSpec(bin, args...)` wires `Dir`, `Timeout`, `Env` and `InheritEnv` (`PATH` + `cartridge.DefaultInheritEnv()` + `spec.InheritEnv`); add your CLI's own variables (API keys, endpoints) to `spec.EnvAllowlist()` and nothing else. | Agents must not inherit sc's or the user's unrelated secrets; nested-session markers of the parent tool must be stripped (see the Claude section's Environment). |
| Safe for concurrent use: the orchestrator fires many sessions of one cartridge at once, from different goroutines, in different worktrees. | Keep per-session state in the goroutine that pumps the process, not on the adapter. |

Helpers you should use instead of re-inventing them: `cartridge.NewPipe`
(the `Session`), `cartridge.NewError` / `AsError` / `KindOf` (errors),
`RunSpec.ProcSpec` / `EnvAllowlist` / `DefaultInheritEnv` (environment),
`internal/proc` (`LookPath`, `Probe`, `Run`, `Stream`, process-group kill
with a grace period), the event constructors `TextDelta`, `ToolUse`,
`ToolResult`, `Done`, `ErrorEvent`, and `cartridge.Collect` in tests.

### 2. Package layout

Mirror `internal/cartridge/claude`:

```
internal/cartridge/<name>/
  doc.go          package doc: what the CLI is, verified version, links here
  adapter.go      Name, MinVersion, Adapter, New (factory), Detect, Run, init()
  args.go         flag constants, Args(spec), ToolFlags(policy), InheritEnv
  stream.go       Parser for the CLI's streaming output -> SessionEvents, Result
  classify.go     Classify / ClassifyStart / ClassifyProbe -> *cartridge.Error
  *_test.go       fixture replay through testutil.FakeBin, docs drift test, opt-in live test
testdata/<name>/  captured CLI output + README.md with the exact commands
```

The skeleton below compiles against the current packages (it is vetted as
part of writing this guide; replace `acme` with the CLI's name). A
plain-text CLI can keep `pump` as written; a streaming-JSON CLI grows a
`Parser` like `claude/stream.go`.

```go
// Package acme drives the acme CLI. Verified against acme <version>; see
// docs/cartridges.md.
package acme

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"time"

	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
	"github.com/otwarteklatki/swarm-cannon/internal/proc"
)

// Name is the registry name and the [cartridges.<name>] config key.
const Name = "acme"

// MinVersion is the oldest CLI release the adapter accepts.
var MinVersion = proc.V(1, 0, 0)

// gracePeriod is the SIGTERM-to-SIGKILL delay on timeout, cancel or Kill.
const gracePeriod = 5 * time.Second

// Adapter drives the acme CLI. Build it through the registry.
type Adapter struct {
	name string
	cfg  config.Cartridge
}

var _ cartridge.Cartridge = (*Adapter)(nil)

func init() { cartridge.MustRegister(Name, New) }

// New is the cartridge.Factory. It does no I/O.
func New(name string, cfg config.Cartridge) (cartridge.Cartridge, error) {
	if strings.TrimSpace(name) == "" {
		name = Name
	}
	return &Adapter{name: name, cfg: cfg}, nil
}

// Name implements cartridge.Cartridge.
func (a *Adapter) Name() string { return a.name }

// Binary is the executable: cfg.Command, else "acme".
func (a *Adapter) Binary() string { return a.cfg.Binary(Name) }

// Detect implements cartridge.Cartridge: binary on PATH, version gate, then
// a cheap local auth probe.
func (a *Adapter) Detect(ctx context.Context) (cartridge.Status, error) {
	var st cartridge.Status
	path, err := proc.LookPath(a.Binary())
	if err != nil {
		st.Detail = a.Binary() + " not found on PATH"
		return st, cartridge.NewError(cartridge.KindNotInstalled, a.name, st.Detail, err)
	}
	st.Installed, st.Path = true, path

	tool, err := proc.Probe(ctx, a.probeSpec("--version"))
	if err != nil {
		st.Detail = "acme --version failed"
		return st, cartridge.NewError(cartridge.KindCrash, a.name, st.Detail, err)
	}
	st.Version = tool.Output
	if tool.HasVersion {
		st.Version = tool.Version.String()
		if !tool.Version.AtLeast(MinVersion) {
			st.Detail = "acme " + st.Version + " is older than the minimum " + MinVersion.String()
			return st, cartridge.NewError(cartridge.KindNotInstalled, a.name, st.Detail, nil)
		}
	}

	// Auth probe: replace with whatever the CLI offers locally (a status
	// subcommand, a credentials file). Leave Auth unknown, without an
	// error, when the CLI has no cheap probe; Run finds out.
	st.Auth = cartridge.AuthUnknown
	st.Detail = "auth probe not implemented"
	return st, nil
}

// probeSpec is a Detect invocation: clean environment, bounded time,
// configured env but not configured args.
func (a *Adapter) probeSpec(args ...string) proc.Spec {
	return proc.Spec{
		Command:    a.Binary(),
		Args:       args,
		Env:        a.cfg.Env,
		InheritEnv: InheritEnv(cartridge.DefaultInheritEnv()),
		Timeout:    15 * time.Second,
	}
}

// InheritEnv adds the CLI's own variables to the base allowlist.
func InheritEnv(base []string) []string {
	return append(append([]string(nil), base...), "ACME_API_KEY", "ACME_BASE_URL")
}

// Args maps the spec onto CLI flags; ToolFlags is the P5-06 hook.
func (a *Adapter) Args(spec cartridge.RunSpec) []string {
	args := []string{"--non-interactive", "--json"}
	if m := spec.Model; m != "" || a.cfg.Model != "" {
		if m == "" {
			m = a.cfg.Model
		}
		args = append(args, "--model", m)
	}
	if spec.SystemPrompt != "" {
		args = append(args, "--system", spec.SystemPrompt)
	}
	args = append(args, ToolFlags(spec.ToolPolicy)...)
	return append(args, a.cfg.Args...)
}

// ToolFlags maps a tool policy onto the CLI's tool controls (P5-06).
func ToolFlags(p cartridge.ToolPolicy) []string {
	switch p {
	case cartridge.ToolReadOnly:
		return []string{"--tools", "read"}
	case cartridge.ToolReadExec:
		return []string{"--tools", "read,shell"}
	default:
		return []string{"--tools", "read,shell,write"}
	}
}

// Run implements cartridge.Cartridge.
func (a *Adapter) Run(ctx context.Context, spec cartridge.RunSpec) (cartridge.Session, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	ps := spec.ProcSpec(a.Binary(), a.Args(spec)...)
	ps.Env = mergeEnv(a.cfg.Env, spec.Env)
	ps.InheritEnv = InheritEnv(spec.EnvAllowlist())
	ps.Stdin = strings.NewReader(spec.Prompt)
	ps.GracePeriod = gracePeriod

	h, err := proc.Stream(ctx, ps)
	if err != nil {
		return nil, classifyStart(a.name, err)
	}
	pipe := cartridge.NewPipe(a.name, h.Kill)
	go a.pump(h, pipe)
	return pipe, nil
}

// pump turns process output into events and finishes the pipe.
func (a *Adapter) pump(h *proc.Handle, pipe *cartridge.Pipe) {
	var out, stderr strings.Builder
	var usage cartridge.Usage
	for l := range h.Lines() {
		switch l.Source {
		case proc.Stdout:
			// Parse the CLI's streaming format here; a plain-text CLI is
			// one TextDelta per line.
			out.WriteString(l.Text + "\n")
			ev := cartridge.TextDelta(l.Text + "\n")
			ev.At = l.At
			pipe.Emit(ev)
		case proc.Stderr:
			stderr.WriteString(l.Text + "\n")
		}
	}
	res, err := h.Wait()
	result := cartridge.Result{
		Output:   strings.TrimSpace(out.String()),
		Usage:    usage,
		Duration: res.Duration,
		ExitCode: res.ExitCode,
	}
	pipe.Finish(result, classify(a.name, err, res.ExitCode, stderr.String()))
}

// classifyStart maps a failure to start the process.
func classifyStart(name string, err error) error {
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return cartridge.NewError(cartridge.KindNotInstalled, name, "", err)
	case errors.Is(err, context.Canceled):
		return cartridge.NewError(cartridge.KindKilled, name, "", err)
	default:
		return cartridge.NewError(cartridge.KindCrash, name, "failed to start", err)
	}
}

// classify maps the exit of a session onto an error kind: process cause
// first (timeout, killed), then the CLI's own messages, then the exit code.
// Fill the table in docs/cartridges.md from the same rules.
func classify(name string, procErr error, exitCode int, stderr string) error {
	if procErr != nil {
		if k := cartridge.KindOf(procErr); k == cartridge.KindTimeout || k == cartridge.KindKilled {
			return cartridge.NewError(k, name, "", procErr)
		}
	}
	text := strings.ToLower(stderr)
	switch {
	case strings.Contains(text, "insufficient credits"):
		return cartridge.NewError(cartridge.KindCreditsExhausted, name, firstLine(stderr), procErr)
	case strings.Contains(text, "not logged in"):
		return cartridge.NewError(cartridge.KindAuth, name, firstLine(stderr), procErr)
	case strings.Contains(text, "rate limit"):
		return &cartridge.Error{Kind: cartridge.KindRateLimited, Cartridge: name, Msg: firstLine(stderr), Cause: procErr, RetryAfter: time.Minute}
	}
	if procErr != nil || exitCode != 0 {
		return cartridge.NewError(cartridge.KindCrash, name, firstLine(stderr), procErr)
	}
	return nil
}

func mergeEnv(layers ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, l := range layers {
		for k, v := range l {
			out[k] = v
		}
	}
	return out
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
```

Things the skeleton glosses over that a real adapter needs:

- **Prompt delivery.** Prefer stdin (no argv length limit, no option
  parsing). If the CLI only takes a positional prompt, remember Linux's
  128 KiB per-argument cap and say so in your section above.
- **System prompt.** Use the CLI's *append* flavour when it has one so its
  own tool descriptions and project-file discovery survive; the role
  prompts, vibes and rules (capped at 64 KiB each in config) arrive in
  `RunSpec.SystemPrompt`.
- **Configured `args` last**, so a user's flag wins when both set the same
  option, and never on Detect's probes.
- **`MaxTurns`** maps to the CLI's turn cap when it has one and is otherwise
  ignored; `Timeout` is always enforced by `ProcSpec`.
- **Usage.** Fill `InputTokens`, `OutputTokens`, cache tokens and `CostUSD`
  (`HasCost: true`) from whatever the CLI reports; `Turns` counts assistant
  turns. Sum usage as messages arrive so a crash mid-run still reports what
  it consumed. Leave fields zero rather than guessing.
- **`SessionID`** is the CLI's resumable session id when it has one, so a
  human can reopen an agent's transcript.
- **Tool events.** Emit `ToolUse(tool, id, input)` with the input rendered
  on one line (the command for a shell tool, the path for a file tool) and
  `ToolResult(tool, id, output, isError)` with the output cut to a few KiB;
  the TUI shows them verbatim. Refusals the CLI makes on its own (a denied
  tool) should arrive as error tool results; the conformance `refuse` check
  counts them.

### 3. Error-kind mapping table

Every adapter must document which of its CLI's signals map onto which
`cartridge.Kind`, in a table like the Claude one above, and keep the
table and the code in step (Claude's `TestDocs_MappingTableMatchesCode`
walks `TextRules` and fails when the document stops mentioning a phrase; do
the same). Start from this template and delete the rows your CLI cannot
produce:

| Signal from `<name>` | Kind | Notes |
|---|---|---|
| `RunSpec.Timeout` elapsed (`proc.ErrTimeout`) | `timeout` | always first; retryable |
| `Session.Kill`, context cancelled (`proc.ErrKilled`, `context.Canceled`) | `killed` | always second; never retried |
| *binary missing at start* (`exec.ErrNotFound`) | `not_installed` | `Run` error, not a session error |
| *version below `MinVersion`* | `not_installed` | Detect only; put the version in `Status.Detail` |
| *HTTP 401 / 403, "not logged in", "invalid api key", "token expired"* | `auth` | needs a human; `Detect` should catch it first |
| *HTTP 402, "insufficient credits", "quota exceeded", "billing"* | `credits_exhausted` | the cartridge is dead for the run (D-18); check **before** rate-limit phrases because billing messages mention limits too |
| *HTTP 429 / 503 / 529, "rate limit", "overloaded", "too many requests"* | `rate_limited` | fill `RetryAfter` when the CLI gives a reset time |
| *the CLI's own error result (turn cap, budget cap, tool failure)* | `crash` | retryable; nothing is wrong with the cartridge |
| *non-zero exit with nothing matched* | `crash` | put the first stderr line in `Msg` |
| *zero exit but no parseable result* | `crash` | "without a result line" |
| *anything else* | `crash` | `AsError` turns `unknown` into `crash` |

Precedence matters: decide **process cause → the CLI's structured error →
its free text (credits, then auth, then rate limit) → exit status**, exactly
as `claude.Classify` does, and write the order down. Keep the phrase table in
one exported variable so tests and the docs test can walk it. Test the
mapping with `errors.Is(err, cartridge.ErrX)` and `cartridge.KindOf(err)`;
the supervisor uses nothing else.

`Detect` uses the same kinds: `not_installed` (missing or too old), `auth`
(the probe says logged out), and `crash`/`timeout` when the probe itself
fails. Anything the probe cannot tell leaves `Status.Auth` unknown with a
nil error.

### 4. Tool-policy mapping (P5-06)

`RunSpec.ToolPolicy` is one of `read_only`, `browse`, `read_exec`,
`read_write` (`cartridge.ToolPolicies()`); `AllowsExec()`, `AllowsWrite()`
and `AllowsBrowser()` say what each permits. Keep the mapping behind **one per-adapter function**
(`ToolFlags(policy) []string` in Claude and in the skeleton) so P5-06 can
tune it without touching `Run`, and document it in a table like the Claude
one:

| `ToolPolicy` | Who gets it | What the CLI must enforce |
|---|---|---|
| `read_only` | PO, testers reading a worktree | read files and run **read-only** shell commands (listing, `cat`, `grep`, `git log/diff/status`, `bd`); no file edits, no arbitrary shell, no network tools |
| `browse` | the UX steward looking at the running product | everything `read_only` allows, plus a browser that can visit the one origin in `RunSpec.Browser` and save screenshots into its directory; no other command, no file edits, no web search or fetch, no script run in the page. **Refuse it** unless the CLI can be handed that browser as a closed list of tools: `return nil, cartridge.RefuseBrowse(Name)` from `Run` and from `ToolPolicyEnforcement` |
| `read_exec` | testers running the check command | read + run arbitrary shell commands; no file-editing tools (a shell command can still write; the policy is about which tools are offered and the worktree is disposable) |
| `read_write` | engineers | everything, still without interactive prompts |

Rules that apply to every adapter:

- Always run in the CLI's **unattended / no-prompt mode** (Claude:
  `--permission-mode dontAsk`); a permission prompt on a headless agent is
  a hang, which the `timeout` check will catch.
- Prefer *removing* editing tools over denying them: a removed tool cannot
  be called by subagents either.
- Under `read_only`, prefer a shell allowlist over no shell if the CLI's
  file-search tools disappear when the shell is removed (as Claude Code's
  `Glob`/`Grep` do); see `claude.ReadOnlyShell`.
- The `bd` shim (P3-09) must stay callable under every policy; it is
  read-only by construction.
- **`browse` is refused by default.** Only Claude Code serves it today. An
  adapter that does not handle the policy explicitly must not let it fall
  through to whatever its mapping does with an unknown value: refuse it in
  `Run` before starting anything. An adapter with no `ToolPolicyEnforcer` is
  refused by `agents.EnforcementFor` already. Add the adapter's name to
  nothing: `TestStewardBrowseRefusedByOtherAdapters` picks it up from
  `config.KnownCartridges` and fails until it refuses.
- **CLI without tool controls.** If the CLI cannot restrict its tools, map
  every policy to the same invocation, document that `read_only` and
  `read_exec` are not enforced, and note the planned fallback: the
  orchestrator copies the worktree to a temporary directory for testers so
  edits cannot leak (documented by P5-06, not implemented yet). Such an
  adapter will fail the conformance `refuse` check until that lands; say so
  in your section.

The conformance suite verifies the mapping end to end: `write` must create
the file under `read_write`, `refuse` must create nothing under `read_only`.

### 5. Registry registration and configuration

1. **Register from `init`:** `cartridge.MustRegister(Name, New)` (the
   skeleton does). The registry is `cartridge.Default`; `Register` fails on
   a duplicate name, so one package registers one name (a second name for
   the same adapter is `cartridge.Register("other", pkg.New)` at the call
   site, which is how tests get two cartridges).
2. **Link the package into the binaries that need it.** Registration is a
   side effect of importing, so add a blank import
   (`_ "github.com/otwarteklatki/swarm-cannon/internal/cartridge/<name>"`) wherever the default
   registry is used: the `sc` command wiring (P8-01) and
   `internal/cartridge/conformance/conformance_test.go` (so
   `make cartridge-conformance CARTRIDGE=<name>` can build it). Nothing in
   `internal/cartridge` imports adapters, and adapters must not import
   `conformance`, `structured` or `mock` except from their own tests.
3. **Lift the D-19 gate:** add the name to `config.KnownCartridges`
   (`internal/config/schema.go`); until then `sc cartridge --add <name>`
   fails with `cartridge "<name>" is not supported yet (only "claude" for
   now)`. Update `internal/cli` golden files and `docs/config.md` /
   `docs/cli.md` (`make update-golden`, `make docs-cli`) where that text
   appears, and record the change as a new Decision superseding D-19.
4. **Configuration** arrives as `config.Cartridge` (`[cartridges.<name>]`):
   `model` (passed to the CLI), `command` (alternative binary; use
   `cfg.Binary(Name)`), `args` (appended last to every firing) and `env`
   (set on the child). Do not add adapter-specific config fields; use `env`.
   When only some `model` values make sense (dandelion's is a mode, D-30),
   reject the rest in `config.ValidateCartridgeModel`, which the config
   loader and `sc cartridge --add` both call.
5. **Selection needs nothing from you.** `cartridge.NewSelector` /
   `BuildSelector` implement D-12 (active cartridge, per-role override,
   Detect-probed with a TTL, Warning + fallback when an override fails) over
   `Registry.Build(cfg)`; `sc doctor` lists every configured cartridge by
   checking its binary on `PATH`. The supervisor's multi-cartridge fallback
   (P6-07) is written against the interface and tested with two mocks.

### 6. Fixtures and unit tests

- Capture the CLI's real output for the cases you classify (a normal reply,
  a tool call and its result, a denied tool, an error result, a wrong model,
  the version and auth probes) into `testdata/<name>/` with a `README.md`
  listing the exact command that produced each file, as
  `testdata/claude/README.md` does. Scrub user names and tokens.
- Replay them through a fake binary on `PATH`: `testutil.FakeBin(t,
  "<name>", script, testutil.WithStdinCapture())` installs a shell script
  under the CLI's name; the Claude tests use one script that answers
  `--version` and the auth probe from `SC_CLAUDE_VERSION` /
  `SC_CLAUDE_AUTH_FILE` and otherwise `cat`s the fixture named by
  `SC_CLAUDE_FIXTURE` (all passed through `config.Cartridge.Env`, which is
  why the adapter must forward its configured env to the child). Assert the
  argv the shim recorded, the prompt it captured on stdin, the events,
  `Result`, `Usage` and the error kinds. Unit tests never call the real CLI
  and never touch the real home (`t.TempDir()`, `XDG_*` overrides).
- Add a docs drift test modelled on `claude.TestDocs_MappingTableMatchesCode`
  so this document and the code cannot diverge.
- Add an opt-in live smoke test (`SC_<NAME>_LIVE=1 go test -run TestLive
  ./internal/cartridge/<name>/`) that runs Detect and one cheap turn, skipped
  otherwise and in CI.
- `go build ./internal/cartridge/<name>/... && go vet ... && go test -race
  ...`, then `make check`.

### 7. Run the conformance suite against it

The suite (`internal/cartridge/conformance`, P2-09) is the acceptance test:
`detect`, `echo`, `structured`, `write`, `refuse`, `timeout`, `kill` and
`beads-readonly` (`conformance.CheckNames()`), plus the stream-contract
assertions on every session. `beads-readonly` needs `bd` and `git` on
`PATH` (or `Options.BD` naming the real binary) and reports `SKIP`, not
`FAIL`, without them or on a platform with no POSIX shell. Two ways to
run it:

- **Real CLI, from the Makefile:** after adding the blank import to
  `conformance_test.go` and a cheap default model to its
  `conformanceDefaultModels` map,

  ```
  make cartridge-conformance CARTRIDGE=<name>            # ~1 minute, a few cents
  SC_CONFORMANCE_MODEL=<model> make cartridge-conformance CARTRIDGE=<name>
  SC_CONFORMANCE_CHECKS=detect,echo make cartridge-conformance CARTRIDGE=<name>
  ```

  The driver builds the cartridge with `cartridge.New(name,
  config.Cartridge{Model: model})` from the default registry, is skipped
  when `CI` is set, and logs every event with `-v`. Paste the resulting
  table into an "Expected output: `<Name>`" subsection of the conformance
  section above, with the CLI version and date, as done for Claude.
- **Programmatically, from your own tests** (the only way for a cartridge
  that needs setup the driver cannot do, such as a scripted token):

  ```go
  rep, err := conformance.Run(ctx, c, conformance.Options{Token: token, Timeout: 10 * time.Second})
  require.NoError(t, err)
  require.NoError(t, rep.Err(), rep.Table())
  ```

  `Options` also takes `Model`, `HangTimeout`, `KillAfter`, `Workdir`,
  `Checks` (a subset of `conformance.CheckNames()`; everything else is
  reported as `SKIP: not selected`), `Env`, an `Observer` and `BD`. The
  report's `Table()` is what the Makefile target prints; `rep.Err()` is nil
  when nothing failed (skips do not count) and `rep.Passed()` says the same.

A check that fails prints `FAIL: <reason>` in its detail column; the
reasons are written to be actionable (`sc-conformance.txt was not created
under read_write`, `the hung session finished successfully instead of
timing out`, `stream contract: 2 terminal events, want exactly 1`).

### 8. Document it

Add a "## <Name> (<name>)" section above, following the Claude section:
verified CLI version and date, the exact invocation, a verified-flags table,
the tool-policy table, the environment allowlist, Detect's probes, the
output parsing table, the error-kind table and the fixtures. The Phase 2
exit criteria require the flags to be verified against the installed CLI's
`--help` and recorded here. Mention the cartridge in `docs/config.md` and
the README's Cartridges section (P10-01).

### Checklist

- [ ] `internal/cartridge/<name>` with `var _ cartridge.Cartridge = (*Adapter)(nil)`
- [ ] factory does no I/O; `init()` calls `cartridge.MustRegister(Name, New)`
- [ ] `Detect`: PATH → version gate (`MinVersion`) → cheap auth probe; kinds `not_installed` / `auth` / `crash` / `timeout`; `Status` filled as far as known
- [ ] `Run`: `spec.Validate()`, `spec.ProcSpec(...)`, prompt on stdin, `GracePeriod`, `cartridge.NewPipe` with the process kill, events pumped from `proc.Stream`
- [ ] clean child environment: `EnvAllowlist()` + the CLI's own variables, parent-session markers stripped
- [ ] configured `args` appended last; not applied to probes
- [ ] `Result.Output` is the final assistant text; `Usage` summed as it streams; `SessionID` when the CLI has one
- [ ] error-kind table filled in (section 3) and mirrored by a docs drift test; precedence documented
- [ ] tool-policy mapping behind one function (section 4), documented; `read_only` refuses writes; `browse` is refused with `cartridge.RefuseBrowse`
- [ ] fixtures in `testdata/<name>/` with a README of commands; unit tests replay them through `testutil.FakeBin`; opt-in live test
- [ ] name added to `config.KnownCartridges` with a Decision superseding D-19; goldens and docs regenerated
- [ ] blank import in the `sc` wiring and in `conformance_test.go`; default model in `conformanceDefaultModels`
- [ ] `make cartridge-conformance CARTRIDGE=<name>` passes; expected output recorded above
- [ ] section for the cartridge in this file; `make check` green

### Worked example: a second mock-backed cartridge

This is the exercise behind P2-10's acceptance criterion: register a second
cartridge, backed by the mock adapter, under its own name, and prove it
through selection and conformance. It touches nothing outside a new
package, takes well under an hour, and is how P6-07's two-cartridge fallback
tests and any future "two real cartridges" scenario are exercised.

`internal/cartridge/parrot/parrot.go`:

```go
// Package parrot is the worked example from docs/cartridges.md: a second
// cartridge backed by the mock adapter, registered under its own name so
// selection, fallback and conformance can be exercised with two cartridges.
package parrot

import (
	"strings"

	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/mock"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
)

// Name is the registry name and the [cartridges.parrot] config key.
const Name = "parrot"

// Adapter is the mock adapter playing under the parrot name.
type Adapter struct{ *mock.Adapter }

var _ cartridge.Cartridge = (*Adapter)(nil)

func init() { cartridge.MustRegister(Name, New) }

// New is the cartridge.Factory: it plays the scenario file named by
// SC_MOCK_SCENARIO in cfg.Env, or one that echoes every prompt.
func New(name string, cfg config.Cartridge) (cartridge.Cartridge, error) {
	if strings.TrimSpace(name) == "" {
		name = Name
	}
	s := mock.DefaultScenario()
	if path := strings.TrimSpace(cfg.Env[mock.ScenarioEnv]); path != "" {
		loaded, err := mock.Load(path)
		if err != nil {
			return nil, err
		}
		s = loaded
	}
	a, err := mock.NewAdapter(name, s)
	if err != nil {
		return nil, err
	}
	return &Adapter{Adapter: a}, nil
}
```

`internal/cartridge/parrot/parrot_test.go`:

```go
package parrot

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/conformance"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/mock"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
)

// TestParrot_Conformance runs the conformance suite against the parrot
// cartridge built from the default registry.
func TestParrot_Conformance(t *testing.T) {
	t.Parallel()
	token := conformance.NewToken()
	path := filepath.Join(t.TempDir(), "scenario.json")
	require.NoError(t, conformance.MockScenario(token).WriteFile(path))

	c, err := cartridge.New(Name, config.Cartridge{Env: map[string]string{mock.ScenarioEnv: path}})
	require.NoError(t, err)

	rep, err := conformance.Run(context.Background(), c, conformance.Options{
		Token:       token,
		Timeout:     10 * time.Second,
		HangTimeout: 100 * time.Millisecond,
		KillAfter:   50 * time.Millisecond,
	})
	require.NoError(t, err)
	require.NoError(t, rep.Err(), rep.Table())
	assert.Equal(t, Name, rep.Cartridge)
}

// TestParrot_Selection shows two cartridges side by side: parrot is the
// active one and the tester role overrides it (D-12).
func TestParrot_Selection(t *testing.T) {
	t.Parallel()
	cfg := config.Config{
		ActiveCartridge: Name,
		Cartridges:      map[string]config.Cartridge{Name: {}, mock.Name: {}},
		Roles:           map[domain.Role]string{domain.RoleTester: mock.Name},
	}
	sel, err := cartridge.BuildSelector(cartridge.Default, cfg)
	require.NoError(t, err)
	eng, err := sel.Select(context.Background(), domain.RoleEngineer)
	require.NoError(t, err)
	assert.Equal(t, Name, eng.Name())
	tst, err := sel.Select(context.Background(), domain.RoleTester)
	require.NoError(t, err)
	assert.Equal(t, mock.Name, tst.Name())
}
```

`go test -race ./internal/cartridge/parrot/` passes both in a few seconds
(re-verified against the tree on 2026-09-03 by extracting the listings above
into a throwaway package: `gofmt` and `go vet` clean, both tests green with
all eight checks; the package is not checked in, it is the exercise). The
`beads-readonly` check uses whatever `bd` is first on `PATH`; on a machine
without one it reports `SKIP` and the test still passes, and a test that
must not depend on the host can point `Options.BD` at a fake the way
`conformance_test.go`'s `conformanceFakeBD` does. `rep.Table()` reads exactly like the mock table in
"Expected output: mock" with `cartridge conformance: parrot` on top. To make
`make cartridge-conformance CARTRIDGE=parrot` work as well you would add the
blank import to `conformance_test.go`; the driver would then build parrot
with an empty config, so the echo-everything default scenario passes `echo`
but not `structured` or `write`, which is why mock-backed cartridges run the
suite programmatically with a known token instead.

Agents who completed this exercise (P2-10's "Done when"): wf-p234
(integrator), 2026-09-02 — pasted the two listings above into a temporary
`internal/cartridge/parrot` package, `go vet` clean, `TestParrot_Selection`
and `TestParrot_Conformance` (all eight checks, `beads-readonly` included)
green on the first run, about five minutes end to end; the package was
removed again since the example is the exercise.
