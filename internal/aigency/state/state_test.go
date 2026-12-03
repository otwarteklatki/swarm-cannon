package state

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateTransition(t *testing.T) {
	t.Parallel()
	require.NoError(t, ValidateTransition(StatusOpen, StatusInProgress))
	require.NoError(t, ValidateTransition(StatusApproved, StatusPrepared))
	require.NoError(t, ValidateTransition(StatusDelivering, StatusApplying))
	require.NoError(t, ValidateTransition(StatusApplying, StatusWatching))
	require.NoError(t, ValidateTransition(StatusWatching, StatusClosed))
	require.NoError(t, ValidateTransition(StatusWatching, StatusNeedsHuman))
	require.NoError(t, ValidateTransition(StatusNeedsHuman, StatusClosed))
	require.NoError(t, ValidateTransition(StatusNeedsHuman, StatusOpen))

	err := ValidateTransition(StatusClosed, StatusInProgress)
	require.ErrorIs(t, err, ErrInvalidTransition)
	err = ValidateTransition(StatusOpen, StatusWatching)
	require.ErrorIs(t, err, ErrInvalidTransition)
}

func TestCustomStatusesAndSeverity(t *testing.T) {
	t.Parallel()
	cs := CustomStatuses()
	names := make([]string, len(cs))
	for i, s := range cs {
		names[i] = s.Name
	}
	assert.Contains(t, names, StatusApplying)
	assert.Contains(t, names, StatusWatching)
	assert.Contains(t, names, StatusPrepared)
	assert.Contains(t, names, StatusInReview)

	assert.True(t, IsHighOrCritical(SeverityCritical))
	assert.True(t, IsHighOrCritical(SeverityHigh))
	assert.False(t, IsHighOrCritical(SeverityMedium))
}

func TestStore_PauseResumePersistence(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, err := OpenStore(dir)
	require.NoError(t, err)
	assert.False(t, st.Paused())

	t0 := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	require.NoError(t, st.Pause(t0, "operator-1", "maintenance"))
	require.NoError(t, st.SetControlTaskID("cu-ctrl-1"))
	require.NoError(t, st.RecordDailyWalk("site-demo", "2026-12-03"))

	// Reopen from disk to prove durability across restarts.
	reopened, err := OpenStore(dir)
	require.NoError(t, err)
	assert.True(t, reopened.Paused())
	snap := reopened.Snapshot()
	assert.Equal(t, "cu-ctrl-1", snap.ControlTaskID)
	assert.Equal(t, "2026-12-03", snap.LastDailyWalk["site-demo"])

	pausedFor, err := reopened.Resume(t0.Add(45 * time.Minute))
	require.NoError(t, err)
	assert.Equal(t, 45*time.Minute, pausedFor)
	assert.False(t, reopened.Paused())
}
