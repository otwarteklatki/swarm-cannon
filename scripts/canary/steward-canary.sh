#!/bin/sh
# steward-canary.sh — one real UX audit of the fixture (`make steward-canary`).
#
# The mock-cartridge tests prove the UX steward's loop; this proves its
# judgement, once, on a real model. It copies testdata/ux-fixture into a
# throwaway git repository, turns the steward on with the real Claude
# cartridge, runs `sc audit --json` against it, and passes only if all of
# these hold:
#
#   1. the audit validated (sc checked it and printed it);
#   2. the screens whose url ends in chat.html and object.html are both
#      assessed overloaded;
#   3. no screen whose url ends in clear.html is overloaded, and no bead
#      cites a finding on it;
#   4. at least one bead cites a finding on each of the two overloaded pages;
#   5. every bead has at least one preserves entry;
#   6. every screenshot the audit names exists.
#
# It needs a real login, a network and a few dollars of model time, so it
# never runs in CI or under `go test`. sc gets throwaway config and state
# directories (XDG_CONFIG_HOME and XDG_STATE_HOME point inside a temporary
# directory); HOME and CLAUDE_CONFIG_DIR are left alone so `claude` finds
# its own login, the way `make cartridge-conformance` uses the real CLI.
# Nothing is written to your own sc configuration or state, and nothing is
# filed: `sc audit` only reports.
#
# Usage:
#   scripts/canary/steward-canary.sh [--keep]
#
#   --keep   leave the temporary directory (the repository, the audit with
#            its screenshots, the steward's prompt) on disk and print its path
#
# Environment:
#   SC_STEWARD_CANARY_MODEL   the model the steward runs on (default
#                             claude-opus-5-5); it must read images
#
# Exit status: 0 every condition held; 1 the audit failed or a condition did
# not hold; 2 skipped, because claude, npx or the Chromium build the browser
# server needs is missing (the message says how to install it).

set -eu

root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
model=${SC_STEWARD_CANARY_MODEL:-claude-opus-5-5}

keep=0
for arg in "$@"; do
	case "$arg" in
	--keep) keep=1 ;;
	-h | --help)
		sed -n '2,/^$/p' "$0" | sed 's/^# \{0,1\}//'
		exit 0
		;;
	*)
		echo "steward-canary: unknown argument: $arg (try --help)" >&2
		exit 1
		;;
	esac
done

skip() {
	echo "steward-canary: SKIPPED: $*" >&2
	exit 2
}

for tool in go git; do
	command -v "$tool" >/dev/null 2>&1 || {
		echo "steward-canary: $tool is not on PATH" >&2
		exit 1
	}
done
command -v claude >/dev/null 2>&1 ||
	skip "claude is not on PATH; the canary fires the real Claude Code CLI with your login (install Claude Code and run claude once to log in)"
command -v npx >/dev/null 2>&1 ||
	skip "npx is not on PATH; the steward's browser server is started with it (install Node.js)"

work=$(mktemp -d "${TMPDIR:-/tmp}/sc-steward-canary.XXXXXXXX")
if [ "$keep" -eq 1 ]; then
	trap 'echo "steward-canary: kept $work" >&2' EXIT
else
	trap 'rm -rf "$work"' EXIT
fi
bin=$work/bin
repo=$work/repo
mkdir -p "$bin" "$work/config/swarm-cannon" "$work/state"

# --- the binaries (built into the temporary directory, never installed) ----
echo "steward-canary: building sc, the fixture's server and the checker" >&2
(cd "$root" && go build -o "$bin/sc" ./cmd/sc)
(cd "$root" && go build -o "$bin/ux-fixture-serve" ./scripts/demo/uxfixture)
(cd "$root" && go build -o "$bin/stewardcheck" ./scripts/canary/stewardcheck)

# --- the fixture repository --------------------------------------------------
GIT_CONFIG_NOSYSTEM=1
GIT_CONFIG_GLOBAL=/dev/null
GIT_AUTHOR_NAME="Fixture Author"
GIT_AUTHOR_EMAIL=fixture@example.com
GIT_COMMITTER_NAME="Fixture Author"
GIT_COMMITTER_EMAIL=fixture@example.com
GIT_TERMINAL_PROMPT=0
export GIT_CONFIG_NOSYSTEM GIT_CONFIG_GLOBAL GIT_TERMINAL_PROMPT
export GIT_AUTHOR_NAME GIT_AUTHOR_EMAIL GIT_COMMITTER_NAME GIT_COMMITTER_EMAIL

cp -R "$root/testdata/ux-fixture" "$repo"
mkdir -p "$repo/.swarm-cannon"
cat >"$repo/.swarm-cannon/config.toml" <<EOF
[steward]
enabled = true
serve_command = '$bin/ux-fixture-serve'
flows = ["../flows.md"]
ui_paths = ["*.html", "*.css"]
EOF
git -C "$repo" init -q -b main
git -C "$repo" add -A
git -C "$repo" commit -q -m "The UX fixture"

# --- sc's own configuration: throwaway, and only the steward's cartridge ----
cat >"$work/config/swarm-cannon/config.toml" <<EOF
active_cartridge = "claude"

[cartridges.claude]
model = "$model"

[roles.steward]
cartridge = "claude"
model = "$model"
EOF
XDG_CONFIG_HOME=$work/config
XDG_STATE_HOME=$work/state
export XDG_CONFIG_HOME XDG_STATE_HOME

# --- Chromium: sc doctor's own row asks the pinned browser server ----------
echo "steward-canary: asking the browser server which Chromium it needs" >&2
"$bin/sc" doctor --repo "$repo" --json >"$work/doctor.json" 2>"$work/doctor.err" || true
if ! "$bin/stewardcheck" chromium "$work/doctor.json" >"$work/chromium.txt"; then
	cat "$work/chromium.txt" >&2
	skip "the browser server has no Chromium to drive; install it with the command above"
fi
cat "$work/chromium.txt" >&2

# --- one audit ---------------------------------------------------------------
echo "steward-canary: one UX audit of the fixture by $model (this takes minutes and spends model time)" >&2
status=0
"$bin/sc" audit "$repo" --json >"$work/audit.json" || status=$?
if [ "$status" -ne 0 ]; then
	echo "steward-canary: FAIL the audit validated: sc audit exited $status" >&2
	exit 1
fi

status=0
"$bin/stewardcheck" audit "$work/audit.json" || status=$?
dir=$(find "$work/state/swarm-cannon" -type d -path '*/audits/*' -name shots -print 2>/dev/null | head -1)
if [ -n "$dir" ]; then
	echo "steward-canary: the audit and its screenshots: $(dirname "$dir")" >&2
fi
if [ "$status" -ne 0 ]; then
	echo "steward-canary: FAILED" >&2
	exit 1
fi
echo "steward-canary: passed" >&2
