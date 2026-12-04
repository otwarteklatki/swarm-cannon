package collectors

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	acfg "slop-cannon/internal/aigency/config"
	"slop-cannon/internal/proc"
)

func (c *Collector) collectGitHubRepo(ctx context.Context, ghCfg acfg.GitHubConfig, repo acfg.RepoConfig) Reading {
	now := c.now()
	env := map[string]string{}
	if tok := strings.TrimSpace(c.env(ghCfg.TokenEnv)); tok != "" {
		env["GH_TOKEN"] = tok
	}

	// Open Dependabot alerts (best-effort; 403/404 if disabled recorded transparently).
	depRes, depErr := c.execFn()(ctx, proc.Spec{
		Command:    "gh",
		Args:       []string{"api", fmt.Sprintf("repos/%s/dependabot/alerts?state=open&per_page=50", repo.Repo)},
		Env:        env,
		InheritEnv: []string{"HOME", "PATH", "GH_TOKEN", "GITHUB_TOKEN"},
		Timeout:    25 * time.Second,
	})
	var depPayload any
	var depNote string
	if depErr != nil {
		depNote = redactString(depErr.Error())
	} else if strings.TrimSpace(depRes.Stdout) != "" {
		_ = json.Unmarshal([]byte(depRes.Stdout), &depPayload)
	}

	// Open pull requests (including Dependabot PRs and AIgency's own PRs).
	prRes, prErr := c.execFn()(ctx, proc.Spec{
		Command:    "gh",
		Args:       []string{"pr", "list", "-R", repo.Repo, "--state", "open", "--limit", "30", "--json", "number,title,url,headRefName,author,labels,isDraft,updatedAt"},
		Env:        env,
		InheritEnv: []string{"HOME", "PATH", "GH_TOKEN", "GITHUB_TOKEN"},
		Timeout:    25 * time.Second,
	})
	if prErr != nil {
		return couldntCheck("github", repo.Repo, now, prErr)
	}
	var prs any
	if strings.TrimSpace(prRes.Stdout) != "" {
		_ = json.Unmarshal([]byte(prRes.Stdout), &prs)
	}

	return Reading{
		Source:      "github",
		Target:      repo.Repo,
		Status:      StatusOK,
		CollectedAt: now,
		Payload: map[string]any{
			"default_branch":    repo.DefaultBranch,
			"has_ci":            repo.HasCI,
			"has_dependabot":    repo.HasDependabot,
			"dependabot_alerts": depPayload,
			"dependabot_note":   depNote,
			"open_prs":          prs,
		},
	}
}

func (c *Collector) collectCloudRunLogs(ctx context.Context, sys *acfg.SystemConfig, since time.Time) Reading {
	now := c.now()
	if strings.TrimSpace(sys.GCP.Project) == "" {
		return notConfigured("cloud_logging", sys.ID, now, "gcp.project not configured")
	}
	var names []string
	for _, svc := range sys.Services {
		if svc.Role == "prod" && strings.TrimSpace(svc.Name) != "" {
			names = append(names, fmt.Sprintf(`resource.labels.service_name="%s"`, svc.Name))
		}
	}
	if len(names) == 0 {
		return notConfigured("cloud_logging", sys.ID, now, "no prod services configured")
	}
	filter := fmt.Sprintf(`resource.type="cloud_run_revision" AND (%s) AND (severity>=ERROR OR httpRequest.status>=500) AND timestamp>="%s"`,
		strings.Join(names, " OR "), since.UTC().Format(time.RFC3339))

	res, err := c.execFn()(ctx, proc.Spec{
		Command:    "gcloud",
		Args:       []string{"logging", "read", filter, "--project", sys.GCP.Project, "--limit", "50", "--format", "json"},
		InheritEnv: []string{"HOME", "PATH", "CLOUDSDK_CONFIG", "GOOGLE_APPLICATION_CREDENTIALS"},
		Timeout:    30 * time.Second,
	})
	if err != nil {
		return couldntCheck("cloud_logging", sys.GCP.Project+"/"+sys.ID, now, err)
	}
	var entries any
	if strings.TrimSpace(res.Stdout) != "" {
		_ = json.Unmarshal([]byte(res.Stdout), &entries)
	}
	return Reading{
		Source:      "cloud_logging",
		Target:      sys.GCP.Project + "/" + sys.ID,
		Status:      StatusOK,
		CollectedAt: now,
		WindowStart: since,
		Payload:     entries,
	}
}

func (c *Collector) collectVMLogs(ctx context.Context, sys *acfg.SystemConfig, since time.Time) Reading {
	now := c.now()
	proj := strings.TrimSpace(sys.VM.Project)
	if proj == "" {
		proj = strings.TrimSpace(sys.GCP.Project)
	}
	if proj == "" || strings.TrimSpace(sys.VM.Instance) == "" {
		return notConfigured("cloud_logging", sys.ID, now, "vm project or instance not configured")
	}
	filter := fmt.Sprintf(`resource.type="gce_instance" AND severity>=ERROR AND timestamp>="%s"`, since.UTC().Format(time.RFC3339))
	res, err := c.execFn()(ctx, proc.Spec{
		Command:    "gcloud",
		Args:       []string{"logging", "read", filter, "--project", proj, "--limit", "50", "--format", "json"},
		InheritEnv: []string{"HOME", "PATH", "CLOUDSDK_CONFIG", "GOOGLE_APPLICATION_CREDENTIALS"},
		Timeout:    30 * time.Second,
	})
	if err != nil {
		return couldntCheck("cloud_logging", proj+"/"+sys.VM.Instance, now, err)
	}
	var entries any
	if strings.TrimSpace(res.Stdout) != "" {
		_ = json.Unmarshal([]byte(res.Stdout), &entries)
	}
	return Reading{
		Source:      "cloud_logging",
		Target:      proj + "/" + sys.VM.Instance,
		Status:      StatusOK,
		CollectedAt: now,
		WindowStart: since,
		Payload:     entries,
	}
}

func (c *Collector) collectWordPress(ctx context.Context, cfg *acfg.Bundle, sys *acfg.SystemConfig, since time.Time) []Reading {
	now := c.now()
	var readings []Reading

	// Resolve host VM for SSH via depends_on.
	var hostVM *acfg.SystemConfig
	for _, depID := range sys.DependsOn {
		if dep, ok := cfg.System(depID); ok && dep.Kind == acfg.KindVM {
			hostVM = dep
			break
		}
	}
	if hostVM == nil {
		readings = append(readings, couldntCheck("wp_inventory", sys.WordPress.Install, now, fmt.Errorf("no host vm in depends_on")))
	} else {
		readings = append(readings, c.sshWatcherCmd(ctx, cfg.Root.VMSSH, hostVM, "wp_inventory", sys.WordPress.Install, "collect"))
		if !sys.WordPress.DebugLogConfigured {
			readings = append(readings, notConfigured("wp_debug_log", sys.WordPress.Install, now, "wordpress.debug_log_configured is false (onboarding gap)"))
		} else {
			readings = append(readings, c.sshWatcherCmd(ctx, cfg.Root.VMSSH, hostVM, "wp_debug_log", sys.WordPress.Install, "logs "+sys.WordPress.Install))
		}
	}

	// Onboarding gap summary for staging copy & debug log.
	readings = append(readings, Reading{
		Source:      "wp_readiness",
		Target:      sys.WordPress.Install,
		Status:      StatusOK,
		CollectedAt: now,
		WindowStart: since,
		Payload: map[string]any{
			"staging_provisioned":  sys.Staging.Provisioned,
			"staging_hostname":     sys.Staging.Hostname,
			"debug_log_configured": sys.WordPress.DebugLogConfigured,
			"live_blogs":           sys.WordPress.LiveBlogs,
		},
	})

	// Live HTTPS probes on root + live blogs.
	for _, blog := range sys.WordPress.LiveBlogs {
		readings = append(readings, c.probeHTTP(ctx, "wp_http_probe", "https://"+blog+"/wp-admin/"))
	}
	return readings
}

func (c *Collector) collectVMHealth(ctx context.Context, sshCfg acfg.VMSSHConfig, sys *acfg.SystemConfig) Reading {
	return c.sshWatcherCmd(ctx, sshCfg, sys, "vm_health", sys.VM.Instance, "vm-health")
}

// sshWatcherCmd invokes the dedicated read-only watcher SSH identity
// (aigency-watcher, ADR 0003 & ADR 0005), never the write agent identity.
func (c *Collector) sshWatcherCmd(ctx context.Context, sshCfg acfg.VMSSHConfig, vm *acfg.SystemConfig, source, target, remoteCmd string) Reading {
	now := c.now()
	host := strings.TrimSpace(c.env(vm.VM.HostEnv))
	if host == "" {
		return couldntCheck(source, target, now, fmt.Errorf("missing env %s", vm.VM.HostEnv))
	}
	keyPath := strings.TrimSpace(c.env(sshCfg.WatcherKeyEnv))
	if keyPath == "" {
		return couldntCheck(source, target, now, fmt.Errorf("missing env %s", sshCfg.WatcherKeyEnv))
	}
	user := strings.TrimSpace(vm.VM.WatcherSSHUser)
	if user == "" {
		user = strings.TrimSpace(sshCfg.WatcherUser)
	}
	if user == "" {
		return couldntCheck(source, target, now, fmt.Errorf("watcher SSH user not configured"))
	}
	args := []string{
		"-i", keyPath,
		"-o", "IdentitiesOnly=yes",
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=15",
	}
	if kh := strings.TrimSpace(c.env(sshCfg.KnownHostsEnv)); kh != "" {
		args = append(args, "-o", "StrictHostKeyChecking=yes", "-o", "UserKnownHostsFile="+kh)
	} else {
		args = append(args, "-o", "StrictHostKeyChecking=yes")
	}
	args = append(args, user+"@"+host, remoteCmd)

	res, err := c.execFn()(ctx, proc.Spec{
		Command:    "ssh",
		Args:       args,
		InheritEnv: []string{"PATH", "HOME"},
		Timeout:    30 * time.Second,
	})
	if err != nil {
		return couldntCheck(source, target, now, err)
	}
	var parsed any
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &parsed); err != nil {
		parsed = redactString(truncate(res.Stdout, 8000))
	}
	return Reading{
		Source:      source,
		Target:      target,
		Status:      StatusOK,
		CollectedAt: now,
		Payload:     parsed,
	}
}

func (c *Collector) probeHTTP(ctx context.Context, source, targetURL string) Reading {
	now := c.now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return couldntCheck(source, targetURL, now, err)
	}
	start := time.Now()
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return couldntCheck(source, targetURL, now, err)
	}
	_ = resp.Body.Close()
	return Reading{
		Source:      source,
		Target:      targetURL,
		Status:      StatusOK,
		CollectedAt: now,
		Payload: map[string]any{
			"status_code": resp.StatusCode,
			"duration_ms": time.Since(start).Milliseconds(),
		},
	}
}
