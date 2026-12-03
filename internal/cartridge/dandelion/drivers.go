package dandelion

import (
	"fmt"
	"log/slog"
	"slices"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/agy"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/claude"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/codex"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/cursor"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/grok"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/hermes"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/junie"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/kilo"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/kimi"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
	"github.com/otwarteklatki/swarm-cannon/internal/proc"
)

// driverCapabilities is the complete integration contract for a delegated
// CLI. factory is the adapter's ordinary cartridge.Factory. policies declares
// only policies the adapter can hold: native restriction, or none for an
// unrestricted read_write firing. checkBinary removes its accounts from
// routing when binary is absent. homeEnv names the environment variable that
// carries an account-specific config home (empty when the driver has none).
// mapRoute customizes the routed model, effort and driver environment; nil
// uses routeModel.
type driverCapabilities struct {
	binary      string
	checkBinary bool
	homeEnv     string
	factory     cartridge.Factory
	policies    map[cartridge.ToolPolicy]agents.EnforcementMode
	detail      string
	mapRoute    routeMapper
}

// builtinDrivers is the one dispatch table. Restricted policies appear only
// where the delegated adapter has exact native controls. agy and Grok
// read_only stay absent because their installed-CLI canaries failed. browse
// appears under Claude Code alone, the one adapter sc can hand a browser;
// which of its accounts may serve it is decided per account (accountServes).
var builtinDrivers = map[Driver]driverCapabilities{
	DriverClaude: {
		binary:  claude.Name,
		homeEnv: "CLAUDE_CONFIG_DIR",
		factory: claude.New,
		policies: map[cartridge.ToolPolicy]agents.EnforcementMode{
			cartridge.ToolReadOnly:  agents.EnforceNative,
			cartridge.ToolBrowse:    agents.EnforceNative,
			cartridge.ToolReadExec:  agents.EnforceNative,
			cartridge.ToolReadWrite: agents.EnforceNone,
		},
		detail:   "Claude Code accounts",
		mapRoute: claudeRoute,
	},
	DriverCursor: {
		binary:      cursor.DefaultBinary,
		checkBinary: true,
		factory:     cursor.New,
		policies: map[cartridge.ToolPolicy]agents.EnforcementMode{
			cartridge.ToolReadWrite: agents.EnforceNone,
		},
		detail: "Cursor Agent",
	},
	DriverAgy: {
		binary: agy.Name, checkBinary: true, factory: agy.New,
		policies: map[cartridge.ToolPolicy]agents.EnforcementMode{
			cartridge.ToolReadWrite: agents.EnforceNone,
		},
		detail: "agy", mapRoute: argumentRoute("--effort", Efforts),
	},
	DriverCodex: {
		binary: codex.Name, checkBinary: true, homeEnv: "CODEX_HOME", factory: codex.New,
		policies: map[cartridge.ToolPolicy]agents.EnforcementMode{
			cartridge.ToolReadExec:  agents.EnforceNative,
			cartridge.ToolReadWrite: agents.EnforceNone,
		},
		detail: "Codex accounts", mapRoute: codexRoute,
	},
	DriverKimi: {
		binary: kimi.Name, checkBinary: true, factory: kimi.New,
		policies: map[cartridge.ToolPolicy]agents.EnforcementMode{
			cartridge.ToolReadExec:  agents.EnforceNative,
			cartridge.ToolReadWrite: agents.EnforceNone,
		},
		detail: "Kimi Code", mapRoute: kimiRoute,
	},
	DriverGrok: {
		binary: grok.Name, checkBinary: true, factory: grok.New,
		policies: map[cartridge.ToolPolicy]agents.EnforcementMode{
			cartridge.ToolReadExec:  agents.EnforceNative,
			cartridge.ToolReadWrite: agents.EnforceNone,
		},
		detail: "Grok Build", mapRoute: argumentRoute("--reasoning-effort", Efforts),
	},
	DriverJunie: {
		binary: junie.DefaultBinary, checkBinary: true, factory: junie.New,
		policies: map[cartridge.ToolPolicy]agents.EnforcementMode{
			cartridge.ToolReadWrite: agents.EnforceNone,
		},
		detail: "Junie", mapRoute: argumentRoute("--effort", junie.Efforts),
	},
	DriverHermes: {
		binary: hermes.Name, checkBinary: true, factory: hermes.New,
		policies: map[cartridge.ToolPolicy]agents.EnforcementMode{
			cartridge.ToolReadExec:  agents.EnforceNative,
			cartridge.ToolReadWrite: agents.EnforceNone,
		},
		detail: "Hermes Agent", mapRoute: argumentRoute("--reasoning", Efforts),
	},
	DriverKilo: {
		binary: kilo.Name, checkBinary: true, factory: kilo.New,
		policies: map[cartridge.ToolPolicy]agents.EnforcementMode{
			cartridge.ToolReadExec:  agents.EnforceNative,
			cartridge.ToolReadWrite: agents.EnforceNone,
		},
		detail: "Kilo", mapRoute: kiloRoute,
	},
}

func cloneDrivers() map[Driver]driverCapabilities {
	out := make(map[Driver]driverCapabilities, len(builtinDrivers))
	for d, capabilities := range builtinDrivers {
		out[d] = capabilities
	}
	return out
}

// policyMode returns a declared, constructible enforcement mode. EnforceNone
// is never sufficient for a restricted policy, even if a table entry says so.
func (c driverCapabilities) policyMode(policy cartridge.ToolPolicy) (agents.EnforcementMode, bool) {
	if c.factory == nil {
		return "", false
	}
	mode, ok := c.policies[policy]
	if !ok {
		return "", false
	}
	switch mode {
	case agents.EnforceNative:
		return mode, true
	case agents.EnforceNone:
		return mode, policy == cartridge.ToolReadWrite
	default:
		return "", false
	}
}

func driverAllows(drivers map[Driver]driverCapabilities, driver Driver, policy cartridge.ToolPolicy) bool {
	capabilities, ok := drivers[driver]
	if !ok {
		return false
	}
	_, ok = capabilities.policyMode(policy)
	return ok
}

func driverAvailable(drivers map[Driver]driverCapabilities, driver Driver) bool {
	capabilities, ok := drivers[driver]
	if !ok || !capabilities.checkBinary {
		return ok
	}
	if capabilities.binary == "" {
		return false
	}
	_, err := proc.LookPath(capabilities.binary)
	return err == nil
}

// unroutableReason reports why acct can never be routed, or "" when it is
// routable: an unknown driver, a home whose driver has no home environment
// variable, or a home that is neither absolute nor `~/`-prefixed. Launching
// an account with a bad or unsupported home on the default home would spend
// another account's quota.
func unroutableReason(drivers map[Driver]driverCapabilities, acct Account) string {
	capabilities, ok := drivers[acct.Driver]
	if !ok || capabilities.factory == nil {
		return "unsupported driver"
	}
	if acct.Home != "" {
		if capabilities.homeEnv == "" {
			return "driver has no home environment variable"
		}
		if !validAccountHome(acct.Home) {
			return "home is neither absolute nor ~/-prefixed"
		}
	}
	return ""
}

// accountServes is the one place that decides whether an account may serve
// a policy. The account must be routable, its driver must hold the policy,
// and a browse firing, which is judged from screenshots, additionally needs
// an account whose models read images (Account.Vision): a driver that can be
// handed a browser is not enough when the model behind the account cannot
// see what it shows.
func accountServes(drivers map[Driver]driverCapabilities, acct Account, policy cartridge.ToolPolicy) bool {
	if unroutableReason(drivers, acct) != "" {
		return false
	}
	if policy.AllowsBrowser() && !acct.Vision {
		return false
	}
	return driverAllows(drivers, acct.Driver, policy)
}

func allowedAccounts(accounts []Account, drivers map[Driver]driverCapabilities, policy cartridge.ToolPolicy, available func(Driver) bool) []string {
	var out []string
	for _, acct := range accounts {
		if accountServes(drivers, acct, policy) && available(acct.Driver) {
			out = append(out, acct.ID)
		}
	}
	return out
}

// delegateRequest is one routed firing before its driver maps the route.
type delegateRequest struct {
	account Account
	route   Route
	spec    cartridge.RunSpec
	env     map[string]string
	logger  *slog.Logger
}

// delegateMapping is the adapter configuration and run spec to launch. effort
// is retained for route logging even when it is represented by CLI-specific
// configuration rather than a common flag.
type delegateMapping struct {
	cfg    config.Cartridge
	spec   cartridge.RunSpec
	effort string
}

type routeMapper func(delegateRequest) (delegateMapping, error)

// routeModel is the default model mapping: the routed model wins, effort is
// not passed to a CLI that has not declared how to accept it, and the router's
// configured environment reaches the delegated adapter.
func routeModel(request delegateRequest) (delegateMapping, error) {
	request.spec.Model = request.route.Model
	return delegateMapping{
		cfg:  config.Cartridge{Model: request.route.Model, Env: request.env},
		spec: request.spec,
	}, nil
}

// argumentRoute passes a supported routed effort as flag/value. Unknown or
// empty efforts add no arguments; in particular Junie's xhigh and max routes
// are never rewritten to a different effort.
func argumentRoute(flag string, efforts []string) routeMapper {
	return func(request delegateRequest) (delegateMapping, error) {
		return mapEffort(request, efforts, func(mapped *delegateMapping, effort string) {
			mapped.cfg.Args = []string{flag, effort}
		})
	}
}

func mapEffort(request delegateRequest, efforts []string, apply func(*delegateMapping, string)) (delegateMapping, error) {
	mapped, err := routeModel(request)
	if err != nil {
		return delegateMapping{}, err
	}
	effort := request.route.Effort
	if !slices.Contains(efforts, effort) {
		if effort != "" {
			request.logger.Warn("dandelion route has an effort the delegated CLI does not accept; dropped",
				slog.String("driver", string(request.account.Driver)), slog.String("route", request.route.String()))
		}
		return mapped, nil
	}
	apply(&mapped, effort)
	mapped.effort = effort
	return mapped, nil
}

func codexRoute(request delegateRequest) (delegateMapping, error) {
	return mapEffort(request, Efforts, func(mapped *delegateMapping, effort string) {
		mapped.cfg.Args = []string{"-c", "model_reasoning_effort=" + effort}
	})
}

func kimiRoute(request delegateRequest) (delegateMapping, error) {
	return mapEffort(request, Efforts, func(mapped *delegateMapping, effort string) {
		mapped.spec.Env = withChildEnv(mapped.spec.Env, map[string]string{"KIMI_MODEL_THINKING_EFFORT": effort})
	})
}

func kiloRoute(request delegateRequest) (delegateMapping, error) {
	mapped, err := argumentRoute("--variant", Efforts)(request)
	if err != nil {
		return delegateMapping{}, err
	}
	mapped.spec.Env = withChildEnv(mapped.spec.Env, map[string]string{"SC_KILO_MIN_BALANCE_USD": "10"})
	return mapped, nil
}

func claudeRoute(request delegateRequest) (delegateMapping, error) {
	mapped, err := routeModel(request)
	if err != nil {
		return delegateMapping{}, err
	}
	mapped.effort = request.route.Effort
	if slices.Contains(Efforts, mapped.effort) {
		mapped.cfg.Args = []string{"--effort", mapped.effort}
		return mapped, nil
	}
	if mapped.effort != "" {
		request.logger.Warn("dandelion route has an effort Claude Code does not accept; dropped",
			slog.String("route", request.route.String()))
	}
	mapped.effort = ""
	return mapped, nil
}

// withChildEnv returns a new environment with overrides applied. It neither
// mutates nor retains base or overrides, so account-specific homes such as
// CLAUDE_CONFIG_DIR and CODEX_HOME cannot leak into another firing.
func withChildEnv(base, overrides map[string]string) map[string]string {
	if base == nil && len(overrides) == 0 {
		return nil
	}
	out := make(map[string]string, len(base)+len(overrides))
	for key, value := range base {
		out[key] = value
	}
	for key, value := range overrides {
		out[key] = value
	}
	return out
}

func (a *Adapter) delegate(acct Account, r Route, spec *cartridge.RunSpec) (cartridge.Cartridge, string, error) {
	capabilities, ok := a.drivers[acct.Driver]
	if !ok || capabilities.factory == nil {
		return nil, "", fmt.Errorf("dandelion has no factory for driver %q", acct.Driver)
	}
	request := delegateRequest{
		account: acct, route: r, spec: *spec, env: a.cfg.Env, logger: a.log(),
	}
	mapper := capabilities.mapRoute
	if mapper == nil {
		mapper = routeModel
	}
	mapped, err := mapper(request)
	if err != nil {
		return nil, "", cartridge.NewError(cartridge.KindCrash, a.name, "", err)
	}
	if acct.Home != "" {
		if capabilities.homeEnv == "" || !validAccountHome(acct.Home) {
			return nil, "", cartridge.NewError(cartridge.KindCrash, a.name,
				fmt.Sprintf("dandelion account %q has an unusable home for driver %q", acct.ID, acct.Driver), nil)
		}
		dir, herr := expandHome(acct.ID, acct.Home, a.homeDir)
		if herr != nil {
			return nil, "", cartridge.NewError(cartridge.KindCrash, a.name, "", herr)
		}
		mapped.spec.Env = withChildEnv(mapped.spec.Env, map[string]string{capabilities.homeEnv: dir})
	}
	inner, err := capabilities.factory(a.name, mapped.cfg)
	if err != nil {
		return nil, "", fmt.Errorf("building dandelion driver %q: %w", acct.Driver, err)
	}
	if inner == nil {
		return nil, "", fmt.Errorf("building dandelion driver %q: factory returned nil", acct.Driver)
	}
	*spec = mapped.spec
	return inner, mapped.effort, nil
}
