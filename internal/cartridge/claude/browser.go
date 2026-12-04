package claude

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
)

// This file is the browser a browse firing is given. Claude Code has no
// browser of its own: sc hands it one MCP server (the Playwright MCP server,
// cartridge.Browser.ServerCommand) in a config file, tells it to use no
// other MCP server, and names the handful of that server's tools the
// session may call.

// BrowserServerName is the name the browser server has in the MCP config
// file. Claude Code calls an MCP tool mcp__<server>__<tool>, so it is part
// of every permission rule in BrowserToolRules.
const BrowserServerName = "browser"

// BrowserConfigFile is the MCP config file's name inside
// cartridge.Browser.ConfigDir.
const BrowserConfigFile = "browser-mcp.json"

// BrowserTools is the closed list of the browser server's tools a browse
// firing may call, by the server's own names: navigate, go back, click,
// hover, type, press a key, select an option, resize, wait, answer a
// JavaScript dialog, take an accessibility snapshot, take a screenshot,
// close. Under dontAsk nothing else that server offers can be called,
// whatever a later release adds.
//
// Answering a dialog is on the list because the session cannot go on
// without it: while an alert, confirm or prompt is open the server refuses
// the snapshot, screenshot and key tools, navigating away does not clear it
// and closing the browser does not return. It accepts or dismisses the
// dialog and can give a prompt its text; it runs no script and reads no
// file.
var BrowserTools = []string{
	"browser_navigate", "browser_navigate_back",
	"browser_click", "browser_hover", "browser_type", "browser_press_key", "browser_select_option",
	"browser_resize", "browser_wait_for",
	"browser_handle_dialog",
	"browser_snapshot", "browser_take_screenshot",
	"browser_close",
}

// BrowserWithheldTools is every other tool the pinned server
// (config.BrowserServerVersion) offers. They are already denied by not being
// allowed; naming them in --disallowedTools as well removes them from the
// session, so the model is never shown them, and puts them beyond an allow
// rule in the user's own Claude Code settings, because a deny rule wins. The
// first four are the ones that matter: they run arbitrary script in the
// page, or put a file from the machine into it. Together with BrowserTools
// this is the server's whole tool list (testdata/browser/tools.txt).
var BrowserWithheldTools = []string{
	"browser_evaluate", "browser_run_code_unsafe",
	"browser_file_upload", "browser_drop",
	"browser_tabs", "browser_drag", "browser_fill_form", "browser_find",
	"browser_emulate_media",
	"browser_console_messages", "browser_network_requests", "browser_network_request",
}

// BrowserDiagnosticTools are read-only console and network inspection tools
// optionally enabled when cartridge.Browser.DiagnosticTools is true (e.g. for
// site walks checking JS console errors and HTTP failures).
var BrowserDiagnosticTools = []string{
	"browser_console_messages", "browser_network_requests",
}

// BrowserToolRules turns the server's tool names into Claude Code
// permission rules for the server registered as BrowserServerName.
func BrowserToolRules(tools []string) []string {
	out := make([]string, len(tools))
	for i, tool := range tools {
		out[i] = "mcp__" + BrowserServerName + "__" + tool
	}
	return out
}

// BrowserConfigPath is where the MCP config file of a browse firing is
// written: BrowserConfigFile in the firing's config directory, which sc
// names under the run directory.
func BrowserConfigPath(b cartridge.Browser) string {
	return filepath.Join(b.ConfigDir, BrowserConfigFile)
}

// mcpConfig is the file --mcp-config reads.
type mcpConfig struct {
	MCPServers map[string]mcpServer `json:"mcpServers"`
}

// mcpServer is one stdio MCP server: a command and its arguments.
type mcpServer struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

// BrowserConfig renders the MCP config for a browse firing: one stdio
// server, BrowserServerName, started with cartridge.Browser.ServerCommand.
func BrowserConfig(b cartridge.Browser) ([]byte, error) {
	argv, err := b.ServerCommand()
	if err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(mcpConfig{MCPServers: map[string]mcpServer{
		BrowserServerName: {Command: argv[0], Args: argv[1:]},
	}}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("claude: encoding the browser MCP config: %w", err)
	}
	return append(data, '\n'), nil
}

// writeBrowserConfig makes the firing's screenshot and config directories
// and writes the MCP config file, replacing an earlier attempt's atomically.
// The file is left in place afterwards: like the debug copy of a prompt, it
// is the record of what the session was given.
func writeBrowserConfig(b cartridge.Browser) (string, error) {
	data, err := BrowserConfig(b)
	if err != nil {
		return "", err
	}
	for _, dir := range []string{b.ScreenshotDir, b.ConfigDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", fmt.Errorf("claude: creating %s: %w", dir, err)
		}
	}
	path := BrowserConfigPath(b)
	tmp, err := os.CreateTemp(b.ConfigDir, "."+BrowserConfigFile+".*")
	if err != nil {
		return "", fmt.Errorf("claude: creating the browser MCP config: %w", err)
	}
	tmpName := tmp.Name()
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(tmpName)
		if werr == nil {
			werr = cerr
		}
		return "", fmt.Errorf("claude: writing the browser MCP config: %w", werr)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return "", fmt.Errorf("claude: installing the browser MCP config: %w", err)
	}
	return path, nil
}
