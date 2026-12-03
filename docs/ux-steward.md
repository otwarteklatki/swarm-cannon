# The UX steward

`sc` ships features one bead at a time, and each bead puts its control where
the feature is used. Nothing else in the loop looks at a whole screen, so
screens fill up: after a few weeks of autopilot a reply can carry a dozen
actions and an object page a dozen controls above its content. The **UX
steward** is a fourth agent role (`steward`, beside the product owner,
engineers and testers) that uses the running app in a browser and keeps it
usable while features keep arriving. It may move, group, collapse or restyle.
It may never remove what the product can do.

This page is for someone wiring a repository up to it: what the steward does,
what the repository has to provide, the messages it exchanges, how to read
an audit, and a worked configuration. It is off by default; with no
`[steward]` table nothing on this page happens and every prompt is what it
was without it.

- [What it does](#what-it-does)
- [What the repository must provide](#what-the-repository-must-provide)
- [Configuration, worked through](#configuration-worked-through)
- [The messages](#the-messages)
- [Reading an audit](#reading-an-audit)
- [Commands](#commands)
- [Limits and things to know](#limits-and-things-to-know)

## What it does

The steward acts at three points and keeps one list.

| When | Run mode | What happens | Can it block? |
|---|---|---|---|
| **Audit** | autopilot | sc serves the default branch, the steward walks the journeys in the flows files at every viewport, photographs what it sees, and proposes a few beads that reduce overload | no: its beads are filed and ship like any other bead |
| **Plan review** | autopilot | every product-owner plan is shown to the steward after it validates and before any bead exists | yes: it can send beads back to the product owner, and after `max_plan_revisions` its veto drops them |
| **Visual review** | every mode | a bead whose change touches `ui_paths` is user-facing; the steward follows the engineer's demo in the bead's own running copy | yes: the bead is approved only when the `visual` lens approves too |
| **Placement rules** | every mode | each accepted audit replaces a short list of rules ("where new controls go on this surface"), which the product owner, the engineers, the `ux` tester and the steward are given | no: guidance, never a hard rule |

### Audits

An audit is the demand kind `audit`, agent id `steward-audit-<n>`. It is
background work: lowest priority, at most one at a time, and it spends a
tester's slot, so a run never goes over `ammo` for it and the planner's
replan timing does not move because one ran.

It fires in autopilot when the run has its epic (the first audit follows the
first plan) and all of these hold:

- no audit is running and no back-off is in force;
- either no audit has ever finished for this repository, or at least
  `steward.audit_every` work beads have closed and `steward.audit_min_interval`
  has passed since the last one finished;
- fewer than `2 × steward.max_beads_per_audit` beads the steward filed are
  still not closed.

What sc does, in order: fetch the default branch and make a detached
worktree of its tip (the remote's tip when there is a remote) under
`<run-dir>/ux/audits/<n>/wt`; start the app there with `serve_command`
(`SC_UX_KIND=audit`); fire the steward with that worktree as its working
directory and a browser that may visit only the served origin; check the
report; stop the app and remove the worktree on every way out.

The steward is given its principles (thirteen, built in, plus the
repository's `principles` files), the flows files, the run's rules and vibes,
the repository context, the placement rules in force, the beads closed since
the last audit, the open beads, a summary of the previous audit, the base
URL, the viewports and the screenshot rule. It is told to walk every journey
at every viewport as a first-time user; take an accessibility snapshot at
each step and a screenshot where a person would pause (at most 40); state
each screen's purpose, count the actions visible before any menu is opened,
and assess it `clear`, `busy` or `overloaded`; read the code that renders a
surface before proposing to change it; propose at most
`max_beads_per_audit` beads, most valuable first, or none if nothing is
overloaded; and return the complete replacement set of placement rules.

Every bead must keep the **depth rule**: everything a person could do
before, they can still do after, from the same screen, in at most one more
interaction (two for management actions), under a label they would look
for. Each bead lists what it preserves, and sc adds two acceptance criteria
to it: every preserved capability is still reachable as described with its
tests still passing (selectors updated, none deleted or skipped), and the
implementation report carries a visual demo showing the surface before and
after any menu is opened.

A report is **rejected and retried with the reason** when it fails the
schema; when a screenshot it names is missing, empty or older than the
firing; when a configured viewport has no screenshot; when a finding names
an unknown screen or a bead an unknown finding; when it proposes more beads
than the cap; when its beads fail the checks a product owner's plan gets
(including duplicates of open beads); or when its placement rules break a
bound. A failed or rejected audit never fails the run: the next one waits
`audit_min_interval`, doubled for each failure in a row, up to 24 hours.

An accepted audit's beads are created under the run epic with the label
`sc:role:steward` and the metadata `sc_audit: <n>`; it is posted on the epic
as a `ux_audit` comment; and its files are written beside the screenshots
(see [Reading an audit](#reading-an-audit)). Beads the steward filed do not
count toward the signals backlog bound, and they are never plan-reviewed.

### Plan review

With `steward.plan_review` on (the default) in autopilot, the product
owner's plan instructions gain one paragraph: every bead that adds or
changes something a person sees ends its description with a line
`Placement: <which screen, which existing group or menu it goes in, and what
it sits beside or replaces>`. The `plan` schema does not change.

Once a plan has passed validation (for parallel planners, once it has been
reconciled), sc fires the steward on it (task `ux_plan_review`, policy
`read_only`, no browser, agent id `steward-plan-<round>`) inside the same
planning round, so the planning slot is held throughout. The steward is given
the candidate beads, the placement rules, the last audit's screens with their
counts and assessments, its principles and the repository context, and
answers with a `ux_plan_review`:

- `approve`, possibly with `note` items: each note's instruction is appended
  to its bead's description as `UX steward's placement note: <instruction>`.
- `revise`: the product owner is fired again (`po-plan-<round>-r<n>`) with
  its plan and a section "UX steward's objections", and returns a whole new
  plan, which is validated and reviewed again (`steward-plan-<round>-r<n>`).
  This happens at most `max_plan_revisions` times and does not count as a
  rejected plan.
- If the review still says `revise` after the last revision, **the veto
  falls**: the beads named in its revise items, and every bead that depends
  on one, are dropped; the rest is applied with its notes; a warning names
  what was dropped and why.
- **It fails closed.** If the review firing fails after the supervisor's
  retries, the plan is not applied. The planner counts it as a failed plan,
  with the same back-off, and says so in one warning.

Every review is published as a `ux_plan_reviewed` event and posted on the
run epic as a `ux_plan_review` comment.

### Visual review

With `steward.visual_review` on (the default), in every run mode:

- **User-facing is decided by sc, not by an agent.** When a round is
  submitted, sc lists the files the bead's branch changes against its merge
  base with the default branch. If any matches a `ui_paths` glob (the
  matcher `exclude` uses: a bare name matches anywhere, a directory matches
  everything under it, a pattern with a `/` matches the whole path), the
  bead is user-facing for the rest of its thread. Beads that review somebody
  else's pull request (D-11) never are.
- **The engineer writes the demo; the steward walks it.** The engineer's
  implement and address-feedback prompts gain a section "Demo environment"
  with the flows files and one instruction: if the change is visible to
  users, make it showable in the demo environment (extending the seeded demo
  data when the feature needs state to be seen) and list the steps in
  `demo`. The engineer never needs a browser. The demo in force is the
  latest non-empty one in the bead's thread, from an implementation report
  or from an answer to feedback.
- **No demo, no review.** A user-facing round with no demo in force gets a
  `visual` verdict of `changes` from sc itself, with one `major` item
  (`visual-r<n>-demo`) naming up to three of the matching files and asking
  for demo steps. No agent is fired for it.
- **The review.** The demand kind `visual` (task `visual_review`, agent id
  `steward-visual-<bead>-r<round>`) ranks with tester reviews, spends a
  tester's slot and is capped by `max_servers`. sc serves the bead's own
  worktree (`SC_UX_KIND=visual`) and fires the steward there with the bead,
  its acceptance criteria and Preserves, the latest implementation report
  with the demo, the change set the testers get, the placement rules, its
  principles and the flows. It follows the demo at every viewport,
  screenshots each step into `<run-dir>/ux/visual/<bead>/r<round>/shots/`,
  checks the change against the acceptance criteria, the depth rule and the
  placement rules, and then looks at the whole screen: did this addition push
  it over? Steps that do not lead to the change are a `changes` item.
- **In the loop.** A `visual` verdict is a full member of the review
  thread: consolidation, the engineer's answer, pushback (evaluated by the
  steward with the app served again, `steward-visual-<bead>-r<round>-pushback`,
  shots in `r<round>-pushback/shots/`), product-owner arbitration,
  re-review, the round cap and escalation work as for a tester lens, and an
  arbitration or escalation ruling can settle its items. A user-facing bead
  is approved only when the `visual` lens has approved as well.
- **When the app will not start** from the bead's worktree, sc tries once
  more, then records a `visual` verdict of `changes` with one `major` item
  (`visual-r<n>-serve`) carrying the end of the command's output, the way a
  failed check command becomes a `qa` item. It is never turned into an
  approval.
- **Delivery.** The pull request of a user-facing bead gains a section
  "Visual demo" with the demo steps and the line "Run `sc demo <bead-id>` to
  see it." Screenshots stay in the run directory; they are not uploaded.

### Placement rules

Each accepted audit's `rules` replace the stored set, atomically, at
`<repo-state-dir>/ux/placement-rules.json` (the repository's state
directory, `<state-home>/swarm-cannon/<repo-id>/`). They are cleaned like a
signals reading (control characters dropped, secrets masked) and bounded:
at most 40 rules, each at most 300 characters, the set at most 8 KiB. An
audit over a bound is rejected like any other invalid audit; an empty set is
valid and clears the list. `sc audit` never replaces them.

The set is read fresh for every firing and, when it is not empty, given as a
section "UX placement rules" to the product owner's plan ("Follow these when
deciding where a feature goes."), the engineer's implement and
address-feedback prompts ("Follow these. If your bead cannot be done without
breaking one, say so in your report."), the `ux` tester only ("A change that
adds a visible control to a surface against one of these rules is at least
`major`."), and every steward firing. They are written by an agent and are
guidance: they never enter the rules gate (`rules` in the config), and a
repository's own `principles` files, written by people, come before them.
`sc status` shows how many rules are stored and where.

## What the repository must provide

A second project wiring a real app to the steward implements exactly this.

### Config

Everything lives under `[steward]` in `<repo>/.swarm-cannon/config.toml` (or
the global file); [config.md](config.md#the-ux-steward-steward) lists every
key with its default. The keys are effective configuration: re-read on
`--resume`, not frozen with the run, and list keys are replaced by the
higher layer, not merged. With the steward enabled, `serve_command` and at
least one `flows` file are required, and so is at least one `ui_paths` glob
while `visual_review` is on. `[roles.steward] cartridge` and `model` choose
where the steward runs, like the other roles.

The steward runs only on Claude Code with a vision-capable Claude model,
through the tool policy `browse` ([cartridges.md](cartridges.md)): the
`claude` cartridge, or `dandelion`, which serves it only from its
`claude`, `claude-work` and `claude-animus` accounts. A run whose steward
cartridge cannot be given a browser refuses to start and says how to fix
it.

### The serve command

sc owns the app's lifecycle; the steward's own shell stays read-only. sc
runs `serve_command` with `sh -c`, the working directory set to the copy
being served (a detached worktree of the default branch for an audit, the
bead's own worktree for a visual review, either for `sc demo`), your whole
environment, and four more variables:

| Variable | Value |
|---|---|
| `SC_UX_PORT` | a free loopback port sc chose |
| `SC_UX_BASE_URL` | `http://127.0.0.1:<port>` |
| `SC_UX_ID` | a short name unique to this served copy (letters, digits, `_`), for naming an isolated database or data directory |
| `SC_UX_KIND` | `audit`, `visual` or `demo` |

The command must:

- **listen on `127.0.0.1:$SC_UX_PORT`**, and answer as that origin. It must
  **never redirect to `localhost`** or to any other host name: the browser
  may visit `http://127.0.0.1:<port>` and nothing else, so
  `http://localhost:<port>` is a different, blocked origin. An app that
  builds absolute URLs from a configured host (a Phoenix endpoint with
  `url: [host: "localhost"]`, for example) must take the host and port from
  `SC_UX_BASE_URL` instead, or its redirects and links will fail.
- serve its own assets. Scripts, fonts and styles from another origin (a
  CDN) do not load in the steward's browser. Same-origin WebSockets work.
- stay in the foreground, and exit on SIGTERM. sc stops it on every way
  out: SIGTERM to its process group, a grace period, SIGKILL, and anything
  that left the group is reaped.
- prepare its own seeded demo data, the same every time it starts, and keep
  it apart from every other copy (use `SC_UX_ID`). Two copies can run at
  once (`steward.max_servers`, default 2).
- use no real external service: no real payments, mail or third-party APIs.
- start from a fresh checkout: the worktree has no build output and no
  ignored files, so the command builds or fetches what it needs within
  `serve_timeout` (10 minutes by default).

sc polls `GET $SC_UX_BASE_URL<ready_path>` once a second and counts the app
as up at its first 2xx. A redirect is not ready: point `ready_path` at a
page that answers directly (`/` or a health check). No 2xx within
`serve_timeout` is a failure, reported with the last 4 KiB of the command's
output. `sc demo` runs the same command for a person, which is the quickest
way to try it.

### The flows files

Markdown files (`steward.flows`) that tell the steward how to get in and
what people do: how to sign in (a seeded user and password, or "nobody signs
in"), and each journey as numbered steps starting from a path. Write them
for a first-time user and keep them true: the engineers get them as their
"Demo environment" too. The same file rules as `rules` apply: paths relative
to the config file's directory, UTF-8, at most 64 KiB each.

If a journey has to accept a confirmation dialog (`window.confirm`, which
Phoenix's `data-confirm` uses), say so in the flow: the steward dismisses
every dialog unless the flow it is walking (in a visual review, the
engineer's demo) says to accept it, so an audit never deletes demo data it
still needs.

`steward.principles` files are product-specific UX principles in the same
format, given after the built-in ones.

### `ui_paths`

Globs, in the syntax `exclude` takes, for the files whose change a person
can see: templates, components, styles, client code. A bead whose diff
touches one needs a demo and the steward's approval. Leave out what is not
seen (back-end code, migrations), or every bead will need a demo.

A pattern is tried against the whole path, against each name in it, and
against every directory the file is in. So `lib/my_app_web` covers every
file under that directory, `*.heex` covers every template wherever it is,
and a bare name such as `web` covers any directory called `web` at any
depth.

## Configuration, worked through

A Phoenix app whose demo data comes from a seed script, served by a small
wrapper script in the repository:

```toml
# <repo>/.swarm-cannon/config.toml
[steward]
enabled = true
serve_command = "bin/ux-serve"
ready_path = "/health"
serve_timeout = "15m"
flows = ["../docs/ux/flows.md"]
principles = ["../docs/ux/principles.md"]
ui_paths = ["lib/my_app_web", "assets/css", "assets/js", "*.heex"]
viewports = ["1280x800", "390x844"]
audit_every = 10
audit_min_interval = "2h"
max_beads_per_audit = 3
max_plan_revisions = 1

[roles.steward]
cartridge = "claude"
model = "claude-opus-5-5"
```

```sh
#!/bin/sh
# bin/ux-serve: start the app for sc on 127.0.0.1:$SC_UX_PORT with its own
# database and seeded demo data.
set -eu
export MIX_ENV=dev PORT="$SC_UX_PORT" PHX_HOST=127.0.0.1
export DATABASE_URL="ecto://postgres:postgres@127.0.0.1/my_app_ux_$SC_UX_ID"
mix deps.get >/dev/null
mix ecto.reset            # create, migrate and run priv/repo/seeds.exs
exec mix phx.server       # foreground; exits on SIGTERM
```

Configure the endpoint's `url` and `check_origin` from `PHX_HOST` and
`PORT` (in `config/runtime.exs`), so every redirect and LiveView socket
stays on `http://127.0.0.1:$SC_UX_PORT`.

Check it in this order:

1. `sc demo` serves the default branch and prints the URL; open it and walk
   a flow by hand. Ctrl-C stops it and removes the copy.
2. `sc doctor` (with `enabled = true`) checks the serve command, that each
   flows and principles file reads, that the browser command is on `PATH`,
   that the Chromium the pinned browser server needs is installed (and
   prints the command that installs it), and that the steward's cartridge
   can be given a browser.
3. `sc audit` runs one audit and prints the screens, findings and proposed
   beads without filing anything.
4. Then run autopilot as usual.

The repository's own `testdata/ux-fixture` is a complete small example: a
static site with an overloaded chat reply, a table page buried under its
chrome, a clean settings page, and `flows.md` describing three journeys.

## The messages

Every steward reply is checked by sc before anything acts on it. The JSON
Schemas, with valid and invalid examples, are in [schemas/](schemas/README.md).

| Message | Who writes it | Where it goes |
|---|---|---|
| `ux_audit` | the steward, for an audit | checked, then posted on the run epic; `audit.json` beside the screenshots |
| `ux_plan_review` | the steward, for a plan | checked against the plan's keys, then posted on the run epic |
| `verdict` with `lens: "visual"` and `screenshots` | the steward, for a visual review | on the bead, like a tester's verdict; `screenshots` is required for this lens and checked against the shots directory |
| `verdict` with `lens: "visual"`, actor `sc:feedback` | sc itself (no demo, or the app did not start) | on the bead |
| `impl_report` with `demo` | the engineer | on the bead |
| `response` with `demo` | the engineer, answering feedback | on the bead |

`ux_audit`, in short:

```json
{
  "type": "ux_audit",
  "commit": "<sha audited; sc overwrites it with the one it checked out>",
  "summary": "…",
  "screens": [
    { "id": "chat-reply", "title": "Chat", "flow": "Act on a reply", "url": "/chat.html",
      "purpose": "Read the reply and act on it.", "visible_actions": 15,
      "assessment": "overloaded", "screenshots": ["03-chat-reply-1280x800.png"] }
  ],
  "findings": [
    { "id": "F1", "screen": "chat-reply", "principle": "choice_overload",
      "severity": "major", "evidence": "12 text actions in two rows under every reply.",
      "screenshots": ["03-chat-reply-1280x800.png"] }
  ],
  "beads": [
    { "key": "reply-menus", "title": "Group the actions under a reply",
      "description": "…", "acceptance": ["…"], "type": "task", "priority": 1,
      "size": "m", "deps": [], "findings": ["F1"],
      "preserves": [ { "capability": "Translate a reply",
                       "now": "a link under every reply",
                       "after": "in the More menu under every reply" } ] }
  ],
  "rules": [ { "surface": "Actions under a chat message", "rule": "At most four controls visible." } ]
}
```

`assessment` is `clear`, `busy` or `overloaded`; `severity` is `major` or
`minor`; `principle` is one of `purpose`, `choice_overload`,
`progressive_disclosure`, `hierarchy`, `grouping`, `placement`,
`content_first`, `consistency`, `conservation_of_complexity`, `minimalism`,
`targets_and_touch`, `accessibility`, `empty_states`. `screens`, each
screen's and finding's `screenshots`, each bead's `findings` and
`preserves` must not be empty; `beads` and `rules` may be.

Screenshots are named `<two-digit step>-<screen-id>-<WIDTHxHEIGHT>.png` in
an audit and `<step>-<WIDTHxHEIGHT>.png` in a visual review, so sc can tell
that every viewport was looked at.

`ux_plan_review`:

```json
{
  "type": "ux_plan_review",
  "outcome": "revise",
  "items": [
    { "bead": "share", "action": "revise", "issue": "overloads_surface",
      "detail": "The row under a reply already holds 12 actions.",
      "instruction": "Put sharing in the reply's More menu." }
  ]
}
```

`outcome` is `revise` exactly when at least one item's `action` is
`revise`; `action` is `note` or `revise`; `issue` is `no_placement`,
`overloads_surface`, `duplicates_existing_ui`, `breaks_placement_rule` or
`other`; `bead` must be a key of the plan under review.

The demo, in an `impl_report` or a `response`:

```json
"demo": {
  "steps": [
    { "open": "/chat.html", "look_for": "One row of actions under the reply." },
    { "open": "/chat.html", "do": "Open the More menu under the reply.",
      "look_for": "Translate and Save in the menu." }
  ],
  "notes": "No sign-in needed."
}
```

One to twelve steps; `open` is a path on the served app, `do` is optional.

## Reading an audit

A run's audit `<n>` lives in `<run-dir>/ux/audits/<n>/`; an `sc audit` in
`<repo-state-dir>/audits/<UTC timestamp>/`. Each holds:

- `audit.md`, the readable report: the summary, a table of screens (title,
  URL, assessment, visible actions), the findings with their principle,
  severity and evidence, each proposed bead with what it preserves (and,
  in a run, the bead id it was filed as), and the placement rules.
- `audit.json`, the same as data: the audited commit and branch, the
  viewports, the outcome (`filed`, `clean`, `rejected`, `failed`), the
  filed bead ids by key, and the report.
- `shots/`, every screenshot, named as above, so each finding can be
  checked against what the steward saw.
- `prompts/` (for `sc audit`) or the run's `prompts/steward-audit-<n>.md`,
  the exact prompt the steward was given.

Read the screens first: an `overloaded` screen with a high
`visible_actions` count and a finding that cites a principle by name is the
steward's case; a `clear` screen with no findings is the steward saying the
screen is fine, which is a valid answer. Then read each bead's Preserves:
nothing a person can do today may be missing from it.

In a run, `sc status` has a `steward:` line (the last audit's time,
outcome and counts, what the next audit is waiting for, failures in a row,
the last error, and plan-review counts) and a `placement rules:` line. The
event log has `ux_audit_finished` (audit number, outcome, counts of
screens, findings and beads, and the error for a failure) and
`ux_plan_reviewed` (round, revision, outcome, counts of notes, revise items
and dropped beads). The audit is also on the run epic, as `bd show <epic>`
prints it. Between runs, `<repo-state-dir>/ux/state.json` keeps when the
repository was last audited and of which commit, so the cadence survives a
restart.

## Commands

- `sc audit [PATH]` runs one audit and reports it, with `--json` for
  scripts. It files nothing and never replaces the stored placement rules.
  It needs only `serve_command` and a flows file, not `enabled`. Exit 0 when
  an audit was produced, 1 otherwise.
- `sc demo [BEAD-ID]` serves the app for a person until Ctrl-C: a bead's
  worktree from the most recent run when it still exists, otherwise the
  default branch. With a bead id it prints the demo steps in force for that
  bead after the URL.
- `make steward-canary` (in this repository) runs one real audit of
  `testdata/ux-fixture` by the steward on Claude and checks its judgement:
  `chat.html` and `object.html` assessed `overloaded`, `clear.html` not, at
  least one bead on each overloaded page, every bead preserving something,
  and every named screenshot on disk. It needs `claude` logged in, `npx` and
  the browser server's Chromium; without one of them it says what is
  missing and skips (the script exits 2; `make` reports any non-zero
  status as 2, so read the message). `SC_STEWARD_CANARY_MODEL` picks the
  model (default `claude-opus-5-5`; it must read images). It uses throwaway
  `XDG_CONFIG_HOME` and `XDG_STATE_HOME` directories and your own Claude
  login, and spends one audit's worth of model time.

## Limits and things to know

- **Rebuild `sc dash` and `sc watch`.** An `sc dash` or `sc watch` binary
  built before the steward existed cannot decode the new `steward` role,
  which every steward firing in a run's event log names (roles are decoded
  strictly), nor the two new event kinds. Rebuild it from this version
  before watching a run that has the steward on.
- **Chromium.** The default `steward.browser_command` is the Playwright MCP
  server pinned in `sc` (`npx -y @playwright/mcp@0.0.84`). It drives its own
  Chromium build from the Playwright cache, which is not installed by
  default: `npx -y @playwright/mcp@0.0.84 install-browser chrome-for-testing`
  installs it, and `sc doctor` says so when it is missing. The first use of
  `npx` downloads the package. `PLAYWRIGHT_*` variables do not reach the
  server; a custom browser cache needs `[cartridges.claude] env`.
- **One origin.** The browser may visit only the served origin; sc adds the
  flags that enforce it, whatever `browser_command` says. A navigation right
  after a refused one can fail once ("interrupted by another navigation");
  the steward is told to try it once more before it calls a step broken.
- **Nothing the steward writes becomes a hard rule.** Its beads ship like
  any other bead (engineer, testers, delivery, auto-merge where the run has
  it); its placement rules are guidance; its veto is binding only on the
  plan it reviewed.
- **Ammo is never exceeded.** Audits and visual reviews spend tester slots;
  plan reviews run inside the planning slot. The D-05 allocation does not
  change.
- **When the steward cannot do its job**, the gate stays shut and a person
  is told: an unreviewable plan is not applied, and a user-facing bead whose
  app will not start gets a `major` item, never an approval.
