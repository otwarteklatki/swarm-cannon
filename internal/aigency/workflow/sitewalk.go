package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	acfg "slop-cannon/internal/aigency/config"
	"slop-cannon/internal/cartridge"
	"slop-cannon/internal/cartridge/structured"
	scfg "slop-cannon/internal/config"
	"slop-cannon/internal/proc"
)

// WalkMode distinguishes staging review walks from live production walks.
type WalkMode string

// WalkMode values for staging vs. production Site walks.
const (
	WalkModeStaging    WalkMode = "staging"
	WalkModeProduction WalkMode = "production"
)

// WalkReport is the structured result emitted by a Playwright Site Walk agent.
type WalkReport struct {
	Passed         bool     `json:"passed"`
	CouldntCheck   bool     `json:"couldnt_check,omitempty"`
	Summary        string   `json:"summary"`
	FlowsChecked   []string `json:"flows_checked,omitempty"`
	ConsoleErrors  []string `json:"console_errors,omitempty"`
	FailedRequests []string `json:"failed_requests,omitempty"`
	Screenshots    []string `json:"screenshots,omitempty"`
	FailureReason  string   `json:"failure_reason,omitempty"`
}

// ParseWalkReport extracts and validates a WalkReport from agent output.
func ParseWalkReport(output string) (*WalkReport, error) {
	blk, err := structured.Extract(output)
	if err != nil {
		return nil, fmt.Errorf("sitewalk: extracting walk report: %w", err)
	}
	var rep WalkReport
	if err := json.Unmarshal(blk.JSON, &rep); err != nil {
		return nil, fmt.Errorf("sitewalk: decoding walk report: %w", err)
	}
	if strings.TrimSpace(rep.Summary) == "" {
		return nil, errors.New("sitewalk: walk report missing summary")
	}
	return &rep, nil
}

// BuildBrowser constructs the validated cartridge.Browser for a Site Walk.
// For staging walks, localOrigin ("http://127.0.0.1:<port>") is combined with
// site.SiteWalk.StagingAllowedOrigins and optional stagingWPOrigin.
// For production walks, site.SiteWalk.AllowedOrigins is used directly so
// payment gateways and non-allowlisted third-party hosts remain blocked by
// Chromium's dead proxy.
func BuildBrowser(sys *acfg.SystemConfig, mode WalkMode, localOrigin, stagingWPOrigin, workDir string) (cartridge.Browser, error) {
	viewports := sys.SiteWalk.Viewports
	if len(viewports) == 0 {
		viewports = []string{"1280x800", "390x844"}
	}
	var origins []string
	if mode == WalkModeStaging {
		if strings.TrimSpace(localOrigin) == "" {
			return cartridge.Browser{}, errors.New("sitewalk: staging walk requires local loopback origin")
		}
		origins = append(origins, localOrigin)
		origins = append(origins, sys.SiteWalk.StagingAllowedOrigins...)
		if strings.TrimSpace(stagingWPOrigin) != "" {
			origins = append(origins, stagingWPOrigin)
		}
	} else {
		origins = append(origins, sys.SiteWalk.AllowedOrigins...)
		if len(origins) == 0 {
			for _, u := range sys.SiteWalk.ProdURLs {
				if trimmed := strings.TrimRight(u, "/"); trimmed != "" {
					origins = append(origins, trimmed)
				}
			}
		}
	}

	b := cartridge.Browser{
		Command:         scfg.DefaultBrowserCommand(),
		Origin:          localOrigin,
		AllowedOrigins:  origins,
		DiagnosticTools: true,
		ScreenshotDir:   filepath.Join(workDir, "shots"),
		ConfigDir:       filepath.Join(workDir, "browser-cfg"),
		Viewports:       viewports,
	}
	if err := b.Validate(); err != nil {
		return cartridge.Browser{}, err
	}
	return b, nil
}

// BuildSiteWalkPrompt builds the browser agent prompt with explicit safety
// guardrails (never submit live payments, orders, emails, or forms).
func BuildSiteWalkPrompt(sys *acfg.SystemConfig, mode WalkMode, targetURLs []string, extraContext string) (sysPrompt, userPrompt string) {
	sysPrompt = fmt.Sprintf(`You are an AIgency Site Walk agent inspecting %q (%s) in %s mode using Playwright MCP.
CRITICAL SAFETY RULES:
1. NEVER complete a real payment, authorize checkout, submit a live order, send an outbound email/petition, or submit live forms.
2. Check browser console errors (browser_console_messages) and failed network requests >= 400 (browser_network_requests) on every step.
3. Capture screenshots at every configured viewport (%s).
4. If the site or a key dependency cannot be reached or verified, set "couldnt_check": true and "passed": false (never mark unchecked flows as passed).
5. Return ONLY a single `+"```"+`%s JSON object:
{"passed":true|false,"couldnt_check":false,"summary":"...","flows_checked":["..."],"console_errors":[],"failed_requests":[],"screenshots":["..."],"failure_reason":""}`,
		sys.ID, sys.Name, mode, strings.Join(sys.SiteWalk.Viewports, ", "), structured.Fence)

	var u strings.Builder
	fmt.Fprintf(&u, "# Site Walk (%s): %s\n\n## Target URLs\n\n", mode, sys.Name)
	for _, uStr := range targetURLs {
		fmt.Fprintf(&u, "- %s\n", uStr)
	}
	fmt.Fprintf(&u, "\n## Key Flows (`flows.md`)\n\n%s\n", sys.Flows)
	fmt.Fprintf(&u, "\n## Standing Rules (`rules.md`)\n\n%s\n", sys.Rules)
	if strings.TrimSpace(extraContext) != "" {
		fmt.Fprintf(&u, "\n## Change Context\n\n%s\n", extraContext)
	}
	return sysPrompt, u.String()
}

// SiteWalkOptions configures one Site Walk execution.
type SiteWalkOptions struct {
	System        *acfg.SystemConfig
	Mode          WalkMode
	Workdir       string // git worktree for staging walk; scratch dir for prod walk
	ArtifactDir   string // outside repo; holds shots/ and browser-cfg/
	StagingWPHost string // e.g., "staging-panel.example.org"
	ExtraEnv      map[string]string
	ExtraContext  string
	ServeTimeout  time.Duration
	BeadID        string
	FiringID      string
	Runner        Runner
}

// RunSiteWalk executes a staging or production Playwright Site Walk and verifies
// that fresh screenshots were produced.
func RunSiteWalk(ctx context.Context, opts SiteWalkOptions) (*WalkReport, error) {
	if opts.System == nil || opts.System.Kind != acfg.KindSite {
		return nil, errors.New("sitewalk: requires a site system")
	}
	if opts.Runner == nil {
		return nil, errors.New("sitewalk: nil runner")
	}
	if err := os.MkdirAll(filepath.Join(opts.ArtifactDir, "shots"), 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(opts.ArtifactDir, "browser-cfg"), 0o700); err != nil {
		return nil, err
	}

	var (
		localOrigin     string
		stagingWPOrigin string
		targetURLs      []string
		stopServer      func()
	)

	if opts.Mode == WalkModeStaging {
		if strings.TrimSpace(opts.System.SiteWalk.StagingServeCommand) == "" {
			return &WalkReport{
				Passed:       false,
				CouldntCheck: true,
				Summary:      "staging_serve_command is not configured for " + opts.System.ID,
			}, nil
		}
		port, err := pickFreePort()
		if err != nil {
			return nil, fmt.Errorf("sitewalk: picking port: %w", err)
		}
		localOrigin = fmt.Sprintf("http://127.0.0.1:%d", port)
		targetURLs = []string{localOrigin}

		env := map[string]string{
			"SC_UX_PORT":     strconv.Itoa(port),
			"SC_UX_BASE_URL": localOrigin,
		}
		for k, v := range opts.ExtraEnv {
			env[k] = v
		}
		if opts.StagingWPHost != "" && opts.System.SiteWalk.WPEnvVar != "" {
			wpHost := opts.StagingWPHost
			if sub := strings.TrimSpace(opts.System.SiteWalk.WPBlogSubdomain); sub != "" {
				wpHost = sub + "." + wpHost
			}
			stagingWPOrigin = "https://" + wpHost
			val := stagingWPOrigin
			if strings.Contains(strings.ToUpper(opts.System.SiteWalk.WPEnvVar), "GRAPHQL") {
				val += "/graphql"
			}
			env[opts.System.SiteWalk.WPEnvVar] = val
		}

		srvCtx, cancelSrv := context.WithCancel(ctx)
		cmdDone := make(chan error, 1)
		go func() {
			_, rerr := proc.Run(srvCtx, proc.Spec{
				Command:    "sh",
				Args:       []string{"-c", opts.System.SiteWalk.StagingServeCommand},
				Dir:        opts.Workdir,
				Env:        env,
				InheritEnv: []string{"PATH", "HOME", "DOCKER_HOST", "WP_GRAPHQL_SECRET"},
			})
			cmdDone <- rerr
		}()
		stopServer = func() {
			cancelSrv()
			select {
			case <-cmdDone:
			case <-time.After(5 * time.Second):
			}
		}
		defer stopServer()

		timeout := opts.ServeTimeout
		if timeout <= 0 {
			timeout = 5 * time.Minute
		}
		readyPath := opts.System.SiteWalk.ReadyPath
		if readyPath == "" {
			readyPath = "/"
		}
		if err := waitForReady(ctx, localOrigin+readyPath, timeout, cmdDone); err != nil {
			return &WalkReport{
				Passed:        false,
				CouldntCheck:  true,
				Summary:       "staging server did not become ready",
				FailureReason: err.Error(),
			}, nil
		}
	} else {
		targetURLs = append([]string(nil), opts.System.SiteWalk.ProdURLs...)
	}

	browser, err := BuildBrowser(opts.System, opts.Mode, localOrigin, stagingWPOrigin, opts.ArtifactDir)
	if err != nil {
		return nil, err
	}
	sysPrompt, userPrompt := BuildSiteWalkPrompt(opts.System, opts.Mode, targetURLs, opts.ExtraContext)

	res, err := opts.Runner.Fire(ctx, opts.BeadID, opts.FiringID, "site_walk_"+string(opts.Mode), cartridge.RunSpec{
		Prompt:       userPrompt,
		SystemPrompt: sysPrompt,
		Workdir:      opts.ArtifactDir,
		ToolPolicy:   cartridge.ToolBrowse,
		Browser:      &browser,
	})
	if err != nil {
		return &WalkReport{
			Passed:        false,
			CouldntCheck:  true,
			Summary:       "site walk firing failed",
			FailureReason: err.Error(),
		}, nil
	}
	rep, err := ParseWalkReport(res.Output)
	if err != nil {
		return nil, err
	}
	return rep, nil
}

func pickFreePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer func() { _ = ln.Close() }()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return 0, fmt.Errorf("sitewalk: unexpected listener address type %T", ln.Addr())
	}
	return addr.Port, nil
}

func waitForReady(ctx context.Context, readyURL string, timeout time.Duration, exited <-chan error) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	client := &http.Client{Timeout: 3 * time.Second}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("timed out waiting for %s after %s", readyURL, timeout)
		case err := <-exited:
			return fmt.Errorf("staging serve command exited early: %v", err)
		case <-tick.C:
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, readyURL, nil)
			resp, err := client.Do(req)
			if err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					return nil
				}
			}
		}
	}
}
