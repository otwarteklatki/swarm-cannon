package dandelion

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
)

func TestParseAccounts_ValidShapes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  string
		want []Account
	}{
		{
			name: "array with optional fields and unknown fields",
			raw:  `[{"id":"acct-a","driver":"claude","vision":true,"extra":"ignored"},{"id":"acct-b","driver":"codex","home":"/tmp/codex-b","rank":2},{"id":"acct-c","driver":"nosuchcli"}]`,
			want: []Account{
				{ID: "acct-a", Driver: DriverClaude, Vision: true},
				{ID: "acct-b", Driver: DriverCodex, Home: "/tmp/codex-b"},
				{ID: "acct-c", Driver: "nosuchcli"},
			},
		},
		{
			name: "wrapper object with accounts field and unknown envelope fields",
			raw:  `{"version":2,"accounts":[{"id":"acct-a","driver":"claude"},{"id":"acct-b","driver":"kilo"}]}`,
			want: []Account{
				{ID: "acct-a", Driver: DriverClaude},
				{ID: "acct-b", Driver: DriverKilo},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseAccounts(tc.raw)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestAccounts_Errors(t *testing.T) {
	t.Run("old dandelion without accounts subcommand", func(t *testing.T) {
		f := isolate(t, false)
		failAccounts(t, f.router, 1, "unknown command \"accounts\"\nusage: dandelion [route]\n")

		a, _, _ := newAdapter(t, config.Cartridge{})
		st, err := a.Detect(context.Background())
		e := cerr(t, err)
		assert.Equal(t, cartridge.KindNotInstalled, e.Kind)
		assert.False(t, st.Ready())
		assert.Contains(t, err.Error(), "dandelion")
		assert.Contains(t, err.Error(), `unknown command "accounts"`)
		assert.Contains(t, err.Error(), "upgrade to a dandelion that has `dandelion accounts --json`")
		assert.Contains(t, st.Detail, `unknown command "accounts"`)

		// Run on the same adapter returns the cached error without shelling out again.
		_, err2 := a.Run(context.Background(), spec(t, cartridge.ToolReadOnly, okEnv(t)))
		assert.Equal(t, err, err2)
		assert.Len(t, accountCalls(t, f.router), 1)

		// Run on a fresh adapter hits the same error directly.
		b, _, _ := newAdapter(t, config.Cartridge{})
		_, err3 := b.Run(context.Background(), spec(t, cartridge.ToolReadOnly, okEnv(t)))
		e3 := cerr(t, err3)
		assert.Equal(t, cartridge.KindNotInstalled, e3.Kind)
		assert.Contains(t, err3.Error(), "dandelion")
		assert.Contains(t, err3.Error(), `unknown command "accounts"`)
		assert.Contains(t, err3.Error(), "upgrade to a dandelion that has `dandelion accounts --json`")
	})

	t.Run("custom command name appears in upgrade error", func(t *testing.T) {
		f := isolate(t, false)
		failAccounts(t, f.router, 1, "unknown command \"accounts\"\n")
		a, _, _ := newAdapter(t, config.Cartridge{Command: f.router.Path})
		_, err := a.Detect(context.Background())
		e := cerr(t, err)
		assert.Equal(t, cartridge.KindNotInstalled, e.Kind)
		assert.Contains(t, err.Error(), f.router.Path)
		assert.Contains(t, err.Error(), "accounts --json")
		assert.Contains(t, err.Error(), `unknown command "accounts"`)
		assert.Contains(t, err.Error(), "dandelion accounts --json")
	})

	t.Run("unstartable executable returns crash with documented message", func(t *testing.T) {
		badBin := filepath.Join(t.TempDir(), "bad-dandelion")
		require.NoError(t, os.WriteFile(badBin, []byte("not a valid executable\n"), 0o755))

		a, _, _ := newAdapter(t, config.Cartridge{Command: badBin})
		st, err := a.Detect(context.Background())
		e := cerr(t, err)
		assert.Equal(t, cartridge.KindCrash, e.Kind)
		assert.False(t, st.Ready())
		assert.Contains(t, err.Error(), "starting dandelion accounts --json")
		assert.Contains(t, err.Error(), badBin)
		assert.Contains(t, st.Detail, "starting dandelion accounts --json")
	})

	cases := []struct {
		name   string
		stdout string
		substr string
	}{
		{"non-JSON text", "not json at all\n", "did not print a JSON account list"},
		{"empty stdout", "", "did not print a JSON account list"},
		{"JSON scalar", "42\n", "did not print a JSON account list"},
		{"object without accounts field", `{"items":[]}`, "did not print a JSON account list"},
		{"object with null accounts", `{"accounts":null}`, "did not print a JSON account list"},
		{"array with null entry", `[null]`, "did not print a JSON account list"},
		{"trailing garbage", `[{"id":"acct-a","driver":"claude"}] trailing`, "did not print a JSON account list"},
		{"empty array", `[]`, "returned an empty account list"},
		{"empty wrapper array", `{"accounts":[]}`, "returned an empty account list"},
		{"empty id", `[{"id":"","driver":"claude"}]`, "has an account with an empty id"},
		{"missing id", `[{"driver":"claude"}]`, "has an account with an empty id"},
		{"duplicate id", `[{"id":"acct-a","driver":"claude"},{"id":"acct-a","driver":"codex"}]`, `lists duplicate account id "acct-a"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := isolate(t, false)
			setAccountsJSON(t, f.router, tc.stdout)
			a, _, _ := newAdapter(t, config.Cartridge{})
			_, err := a.Detect(context.Background())
			e := cerr(t, err)
			assert.Equal(t, cartridge.KindNotInstalled, e.Kind)
			assert.Contains(t, err.Error(), tc.substr)

			_, err2 := a.Run(context.Background(), spec(t, cartridge.ToolReadOnly, okEnv(t)))
			assert.Equal(t, err, err2, "errors are cached per adapter")
			assert.Len(t, accountCalls(t, f.router), 1)
		})
	}
}

func TestAccounts_PolicyAndDisabled(t *testing.T) {
	t.Parallel()
	accounts := []Account{
		{ID: "acct-claude-v", Driver: DriverClaude, Vision: true},
		{ID: "acct-claude-nv", Driver: DriverClaude},
		{ID: "acct-agy", Driver: DriverAgy},
		{ID: "acct-kimi", Driver: DriverKimi},
		{ID: "acct-grok", Driver: DriverGrok},
		{ID: "acct-codex", Driver: DriverCodex, Home: "/tmp/codex-alt"},
		{ID: "acct-cursor", Driver: DriverCursor},
		{ID: "acct-junie", Driver: DriverJunie},
		{ID: "acct-hermes", Driver: DriverHermes},
		{ID: "acct-kilo", Driver: DriverKilo},
		{ID: "acct-unknown", Driver: "nosuchcli"},
	}
	available := func(Driver) bool { return true }
	assert.Equal(t, []string{"acct-claude-v", "acct-claude-nv"},
		allowedAccounts(accounts, builtinDrivers, cartridge.ToolReadOnly, available))
	assert.Equal(t, []string{"acct-claude-v", "acct-claude-nv", "acct-kimi", "acct-grok", "acct-codex", "acct-hermes", "acct-kilo"},
		allowedAccounts(accounts, builtinDrivers, cartridge.ToolReadExec, available))
	assert.Equal(t, []string{"acct-claude-v", "acct-claude-nv", "acct-agy", "acct-kimi", "acct-grok", "acct-codex", "acct-cursor", "acct-junie", "acct-hermes", "acct-kilo"},
		allowedAccounts(accounts, builtinDrivers, cartridge.ToolReadWrite, available))
	assert.Equal(t, []string{"acct-claude-v"},
		allowedAccounts(accounts, builtinDrivers, cartridge.ToolBrowse, available))

	for policy, want := range map[cartridge.ToolPolicy]string{
		cartridge.ToolReadOnly:  "acct-agy,acct-kimi,acct-grok,acct-codex,acct-cursor,acct-junie,acct-hermes,acct-kilo,acct-unknown",
		cartridge.ToolBrowse:    "acct-claude-nv,acct-agy,acct-kimi,acct-grok,acct-codex,acct-cursor,acct-junie,acct-hermes,acct-kilo,acct-unknown",
		cartridge.ToolReadExec:  "acct-agy,acct-cursor,acct-junie,acct-unknown",
		cartridge.ToolReadWrite: "acct-unknown",
	} {
		allowed := allowedAccounts(accounts, builtinDrivers, policy, available)
		assert.Equal(t, want, Disabled(accounts, allowed, ""), policy)
	}
}
