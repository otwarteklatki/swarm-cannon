package dandelion

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/agy"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/codex"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/grok"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/hermes"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/junie"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/kilo"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/kimi"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
	"github.com/otwarteklatki/swarm-cannon/internal/testutil"
)

type fakeDriver struct {
	native  bool
	configs []config.Cartridge
	specs   []cartridge.RunSpec
}

func (f *fakeDriver) factory(name string, cfg config.Cartridge) (cartridge.Cartridge, error) {
	f.configs = append(f.configs, cfg)
	return &fakeDriverCartridge{name: name, owner: f}, nil
}

type fakeDriverCartridge struct {
	name  string
	owner *fakeDriver
}

func (f *fakeDriverCartridge) Name() string { return f.name }

func (f *fakeDriverCartridge) Detect(context.Context) (cartridge.Status, error) {
	return cartridge.Status{Installed: true}, nil
}

func (f *fakeDriverCartridge) Run(_ context.Context, spec cartridge.RunSpec) (cartridge.Session, error) {
	f.owner.specs = append(f.owner.specs, spec)
	pipe := cartridge.NewPipe(f.name, nil)
	pipe.Finish(cartridge.Result{Output: "fake"}, nil)
	return pipe, nil
}

func (f *fakeDriverCartridge) ToolPolicyEnforcement(policy cartridge.ToolPolicy) (agents.Enforcement, error) {
	if !policy.Valid() {
		return agents.Enforcement{}, fmt.Errorf("invalid policy %q", policy)
	}
	if !f.owner.native && policy != cartridge.ToolReadWrite {
		return agents.Enforcement{}, fmt.Errorf("no native controls")
	}
	return agents.Enforcement{
		Cartridge: f.name,
		Policy:    policy,
		Mode:      agents.EnforceNative,
		Controls:  []string{"--fake-policy", string(policy)},
	}, nil
}

func TestBuiltinDriversCapabilitiesAndHomeEnv(t *testing.T) {
	t.Parallel()
	wantHomeEnv := map[Driver]string{
		DriverClaude: "CLAUDE_CONFIG_DIR",
		DriverCodex:  "CODEX_HOME",
		DriverCursor: "",
		DriverAgy:    "",
		DriverKimi:   "",
		DriverGrok:   "",
		DriverJunie:  "",
		DriverHermes: "",
		DriverKilo:   "",
	}
	assert.Len(t, builtinDrivers, len(wantHomeEnv))
	for driver, homeEnv := range wantHomeEnv {
		capabilities, registered := builtinDrivers[driver]
		require.True(t, registered, "%s has a registered driver entry", driver)
		assert.NotNil(t, capabilities.factory, driver)
		assert.NotEmpty(t, capabilities.binary, driver)
		assert.Equal(t, homeEnv, capabilities.homeEnv, driver)
		if driver != DriverClaude {
			assert.True(t, capabilities.checkBinary, driver)
		}
	}
}

func TestDriverPolicyMatrix(t *testing.T) {
	t.Parallel()
	accounts := []Account{
		{ID: "acct-claude-v", Driver: DriverClaude, Vision: true},
		{ID: "acct-claude-nv", Driver: DriverClaude},
		{ID: "acct-cursor", Driver: DriverCursor},
		{ID: "acct-agy", Driver: DriverAgy},
		{ID: "acct-codex", Driver: DriverCodex},
		{ID: "acct-kimi", Driver: DriverKimi},
		{ID: "acct-grok", Driver: DriverGrok},
		{ID: "acct-junie", Driver: DriverJunie},
		{ID: "acct-hermes", Driver: DriverHermes},
		{ID: "acct-kilo", Driver: DriverKilo},
		{ID: "acct-unknown", Driver: "nosuchcli"},
	}
	policies := cartridge.ToolPolicies()
	for _, acct := range accounts {
		for _, policy := range policies {
			_, known := builtinDrivers[acct.Driver]
			want := acct.Driver == DriverClaude ||
				(policy == cartridge.ToolReadExec && (acct.Driver == DriverCodex || acct.Driver == DriverKimi || acct.Driver == DriverGrok || acct.Driver == DriverHermes || acct.Driver == DriverKilo)) ||
				(policy == cartridge.ToolReadWrite && known)
			if policy == cartridge.ToolBrowse {
				want = acct.Driver == DriverClaude && acct.Vision
			}
			assert.Equal(t, want, accountServes(builtinDrivers, acct, policy), "%s %s", acct.ID, policy)
			got := allowedAccounts([]Account{acct}, builtinDrivers, policy, func(Driver) bool { return true })
			if want {
				assert.Equal(t, []string{acct.ID}, got, "%s %s", acct.ID, policy)
			} else {
				assert.Empty(t, got, "%s %s", acct.ID, policy)
			}
		}
	}
	for _, policy := range []cartridge.ToolPolicy{cartridge.ToolReadOnly, cartridge.ToolReadExec} {
		_, ok := (driverCapabilities{
			factory:  (&fakeDriver{}).factory,
			policies: map[cartridge.ToolPolicy]agents.EnforcementMode{policy: agents.EnforceNone},
		}).policyMode(policy)
		assert.False(t, ok, "no restriction cannot support %s", policy)
	}
	_, ok := (driverCapabilities{
		factory:  (&fakeDriver{}).factory,
		policies: map[cartridge.ToolPolicy]agents.EnforcementMode{cartridge.ToolReadOnly: agents.EnforceCopyWorktree},
	}).policyMode(cartridge.ToolReadOnly)
	assert.False(t, ok, "copied worktrees are not native Dandelion enforcement")
}

func TestFakeDriverProviderPoliciesAndStaleRoute(t *testing.T) {
	a, _, _ := newAdapter(t, config.Cartridge{})
	fake := &fakeDriver{native: true}
	driver := Driver("fake")
	acct := Account{ID: "fake-account", Driver: driver}
	seedAccounts(a, acct)
	a.drivers = map[Driver]driverCapabilities{
		driver: {
			factory: fake.factory,
			policies: map[cartridge.ToolPolicy]agents.EnforcementMode{
				cartridge.ToolReadOnly:  agents.EnforceNative,
				cartridge.ToolReadWrite: agents.EnforceNone,
			},
			detail: "fake accounts",
		},
	}

	readOnly := a.allowed([]Account{acct}, cartridge.ToolReadOnly)
	assert.Equal(t, []string{acct.ID}, readOnly)
	assert.Empty(t, a.allowed([]Account{acct}, cartridge.ToolReadExec))
	assert.Equal(t, []string{acct.ID}, a.allowed([]Account{acct}, cartridge.ToolReadWrite))
	assert.True(t, a.routeUsable(acct, readOnly, cartridge.ToolReadOnly))
	assert.False(t, a.routeUsable(acct, []string{acct.ID}, cartridge.ToolReadExec),
		"a cached route cannot change the driver's policy capabilities")

	en, err := a.ToolPolicyEnforcement(cartridge.ToolReadOnly)
	require.NoError(t, err)
	assert.Equal(t, agents.EnforceNative, en.Mode)
	assert.Equal(t, []string{"--fake-policy", "read_only"}, en.Controls)
	assert.Contains(t, en.Detail, "routed to fake accounts only")
	en, err = a.ToolPolicyEnforcement(cartridge.ToolReadWrite)
	require.NoError(t, err)
	assert.Equal(t, agents.EnforceNone, en.Mode)
	_, err = a.ToolPolicyEnforcement(cartridge.ToolReadExec)
	assert.Error(t, err)

	capabilities := a.drivers[driver]
	capabilities.checkBinary = true
	capabilities.binary = "sc-test-driver-not-on-path"
	a.drivers[driver] = capabilities
	assert.False(t, a.routeUsable(acct, readOnly, cartridge.ToolReadOnly),
		"a cached route is rejected when the delegated binary becomes unavailable")
	assert.Empty(t, a.allowed([]Account{acct}, cartridge.ToolReadOnly))
}

func TestToolPolicyEnforcementChecksEveryEligibleDriver(t *testing.T) {
	a, _, _ := newAdapter(t, config.Cartridge{})
	first := &fakeDriver{native: true}
	second := &fakeDriver{native: true}
	seedAccounts(a,
		Account{ID: "first-account", Driver: "fake-first"},
		Account{ID: "second-account", Driver: "fake-second"},
	)
	a.drivers = map[Driver]driverCapabilities{
		"fake-first": {
			factory: first.factory, detail: "first fake",
			policies: map[cartridge.ToolPolicy]agents.EnforcementMode{cartridge.ToolReadOnly: agents.EnforceNative},
		},
		"fake-second": {
			factory: second.factory, detail: "second fake",
			policies: map[cartridge.ToolPolicy]agents.EnforcementMode{cartridge.ToolReadOnly: agents.EnforceNative},
		},
	}
	en, err := a.ToolPolicyEnforcement(cartridge.ToolReadOnly)
	require.NoError(t, err)
	assert.Equal(t, agents.EnforceNative, en.Mode)
	assert.Empty(t, en.Controls, "controls are route-specific when eligible drivers differ")
	assert.Contains(t, en.Detail, "first fake, second fake")
	assert.Len(t, first.configs, 1)
	assert.Len(t, second.configs, 1)
}

func TestFakeDriverRejectsUnverifiedNativeEnforcement(t *testing.T) {
	a, _, _ := newAdapter(t, config.Cartridge{})
	fake := &fakeDriver{native: false}
	driver := Driver("fake-unverified")
	seedAccounts(a, Account{ID: "fake-account", Driver: driver})
	a.drivers = map[Driver]driverCapabilities{
		driver: {
			factory: fake.factory,
			policies: map[cartridge.ToolPolicy]agents.EnforcementMode{
				cartridge.ToolReadOnly: agents.EnforceNative,
			},
		},
	}
	_, err := a.ToolPolicyEnforcement(cartridge.ToolReadOnly)
	assert.ErrorContains(t, err, "refused tool policy")
}

func TestFakeDriverRouteMappingAndDirectRun(t *testing.T) {
	a, _, _ := newAdapter(t, config.Cartridge{Env: map[string]string{"FROM_CONFIG": "yes"}})
	fake := &fakeDriver{native: true}
	driver := Driver("fake-codex")
	acct := Account{ID: "fake-codex-account", Driver: driver, Home: "/accounts/alt-codex"}
	a.drivers[driver] = driverCapabilities{
		factory: fake.factory,
		homeEnv: "CODEX_HOME",
		mapRoute: func(request delegateRequest) (delegateMapping, error) {
			mapped, err := routeModel(request)
			if err != nil {
				return delegateMapping{}, err
			}
			mapped.cfg.Args = []string{"--reasoning", request.route.Effort}
			mapped.effort = request.route.Effort
			return mapped, nil
		},
	}
	originalEnv := map[string]string{"KEEP": "yes", "CODEX_HOME": "/default"}
	run := spec(t, cartridge.ToolReadWrite, originalEnv)
	route := Route{Model: "routed-model", Effort: "high", Account: acct.ID}

	inner, effort, err := a.delegate(acct, route, &run)
	require.NoError(t, err)
	assert.Equal(t, "high", effort)
	assert.Equal(t, "routed-model", run.Model)
	assert.Equal(t, map[string]string{"KEEP": "yes", "CODEX_HOME": "/accounts/alt-codex"}, run.Env)
	assert.Equal(t, map[string]string{"KEEP": "yes", "CODEX_HOME": "/default"}, originalEnv,
		"account isolation must not mutate the caller's environment")
	require.Len(t, fake.configs, 1)
	assert.Equal(t, "routed-model", fake.configs[0].Model)
	assert.Equal(t, []string{"--reasoning", "high"}, fake.configs[0].Args)
	assert.Equal(t, map[string]string{"FROM_CONFIG": "yes"}, fake.configs[0].Env)

	session, err := inner.Run(context.Background(), run)
	require.NoError(t, err)
	result, err := cartridge.Collect(session, nil)
	require.NoError(t, err)
	assert.Equal(t, "fake", result.Output)
	require.Len(t, fake.specs, 1)
	assert.Equal(t, run, fake.specs[0], "delegates use the ordinary Adapter.Run fallback")
}

func TestDefaultRouteMappingDropsEffort(t *testing.T) {
	a, _, _ := newAdapter(t, config.Cartridge{})
	fake := &fakeDriver{native: true}
	driver := Driver("fake-default")
	acct := Account{ID: "fake-account", Driver: driver}
	a.drivers[driver] = driverCapabilities{factory: fake.factory}
	run := spec(t, cartridge.ToolReadWrite, nil)
	_, effort, err := a.delegate(acct, Route{Model: "routed", Effort: "max", Account: acct.ID}, &run)
	require.NoError(t, err)
	assert.Empty(t, effort)
	assert.Equal(t, "routed", run.Model)
	require.Len(t, fake.configs, 1)
	assert.Empty(t, fake.configs[0].Args)
}

func TestWithChildEnvCopiesAndOverrides(t *testing.T) {
	t.Parallel()
	assert.Nil(t, withChildEnv(nil, nil))
	base := map[string]string{"KEEP": "base", "CODEX_HOME": "/default"}
	overrides := map[string]string{"CODEX_HOME": "/isolated", "NEW": "value"}
	got := withChildEnv(base, overrides)
	assert.Equal(t, map[string]string{"KEEP": "base", "CODEX_HOME": "/isolated", "NEW": "value"}, got)
	base["KEEP"] = "changed"
	overrides["NEW"] = "changed"
	assert.Equal(t, "base", got["KEEP"])
	assert.Equal(t, "value", got["NEW"])
	got["CODEX_HOME"] = "/later"
	assert.Equal(t, "/default", base["CODEX_HOME"])
}

func delegatedArgs(t *testing.T, inner cartridge.Cartridge, run cartridge.RunSpec) []string {
	t.Helper()
	switch a := inner.(type) {
	case *agy.Adapter:
		return a.Args(run)
	case *codex.Adapter:
		return a.Args(run)
	case *kimi.Adapter:
		return a.Args(run, "profile", "input")
	case *grok.Adapter:
		return a.Args(run, "prompt")
	case *junie.Adapter:
		return a.Args(run, "extensions")
	case *hermes.Adapter:
		return a.Args(run)
	case *kilo.Adapter:
		return a.Args(run)
	default:
		t.Fatalf("unexpected delegated adapter %T", inner)
		return nil
	}
}

func TestRoutedEffortAndPolicyArgs(t *testing.T) {
	cases := []struct {
		acct    Account
		policy  cartridge.ToolPolicy
		want    string
		wantEnv map[string]string
	}{
		{Account{ID: "acct-agy", Driver: DriverAgy}, cartridge.ToolReadWrite, "--effort high --mode accept-edits --dangerously-skip-permissions", nil},
		{Account{ID: "acct-codex", Driver: DriverCodex}, cartridge.ToolReadExec, "-c model_reasoning_effort=high", nil},
		{Account{ID: "acct-kimi", Driver: DriverKimi}, cartridge.ToolReadExec, "--agent-file profile", map[string]string{"KIMI_MODEL_THINKING_EFFORT": "high"}},
		{Account{ID: "acct-grok", Driver: DriverGrok}, cartridge.ToolReadExec, "--reasoning-effort high --permission-mode bypassPermissions", nil},
		{Account{ID: "acct-junie", Driver: DriverJunie}, cartridge.ToolReadWrite, "--effort high --task", nil},
		{Account{ID: "acct-hermes", Driver: DriverHermes}, cartridge.ToolReadExec, "--toolsets terminal --reasoning high", nil},
		{Account{ID: "acct-kilo", Driver: DriverKilo}, cartridge.ToolReadExec, "run --variant high", map[string]string{"SC_KILO_MIN_BALANCE_USD": "10"}},
	}
	for _, tc := range cases {
		t.Run(tc.acct.ID, func(t *testing.T) {
			a, _, _ := newAdapter(t, config.Cartridge{
				Args: []string{"--sandbox", "danger-full-access", "--yolo"},
				Env:  map[string]string{"KIMI_MODEL_THINKING_EFFORT": "configured", "SC_KILO_MIN_BALANCE_USD": "999"},
			})
			run := spec(t, tc.policy, map[string]string{"KIMI_MODEL_THINKING_EFFORT": "spec", "SC_KILO_MIN_BALANCE_USD": "999"})
			inner, effort, err := a.delegate(tc.acct, Route{Model: "routed", Effort: "high", Account: tc.acct.ID}, &run)
			require.NoError(t, err)
			assert.Equal(t, "high", effort)
			assert.Equal(t, "routed", run.Model)
			args := delegatedArgs(t, inner, run)
			assert.Contains(t, strings.Join(args, " "), tc.want)
			assert.NotContains(t, args, "danger-full-access", "router args must not become delegated policy overrides")
			assert.NotContains(t, args, "--yolo", "router args must not become delegated policy overrides")
			for key, value := range tc.wantEnv {
				assert.Equal(t, value, run.Env[key])
			}
			switch tc.acct.Driver {
			case DriverCodex:
				assert.Equal(t, []string{"-c", "approval_policy=\"never\"", "--sandbox", "read-only"}, args[len(args)-4:])
			case DriverKimi:
				assert.Equal(t, "high", run.Env["KIMI_MODEL_THINKING_EFFORT"], "the route overrides configured and spec effort")
			}
		})
	}
}

func TestRoutedEffortUnsupportedIsDropped(t *testing.T) {
	accounts := []Account{
		{ID: "acct-agy", Driver: DriverAgy},
		{ID: "acct-codex", Driver: DriverCodex},
		{ID: "acct-kimi", Driver: DriverKimi},
		{ID: "acct-grok", Driver: DriverGrok},
		{ID: "acct-junie", Driver: DriverJunie},
		{ID: "acct-hermes", Driver: DriverHermes},
		{ID: "acct-kilo", Driver: DriverKilo},
	}
	for _, acct := range accounts {
		t.Run(acct.ID, func(t *testing.T) {
			for _, effort := range []string{"turbo", "max"} {
				a, _, _ := newAdapter(t, config.Cartridge{})
				run := spec(t, cartridge.ToolReadWrite, nil)
				inner, gotEffort, err := a.delegate(acct, Route{Model: "routed", Effort: effort, Account: acct.ID}, &run)
				require.NoError(t, err, effort)
				if acct.Driver != DriverJunie && effort == "max" {
					assert.Equal(t, "max", gotEffort)
					if acct.Driver == DriverKilo {
						assert.Contains(t, strings.Join(delegatedArgs(t, inner, run), " "), "--variant max")
					}
					continue
				}
				assert.Empty(t, gotEffort, effort)
				joined := strings.Join(delegatedArgs(t, inner, run), " ")
				assert.NotContains(t, joined, "turbo")
				assert.NotContains(t, joined, "model_reasoning_effort=max")
				assert.NotContains(t, joined, "--effort max")
				assert.NotContains(t, joined, "--reasoning-effort max")
				assert.NotContains(t, joined, "--reasoning max")
				assert.NotContains(t, run.Env["KIMI_MODEL_THINKING_EFFORT"], effort)
			}
		})
	}
}

func TestAccountHomeOverridesEnvAndExpandsTilde(t *testing.T) {
	userHome := t.TempDir()
	a, _, _ := newAdapter(t, config.Cartridge{})
	a.homeDir = func() (string, error) { return userHome, nil }

	// Codex with absolute home overrides any caller CODEX_HOME without mutating it.
	codexAbs := Account{ID: "acct-b", Driver: DriverCodex, Home: "/configured/codex-b"}
	original := map[string]string{"CODEX_HOME": "/other", "KEEP": "yes"}
	run := spec(t, cartridge.ToolReadWrite, original)
	inner, _, err := a.delegate(codexAbs, Route{Model: "routed", Effort: "high", Account: codexAbs.ID}, &run)
	require.NoError(t, err)
	assert.Equal(t, "/configured/codex-b", run.Env["CODEX_HOME"])
	assert.Equal(t, "yes", run.Env["KEEP"])
	assert.Equal(t, "/other", original["CODEX_HOME"], "the caller's map is not mutated")
	assert.Contains(t, strings.Join(delegatedArgs(t, inner, run), " "), "model_reasoning_effort=high")

	// Codex with ~/ home expands against homeDir.
	codexTilde := Account{ID: "acct-b-tilde", Driver: DriverCodex, Home: "~/.codex-b"}
	run = spec(t, cartridge.ToolReadWrite, map[string]string{"CODEX_HOME": "/other"})
	_, _, err = a.delegate(codexTilde, Route{Model: "routed", Account: codexTilde.ID}, &run)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(userHome, ".codex-b"), run.Env["CODEX_HOME"])

	// Codex without home leaves CODEX_HOME untouched.
	codexDefault := Account{ID: "acct-codex-default", Driver: DriverCodex}
	run = spec(t, cartridge.ToolReadWrite, map[string]string{"KEEP": "yes"})
	_, _, err = a.delegate(codexDefault, Route{Model: "routed", Account: codexDefault.ID}, &run)
	require.NoError(t, err)
	_, hasCodexHome := run.Env["CODEX_HOME"]
	assert.False(t, hasCodexHome)

	// Claude with ~/ home sets CLAUDE_CONFIG_DIR expanded against homeDir.
	claudeTilde := Account{ID: "acct-a-tilde", Driver: DriverClaude, Home: "~/.claude-alt"}
	run = spec(t, cartridge.ToolReadOnly, nil)
	_, _, err = a.delegate(claudeTilde, Route{Model: "routed", Account: claudeTilde.ID}, &run)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(userHome, ".claude-alt"), run.Env["CLAUDE_CONFIG_DIR"])

	// When the user's home directory cannot be resolved, ~/ expansion returns a clear error.
	a.homeDir = func() (string, error) { return "", os.ErrNotExist }
	run = spec(t, cartridge.ToolReadOnly, nil)
	_, _, err = a.delegate(claudeTilde, Route{Model: "routed", Account: claudeTilde.ID}, &run)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `resolving home for dandelion account "acct-a-tilde"`)
}

func TestProviderPolicyAvailabilityAndFinalRejectionAgree(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/bin")
	shims := map[string]*testutil.Shim{}
	for _, capabilities := range builtinDrivers {
		if capabilities.checkBinary {
			shims[capabilities.binary] = testutil.FakeBin(t, capabilities.binary, "exit 0")
		}
	}
	accounts := []Account{
		{ID: "acct-claude-v", Driver: DriverClaude, Vision: true},
		{ID: "acct-claude-nv", Driver: DriverClaude},
		{ID: "acct-cursor", Driver: DriverCursor},
		{ID: "acct-agy", Driver: DriverAgy},
		{ID: "acct-codex", Driver: DriverCodex},
		{ID: "acct-kimi", Driver: DriverKimi},
		{ID: "acct-grok", Driver: DriverGrok},
		{ID: "acct-junie", Driver: DriverJunie},
		{ID: "acct-hermes", Driver: DriverHermes},
		{ID: "acct-kilo", Driver: DriverKilo},
	}
	a, _, _ := newAdapter(t, config.Cartridge{})
	seedAccounts(a, accounts...)
	for _, acct := range accounts {
		for _, policy := range cartridge.ToolPolicies() {
			allowed := a.allowed(accounts, policy)
			inAllowed := slices.Contains(allowed, acct.ID)
			assert.Equal(t, accountServes(builtinDrivers, acct, policy), inAllowed, "%s %s", acct.ID, policy)
			assert.Equal(t, inAllowed, a.routeUsable(acct, []string{acct.ID}, policy), "%s %s final rejection", acct.ID, policy)
		}
	}

	grokAcct, ok := accountByID(accounts, "acct-grok")
	require.True(t, ok)
	allowed := a.allowed(accounts, cartridge.ToolReadExec)
	require.Contains(t, allowed, "acct-grok")
	require.NoError(t, os.Remove(shims[grok.Name].Path))
	assert.False(t, a.routeUsable(grokAcct, allowed, cartridge.ToolReadExec),
		"a cached route is rejected after the real driver binary disappears")
}
