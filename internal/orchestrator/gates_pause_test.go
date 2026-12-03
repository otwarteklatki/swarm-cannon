package orchestrator

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGatePoller_PausedSuppressesAutoMerge(t *testing.T) {
	t.Parallel()
	h := newAMHarness(t, nil)
	paused := true
	h.P.paused = func() bool { return paused }
	h.GH.set(amOwnedView(amHead))
	h.pending()

	_, err := h.P.Poll(context.Background())
	require.NoError(t, err)
	assert.Empty(t, h.GH.Merges, "paused poller must not auto-merge")
	assert.Equal(t, 0, h.GH.nReads, "paused poller must not consult gh for auto-merge")

	// Unpausing lets the next poll merge normally.
	paused = false
	h.pending()
	_, err = h.P.Poll(context.Background())
	require.NoError(t, err)
	assert.Len(t, h.GH.Merges, 1)
}
