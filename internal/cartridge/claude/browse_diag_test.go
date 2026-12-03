package claude

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"slop-cannon/internal/config"
)

func TestBrowseDiagnosticTools(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a := claudeNewAdapter(t, config.Cartridge{})

	spec := stewardBrowseSpec(dir, nil)
	spec.Browser.DiagnosticTools = true

	args := a.Args(spec)
	var allowed, denied string
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case flagAllowedTools:
			allowed = args[i+1]
		case flagDisallowedTools:
			denied = args[i+1]
		}
	}
	require.NotEmpty(t, allowed)
	require.NotEmpty(t, denied)

	assert.Contains(t, allowed, "mcp__browser__browser_console_messages")
	assert.Contains(t, allowed, "mcp__browser__browser_network_requests")
	assert.NotContains(t, denied, "mcp__browser__browser_console_messages")
	assert.NotContains(t, denied, "mcp__browser__browser_network_requests")

	// Dangerous script/upload tools remain strictly withheld.
	for _, forbidden := range []string{
		"mcp__browser__browser_evaluate",
		"mcp__browser__browser_run_code_unsafe",
		"mcp__browser__browser_file_upload",
		"mcp__browser__browser_drop",
	} {
		assert.True(t, strings.Contains(denied, forbidden), "expected %s in denied list", forbidden)
		assert.False(t, strings.Contains(allowed, forbidden), "unexpected %s in allowed list", forbidden)
	}
}
