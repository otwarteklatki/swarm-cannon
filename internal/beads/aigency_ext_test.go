package beads

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"slop-cannon/internal/domain"
	"slop-cannon/internal/proc"
)

func TestSpec_BeadsDir(t *testing.T) {
	t.Parallel()
	spec := Spec(CallOptions{Repo: "/repo", BeadsDir: "/central/.beads"}, "list", "--json")
	assert.Equal(t, "/central/.beads", spec.Env["BEADS_DIR"])

	plain := Spec(CallOptions{Repo: "/repo"}, "list", "--json")
	_, has := plain.Env["BEADS_DIR"]
	assert.False(t, has)
}

func TestPatch_TitleDescriptionExternalRef(t *testing.T) {
	t.Parallel()
	var gotArgs []string
	c := New("/repo", Options{BeadsDir: "/central/.beads"})
	c.exec = func(_ context.Context, spec proc.Spec) (proc.Result, error) {
		gotArgs = append([]string(nil), spec.Args...)
		assert.Equal(t, "/central/.beads", spec.Env["BEADS_DIR"])
		out, _ := json.Marshal([]Issue{{ID: "ag-1", Title: "Updated", Status: "open"}})
		return proc.Result{Stdout: string(out)}, nil
	}
	title := "Updated"
	desc := "Body text"
	ext := "clickup:abc"
	p := Patch{Title: &title, Description: &desc, ExternalRef: &ext}
	assert.False(t, p.IsEmpty())

	is, err := c.Update(context.Background(), "ag-1", p)
	require.NoError(t, err)
	assert.Equal(t, "Updated", is.Title)
	assert.Contains(t, gotArgs, "--title")
	assert.Contains(t, gotArgs, "--description")
	assert.Contains(t, gotArgs, "--external-ref")
}

func TestEnsureCustomStatusesAndSetAnyStatus(t *testing.T) {
	t.Parallel()
	var calls [][]string
	c := New("/repo", Options{})
	c.exec = func(_ context.Context, spec proc.Spec) (proc.Result, error) {
		calls = append(calls, append([]string(nil), spec.Args...))
		joined := strings.Join(spec.Args, " ")
		switch {
		case strings.Contains(joined, "config get"):
			return proc.Result{Stdout: `{"key":"status.custom","value":"in_review:wip"}`}, nil
		case strings.Contains(joined, "config set"):
			return proc.Result{Stdout: `{}`}, nil
		case strings.Contains(joined, "statuses"):
			return proc.Result{Stdout: `{"built_in_statuses":[{"name":"open","category":"active"}],"custom_statuses":[{"name":"in_review","category":"wip"},{"name":"applying","category":"wip"},{"name":"watching","category":"wip"},{"name":"prepared","category":"frozen"}]}`}, nil
		case strings.Contains(joined, "update"):
			return proc.Result{Stdout: `[{"id":"ag-1","title":"x","status":"watching"}]`}, nil
		default:
			return proc.Result{Stdout: `{}`}, nil
		}
	}

	extra := []CustomStatus{
		{Name: "applying", Category: domain.CategoryWIP},
		{Name: "watching", Category: domain.CategoryWIP},
		{Name: "prepared", Category: domain.CategoryFrozen},
	}
	res, err := c.EnsureCustomStatuses(context.Background(), extra)
	require.NoError(t, err)
	assert.Len(t, res.Added, 3)
	assert.Contains(t, res.Value, "applying:wip")
	assert.Contains(t, res.Value, "watching:wip")
	assert.Contains(t, res.Value, "prepared:frozen")

	is, err := c.SetAnyStatus(context.Background(), "ag-1", "watching")
	require.NoError(t, err)
	assert.Equal(t, "watching", is.Status)

	_, err = c.SetAnyStatus(context.Background(), "ag-1", "closed")
	require.ErrorIs(t, err, ErrInvalid)
	_, err = c.SetAnyStatus(context.Background(), "ag-1", "")
	require.ErrorIs(t, err, ErrInvalid)
}

func TestShimScriptWithBeadsDir(t *testing.T) {
	t.Parallel()
	s := ShimScriptWithBeadsDir("/usr/bin/bd", "/var/lib/aigency/systems/.beads")
	assert.Contains(t, s, "export BEADS_DIR='/var/lib/aigency/systems/.beads'\n")
	assert.Contains(t, s, "exec '/usr/bin/bd' --readonly \"$@\"\n")

	plain := ShimScript("/usr/bin/bd")
	assert.NotContains(t, plain, "export BEADS_DIR=")
}

func TestIssueChanged_DetectsMetadataLabelsTitleComments(t *testing.T) {
	t.Parallel()
	base := Issue{
		ID:          "ag-1",
		Title:       "t",
		Description: "d",
		ExternalRef: "cu-1",
		Status:      "open",
		Labels:      []string{"a"},
		Metadata:    Metadata{"k": "v1"},
	}
	assert.False(t, issueChanged(base, base))

	m := base
	m.Metadata = Metadata{"k": "v2"}
	assert.True(t, issueChanged(base, m))

	l := base
	l.Labels = []string{"a", "b"}
	assert.True(t, issueChanged(base, l))

	ti := base
	ti.Title = "t2"
	assert.True(t, issueChanged(base, ti))

	cm := base
	cm.Comments = []Comment{{ID: "c1", Text: "hi"}}
	assert.True(t, issueChanged(base, cm))
}
