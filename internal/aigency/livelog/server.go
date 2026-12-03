// Package livelog serves AIgency's read-only, secret-redacted live agent log
// HTTP + SSE page bound to loopback (127.0.0.1:8787) behind Cloudflare Tunnel
// and Cloudflare Access (ADR 0007). It has zero mutation endpoints.
package livelog

import (
	"bufio"
	"encoding/json"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"slop-cannon/internal/agents"
	"slop-cannon/internal/dash"
)

const defaultRingLimit = 2000

var safeBeadIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// Line is one timestamped, secret-redacted agent log entry.
type Line struct {
	At       time.Time `json:"at"`
	BeadID   string    `json:"bead_id"`
	FiringID string    `json:"firing_id,omitempty"`
	Role     string    `json:"role,omitempty"`
	Text     string    `json:"text"`
}

// CardSummary summarizes the live log state of one card for the overview page.
type CardSummary struct {
	BeadID    string    `json:"bead_id"`
	LastRole  string    `json:"last_role,omitempty"`
	Lines     int       `json:"lines"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ServiceStatus is optional daemon status shown on the read-only overview header.
type ServiceStatus struct {
	Paused                   bool `json:"paused"`
	ProductionChangesEnabled bool `json:"production_changes_enabled"`
}

// Hub stores redacted per-card live log lines in memory + JSONL files on disk
// and fans out live lines to SSE subscribers. Safe for concurrent use.
type Hub struct {
	dir       string
	ringLimit int
	statusFn  func() ServiceStatus

	mu    sync.RWMutex
	cards map[string][]Line
	subs  map[string]map[chan Line]struct{}
}

// NewHub initializes a Hub persisting redacted JSONL logs under dir (or
// memory-only when dir is empty).
func NewHub(dir string, statusFn func() ServiceStatus) (*Hub, error) {
	if dir != "" {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, fmt.Errorf("livelog: creating %s: %w", dir, err)
		}
	}
	h := &Hub{
		dir:       dir,
		ringLimit: defaultRingLimit,
		statusFn:  statusFn,
		cards:     map[string][]Line{},
		subs:      map[string]map[chan Line]struct{}{},
	}
	if dir != "" {
		_ = h.loadExisting()
	}
	return h, nil
}

func (h *Hub) loadExisting() error {
	entries, err := os.ReadDir(h.dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		beadID := strings.TrimSuffix(e.Name(), ".jsonl")
		if !safeBeadIDRe.MatchString(beadID) {
			continue
		}
		f, err := os.Open(filepath.Join(h.dir, e.Name()))
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		var lines []Line
		for sc.Scan() {
			var ln Line
			if json.Unmarshal(sc.Bytes(), &ln) == nil {
				lines = append(lines, ln)
			}
		}
		_ = f.Close()
		if len(lines) > h.ringLimit {
			lines = lines[len(lines)-h.ringLimit:]
		}
		if len(lines) > 0 {
			h.cards[beadID] = lines
		}
	}
	return nil
}

// AppendLine implements workflow.LogSink: redacts secrets, appends to the ring
// buffer and optional JSONL file, and notifies active SSE subscribers.
func (h *Hub) AppendLine(beadID, firingID, role, text string) {
	if !safeBeadIDRe.MatchString(beadID) {
		return
	}
	var sf *agents.SecretFilter
	ln := Line{
		At:       time.Now().UTC(),
		BeadID:   beadID,
		FiringID: firingID,
		Role:     role,
		Text:     sf.Text(text),
	}

	h.mu.Lock()
	buf := append(h.cards[beadID], ln)
	if len(buf) > h.ringLimit {
		buf = append([]Line(nil), buf[len(buf)-h.ringLimit:]...)
	}
	h.cards[beadID] = buf
	var watchers []chan Line
	for ch := range h.subs[beadID] {
		watchers = append(watchers, ch)
	}
	h.mu.Unlock()

	if h.dir != "" {
		if raw, err := json.Marshal(ln); err == nil {
			p := filepath.Join(h.dir, beadID+".jsonl")
			if f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640); err == nil {
				_, _ = f.Write(append(raw, '\n'))
				_ = f.Close()
			}
		}
	}

	for _, ch := range watchers {
		select {
		case ch <- ln:
		default:
		}
	}
}

// Lines returns a snapshot of redacted log lines for beadID.
func (h *Hub) Lines(beadID string) []Line {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return append([]Line(nil), h.cards[beadID]...)
}

// Summaries returns all cards ordered by most recently updated first.
func (h *Hub) Summaries() []CardSummary {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]CardSummary, 0, len(h.cards))
	for id, lines := range h.cards {
		var last Line
		if len(lines) > 0 {
			last = lines[len(lines)-1]
		}
		out = append(out, CardSummary{
			BeadID:    id,
			LastRole:  last.Role,
			Lines:     len(lines),
			UpdatedAt: last.At,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].BeadID < out[j].BeadID
	})
	return out
}

func (h *Hub) subscribe(beadID string) (chan Line, func()) {
	ch := make(chan Line, 64)
	h.mu.Lock()
	if h.subs[beadID] == nil {
		h.subs[beadID] = map[chan Line]struct{}{}
	}
	h.subs[beadID][ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs[beadID], ch)
		if len(h.subs[beadID]) == 0 {
			delete(h.subs, beadID)
		}
		h.mu.Unlock()
	}
}

var overviewTmpl = template.Must(template.New("overview").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>AIgency Live Logs</title>
<style>body{font-family:ui-monospace,SFMono-Regular,Menlo,monospace;margin:2rem;background:#0f172a;color:#e2e8f0}
a{color:#38bdf8}table{border-collapse:collapse;width:100%}th,td{text-align:left;padding:.5rem;border-bottom:1px solid #334155}
.badge{padding:.15rem .5rem;border-radius:4px;font-size:.85rem;background:#1e293b;margin-right:.5rem}</style></head>
<body><h1>AIgency Live Agent Logs (Read-Only)</h1>
<p><span class="badge">Service: {{if .Status.Paused}}PAUSED{{else}}RUNNING{{end}}</span>
<span class="badge">Production changes: {{if .Status.ProductionChangesEnabled}}ENABLED{{else}}DISABLED (pre-go-live){{end}}</span></p>
<table><thead><tr><th>Card</th><th>Last role</th><th>Lines</th><th>Updated (UTC)</th></tr></thead><tbody>
{{range .Cards}}<tr><td><a href="/cards/{{.BeadID}}">{{.BeadID}}</a></td><td>{{.LastRole}}</td><td>{{.Lines}}</td><td>{{.UpdatedAt.Format "2006-01-02 15:04:05"}}</td></tr>
{{else}}<tr><td colspan="4">No agent logs recorded yet.</td></tr>{{end}}
</tbody></table></body></html>`))

var cardTmpl = template.Must(template.New("card").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>AIgency Log: {{.BeadID}}</title>
<style>body{font-family:ui-monospace,SFMono-Regular,Menlo,monospace;margin:2rem;background:#0f172a;color:#e2e8f0}
a{color:#38bdf8}pre{background:#020617;padding:1rem;border-radius:6px;overflow-x:auto;white-space:pre-wrap;line-height:1.45}</style></head>
<body><p><a href="/">&larr; All cards</a></p><h1>Card {{.BeadID}} (Read-Only Live Log)</h1>
<pre id="log">{{range .Lines}}[{{.At.Format "15:04:05"}}] [{{.Role}}] {{.Text}}
{{end}}</pre>
<script>
const el = document.getElementById("log");
const es = new EventSource("/cards/{{.BeadID}}/stream");
es.onmessage = (e) => {
  try {
    const ln = JSON.parse(e.data);
    el.textContent += "[" + ln.at.slice(11,19) + "] [" + (ln.role||"agent") + "] " + ln.text + "\n";
  } catch (_) {}
};
</script></body></html>`))

// NewHandler constructs a read-only HTTP handler with strict Host validation
// (loopback plus any configured external baseURL host) and zero write routes.
func NewHandler(hub *Hub, baseURL string, extraAllowedHosts ...string) (http.Handler, error) {
	hosts := append([]string(nil), extraAllowedHosts...)
	if strings.TrimSpace(baseURL) != "" {
		if u, err := url.Parse(baseURL); err == nil && u.Hostname() != "" {
			hosts = append(hosts, u.Hostname())
		}
	}
	normHosts, err := dash.NormalizeAllowedHosts(hosts)
	if err != nil {
		return nil, err
	}
	allowed := map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true}
	for _, h := range normHosts {
		allowed[h] = true
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if !hostAllowed(r.Host, allowed) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		path := r.URL.Path
		switch {
		case path == "/" || path == "":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
			var st ServiceStatus
			if hub.statusFn != nil {
				st = hub.statusFn()
			}
			_ = overviewTmpl.Execute(w, struct {
				Status ServiceStatus
				Cards  []CardSummary
			}{Status: st, Cards: hub.Summaries()})
		case path == "/health":
			writeJSON(w, map[string]any{"ok": true})
		case path == "/api/cards":
			writeJSON(w, hub.Summaries())
		case strings.HasPrefix(path, "/api/cards/"):
			beadID := strings.TrimPrefix(path, "/api/cards/")
			if !safeBeadIDRe.MatchString(beadID) {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, hub.Lines(beadID))
		case strings.HasPrefix(path, "/cards/"):
			rest := strings.TrimPrefix(path, "/cards/")
			if strings.HasSuffix(rest, "/stream") {
				beadID := strings.TrimSuffix(rest, "/stream")
				if !safeBeadIDRe.MatchString(beadID) {
					http.NotFound(w, r)
					return
				}
				serveSSE(w, r, hub, beadID)
				return
			}
			if !safeBeadIDRe.MatchString(rest) {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
			_ = cardTmpl.Execute(w, struct {
				BeadID string
				Lines  []Line
			}{BeadID: rest, Lines: hub.Lines(rest)})
		default:
			http.NotFound(w, r)
		}
	}), nil
}

func serveSSE(w http.ResponseWriter, r *http.Request, hub *Hub, beadID string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Connection", "keep-alive")

	ch, unsub := hub.subscribe(beadID)
	defer unsub()

	flusher.Flush()
	for {
		select {
		case <-r.Context().Done():
			return
		case ln := <-ch:
			if raw, err := json.Marshal(ln); err == nil {
				_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
				flusher.Flush()
			}
		}
	}
}

func hostAllowed(header string, allowed map[string]bool) bool {
	host := strings.ToLower(strings.TrimSpace(header))
	if host == "" {
		return false
	}
	if strings.HasPrefix(host, "[") {
		end := strings.LastIndex(host, "]")
		if end < 0 {
			return false
		}
		ip := host[1:end]
		if net.ParseIP(ip) == nil {
			return false
		}
		rest := host[end+1:]
		if rest != "" {
			if !strings.HasPrefix(rest, ":") || !validPort(rest[1:]) {
				return false
			}
		}
		return allowed[ip]
	}
	if net.ParseIP(host) != nil {
		return allowed[host]
	}
	if strings.Contains(host, ":") {
		h, p, err := net.SplitHostPort(host)
		if err != nil || !validPort(p) {
			return false
		}
		host = h
	}
	host = strings.TrimSuffix(host, ".")
	return allowed[host]
}

func validPort(p string) bool {
	n, err := strconv.Atoi(p)
	return err == nil && n > 0 && n <= 65535
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}
