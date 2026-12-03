package claude

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
	"github.com/otwarteklatki/swarm-cannon/internal/proc"
)

// TestStewardLiveBrowseSessionOffersOnlyTheAllowedTools starts the installed
// Claude Code with exactly the arguments and environment a browse firing
// gets and reads the first thing it prints, the "init" line: the MCP servers
// it connected and the tools the model would be offered. It then stops the
// session.
//
// No model is called and nothing is spent: ANTHROPIC_BASE_URL points at a
// port where nothing listens, and the init line is printed before the first
// request. What it proves is that this release of the CLI takes the flags,
// reads the config file, starts the pinned browser server, uses no other MCP
// server, and offers the thirteen allowed browser tools and none of the
// withheld ones, no file-editing tool and no web tool.
//
// It needs the CLI, npx and, once, the network to fetch the pinned package.
// It does not need a Chromium: the server starts its browser on the first
// tool call, and none is made. Skipped unless SC_CLAUDE_LIVE=1; never in CI:
//
//	SC_CLAUDE_LIVE=1 go test -run TestStewardLiveBrowseSession -v ./internal/cartridge/claude/
func TestStewardLiveBrowseSessionOffersOnlyTheAllowedTools(t *testing.T) {
	if os.Getenv("SC_CLAUDE_LIVE") != "1" {
		t.Skip("set SC_CLAUDE_LIVE=1 to start the real claude CLI (no model is called)")
	}
	dir := t.TempDir()
	spec := stewardBrowseSpec(dir, map[string]string{"ANTHROPIC_BASE_URL": "http://127.0.0.1:9"})
	spec.Model = claudeLiveModel
	spec.MaxTurns = 1
	spec.Timeout = 3 * time.Minute
	require.NoError(t, os.MkdirAll(spec.Workdir, 0o755))
	require.NoError(t, spec.Validate())

	c, err := cartridge.New(Name, config.Cartridge{})
	require.NoError(t, err)
	a, ok := c.(*Adapter)
	require.True(t, ok)
	_, err = writeBrowserConfig(*spec.Browser)
	require.NoError(t, err)

	// The same process Run starts, read line by line instead of parsed.
	ps := spec.ProcSpec(a.Binary(), a.Args(spec)...)
	ps.Env = a.childEnv(spec.Env)
	ps.InheritEnv = InheritEnv(spec.EnvAllowlist())
	ps.Stdin = strings.NewReader(spec.Prompt)
	ps.GracePeriod = gracePeriod
	ctx, cancel := context.WithTimeout(context.Background(), spec.Timeout)
	defer cancel()
	h, err := proc.Stream(ctx, ps)
	require.NoError(t, err)

	var first struct {
		Version        string   `json:"claude_code_version"`
		PermissionMode string   `json:"permissionMode"`
		Tools          []string `json:"tools"`
		MCPServers     []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"mcp_servers"`
	}
	found := false
	for l := range h.Lines() {
		if found || l.Source != proc.Stdout {
			continue // keep draining after the kill
		}
		var head struct {
			Type    string `json:"type"`
			Subtype string `json:"subtype"`
		}
		if json.Unmarshal([]byte(l.Text), &head) != nil || head.Type != typeSystem || head.Subtype != subtypeInit {
			continue
		}
		require.NoError(t, json.Unmarshal([]byte(l.Text), &first))
		found = true
		h.Kill()
	}
	_, _ = h.Wait()
	require.True(t, found, "claude printed no init line")
	t.Logf("claude %s, permission mode %s, MCP servers %+v", first.Version, first.PermissionMode, first.MCPServers)

	assert.Equal(t, permissionModeNoAsk, first.PermissionMode)
	require.Len(t, first.MCPServers, 1, "exactly the one server sc handed over (--strict-mcp-config)")
	assert.Equal(t, BrowserServerName, first.MCPServers[0].Name)
	assert.Equal(t, "connected", first.MCPServers[0].Status)

	var offered []string
	for _, tool := range first.Tools {
		if strings.HasPrefix(tool, "mcp__") {
			offered = append(offered, tool)
		}
	}
	want := BrowserToolRules(BrowserTools)
	sort.Strings(offered)
	sort.Strings(want)
	assert.Equal(t, want, offered, "the model is offered the allowed browser tools and no other MCP tool")
	for _, tool := range append(append([]string(nil), editTools...), WebTools...) {
		assert.NotContains(t, first.Tools, tool, "%s must be removed from a browse session", tool)
	}
	assert.FileExists(t, filepath.Join(dir, "audit", BrowserConfigFile))
}
