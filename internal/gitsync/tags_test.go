package gitsync

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPushSendsTagsOnBranch(t *testing.T) {
	ctx := context.Background()
	repo, guestPath := newSyncedRepo(t)

	// Tagged after the branch was pushed: the next push sends the tags alone.
	gitIn(t, repo.Dir, "tag", "v1.0.0")
	gitIn(t, repo.Dir, "tag", "-a", "-m", "release", "v1.0.1")
	// A tag on another branch stays on the host.
	gitIn(t, repo.Dir, "checkout", "-q", "-b", "other")
	gitIn(t, repo.Dir, "commit", "-q", "--allow-empty", "-m", "other")
	gitIn(t, repo.Dir, "tag", "other-tag")
	gitIn(t, repo.Dir, "checkout", "-q", "main")

	var output bytes.Buffer
	repo.Output = &output
	require.NoError(t, repo.Push(ctx, nil))
	assert.Contains(t, output.String(), "Pushed tag(s) v1.0.0, v1.0.1 to the VM.")

	hostTags, err := repo.TagsOn(ctx, "main")
	require.NoError(t, err)
	assert.Len(t, hostTags, 2)
	guestTags, err := Repo{Dir: guestPath}.TagsOn(ctx, "main")
	require.NoError(t, err)
	assert.Equal(t, hostTags, guestTags, "annotated tags keep their tag object")
	missing, differing := CompareTags(hostTags, guestTags)
	assert.Empty(t, missing)
	assert.Empty(t, differing)

	// Nothing new: no note.
	output.Reset()
	require.NoError(t, repo.Push(ctx, nil))
	assert.NotContains(t, output.String(), "Pushed tag")
}

func TestPushKeepsConflictingVMTag(t *testing.T) {
	ctx := context.Background()
	repo, guestPath := newSyncedRepo(t)

	// The VM has its own v1 on a commit the host does not have.
	require.NoError(t, os.WriteFile(filepath.Join(guestPath, "VM"), []byte("vm\n"), 0o644))
	gitIn(t, guestPath, "add", "VM")
	gitIn(t, guestPath, "commit", "-q", "-m", "vm")
	gitIn(t, guestPath, "tag", "v1")
	guestV1 := gitIn(t, guestPath, "rev-parse", "v1")
	gitIn(t, guestPath, "reset", "-q", "--hard", "HEAD~1")

	gitIn(t, repo.Dir, "tag", "v1")
	gitIn(t, repo.Dir, "tag", "v2")
	var output bytes.Buffer
	repo.Output = &output
	require.NoError(t, repo.Push(ctx, nil), "the branch is in the VM: a kept VM tag is only a warning")
	assert.Contains(t, output.String(), "Pushed tag(s) v2 to the VM.")
	assert.Contains(t, output.String(), "Warning: the VM has other tags named v1 and keeps them.")
	assert.Contains(t, output.String(), "'git tag -d v1' in 'kastl shell'")

	assert.Equal(t, guestV1, gitIn(t, guestPath, "rev-parse", "v1"), "a VM tag is never replaced")
	assert.Equal(t, gitIn(t, repo.Dir, "rev-parse", "v2"), gitIn(t, guestPath, "rev-parse", "v2"),
		"the other tags are pushed anyway")
}

func TestParseTagPush(t *testing.T) {
	out := "To /tmp/vm\n" +
		"*\trefs/tags/v1:refs/tags/v1\t[new tag]\n" +
		"=\trefs/tags/v0:refs/tags/v0\t[up to date]\n" +
		"!\trefs/tags/v2:refs/tags/v2\t[rejected] (already exists)\n" +
		"!\trefs/tags/v3:refs/tags/v3\t[remote rejected] (hook declined)\n" +
		"*\trefs/heads/x:refs/heads/x\t[new branch]\n" +
		"Done\n"
	pushed, rejected := parseTagPush(out)
	assert.Equal(t, []string{"v1"}, pushed)
	assert.Equal(t, []rejectedTag{
		{Name: "v2", Reason: "[rejected] (already exists)"},
		{Name: "v3", Reason: "[remote rejected] (hook declined)"},
	}, rejected)
	assert.True(t, rejected[0].alreadyExists())
	assert.False(t, rejected[1].alreadyExists())
}

func TestRejectedTagsWarning(t *testing.T) {
	assert.Empty(t, rejectedTagsWarning(nil))
	warning := rejectedTagsWarning([]rejectedTag{
		{Name: "v1", Reason: "[rejected] (already exists)"},
		{Name: "v2", Reason: "[rejected] (already exists)"},
		{Name: "v3", Reason: "[remote rejected] (\x1b]52;c;eA==\a)"},
	})
	assert.Contains(t, warning, "the VM has other tags named v1, v2 and keeps them")
	assert.Contains(t, warning, "'git tag -d v1 v2'")
	assert.Contains(t, warning, "the VM did not take tag v3: [remote rejected]")
	assert.NotContains(t, warning, "\x1b", "the reason quotes the VM")
}

func TestCompareTags(t *testing.T) {
	host := map[string]string{"v1": "a", "v2": "b", "v3": "c", "v4": "d"}
	guest := map[string]string{"v1": "a", "v2": "x", "v4": "y", "vm-only": "e"}
	missing, differing := CompareTags(host, guest)
	assert.Equal(t, []string{"v3"}, missing)
	assert.Equal(t, []string{"v2", "v4"}, differing)

	missing, differing = CompareTags(host, host)
	assert.Empty(t, missing)
	assert.Empty(t, differing)

	missing, differing = CompareTags(host, map[string]string{})
	assert.Equal(t, []string{"v1", "v2", "v3", "v4"}, missing)
	assert.Empty(t, differing)
}

func TestPushRunsPrePushHookOnce(t *testing.T) {
	ctx := context.Background()
	repo, _ := newSyncedRepo(t)
	gitIn(t, repo.Dir, "tag", "v1")

	runs := filepath.Join(t.TempDir(), "runs")
	hook := filepath.Join(repo.Dir, ".git", "hooks", "pre-push")
	require.NoError(t, os.WriteFile(hook, []byte("#!/bin/sh\necho run >> '"+runs+"'\n"), 0o755))

	require.NoError(t, repo.Push(ctx, nil))
	data, err := os.ReadFile(runs)
	require.NoError(t, err)
	assert.Equal(t, "run\n", string(data), "the tag push must not run the hook again")
}
