package gitx

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"slop-cannon/internal/proc"
)

func TestOwnedByRun_CustomLabelAndIgnoreRunStarted(t *testing.T) {
	t.Parallel()
	pr := amOwnedPR()
	pr.Labels = []string{"aigency"}
	pr.CreatedAt = dpStarted.Add(-24 * time.Hour)

	o := amOwner()
	o.Label = "aigency"
	o.IgnoreRunStarted = true

	ok, why := OwnedByRun(pr, o)
	assert.True(t, ok, why)

	o.IgnoreRunStarted = false
	ok, why = OwnedByRun(pr, o)
	assert.False(t, ok)
	assert.Contains(t, why, "before this run started")
}

func TestCheckSummary_GreenAllowEmpty(t *testing.T) {
	t.Parallel()
	empty := CheckSummary{Total: 0}
	assert.False(t, empty.Green())
	assert.True(t, empty.GreenAllowEmpty())

	withMissing := CheckSummary{Total: 0, Missing: []string{"ci"}}
	assert.False(t, withMissing.GreenAllowEmpty())
}

func TestParsePRView_MergeMetadata(t *testing.T) {
	t.Parallel()
	raw := `{"number":7,"state":"MERGED","isDraft":false,"headRefName":"sc/ag-1","headRefOid":"abc","baseRefName":"main","mergeable":"UNKNOWN","mergeStateStatus":"UNKNOWN","mergeCommit":{"oid":"deadbeef"},"mergedAt":"2026-12-03T12:00:00Z","labels":[],"body":"","createdAt":"2026-12-03T10:00:00Z","author":{"login":"bot"},"statusCheckRollup":[]}`
	v, err := ParsePRView([]byte(raw))
	require.NoError(t, err)
	assert.Equal(t, "MERGED", v.State)
	assert.Equal(t, "deadbeef", v.MergeCommit)
	assert.Equal(t, time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC), v.MergedAt)
}

func TestGH_CreatePRDraftAndClosePR(t *testing.T) {
	t.Parallel()
	var seen [][]string
	g := &GH{
		repo: &Repo{Root: "/tmp"},
		exec: func(_ context.Context, spec proc.Spec) (proc.Result, error) {
			seen = append(seen, append([]string(nil), spec.Args...))
			if strings.Contains(strings.Join(spec.Args, " "), "pr create") {
				return proc.Result{Stdout: "https://github.com/example/repo/pull/42\n"}, nil
			}
			return proc.Result{}, nil
		},
	}

	pr, warn, err := g.CreatePR(context.Background(), PRSpec{
		Head: "aigency/ag-1", Base: "main", Title: "Fix", Draft: true,
	})
	require.NoError(t, err)
	assert.Empty(t, warn)
	assert.Equal(t, 42, pr.Number)
	require.Len(t, seen, 1)
	assert.Contains(t, seen[0], "--draft")

	require.NoError(t, g.ClosePR(context.Background(), 42, "Stopped by operator"))
	require.Len(t, seen, 2)
	assert.Equal(t, []string{"pr", "close", "42", "--comment", "Stopped by operator"}, seen[1])

	require.Error(t, g.ClosePR(context.Background(), 0, ""))
}
