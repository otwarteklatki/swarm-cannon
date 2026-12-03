package cartridge

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/config"
)

// stewardBrowser is a valid set of browser settings rooted in dir.
func stewardBrowser(dir string) Browser {
	return Browser{
		Command:       config.DefaultBrowserCommand(),
		Origin:        "http://127.0.0.1:43117",
		ScreenshotDir: filepath.Join(dir, "shots"),
		Viewports:     []string{"1280x800", "390x844"},
		ConfigDir:     dir,
	}
}

// stewardRepoFile reads a file from the repository root.
func stewardRepoFile(t testing.TB, parts ...string) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join(append([]string{"..", ".."}, parts...)...))
	require.NoError(t, err)
	data, err := os.ReadFile(p)
	require.NoError(t, err)
	return string(data)
}

// TestStewardBrowserServerCommand pins the whole command line the browser
// server is started with: the shell that puts it in the screenshot
// directory, the configured launcher, then sc's own flags, last.
func TestStewardBrowserServerCommand(t *testing.T) {
	t.Parallel()
	b := stewardBrowser("/run/ux/audits/1")

	argv, err := b.ServerCommand()
	require.NoError(t, err)
	assert.Equal(t, []string{
		"sh", "-c", `cd "$1" && shift && exec "$@"`, "sc-browser", "/run/ux/audits/1/shots",
		"npx", "-y", "@playwright/mcp@0.0.84",
		"--headless",
		"--isolated",
		"--browser", "chromium",
		"--ignore-roots",
		"--no-webmcp",
		"--block-service-workers",
		"--snapshot-mode", "none",
		"--output-dir", "/run/ux/audits/1/shots",
		"--viewport-size", "1280x800",
		"--allowed-origins", "http://127.0.0.1:43117",
		"--proxy-server", "http://127.0.0.1:9",
		"--proxy-bypass", "<-loopback>,127.0.0.1:43117",
	}, argv)

	// A launcher somebody configured keeps every one of sc's flags, after
	// its own, where a repeated flag wins.
	b.Command = []string{"/opt/pw/playwright-mcp", "--allowed-origins", "*", "--executable-path", "/opt/chrome"}
	argv, err = b.ServerCommand()
	require.NoError(t, err)
	args, err := b.ServerArgs()
	require.NoError(t, err)
	assert.Equal(t, args, argv[len(argv)-len(args):])
	last := func(flag string) string {
		for i := len(argv) - 2; i >= 0; i-- {
			if argv[i] == flag {
				return argv[i+1]
			}
		}
		return ""
	}
	assert.Equal(t, "http://127.0.0.1:43117", last(BrowserFlagAllowedOrigins))
	assert.Equal(t, "/opt/chrome", last("--executable-path"), "the launcher's own flags are passed through")

	// The exemption from the dead proxy is the served port and nothing
	// else: the rule that sends loopback to the proxy comes first, because
	// Chromium lets the last matching rule win.
	bypass, err := b.ProxyBypass()
	require.NoError(t, err)
	assert.Equal(t, "<-loopback>,127.0.0.1:43117", bypass)

	// An invalid browser yields no command at all.
	b.Origin = "http://example.com"
	_, err = b.ServerCommand()
	require.Error(t, err)
	_, err = b.ServerArgs()
	require.Error(t, err)
	_, err = b.ProxyBypass()
	require.Error(t, err)
}

// TestStewardBrowserValidate walks every rule of Browser.Validate. The
// origin rules matter most: the allow-list flag takes a semicolon-separated
// list and a wildcard port, so only one exact loopback origin may get
// through.
func TestStewardBrowserValidate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, stewardBrowser(dir).Validate())

	cases := []struct {
		name   string
		mutate func(*Browser)
		want   string
	}{
		{"no command", func(b *Browser) { b.Command = nil }, "no server command"},
		{"blank command", func(b *Browser) { b.Command = []string{" "} }, "no server command"},
		{"no origin", func(b *Browser) { b.Origin = "" }, "is not http://127.0.0.1:<port>"},
		{"another host", func(b *Browser) { b.Origin = "http://example.com:80" }, "is not http://127.0.0.1:<port>"},
		{"localhost by name", func(b *Browser) { b.Origin = "http://localhost:4000" }, "is not http://127.0.0.1:<port>"},
		{"https", func(b *Browser) { b.Origin = "https://127.0.0.1:4000" }, "is not http://127.0.0.1:<port>"},
		{"no port", func(b *Browser) { b.Origin = "http://127.0.0.1" }, "is not http://127.0.0.1:<port>"},
		{"wildcard port", func(b *Browser) { b.Origin = "http://127.0.0.1:*" }, "is not http://127.0.0.1:<port>"},
		{"wildcard origin", func(b *Browser) { b.Origin = "*" }, "is not http://127.0.0.1:<port>"},
		{"two origins", func(b *Browser) { b.Origin = "http://127.0.0.1:4000;http://example.com" }, "is not http://127.0.0.1:<port>"},
		{"a path", func(b *Browser) { b.Origin = "http://127.0.0.1:4000/" }, "is not http://127.0.0.1:<port>"},
		{"a trailing newline", func(b *Browser) { b.Origin = "http://127.0.0.1:4000\n" }, "is not http://127.0.0.1:<port>"},
		{"user info", func(b *Browser) { b.Origin = "http://a@127.0.0.1:4000" }, "is not http://127.0.0.1:<port>"},
		{"port zero", func(b *Browser) { b.Origin = "http://127.0.0.1:0" }, "has no valid port"},
		{"port too large", func(b *Browser) { b.Origin = "http://127.0.0.1:65536" }, "has no valid port"},
		{"port with a leading zero", func(b *Browser) { b.Origin = "http://127.0.0.1:080" }, "has no valid port"},
		{"no screenshot dir", func(b *Browser) { b.ScreenshotDir = "" }, "no screenshot directory"},
		{"relative screenshot dir", func(b *Browser) { b.ScreenshotDir = "shots" }, "is not absolute"},
		{"no config dir", func(b *Browser) { b.ConfigDir = "" }, "no config directory"},
		{"relative config dir", func(b *Browser) { b.ConfigDir = "cfg" }, "is not absolute"},
		{"config dir is the screenshot dir", func(b *Browser) { b.ConfigDir = b.ScreenshotDir }, "inside the screenshot directory"},
		{"config dir under the screenshot dir", func(b *Browser) { b.ConfigDir = filepath.Join(b.ScreenshotDir, "cfg") }, "inside the screenshot directory"},
		{"no viewport", func(b *Browser) { b.Viewports = nil }, "no viewport"},
		{"viewport with a comma", func(b *Browser) { b.Viewports = []string{"1280,800"} }, "is not WIDTHxHEIGHT"},
		{"viewport missing a side", func(b *Browser) { b.Viewports = []string{"1280x800", "390"} }, "is not WIDTHxHEIGHT"},
		{"viewport of zero", func(b *Browser) { b.Viewports = []string{"0x800"} }, "is not WIDTHxHEIGHT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := stewardBrowser(dir)
			tc.mutate(&b)
			err := b.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}

	for _, origin := range []string{"http://127.0.0.1:1", "http://127.0.0.1:65535"} {
		b := stewardBrowser(dir)
		b.Origin = origin
		assert.NoError(t, b.Validate(), origin)
	}
}

// TestStewardRunSpecBrowseNeedsABrowser pins how the browser settings and
// the policy go together: browse needs valid settings and never has web
// tools, and no other policy takes settings it would ignore.
func TestStewardRunSpecBrowseNeedsABrowser(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	b := stewardBrowser(dir)
	spec := RunSpec{Prompt: "walk the flows", Workdir: dir, ToolPolicy: ToolBrowse, Browser: &b}
	require.NoError(t, spec.Validate())

	missing := spec
	missing.Browser = nil
	require.ErrorContains(t, missing.Validate(), "tool policy browse has no browser settings")

	web := spec
	web.Web = true
	require.ErrorContains(t, web.Validate(), "never has web search or fetch tools")

	bad := b
	bad.Origin = "http://example.com"
	invalid := spec
	invalid.Browser = &bad
	require.ErrorContains(t, invalid.Validate(), "browser origin")

	for _, p := range ToolPolicies() {
		if p == ToolBrowse {
			continue
		}
		other := spec
		other.ToolPolicy = p
		require.ErrorContains(t, other.Validate(), "has browser settings, which tool policy "+p.String()+" cannot use", p)
		other.Browser = nil
		require.NoError(t, other.Validate(), p)
	}
}

// TestStewardBrowseRefusalIsOneSentinel pins the error every adapter without
// a browser returns: it names the adapter and wraps ErrBrowseUnsupported.
func TestStewardBrowseRefusalIsOneSentinel(t *testing.T) {
	t.Parallel()
	err := RefuseBrowse("kilo")
	require.True(t, errors.Is(err, ErrBrowseUnsupported))
	assert.Equal(t, "kilo: browse is unavailable: sc can give a browser only to Claude Code", err.Error())
}

// TestStewardBrowserFlagsMatchThePinnedServer fails when a flag sc passes is
// not in the --help of the pinned release (testdata/browser/help.txt), when
// that help stops warning that the origin allow-list alone is not a
// boundary, or when docs/cartridges.md stops mentioning the pin or a flag.
func TestStewardBrowserFlagsMatchThePinnedServer(t *testing.T) {
	t.Parallel()
	help := stewardRepoFile(t, "testdata", "browser", "help.txt")
	doc := stewardRepoFile(t, "docs", "cartridges.md")

	args, err := stewardBrowser("/run").ServerArgs()
	require.NoError(t, err)
	var flags []string
	for _, a := range args {
		if strings.HasPrefix(a, "--") {
			flags = append(flags, a)
		}
	}
	assert.Equal(t, []string{
		BrowserFlagHeadless, BrowserFlagIsolated, BrowserFlagBrowser, BrowserFlagIgnoreRoots,
		BrowserFlagNoWebMCP, BrowserFlagBlockServiceWorkers, BrowserFlagSnapshotMode,
		BrowserFlagOutputDir, BrowserFlagViewportSize, BrowserFlagAllowedOrigins,
		BrowserFlagProxyServer, BrowserFlagProxyBypass,
	}, flags, "every flag sc passes is one of the named constants")
	for _, flag := range flags {
		assert.Truef(t, strings.Contains(help, "\n  "+flag+" "), "%s is not an option of the pinned server (testdata/browser/help.txt)", flag)
		assert.Truef(t, strings.Contains(doc, "`"+flag), "%s is not mentioned in docs/cartridges.md", flag)
	}

	// The reason there is a second layer: the server's own help says the
	// allow-list is not a boundary and does not see redirects. If a later
	// release drops the warning, read what changed before trusting it more.
	flat := strings.Join(strings.Fields(help), " ")
	assert.Contains(t, flat, "*does not* serve as a security boundary and *does not* affect redirects")
	// A file name the agent gives is resolved against the server's working
	// directory, not --output-dir, which is why sc sets both.
	assert.Contains(t, flat, "Files with an explicit name are resolved against the workspace root")

	pin := config.BrowserServerPackage + "@" + config.BrowserServerVersion
	assert.Equal(t, []string{"npx", "-y", pin}, config.DefaultBrowserCommand())
	assert.NotContains(t, pin, "latest")
	assert.Truef(t, strings.Contains(doc, "`"+pin+"`"), "the pinned server %s is not mentioned in docs/cartridges.md", pin)
	for _, value := range []string{BrowserEngine, BrowserSnapshotMode, BrowserDeadProxy} {
		assert.Truef(t, strings.Contains(doc, value), "%s is not mentioned in docs/cartridges.md", value)
	}
}
