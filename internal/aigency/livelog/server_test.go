package livelog

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHandler_ReadOnlyHostGuardRedactionAndReload(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	hub, err := NewHub(dir, func() ServiceStatus {
		return ServiceStatus{Paused: false, ProductionChangesEnabled: false}
	})
	require.NoError(t, err)

	hub.AppendLine("ag-42", "f1", "engineer", "Running build with API_TOKEN=secretvalue987654")

	// Reloading a fresh Hub from disk recovers redacted history.
	hub2, err := NewHub(dir, nil)
	require.NoError(t, err)
	lines := hub2.Lines("ag-42")
	require.Len(t, lines, 1)
	assert.NotContains(t, lines[0].Text, "secretvalue987654")

	h, err := NewHandler(hub, "https://logs.example.org")
	require.NoError(t, err)

	// Allowed external tunnel Host succeeds.
	req := httptest.NewRequest(http.MethodGet, "/cards/ag-42", nil)
	req.Host = "logs.example.org"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "Card ag-42")
	assert.NotContains(t, rec.Body.String(), "secretvalue987654")
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))

	// Unlisted Host rejected with 403.
	evil := httptest.NewRequest(http.MethodGet, "/", nil)
	evil.Host = "attacker.example.net"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, evil)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// Mutation methods strictly rejected with 405.
	post := httptest.NewRequest(http.MethodPost, "/cards/ag-42", nil)
	post.Host = "127.0.0.1:8787"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, post)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)

	// Path traversal rejected with 404.
	trav := httptest.NewRequest(http.MethodGet, "/cards/..%2Fetc%2Fpasswd", nil)
	trav.Host = "127.0.0.1:8787"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, trav)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestHandler_SSEStream(t *testing.T) {
	t.Parallel()
	hub, err := NewHub("", nil)
	require.NoError(t, err)
	h, err := NewHandler(hub, "")
	require.NoError(t, err)

	srv := httptest.NewServer(h)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/cards/ag-99/stream", nil)
	require.NoError(t, err)

	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))

	go func() {
		time.Sleep(50 * time.Millisecond)
		hub.AppendLine("ag-99", "f1", "watcher", "Checking baseline OK")
	}()

	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "data: ") {
			assert.Contains(t, line, "Checking baseline OK")
			return
		}
	}
	t.Fatal("did not receive SSE data event")
}
