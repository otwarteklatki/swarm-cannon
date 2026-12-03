package slack

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNotifier_ThreeCasesAndSecretRedaction(t *testing.T) {
	t.Parallel()
	var posted []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer test-slack-tok", r.Header.Get("Authorization"))
		assert.Equal(t, "/chat.postMessage", r.URL.Path)
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		posted = append(posted, body)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	defer srv.Close()

	n := NewNotifier("test-slack-tok", "C01AIGENCY", srv.URL, srv.Client())
	require.NoError(t, n.NotifyNeedsPerson(context.Background(), "site-demo", "ag-1", "Check finding", "API_TOKEN=supersecret123456 failed", "https://logs.example.org/cards/ag-1"))
	require.NoError(t, n.NotifyProductionLive(context.Background(), "wp-demo", "ag-2", "Plugin update", "Applied cleanly", "https://github.com/example/repo/pull/5", "https://logs.example.org/cards/ag-2"))
	require.NoError(t, n.NotifyChangeUndone(context.Background(), "wp-demo", "ag-3", "Bad upgrade", "Restored snapshot", "https://logs.example.org/cards/ag-3"))

	require.Len(t, posted, 3)
	assert.Equal(t, "C01AIGENCY", posted[0]["channel"])
	assert.Contains(t, posted[0]["text"], "[Needs a person]")
	assert.NotContains(t, posted[0]["text"], "supersecret123456")
	assert.Contains(t, posted[1]["text"], "[Production live — 24h Watch started]")
	assert.Contains(t, posted[2]["text"], "[Change undone]")
}
