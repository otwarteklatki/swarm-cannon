package watcher

import (
	"context"
	"fmt"
	"strings"
	"time"

	"slop-cannon/internal/aigency/collectors"
	acfg "slop-cannon/internal/aigency/config"
	"slop-cannon/internal/aigency/state"
	"slop-cannon/internal/beads"
	"slop-cannon/internal/domain"
)

// Tracker is the narrow slice of *beads.Client needed to apply Watcher reports.
type Tracker interface {
	Create(ctx context.Context, in beads.BeadInput) (beads.Issue, error)
	Update(ctx context.Context, id domain.BeadID, p beads.Patch) (beads.Issue, error)
	SetAnyStatus(ctx context.Context, id domain.BeadID, status string) (beads.Issue, error)
	Close(ctx context.Context, id domain.BeadID, reason string) (beads.Issue, error)
	Comment(ctx context.Context, id domain.BeadID, body string) (beads.Comment, error)
}

var _ Tracker = (*beads.Client)(nil)

// NoiseLogger records routine security noise without creating a card (Q28).
type NoiseLogger func(systemID string, f Finding)

// ApplyOutcome summarizes every state change made while applying a Watcher report.
type ApplyOutcome struct {
	Created         []domain.BeadID
	Updated         []domain.BeadID
	ClosedWatches   []domain.BeadID
	EscalatedToUser []domain.BeadID
	Regressions     []domain.BeadID
	NoiseLogged     int
	DeclinedHumans  []HumanTaskDecision
	AcceptedHumans  []domain.BeadID
}

// ApplyReport applies a validated Watcher Report against the central beads
// tracker while enforcing:
//   - Go-side fingerprint deduplication across open beads
//   - Routine security noise logged without creating cards
//   - ADR 0006 Watch completion guardrails (couldnt_check configured signals,
//     unresolved regression follow-ups, and High/Critical human-closure rule)
func ApplyReport(
	ctx context.Context,
	tracker Tracker,
	sys *acfg.SystemConfig,
	rep *Report,
	bundle collectors.Bundle,
	existing []beads.Issue,
	now time.Time,
	logNoise NoiseLogger,
) (ApplyOutcome, error) {
	var out ApplyOutcome
	byFP := make(map[string]beads.Issue)
	byID := make(map[domain.BeadID]beads.Issue)
	openRegressionsByParent := make(map[domain.BeadID][]domain.BeadID)

	for _, is := range existing {
		byID[is.ID] = is
		if is.Status == state.StatusClosed {
			continue
		}
		if fp, ok := is.Metadata.String(state.MetaFingerprint); ok && fp != "" {
			byFP[fp] = is
		}
		if parent, ok := is.Metadata.String(state.MetaWatchParent); ok && parent != "" {
			openRegressionsByParent[domain.BeadID(parent)] = append(openRegressionsByParent[domain.BeadID(parent)], is.ID)
		}
	}

	couldntCheck := bundle.CouldntCheckSources()

	for _, f := range rep.Findings {
		if f.System == "" {
			f.System = sys.ID
		}
		switch f.Action {
		case ActionLogNoise:
			out.NoiseLogged++
			if logNoise != nil {
				logNoise(sys.ID, f)
			}
		case ActionDeclineFeature:
			// Recorded via summary/human task handler; no maintenance bead created.
		case ActionUpdate:
			targetID := domain.BeadID(strings.TrimSpace(f.ExistingBeadID))
			if targetID == "" && f.Fingerprint != "" {
				if match, ok := byFP[f.Fingerprint]; ok {
					targetID = match.ID
				}
			}
			if targetID == "" {
				continue
			}
			body := fmt.Sprintf("Watcher scan update (%s):\n\n%s", now.UTC().Format(time.RFC3339), FormatCardDescription(f, couldntCheck))
			if _, err := tracker.Comment(ctx, targetID, body); err != nil {
				return out, err
			}
			out.Updated = append(out.Updated, targetID)
		case ActionCreate:
			// Enforce fingerprint deduplication even if the model chose "create".
			if match, ok := byFP[f.Fingerprint]; ok {
				body := fmt.Sprintf("Watcher scan update (deduplicated `%s`, %s):\n\n%s",
					f.Fingerprint, now.UTC().Format(time.RFC3339), FormatCardDescription(f, couldntCheck))
				if _, err := tracker.Comment(ctx, match.ID, body); err != nil {
					return out, err
				}
				out.Updated = append(out.Updated, match.ID)
				continue
			}
			created, err := createBeadFromFinding(ctx, tracker, sys, f, couldntCheck)
			if err != nil {
				return out, err
			}
			byFP[f.Fingerprint] = created
			byID[created.ID] = created
			out.Created = append(out.Created, created.ID)
		}
	}

	for _, h := range rep.HumanTaskDecisions {
		if !h.Accepted {
			out.DeclinedHumans = append(out.DeclinedHumans, h)
			continue
		}
		workKind := h.WorkKind
		if workKind == "" {
			workKind = defaultWorkKind(sys.Kind)
		}
		prio := domain.Priority(h.Priority)
		if !prio.Valid() {
			prio = domain.PriorityDefault
		}
		meta := map[string]any{
			state.MetaSystem:    sys.ID,
			state.MetaWorkKind:  workKind,
			state.MetaClickUpID: h.ClickUpID,
			state.MetaSource:    "human",
			state.MetaSeverity:  normalizeSeverity(h.Severity),
			state.MetaAutonomy:  string(sys.Autonomy),
		}
		if h.TargetRepo != "" {
			meta[state.MetaRepo] = h.TargetRepo
		}
		created, err := tracker.Create(ctx, beads.BeadInput{
			Title:       h.Title,
			Type:        domain.BeadTypeTask,
			Priority:    prio,
			Description: h.Description,
			Acceptance:  h.Acceptance,
			ExternalRef: "clickup:" + h.ClickUpID,
			Labels:      []string{"system:" + sys.ID, "source:human"},
			Metadata:    meta,
		})
		if err != nil {
			return out, err
		}
		out.AcceptedHumans = append(out.AcceptedHumans, created.ID)
	}

	for _, wv := range rep.WatchVerdicts {
		bid := domain.BeadID(wv.BeadID)
		watched, ok := byID[bid]
		if !ok || watched.Status != state.StatusWatching {
			continue
		}
		switch wv.Outcome {
		case WatchStillWatching:
			continue
		case WatchRegression:
			fp := fmt.Sprintf("watch-regression:%s:%s", bid, slugKey(wv.RegressionTitle))
			if match, dup := byFP[fp]; dup {
				if _, err := tracker.Comment(ctx, match.ID, "Watcher confirmed ongoing regression: "+wv.RegressionDetails); err != nil {
					return out, err
				}
				continue
			}
			reg, err := tracker.Create(ctx, beads.BeadInput{
				Title:       wv.RegressionTitle,
				Type:        domain.BeadTypeBug,
				Priority:    domain.PriorityHighest,
				Description: fmt.Sprintf("Regression detected during 24-hour Watch of `%s`.\n\n## Details\n\n%s\n\n## Watch evaluation\n\n%s\n", bid, wv.RegressionDetails, wv.Reason),
				Acceptance:  "Investigate the regression relative to the pre-change baseline and either fix forward or undo the change cleanly, then pass review and a fresh 24-hour Watch.",
				Labels:      []string{"system:" + sys.ID, "source:watch-regression"},
				Metadata: map[string]any{
					state.MetaSystem:      sys.ID,
					state.MetaWorkKind:    defaultWorkKind(sys.Kind),
					state.MetaSource:      "watch-regression",
					state.MetaSeverity:    state.SeverityHigh,
					state.MetaAutonomy:    string(sys.Autonomy),
					state.MetaFingerprint: fp,
					state.MetaWatchParent: string(bid),
					state.MetaRepo:        wv.RegressionRepo,
				},
			})
			if err != nil {
				return out, err
			}
			byFP[fp] = reg
			openRegressionsByParent[bid] = append(openRegressionsByParent[bid], reg.ID)
			out.Regressions = append(out.Regressions, reg.ID)
			if _, err := tracker.Comment(ctx, bid, fmt.Sprintf("24-hour Watch detected a regression and opened follow-up card `%s`: %s", reg.ID, wv.RegressionTitle)); err != nil {
				return out, err
			}
		case WatchNeedsPerson:
			if err := escalateWatch(ctx, tracker, bid, wv.Reason, append(couldntCheck, wv.MissingSignals...)); err != nil {
				return out, err
			}
			out.EscalatedToUser = append(out.EscalatedToUser, bid)
		case WatchHealthyDone:
			// Verify watch window actually elapsed.
			if rawUntil, has := watched.Metadata.String(state.MetaWatchUntil); has && rawUntil != "" {
				if until, err := time.Parse(time.RFC3339, rawUntil); err == nil && now.Before(until) {
					continue
				}
			}
			// Guardrail 1 (ADR 0006): never close as Done if any configured signal could not be checked.
			missing := append(append([]string(nil), couldntCheck...), wv.MissingSignals...)
			if len(missing) > 0 {
				if err := escalateWatch(ctx, tracker, bid, "24-hour Watch ended with unchecked configured signals (couldn't check is never counted as clean)", missing); err != nil {
					return out, err
				}
				out.EscalatedToUser = append(out.EscalatedToUser, bid)
				continue
			}
			// Guardrail 2 (ADR 0006): never close as Done while a regression follow-up card is still open.
			if regs := openRegressionsByParent[bid]; len(regs) > 0 {
				if err := escalateWatch(ctx, tracker, bid, fmt.Sprintf("24-hour Watch ended with unresolved follow-up regression card(s): %v", regs), nil); err != nil {
					return out, err
				}
				out.EscalatedToUser = append(out.EscalatedToUser, bid)
				continue
			}
			// Guardrail 3 (ADR 0003 / Q28): High/Critical cards must be closed by an allowlisted human.
			sev, _ := watched.Metadata.String(state.MetaSeverity)
			if state.IsHighOrCritical(sev) {
				airtableURL, _ := watched.Metadata.String(state.MetaAirtableURL)
				msg := fmt.Sprintf("24-hour Watch completed cleanly for **%s** finding. Moving to `Needs a person` so an allowlisted operator can verify and move to `Done`.", sev)
				if airtableURL != "" {
					msg += "\n\nSecurity register record (close there too): " + airtableURL
				}
				if wv.Reason != "" {
					msg += "\n\nWatch summary: " + wv.Reason
				}
				if _, err := tracker.Comment(ctx, bid, msg); err != nil {
					return out, err
				}
				if _, err := tracker.SetAnyStatus(ctx, bid, state.StatusNeedsHuman); err != nil {
					return out, err
				}
				out.EscalatedToUser = append(out.EscalatedToUser, bid)
				continue
			}
			// Standard card: clean 24h watch -> Done (closed).
			note := "24-hour Watch completed cleanly."
			if wv.Reason != "" {
				note += " " + wv.Reason
			}
			if notConf := bundle.NotConfiguredSources(); len(notConf) > 0 {
				note += fmt.Sprintf(" Not checked (not configured): %s.", strings.Join(notConf, ", "))
			}
			if _, err := tracker.Comment(ctx, bid, note); err != nil {
				return out, err
			}
			if _, err := tracker.Close(ctx, bid, note); err != nil {
				return out, err
			}
			out.ClosedWatches = append(out.ClosedWatches, bid)
		}
	}

	return out, nil
}

func escalateWatch(ctx context.Context, tracker Tracker, bid domain.BeadID, reason string, missing []string) error {
	var b strings.Builder
	b.WriteString("24-hour Watch requires human review: " + reason)
	if len(missing) > 0 {
		b.WriteString("\n\nUnchecked signals (`couldnt_check`): " + strings.Join(missing, ", "))
	}
	if _, err := tracker.Comment(ctx, bid, b.String()); err != nil {
		return err
	}
	_, err := tracker.SetAnyStatus(ctx, bid, state.StatusNeedsHuman)
	return err
}

func createBeadFromFinding(ctx context.Context, tracker Tracker, sys *acfg.SystemConfig, f Finding, couldntCheck []string) (beads.Issue, error) {
	workKind := f.WorkKind
	if workKind == "" {
		workKind = defaultWorkKind(sys.Kind)
	}
	prio := domain.Priority(f.Priority)
	if !prio.Valid() {
		prio = severityToPriority(f.Severity)
	}
	bType := domain.BeadTypeTask
	if f.Source == "sentry" || f.Source == "cloud-log" || f.Source == "site-walk" || f.Source == "watch-regression" {
		bType = domain.BeadTypeBug
	}
	meta := map[string]any{
		state.MetaSystem:      sys.ID,
		state.MetaWorkKind:    workKind,
		state.MetaFingerprint: f.Fingerprint,
		state.MetaSource:      f.Source,
		state.MetaSeverity:    normalizeSeverity(f.Severity),
		state.MetaAutonomy:    string(sys.Autonomy),
	}
	if f.TargetRepo != "" {
		meta[state.MetaRepo] = f.TargetRepo
	} else if sys.Kind == acfg.KindSite && len(sys.Repos) > 0 {
		meta[state.MetaRepo] = sys.Repos[0].Repo
	}
	if f.AirtableID != "" {
		meta[state.MetaAirtableID] = f.AirtableID
	}
	if f.AirtableURL != "" {
		meta[state.MetaAirtableURL] = f.AirtableURL
	}
	return tracker.Create(ctx, beads.BeadInput{
		Title:       f.Title,
		Type:        bType,
		Priority:    prio,
		Description: FormatCardDescription(f, couldntCheck),
		Acceptance:  f.Acceptance,
		Labels:      []string{"system:" + sys.ID, "source:" + f.Source, "severity:" + strings.ToLower(normalizeSeverity(f.Severity))},
		Metadata:    meta,
	})
}

func defaultWorkKind(kind acfg.SystemKind) string {
	if kind == acfg.KindSite {
		return "code"
	}
	return "server"
}

func severityToPriority(sev string) domain.Priority {
	switch normalizeSeverity(sev) {
	case state.SeverityCritical:
		return domain.PriorityHighest
	case state.SeverityHigh:
		return domain.Priority(1)
	case state.SeverityMedium:
		return domain.PriorityDefault
	case state.SeverityLow:
		return domain.Priority(3)
	default:
		return domain.PriorityLowest
	}
}

func slugKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else if b.Len() > 0 {
			b.WriteByte('-')
		}
		if b.Len() >= 32 {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}
