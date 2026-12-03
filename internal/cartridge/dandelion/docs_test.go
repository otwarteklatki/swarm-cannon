package dandelion

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
)

// TestDocs_SectionMatchesCode fails when the Dandelion section of
// docs/cartridges.md drifts from the code: the accounts --json contract
// fields, every driver row in builtinDrivers (its exact policies and home
// variable), the router flags, the efforts passed on and the timings.
func TestDocs_SectionMatchesCode(t *testing.T) {
	t.Parallel()
	p, err := filepath.Abs(filepath.Join("..", "..", "..", "docs", "cartridges.md"))
	require.NoError(t, err)
	data, err := os.ReadFile(p)
	require.NoError(t, err)
	doc := string(data)
	start := strings.Index(doc, "## Dandelion (`dandelion`)")
	require.GreaterOrEqual(t, start, 0, "docs/cartridges.md has no Dandelion section")
	end := strings.Index(doc[start:], "\n## Conformance suite")
	require.Positive(t, end)
	section := doc[start : start+end]

	mentions := func(what, needle string) {
		t.Helper()
		assert.True(t, strings.Contains(section, needle), "%s %q is not mentioned in the Dandelion section of docs/cartridges.md", what, needle)
	}
	mentions("accounts command", accountsSubcommand+" "+flagJSON)
	for _, field := range []string{"id", "driver", "home", "vision", "accounts"} {
		mentions("contract field", "`"+field+"`")
	}

	driverRows := map[string][]string{}
	for _, line := range strings.Split(section, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "| `") {
			continue
		}
		cells := strings.Split(strings.Trim(trimmed, "|"), "|")
		if len(cells) != 4 {
			continue
		}
		key := strings.Trim(strings.TrimSpace(cells[0]), "`")
		if _, ok := builtinDrivers[Driver(key)]; ok {
			for i := range cells {
				cells[i] = strings.TrimSpace(cells[i])
			}
			driverRows[key] = cells
		}
	}
	for driver, caps := range builtinDrivers {
		row, ok := driverRows[string(driver)]
		require.True(t, ok, "driver %q has no row in the Dandelion driver table of docs/cartridges.md", driver)
		for _, policy := range cartridge.ToolPolicies() {
			_, supported := caps.policies[policy]
			assert.Equal(t, supported, strings.Contains(row[1], "`"+string(policy)+"`"),
				"driver %q row policy %q disagrees with builtinDrivers", driver, policy)
		}
		if caps.homeEnv != "" {
			assert.Contains(t, row[2], "`"+caps.homeEnv+"`", "driver %q home variable missing from row", driver)
		} else {
			assert.Equal(t, "–", row[2], "driver %q has no home variable", driver)
		}
	}

	for _, e := range Efforts {
		mentions("effort", "`"+e+"`")
	}
	for _, flag := range []string{routeSubcommand, flagHigh, flagMaxAge + " 120", disableEnv, string(ModeHigh), string(ModeStandard)} {
		mentions("router flag or mode", flag)
	}
	assert.Equal(t, 2*time.Minute, CacheTTL)
	mentions("cache TTL", "**2 minutes**")
	assert.Equal(t, 5*time.Minute, NoRouteRetryAfter)
	mentions("no-route pause", "`RetryAfter` 5 min")
	assert.Equal(t, time.Minute, AccountRetryAfter)
	mentions("account pause", "`RetryAfter` 1 min")
	assert.Equal(t, 5*time.Minute, BenchFor)
	mentions("bench", "5 minutes (`dandelion.BenchFor`)")
	assert.Equal(t, 90*time.Second, RouteTimeout)
	mentions("router timeout", "(90 s)")
}
