package dandelion

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
)

// Driver says which of sc's adapters can launch a dandelion account.
type Driver string

// Drivers.
const (
	// DriverNone is an account sc has no adapter for. The router is told to
	// skip it (DANDELION_DISABLE) and a route naming it is treated as no route.
	DriverNone Driver = ""
	// DriverClaude launches the account through the Claude Code adapter,
	// which holds every tool policy natively.
	DriverClaude Driver = "claude"
	// DriverCursor launches the account through the Cursor Agent adapter,
	// which has no tool controls, so only read_write firings may use it.
	DriverCursor Driver = "cursor"
	DriverAgy    Driver = "agy"
	DriverCodex  Driver = "codex"
	DriverKimi   Driver = "kimi"
	DriverGrok   Driver = "grok"
	DriverJunie  Driver = "junie"
	DriverHermes Driver = "hermes"
	DriverKilo   Driver = "kilo"
)

// Account is one dandelion account reported by `<command> accounts --json`.
// Unknown JSON fields are ignored.
type Account struct {
	// ID is the account id: the account token a route line ends with and a
	// DANDELION_DISABLE entry. Required, non-empty and unique.
	ID string `json:"id"`
	// Driver names the delegated CLI adapter (claude, cursor, agy, codex,
	// kimi, grok, junie, hermes or kilo). An account whose driver is not in
	// builtinDrivers is never routed and is always put in DANDELION_DISABLE.
	Driver Driver `json:"driver"`
	// Home is the account's optional config home: absolute or `~/`-prefixed
	// (expanded against the user's home directory). Applied as
	// CLAUDE_CONFIG_DIR for claude and CODEX_HOME for codex; empty leaves the
	// CLI on its default home.
	Home string `json:"home,omitempty"`
	// Vision reports whether the account's models read images and may serve
	// browse. Defaults to false so an account serves browse only once marked.
	Vision bool `json:"vision,omitempty"`
}

// parseAccounts decodes stdout of `<command> accounts --json`. Stdout must be
// either a JSON array of account objects or an object whose `accounts` field
// is that array. Unknown fields are ignored.
func parseAccounts(raw string) ([]Account, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("dandelion accounts --json did not print a JSON account list")
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	var top json.RawMessage
	if err := dec.Decode(&top); err != nil {
		return nil, fmt.Errorf("dandelion accounts --json did not print a JSON account list: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, errors.New("dandelion accounts --json did not print a JSON account list: trailing output")
	}
	top = bytes.TrimSpace(top)
	if len(top) == 0 {
		return nil, errors.New("dandelion accounts --json did not print a JSON account list")
	}

	var listRaw json.RawMessage
	switch top[0] {
	case '[':
		listRaw = top
	case '{':
		var env struct {
			Accounts *json.RawMessage `json:"accounts"`
		}
		if err := json.Unmarshal(top, &env); err != nil || env.Accounts == nil {
			return nil, errors.New("dandelion accounts --json did not print a JSON account list")
		}
		listRaw = bytes.TrimSpace(*env.Accounts)
		if len(listRaw) == 0 || listRaw[0] != '[' {
			return nil, errors.New("dandelion accounts --json did not print a JSON account list")
		}
	default:
		return nil, errors.New("dandelion accounts --json did not print a JSON account list")
	}

	var items []json.RawMessage
	if err := json.Unmarshal(listRaw, &items); err != nil {
		return nil, fmt.Errorf("dandelion accounts --json did not print a JSON account list: %w", err)
	}
	if len(items) == 0 {
		return nil, errors.New("dandelion accounts --json returned an empty account list")
	}
	out := make([]Account, 0, len(items))
	seen := make(map[string]bool, len(items))
	for i, item := range items {
		item = bytes.TrimSpace(item)
		if len(item) == 0 || item[0] != '{' {
			return nil, fmt.Errorf("dandelion accounts --json did not print a JSON account list: entry %d is not an object", i)
		}
		var acct Account
		if err := json.Unmarshal(item, &acct); err != nil {
			return nil, fmt.Errorf("dandelion accounts --json did not print a JSON account list: entry %d: %w", i, err)
		}
		if strings.TrimSpace(acct.ID) == "" {
			return nil, fmt.Errorf("dandelion accounts --json has an account with an empty id (entry %d)", i)
		}
		if seen[acct.ID] {
			return nil, fmt.Errorf("dandelion accounts --json lists duplicate account id %q", acct.ID)
		}
		seen[acct.ID] = true
		out = append(out, acct)
	}
	return out, nil
}

// validAccountHome reports whether home is empty, an absolute path, or
// prefixed with `~/`.
func validAccountHome(home string) bool {
	if home == "" {
		return true
	}
	return filepath.IsAbs(home) || strings.HasPrefix(home, "~/")
}

// expandHome returns home as an absolute path, expanding a `~/` prefix
// against homeDir. Callers must check validAccountHome first.
func expandHome(id, home string, homeDir func() (string, error)) (string, error) {
	if home == "" || filepath.IsAbs(home) {
		return home, nil
	}
	base, err := homeDir()
	if err != nil {
		return "", fmt.Errorf("resolving home for dandelion account %q: %w", id, err)
	}
	return filepath.Join(base, strings.TrimPrefix(home, "~/")), nil
}

// accountByID returns the account entry for id.
func accountByID(accounts []Account, id string) (Account, bool) {
	for _, acct := range accounts {
		if acct.ID == id {
			return acct, true
		}
	}
	return Account{}, false
}

// Disabled returns the DANDELION_DISABLE value that leaves the router only
// the allowed ids: every other account in accounts, plus whatever the user
// already disabled (extra), deduplicated in accounts order with the user's
// own unknown ids last.
func Disabled(accounts []Account, allowed []string, extra string) string {
	var out []string
	seen := map[string]bool{}
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	user := map[string]bool{}
	for _, id := range strings.Split(extra, ",") {
		user[strings.TrimSpace(id)] = true
	}
	for _, acct := range accounts {
		if !slices.Contains(allowed, acct.ID) || user[acct.ID] {
			add(acct.ID)
		}
	}
	for _, id := range strings.Split(extra, ",") {
		add(strings.TrimSpace(id))
	}
	return strings.Join(out, ",")
}

// Efforts is the routed effort vocabulary shared by Claude, agy, Codex, Kimi,
// Grok, Hermes and Kilo. Junie declares a narrower list in its own adapter. Anything
// outside the selected driver's list is dropped rather than rewritten.
var Efforts = []string{"low", "medium", "high", "xhigh", "max"}

// NoRoute is what the router prints when nothing is routable.
const NoRoute = "none"

// Route is one answer of "dandelion route": the model, the effort when the
// line has one, and the account to launch it on.
type Route struct {
	Model   string
	Effort  string
	Account string
}

// String renders the route the way the router printed it.
func (r Route) String() string {
	if r.Effort == "" {
		return r.Model + " " + r.Account
	}
	return r.Model + " " + r.Effort + " " + r.Account
}

// ParseRoute reads one route line, "<model>[ <effort>] <account>". The
// error names the line when it has the wrong number of fields; "none" is
// not a route and is an error too (the caller checks for it first).
func ParseRoute(line string) (Route, error) {
	f := strings.Fields(line)
	switch len(f) {
	case 2:
		return Route{Model: f[0], Account: f[1]}, nil
	case 3:
		return Route{Model: f[0], Effort: f[1], Account: f[2]}, nil
	default:
		return Route{}, fmt.Errorf("route line %q is not \"<model>[ <effort>] <account>\"", line)
	}
}
