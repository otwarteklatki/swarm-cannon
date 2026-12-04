package collectors

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	acfg "slop-cannon/internal/aigency/config"
)

// AirtableIncident is one matched High/Critical incident from the security register.
type AirtableIncident struct {
	RecordID    string `json:"record_id"`
	IncidentID  string `json:"incident_id,omitempty"`
	Title       string `json:"title,omitempty"`
	RiskLevel   string `json:"risk_level,omitempty"`
	Status      string `json:"status,omitempty"`
	Verdict     string `json:"verdict,omitempty"`
	SourceType  string `json:"source_type,omitempty"`
	Date        string `json:"date,omitempty"`
	Description string `json:"description,omitempty"`
	RecordURL   string `json:"record_url"`
}

type airtableResponse struct {
	Records []struct {
		ID     string         `json:"id"`
		Fields map[string]any `json:"fields"`
	} `json:"records"`
	Offset string `json:"offset"`
}

// collectAirtable paginates the full Incidents table without a UI view filter,
// matches Risk Level case-insensitively ("High"/"HIGH"/"Critical"), and matches
// system match_terms across Assets, Affected Assets, System, Title, Description,
// and Source Type (because upstream sync omits structured assets).
func (c *Collector) collectAirtable(ctx context.Context, cfg acfg.AirtableCfg, sys *acfg.SystemConfig) Reading {
	now := c.now()
	if strings.TrimSpace(cfg.BaseID) == "" || strings.TrimSpace(cfg.IncidentsTable) == "" {
		return notConfigured("airtable", sys.ID, now, "airtable base_id or incidents_table not configured")
	}
	tok := strings.TrimSpace(c.env(cfg.TokenEnv))
	if tok == "" {
		return couldntCheck("airtable", cfg.BaseID, now, fmt.Errorf("missing env %s", cfg.TokenEnv))
	}

	baseURL := strings.TrimRight(c.AirtableBaseURL, "/")
	if baseURL == "" {
		baseURL = "https://api.airtable.com/v0"
	}

	var matched []AirtableIncident
	totalScanned := 0
	offset := ""
	for page := 0; page < 50; page++ {
		q := url.Values{}
		q.Set("pageSize", "100")
		if offset != "" {
			q.Set("offset", offset)
		}
		endpoint := fmt.Sprintf("%s/%s/%s?%s", baseURL, url.PathEscape(cfg.BaseID), url.PathEscape(cfg.IncidentsTable), q.Encode())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return couldntCheck("airtable", cfg.BaseID, now, err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)

		resp, err := c.httpClient().Do(req)
		if err != nil {
			return couldntCheck("airtable", cfg.BaseID, now, err)
		}
		var pageData airtableResponse
		decErr := json.NewDecoder(resp.Body).Decode(&pageData)
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return couldntCheck("airtable", cfg.BaseID, now, formatHTTPError("airtable", resp.StatusCode))
		}
		if decErr != nil {
			return couldntCheck("airtable", cfg.BaseID, now, decErr)
		}

		for _, rec := range pageData.Records {
			totalScanned++
			risk := fieldString(rec.Fields, "Risk Level")
			if !isHighOrCriticalRisk(risk) {
				continue
			}
			status := fieldString(rec.Fields, "Status")
			if isClosedAirtableStatus(status) {
				continue
			}
			if !matchesSystemFields(rec.Fields, sys.MatchTerms) {
				continue
			}
			matched = append(matched, AirtableIncident{
				RecordID:    rec.ID,
				IncidentID:  fieldString(rec.Fields, "Incident ID"),
				Title:       redactString(fieldString(rec.Fields, "Incident Title")),
				RiskLevel:   risk,
				Status:      status,
				Verdict:     fieldString(rec.Fields, "Verdict"),
				SourceType:  fieldString(rec.Fields, "Source Type"),
				Date:        fieldString(rec.Fields, "Date"),
				Description: redactString(truncate(fieldString(rec.Fields, "Incident Description"), 1000)),
				RecordURL:   fmt.Sprintf("https://airtable.com/%s/%s/%s", cfg.BaseID, url.PathEscape(cfg.IncidentsTable), rec.ID),
			})
		}
		if pageData.Offset == "" {
			break
		}
		offset = pageData.Offset
	}

	return Reading{
		Source:      "airtable",
		Target:      cfg.BaseID + "/" + cfg.IncidentsTable,
		Status:      StatusOK,
		CollectedAt: now,
		Payload: map[string]any{
			"total_scanned": totalScanned,
			"matched":       matched,
		},
	}
}

func isHighOrCriticalRisk(risk string) bool {
	switch strings.ToLower(strings.TrimSpace(risk)) {
	case "high", "critical":
		return true
	default:
		return false
	}
}

func isClosedAirtableStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "closed", "resolved", "done", "archived", "false positive":
		return true
	default:
		return false
	}
}

func matchesSystemFields(fields map[string]any, terms []string) bool {
	haystack := strings.ToLower(strings.Join([]string{
		fieldString(fields, "Assets"),
		fieldString(fields, "Affected Assets"),
		fieldString(fields, "System"),
		fieldString(fields, "Incident Title"),
		fieldString(fields, "Incident Description"),
		fieldString(fields, "Source Type"),
		fieldString(fields, "Analysis"),
	}, "\n"))
	for _, t := range terms {
		t = strings.ToLower(strings.TrimSpace(t))
		if t != "" && strings.Contains(haystack, t) {
			return true
		}
	}
	return false
}

func fieldString(fields map[string]any, key string) string {
	v, ok := fields[key]
	if !ok || v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case []any:
		parts := make([]string, 0, len(x))
		for _, item := range x {
			parts = append(parts, fmt.Sprint(item))
		}
		return strings.Join(parts, ", ")
	default:
		return fmt.Sprint(x)
	}
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
