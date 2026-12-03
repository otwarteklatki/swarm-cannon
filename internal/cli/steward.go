package cli

import (
	"fmt"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
)

// This file is what the command layer checks before a run with the UX
// steward enabled may start. The steward looks at the running product in a
// browser, and only some cartridges can be handed one; a run whose steward
// could never do its job is refused here, with the fix, rather than started
// and left to fail every audit and hold every visual review.

// stewardBrowserFix is how to give the steward a cartridge that can be
// handed a browser.
const stewardBrowserFix = `set [roles.steward] cartridge = "claude" (or "dandelion", which serves it through its Claude accounts)`

// stewardFix is what to do about an enabled steward whose cartridge cannot
// be given a browser. It is part of the refusal and of the sc doctor row's
// hint.
const stewardFix = stewardBrowserFix + `, or turn the steward off with steward.enabled = false`

// StewardCartridgeError refuses a run whose enabled steward is on a
// cartridge that cannot serve the browse tool policy.
type StewardCartridgeError struct {
	// Cartridge is the cartridge the steward would fire on: its
	// [roles.steward] override, else the active one.
	Cartridge string
	// Err is the cartridge's own refusal.
	Err error
	// Enabled is whether steward.enabled is on. `sc audit` does not need it
	// to be, and its refusal then does not say the steward is enabled or
	// suggest turning it off.
	Enabled bool
}

// Error names the cartridge and the fix.
func (e *StewardCartridgeError) Error() string {
	if !e.Enabled {
		return fmt.Sprintf("sc audit needs a browser, but the UX steward's cartridge %q cannot be given one: %s", e.Cartridge, stewardBrowserFix)
	}
	return fmt.Sprintf("the UX steward is enabled, but its cartridge %q cannot be given a browser: %s", e.Cartridge, stewardFix)
}

// Unwrap exposes the cartridge's refusal (cartridge.ErrBrowseUnsupported for
// an adapter with no browser).
func (e *StewardCartridgeError) Unwrap() error { return e.Err }

// stewardCartridge resolves the cartridge the steward fires on and builds
// it: the [roles.steward] override when there is one, else the active
// cartridge. It starts nothing.
func stewardCartridge(eff *config.Effective) (string, cartridge.Cartridge, error) {
	name, ok := eff.CartridgeFor(domain.RoleSteward)
	if !ok {
		return "", nil, config.ErrNoCartridge
	}
	cfg, configured := eff.Cartridges[name]
	if !configured {
		return name, nil, fmt.Errorf("%w: [roles.steward] names %q, which is not configured", cartridge.ErrCartridgeNotBuilt, name)
	}
	c, err := cartridge.Default.New(name, cfg)
	if err != nil {
		return name, nil, err
	}
	return name, c, nil
}

// stewardBrowse reports how the steward's cartridge would hold the browse
// policy, or why it cannot.
func stewardBrowse(eff *config.Effective) (name string, en agents.Enforcement, err error) {
	name, c, err := stewardCartridge(eff)
	if err != nil {
		return name, agents.Enforcement{}, err
	}
	en, err = agents.EnforcementFor(c, cartridge.ToolBrowse)
	if err != nil {
		return name, agents.Enforcement{}, &StewardCartridgeError{Cartridge: name, Err: err, Enabled: eff.Steward.Enabled}
	}
	if cerr := en.Check(); cerr != nil {
		return name, agents.Enforcement{}, &StewardCartridgeError{Cartridge: name, Err: cerr, Enabled: eff.Steward.Enabled}
	}
	return name, en, nil
}

// stewardPreflight refuses a run the enabled steward could not work in: a
// cartridge that cannot be given a browser, or a flows or principles file
// that cannot be read. With the steward off it checks nothing. The values
// of the [steward] table themselves were checked when the configuration
// was loaded.
func stewardPreflight(eff *config.Effective) error {
	if eff == nil || !eff.Steward.Enabled {
		return nil
	}
	if _, _, err := stewardBrowse(eff); err != nil {
		return err
	}
	if problems := eff.Steward.CheckFiles(); len(problems) > 0 {
		return problems[0]
	}
	return nil
}
