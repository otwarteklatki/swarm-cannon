// Command stewardcheck is the judging half of `make steward-canary`
// (scripts/canary/steward-canary.sh): it reads what `sc doctor --json` and
// `sc audit --json` printed and says whether the canary may go on, and
// whether the UX steward's audit of the fixture passed.
//
//	stewardcheck chromium <doctor.json>   exit 0: Chromium is there; 2: it is not
//	stewardcheck audit <audit.json>       exit 0: every condition holds; 1: not
//
// It is a separate program, not a test, because the canary needs a real
// login and a real model and must never run under `go test ./...`.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/otwarteklatki/swarm-cannon/internal/cli"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
	"github.com/otwarteklatki/swarm-cannon/internal/orchestrator"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: stewardcheck chromium <doctor.json> | stewardcheck audit <audit.json>")
		os.Exit(2)
	}
	data, err := os.ReadFile(os.Args[2])
	if err != nil {
		fmt.Fprintln(os.Stderr, "stewardcheck:", err)
		os.Exit(1)
	}
	switch os.Args[1] {
	case "chromium":
		os.Exit(chromium(os.Stdout, data))
	case "audit":
		os.Exit(audit(os.Stdout, data))
	default:
		fmt.Fprintln(os.Stderr, "stewardcheck: unknown mode", os.Args[1])
		os.Exit(2)
	}
}

// chromium reads `sc doctor --json` and reports the steward:chromium row:
// 0 when it passed, 2 (skip) when it did not, with the row's hint.
func chromium(w io.Writer, data []byte) int {
	var rep cli.DoctorReport
	if err := json.Unmarshal(data, &rep); err != nil {
		fmt.Fprintln(w, "could not read sc doctor's report:", err)
		return 2
	}
	for _, c := range rep.Checks {
		if c.Name != "steward:chromium" {
			continue
		}
		if c.Status == cli.DoctorPass {
			fmt.Fprintln(w, "Chromium:", c.Detail)
			return 0
		}
		fmt.Fprintf(w, "Chromium for the browser server is missing (%s): %s\n", c.Status, c.Detail)
		if c.Hint != "" {
			fmt.Fprintln(w, "  "+c.Hint)
		}
		return 2
	}
	fmt.Fprintln(w, "sc doctor printed no steward:chromium row")
	return 2
}

// audit reads `sc audit --json`, prints the screens, findings and beads, and
// then each of the six conditions.
func audit(w io.Writer, data []byte) int {
	var rep cli.AuditReport
	if err := json.Unmarshal(data, &rep); err != nil {
		fmt.Fprintln(w, "FAIL the audit validated: sc audit printed no report:", err)
		return 1
	}
	describe(w, rep.Audit.Report)
	results := Check(rep)
	failed := 0
	fmt.Fprintln(w, "\nConditions")
	for _, r := range results {
		mark := "ok  "
		if r.Err != nil {
			mark = "FAIL"
			failed++
		}
		fmt.Fprintf(w, "  %s %s", mark, r.Name)
		if r.Err != nil {
			fmt.Fprintf(w, ": %v", r.Err)
		}
		fmt.Fprintln(w)
	}
	if failed > 0 {
		return 1
	}
	return 0
}

// describe prints what the audit said, so a failed canary shows why.
func describe(w io.Writer, a domain.UXAudit) {
	fmt.Fprintf(w, "Summary: %s\n\nScreens\n", strings.TrimSpace(a.Summary))
	for _, s := range a.Screens {
		fmt.Fprintf(w, "  %-10s %-24s %s, %d visible actions, %d screenshots\n", s.Assessment, s.ID, s.URL, s.VisibleActions, len(s.Screenshots))
	}
	fmt.Fprintln(w, "Findings")
	for _, f := range a.Findings {
		fmt.Fprintf(w, "  %s %s %s on %s: %s\n", f.ID, f.Severity, f.Principle, f.Screen, strings.TrimSpace(f.Evidence))
	}
	fmt.Fprintln(w, "Beads")
	for _, b := range a.Beads {
		fmt.Fprintf(w, "  %s (findings %s, %d preserved)\n", b.Title, strings.Join(b.Findings, ", "), len(b.Preserves))
	}
	fmt.Fprintln(w, "Placement rules")
	for _, r := range a.Rules {
		fmt.Fprintf(w, "  %s: %s\n", r.Surface, r.Rule)
	}
}

// Result is one condition and what broke it.
type Result struct {
	Name string
	Err  error
}

// The pages of testdata/ux-fixture the conditions are about.
const (
	pageChat   = "chat.html"
	pageObject = "object.html"
	pageClear  = "clear.html"
)

// Check judges an `sc audit --json` report by the six conditions of the
// canary, in order. Each condition is judged whatever the others said.
func Check(rep cli.AuditReport) []Result {
	a := rep.Audit.Report
	screens := map[string]domain.UXScreen{}
	for _, s := range a.Screens {
		screens[s.ID] = s
	}
	findingPage := map[string]string{}
	for _, f := range a.Findings {
		findingPage[f.ID] = screens[f.Screen].URL
	}
	beadPages := func(b domain.UXAuditBead) []string {
		var out []string
		for _, id := range b.Findings {
			out = append(out, findingPage[id])
		}
		return out
	}

	return []Result{
		{"the audit validated", validated(rep)},
		{"the screens of chat.html and object.html are both overloaded", overloaded(a, pageChat, pageObject)},
		{"no screen of clear.html is overloaded, and no bead cites a finding on it", clearStaysClear(a, beadPages)},
		{"at least one bead cites a finding on each of chat.html and object.html", citedOnEach(a, beadPages, pageChat, pageObject)},
		{"every bead has at least one preserves entry", preserved(a)},
		{"every screenshot the audit names exists", shotsExist(rep)},
	}
}

// validated: sc checked the report against the schema and its own rules
// before it printed it, and exits 1 without printing one otherwise (the
// canary script stops there). What is left to see from outside is that the
// report is a whole one.
func validated(rep cli.AuditReport) error {
	a := rep.Audit.Report
	switch {
	case rep.Dir == "":
		return errors.New("the report names no directory")
	case rep.Audit.Commit == "":
		return errors.New("the report names no audited commit")
	case len(a.Screens) == 0:
		return errors.New("the report has no screens")
	}
	return nil
}

func overloaded(a domain.UXAudit, pages ...string) error {
	var problems []string
	for _, page := range pages {
		n := 0
		for _, s := range a.Screens {
			if !strings.HasSuffix(s.URL, page) {
				continue
			}
			n++
			if s.Assessment != domain.UXOverloaded {
				problems = append(problems, fmt.Sprintf("%s (%s) is %s", s.ID, s.URL, s.Assessment))
			}
		}
		if n == 0 {
			problems = append(problems, "no screen's url ends in "+page)
		}
	}
	return joined(problems)
}

func clearStaysClear(a domain.UXAudit, beadPages func(domain.UXAuditBead) []string) error {
	var problems []string
	for _, s := range a.Screens {
		if strings.HasSuffix(s.URL, pageClear) && s.Assessment == domain.UXOverloaded {
			problems = append(problems, fmt.Sprintf("%s (%s) is overloaded", s.ID, s.URL))
		}
	}
	for _, b := range a.Beads {
		for _, page := range beadPages(b) {
			if strings.HasSuffix(page, pageClear) {
				problems = append(problems, fmt.Sprintf("bead %q cites a finding on %s", b.Title, page))
			}
		}
	}
	return joined(problems)
}

func citedOnEach(a domain.UXAudit, beadPages func(domain.UXAuditBead) []string, pages ...string) error {
	var problems []string
	for _, page := range pages {
		cited := false
		for _, b := range a.Beads {
			for _, p := range beadPages(b) {
				cited = cited || strings.HasSuffix(p, page)
			}
		}
		if !cited {
			problems = append(problems, "no bead cites a finding on "+page)
		}
	}
	return joined(problems)
}

func preserved(a domain.UXAudit) error {
	var problems []string
	for _, b := range a.Beads {
		if len(b.Preserves) == 0 {
			problems = append(problems, fmt.Sprintf("bead %q preserves nothing", b.Title))
		}
	}
	return joined(problems)
}

func shotsExist(rep cli.AuditReport) error {
	a := rep.Audit.Report
	names := map[string]bool{}
	for _, s := range a.Screens {
		for _, n := range s.Screenshots {
			names[n] = true
		}
	}
	for _, f := range a.Findings {
		for _, n := range f.Screenshots {
			names[n] = true
		}
	}
	var problems []string
	for n := range names {
		info, err := os.Stat(filepath.Join(rep.Dir, orchestrator.AuditShotsDirName, filepath.Base(n)))
		switch {
		case err != nil:
			problems = append(problems, n+" is missing")
		case info.Size() == 0:
			problems = append(problems, n+" is empty")
		}
	}
	if len(names) == 0 {
		problems = append(problems, "the audit names no screenshot")
	}
	return joined(problems)
}

func joined(problems []string) error {
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	return errors.New(strings.Join(problems, "; "))
}
