package cartridge

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/otwarteklatki/swarm-cannon/internal/config"
)

// ErrBrowseUnsupported is the refusal of an adapter that cannot give a
// firing a browser. Only the Claude Code adapter can: it is the one CLI sc
// hands an MCP server and a closed list of that server's tools. Every other
// adapter wraps this from ToolPolicyEnforcement and from Run, before it
// starts anything, so a browse firing is never run with no browser or with
// an unrestricted one.
var ErrBrowseUnsupported = errors.New("browse is unavailable: sc can give a browser only to Claude Code")

// RefuseBrowse is the error an adapter named name returns for a browse
// firing it cannot serve. It wraps [ErrBrowseUnsupported].
func RefuseBrowse(name string) error {
	return fmt.Errorf("%s: %w", name, ErrBrowseUnsupported)
}

// Browser is what a [ToolBrowse] firing needs to be given a browser: the MCP
// server to launch, the one origin that browser may visit, where its
// screenshots go and the sizes to look at. sc owns every path in it; nothing
// here points inside the target repository (D-23).
type Browser struct {
	// Command launches the browser MCP server (config.DefaultBrowserCommand
	// unless configuration names another launcher), with none of the
	// per-firing flags. [Browser.ServerCommand] appends those, so a replaced
	// launcher still gets a headless, isolated, origin-restricted browser.
	Command []string `json:"command"`
	// Origin is the only origin the browser may visit: the base URL of the
	// copy of the app sc is serving for this firing, exactly
	// "http://127.0.0.1:<port>". Ignored only when AllowedOrigins is set.
	Origin string `json:"origin"`
	// AllowedOrigins, when non-empty, widens Origin to an explicit list of
	// exact http:// or https:// origins (no paths, queries, fragments, or
	// wildcards). Every other host still routes to BrowserDeadProxy.
	AllowedOrigins []string `json:"allowed_origins,omitempty"`
	// DiagnosticTools enables read-only console and network inspection tools
	// (browser_console_messages, browser_network_requests) when supported by
	// the adapter, while script execution and file upload remain withheld.
	DiagnosticTools bool `json:"diagnostic_tools,omitempty"`
	// ScreenshotDir is where screenshots are saved. It is also the browser
	// server's working directory, and the only directory the server will
	// save a file into. Absolute.
	ScreenshotDir string `json:"screenshot_dir"`
	// Viewports are the sizes the agent is asked to look at, each
	// "WIDTHxHEIGHT" in CSS pixels. The browser starts at the first; the
	// agent resizes to the others. At least one.
	Viewports []string `json:"viewports"`
	// ConfigDir is a directory the adapter may write the file that hands
	// the server to its CLI into (Claude Code's --mcp-config). Absolute,
	// and outside ScreenshotDir, so nothing the browser saves can replace
	// it. One firing at a time per directory.
	ConfigDir string `json:"config_dir"`
}

// The flags [Browser.ServerArgs] passes to the Playwright MCP server. Every
// one was read from the --help of the pinned release
// (config.BrowserServerVersion) and is mirrored in docs/cartridges.md.
const (
	BrowserFlagHeadless            = "--headless"
	BrowserFlagIsolated            = "--isolated"
	BrowserFlagBrowser             = "--browser"
	BrowserFlagIgnoreRoots         = "--ignore-roots"
	BrowserFlagNoWebMCP            = "--no-webmcp"
	BrowserFlagBlockServiceWorkers = "--block-service-workers"
	BrowserFlagSnapshotMode        = "--snapshot-mode"
	BrowserFlagOutputDir           = "--output-dir"
	BrowserFlagViewportSize        = "--viewport-size"
	BrowserFlagAllowedOrigins      = "--allowed-origins"
	BrowserFlagProxyServer         = "--proxy-server"
	BrowserFlagProxyBypass         = "--proxy-bypass"
)

const (
	// BrowserEngine is the --browser value: Playwright's own Chromium build
	// from its cache, never whichever Chrome the machine happens to have.
	BrowserEngine = "chromium"
	// BrowserSnapshotMode is the --snapshot-mode value. With "none" an
	// action's reply carries no accessibility snapshot; the agent asks for
	// one with the snapshot tool, which answers inline. The default mode
	// instead saves a file per action into the screenshot directory and
	// replies with a link the agent has no tool to follow.
	BrowserSnapshotMode = "none"
	// BrowserDeadProxy is the --proxy-server value: the loopback discard
	// port, where nothing answers as a proxy. Every request the browser's
	// network stack makes goes there and fails, except the ones
	// [Browser.ProxyBypass] exempts.
	BrowserDeadProxy = "http://127.0.0.1:9"
	// browserLoopbackToProxy is Chromium's proxy-bypass rule that removes
	// its implicit "loopback is never proxied" rule, so other loopback
	// ports are sent to the dead proxy too. Playwright appends this rule
	// itself when the list does not name a loopback host, and Chromium lets
	// the last matching rule win; naming it first keeps the exemption for
	// the served port after it.
	browserLoopbackToProxy = "<-loopback>"
	// browserHost is the only host an origin may name.
	browserHost = "127.0.0.1"
)

// browserCwdScript changes into "$1" and runs the rest of its arguments. The
// server resolves a screenshot's file name against its working directory,
// and the CLI that starts an MCP server gives it the agent's worktree; this
// puts it in the screenshot directory instead. Paths travel as arguments,
// never as shell text.
const browserCwdScript = `cd "$1" && shift && exec "$@"`

// browserCwdArg0 is the name the wrapper shell reports itself as.
const browserCwdArg0 = "sc-browser"

var browserOrigin = regexp.MustCompile(`^http://127\.0\.0\.1:([0-9]{1,5})$`)

// Validate reports the first problem with the browser settings. The origin
// must be exactly "http://127.0.0.1:<port>": the allow-list flag takes a
// semicolon-separated list and a wildcard port, so anything looser could
// name more than one origin.
func (b Browser) Validate() error {
	if len(b.Command) == 0 || strings.TrimSpace(b.Command[0]) == "" {
		return errors.New("cartridge: browser settings have no server command")
	}
	if _, _, err := b.resolvedOrigins(); err != nil {
		return err
	}
	switch {
	case b.ScreenshotDir == "":
		return errors.New("cartridge: browser settings have no screenshot directory")
	case !filepath.IsAbs(b.ScreenshotDir):
		return fmt.Errorf("cartridge: browser screenshot directory %q is not absolute", b.ScreenshotDir)
	case b.ConfigDir == "":
		return errors.New("cartridge: browser settings have no config directory")
	case !filepath.IsAbs(b.ConfigDir):
		return fmt.Errorf("cartridge: browser config directory %q is not absolute", b.ConfigDir)
	case pathWithin(b.ScreenshotDir, b.ConfigDir):
		return fmt.Errorf("cartridge: browser config directory %q is inside the screenshot directory %q, which the browser may write to",
			b.ConfigDir, b.ScreenshotDir)
	case len(b.Viewports) == 0:
		return errors.New("cartridge: browser settings have no viewport")
	}
	for _, v := range b.Viewports {
		if _, _, err := config.ParseViewport(v); err != nil {
			return fmt.Errorf("cartridge: browser %w", err)
		}
	}
	return nil
}

// port returns the origin's port, refusing any origin that is not exactly
// "http://127.0.0.1:<port>".
func (b Browser) port() (int, error) {
	m := browserOrigin.FindStringSubmatch(b.Origin)
	if m == nil {
		return 0, fmt.Errorf("cartridge: browser origin %q is not http://%s:<port>", b.Origin, browserHost)
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != m[1] {
		return 0, fmt.Errorf("cartridge: browser origin %q has no valid port", b.Origin)
	}
	return n, nil
}

// pathWithin reports whether child is dir or lies inside it.
func pathWithin(dir, child string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(child))
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// resolvedOrigins returns the validated --allowed-origins entries and their
// Chromium --proxy-bypass host:port entries. When AllowedOrigins is empty it
// enforces the strict single loopback Origin rule; when AllowedOrigins is set
// every entry (plus Origin if non-empty) must be an exact http/https origin.
func (b Browser) resolvedOrigins() (origins []string, bypassHosts []string, err error) {
	if len(b.AllowedOrigins) == 0 {
		port, err := b.port()
		if err != nil {
			return nil, nil, err
		}
		return []string{b.Origin}, []string{browserHost + ":" + strconv.Itoa(port)}, nil
	}
	raw := make([]string, 0, len(b.AllowedOrigins)+1)
	if strings.TrimSpace(b.Origin) != "" {
		raw = append(raw, b.Origin)
	}
	raw = append(raw, b.AllowedOrigins...)
	seen := make(map[string]bool, len(raw))
	for _, entry := range raw {
		norm, bypass, err := parseAllowedOrigin(entry)
		if err != nil {
			return nil, nil, err
		}
		if seen[norm] {
			continue
		}
		seen[norm] = true
		origins = append(origins, norm)
		bypassHosts = append(bypassHosts, bypass)
	}
	if len(origins) == 0 {
		return nil, nil, errors.New("cartridge: browser settings have no allowed origins")
	}
	return origins, bypassHosts, nil
}

func parseAllowedOrigin(raw string) (origin, bypassHost string, err error) {
	if raw == "" || strings.ContainsAny(raw, " \t\r\n;*,") {
		return "", "", fmt.Errorf("cartridge: invalid browser allowed origin %q", raw)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", fmt.Errorf("cartridge: invalid browser allowed origin %q: %w", raw, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", "", fmt.Errorf("cartridge: browser allowed origin %q must use http or https", raw)
	}
	if u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return "", "", fmt.Errorf("cartridge: browser allowed origin %q must contain only scheme, host, and optional port", raw)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", "", fmt.Errorf("cartridge: browser allowed origin %q has no host", raw)
	}
	portStr := u.Port()
	if portStr != "" {
		n, perr := strconv.Atoi(portStr)
		if perr != nil || n < 1 || n > 65535 || strconv.Itoa(n) != portStr {
			return "", "", fmt.Errorf("cartridge: browser allowed origin %q has invalid port %q", raw, portStr)
		}
		origin = scheme + "://" + net.JoinHostPort(host, portStr)
		bypassHost = net.JoinHostPort(host, portStr)
		return origin, bypassHost, nil
	}
	defaultPort := "80"
	if scheme == "https" {
		defaultPort = "443"
	}
	if strings.Contains(host, ":") {
		origin = scheme + "://[" + host + "]"
	} else {
		origin = scheme + "://" + host
	}
	bypassHost = net.JoinHostPort(host, defaultPort)
	return origin, bypassHost, nil
}

// ProxyBypass is the --proxy-bypass value: every loopback address goes to
// the dead proxy like everything else, and only the allowed host(s) and port(s)
// are reached directly.
func (b Browser) ProxyBypass() (string, error) {
	_, hosts, err := b.resolvedOrigins()
	if err != nil {
		return "", err
	}
	return browserLoopbackToProxy + "," + strings.Join(hosts, ","), nil
}

// ServerArgs returns the flags sc adds to the server command for this
// firing. Two of them restrict where the browser can go, and they are
// independent:
//
//   - --allowed-origins makes the server abort every request the page or
//     the agent starts for another origin. The server's own help says this
//     is not a security boundary: it does not see redirects, and it does
//     not see WebSockets.
//   - --proxy-server with --proxy-bypass makes Chromium's network stack
//     send everything but the served host and port to a proxy that does not
//     exist, which covers both.
//
// They come last on the command line, where a repeated flag wins, so a
// configured command cannot loosen them.
func (b Browser) ServerArgs() ([]string, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	origins, hosts, err := b.resolvedOrigins()
	if err != nil {
		return nil, err
	}
	bypass := browserLoopbackToProxy + "," + strings.Join(hosts, ",")
	return []string{
		BrowserFlagHeadless,
		BrowserFlagIsolated,
		BrowserFlagBrowser, BrowserEngine,
		BrowserFlagIgnoreRoots,
		BrowserFlagNoWebMCP,
		BrowserFlagBlockServiceWorkers,
		BrowserFlagSnapshotMode, BrowserSnapshotMode,
		BrowserFlagOutputDir, b.ScreenshotDir,
		BrowserFlagViewportSize, b.Viewports[0],
		BrowserFlagAllowedOrigins, strings.Join(origins, ";"),
		BrowserFlagProxyServer, BrowserDeadProxy,
		BrowserFlagProxyBypass, bypass,
	}, nil
}

// ServerCommand returns the whole argv that starts the browser MCP server
// for this firing: a shell that changes into the screenshot directory, then
// the configured command, then [Browser.ServerArgs].
func (b Browser) ServerCommand() ([]string, error) {
	args, err := b.ServerArgs()
	if err != nil {
		return nil, err
	}
	argv := []string{"sh", "-c", browserCwdScript, browserCwdArg0, b.ScreenshotDir}
	argv = append(argv, b.Command...)
	return append(argv, args...), nil
}
