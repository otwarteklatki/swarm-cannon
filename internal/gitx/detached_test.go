package gitx

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/testutil"
)

// TestStewardDetachedWorktree covers the throwaway worktree an audit and
// `sc demo` serve the default branch from: which commit "the default
// branch" means with and without a remote, that the copy is on no branch,
// and that removing it leaves nothing behind.
func TestStewardDetachedWorktree(t *testing.T) {
	ctx := context.Background()

	t.Run("without a remote the local tip is the tip", func(t *testing.T) {
		r := testutil.NewFixtureRepo(t)
		repo := repoOpen(t, r)
		tip, err := repo.DefaultBranchTip(ctx, true)
		require.NoError(t, err)
		assert.Equal(t, DefaultTip{Branch: "main", Ref: "main", SHA: r.Head(t)}, tip)
	})

	t.Run("with a remote the remote's tip is the tip", func(t *testing.T) {
		r := testutil.NewFixtureRepo(t, testutil.WithBareRemote())
		repo := repoOpen(t, r)
		pushed := r.Head(t)
		// A local commit that was never pushed is not what was delivered.
		r.WriteFile(t, "local-only.txt", "not pushed\n")
		local := r.Commit(t, "a local commit")
		require.NotEqual(t, pushed, local)

		tip, err := repo.DefaultBranchTip(ctx, true)
		require.NoError(t, err)
		assert.Equal(t, DefaultTip{Branch: "main", Ref: "origin/main", SHA: pushed, Remote: true, Fetched: true}, tip)

		// Somebody else lands a commit on the remote: a fetch sees it, and
		// without one the last known tip is used.
		other := filepath.Join(t.TempDir(), "other")
		r.Git(t, "clone", "--quiet", r.RemoteDir, other)
		require.NoError(t, os.WriteFile(filepath.Join(other, "landed.txt"), []byte("landed\n"), 0o644))
		r.Git(t, "-C", other, "add", "landed.txt")
		r.Git(t, "-C", other, "commit", "--quiet", "-m", "landed elsewhere")
		r.Git(t, "-C", other, "push", "--quiet", "origin", "HEAD:main")
		landed := r.Git(t, "-C", other, "rev-parse", "HEAD")

		stale, err := repo.DefaultBranchTip(ctx, false)
		require.NoError(t, err)
		assert.Equal(t, pushed, stale.SHA)
		assert.False(t, stale.Fetched)
		fresh, err := repo.DefaultBranchTip(ctx, true)
		require.NoError(t, err)
		assert.Equal(t, landed, fresh.SHA)
		assert.True(t, fresh.Fetched)
		assert.Equal(t, local, r.Head(t), "resolving the tip moves nothing in the user's checkout")

		// A remote that cannot be reached does not fail the call: the tip
		// is the last one fetched, and the result says the fetch failed.
		r.Git(t, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone.git"))
		offline, err := repo.DefaultBranchTip(ctx, true)
		require.NoError(t, err)
		assert.Equal(t, landed, offline.SHA)
		assert.False(t, offline.Fetched)
		require.Error(t, offline.FetchErr)
	})

	t.Run("the copy is on no branch, and removing it leaves nothing", func(t *testing.T) {
		r := testutil.NewFixtureRepo(t)
		repo := repoOpen(t, r)
		head := r.Head(t)
		state := t.TempDir()
		path := filepath.Join(state, "ux", "audits", "1", "wt")

		require.NoError(t, repo.AddDetachedWorktree(ctx, path, "main"))
		wt, err := Open(ctx, path)
		require.NoError(t, err)
		sha, err := wt.HeadSHA(ctx)
		require.NoError(t, err)
		assert.Equal(t, head, sha)
		_, err = wt.Git(ctx, "symbolic-ref", "-q", "HEAD")
		require.Error(t, err, "the copy has a detached HEAD: it is on no branch")
		assert.FileExists(t, filepath.Join(path, "go.mod"))
		assert.Empty(t, r.Status(t), "the user's checkout is untouched")

		// A second one at the same path is refused; the first is intact.
		err = repo.AddDetachedWorktree(ctx, path, "main")
		require.ErrorIs(t, err, ErrPathOccupied)
		// Inside the repository, or relative: never.
		require.ErrorIs(t, repo.AddDetachedWorktree(ctx, filepath.Join(r.Dir, "wt"), "main"), ErrWorktreeInsideRepo)
		require.ErrorIs(t, repo.AddDetachedWorktree(ctx, "wt", "main"), ErrWorktreeInsideRepo)
		require.ErrorIs(t, repo.AddDetachedWorktree(ctx, filepath.Join(state, "other"), "no-such-rev"), ErrUnknownRevision)

		// What the served app wrote there goes with it.
		require.NoError(t, os.WriteFile(filepath.Join(path, "app.db"), []byte("data"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(path, "go.mod"), []byte("changed\n"), 0o644))
		require.NoError(t, repo.RemoveDetachedWorktree(ctx, path))
		assert.NoDirExists(t, path)
		assert.NotContains(t, r.Git(t, "worktree", "list", "--porcelain"), path)
		assert.Equal(t, head, r.Head(t))
		assert.Empty(t, r.Status(t))

		// Removing it again is not an error.
		require.NoError(t, repo.RemoveDetachedWorktree(ctx, path))

		// A worktree whose registration git lost is still removed: it
		// carries a linked worktree's .git file.
		lost := filepath.Join(state, "lost")
		require.NoError(t, repo.AddDetachedWorktree(ctx, lost, "main"))
		gitFile, err := os.ReadFile(filepath.Join(lost, ".git"))
		require.NoError(t, err)
		require.NoError(t, os.Rename(lost, lost+"-moved"))
		r.Git(t, "worktree", "prune")
		require.NoError(t, os.Rename(lost+"-moved", lost))
		require.NoError(t, os.WriteFile(filepath.Join(lost, ".git"), gitFile, 0o644))
		require.NoError(t, repo.RemoveDetachedWorktree(ctx, lost))
		assert.NoDirExists(t, lost)

		// A directory that is not a worktree at all is somebody's, and is
		// left alone; an empty one is removed.
		stray := filepath.Join(state, "stray")
		require.NoError(t, os.MkdirAll(filepath.Join(stray, "sub"), 0o755))
		require.ErrorIs(t, repo.RemoveDetachedWorktree(ctx, stray), ErrPathOccupied)
		assert.DirExists(t, filepath.Join(stray, "sub"))
		empty := filepath.Join(state, "empty")
		require.NoError(t, os.MkdirAll(empty, 0o755))
		require.NoError(t, repo.RemoveDetachedWorktree(ctx, empty))
		assert.NoDirExists(t, empty)
		// The repository itself is never a worktree to remove.
		require.ErrorIs(t, repo.RemoveDetachedWorktree(ctx, r.Dir), ErrWorktreeInsideRepo)
		require.ErrorIs(t, repo.RemoveDetachedWorktree(ctx, filepath.Join(r.Dir, "internal")), ErrWorktreeInsideRepo)
		assert.DirExists(t, filepath.Join(r.Dir, ".git"))
	})
}
