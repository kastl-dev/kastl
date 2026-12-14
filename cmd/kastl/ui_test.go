package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/gitsync"
	"github.com/kastl-dev/kastl/internal/inventory"
	"github.com/kastl-dev/kastl/internal/tui"
)

func TestBranchNotInVM(t *testing.T) {
	heads := map[string]string{"main": "abc"}

	tests := []struct {
		name    string
		branch  string
		fetched bool
		want    bool
	}{
		{name: "branch in VM", branch: "main", want: false},
		{name: "new host branch", branch: "feature", want: true},
		{name: "just pushed, guest status still cached", branch: "feature", fetched: true, want: false},
		{name: "detached HEAD", branch: "", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := branchNotInVM(tt.branch, heads, func() bool { return tt.fetched })
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestGitPushCommand(t *testing.T) {
	mainPush := tui.GitPush{Branch: "main", Remote: "origin", Upstream: "origin/main"}
	tests := []struct {
		name  string
		setup func(t *testing.T, dir string)
		push  tui.GitPush
		// wantArgs are the arguments after "git push"; HEAD stands for the pushed commit.
		wantArgs []string
		wantRef  string
		wantErr  string
	}{
		{
			name:     "branch with upstream",
			setup:    func(t *testing.T, dir string) { gitTest(t, dir, "commit", "-q", "--allow-empty", "-m", "second") },
			push:     mainPush,
			wantArgs: []string{"origin", "HEAD:refs/heads/main"},
			wantRef:  "refs/heads/main",
		},
		{
			name: "push.default matching does not widen the push",
			setup: func(t *testing.T, dir string) {
				gitTest(t, dir, "branch", "other")
				gitTest(t, dir, "commit", "-q", "--allow-empty", "-m", "second")
				gitTest(t, dir, "config", "push.default", "matching")
			},
			push:     mainPush,
			wantArgs: []string{"origin", "HEAD:refs/heads/main"},
			wantRef:  "refs/heads/main",
		},
		{
			name: "new branch without upstream",
			setup: func(t *testing.T, dir string) {
				gitTest(t, dir, "switch", "-q", "-c", "feature")
				gitTest(t, dir, "commit", "-q", "--allow-empty", "-m", "feature")
			},
			push:     tui.GitPush{Branch: "feature", Remote: "origin"},
			wantArgs: []string{"--set-upstream", "origin", "refs/heads/feature:refs/heads/feature"},
			wantRef:  "refs/heads/feature",
		},
		{
			name: "feature branch tracking main is never pushed into main",
			setup: func(t *testing.T, dir string) {
				gitTest(t, dir, "switch", "-q", "-c", "feature", "--track", "origin/main")
				gitTest(t, dir, "commit", "-q", "--allow-empty", "-m", "feature")
			},
			push:    tui.GitPush{Branch: "feature", Remote: "origin", Upstream: "origin/main"},
			wantErr: "feature tracks origin/main under another name; push it from a terminal",
		},
		{
			name: "pushRemote elsewhere",
			setup: func(t *testing.T, dir string) {
				gitTest(t, dir, "commit", "-q", "--allow-empty", "-m", "second")
				gitTest(t, dir, "config", "branch.main.pushRemote", "fork")
			},
			push:    mainPush,
			wantErr: "main is pushed to fork (pushRemote/pushDefault), not to origin",
		},
		{
			name:    "commit added since the confirmation",
			setup:   func(t *testing.T, dir string) {},
			push:    tui.GitPush{Branch: "main", Remote: "origin", Upstream: "origin/main", Head: strings.Repeat("0", 40)},
			wantErr: "main has new commits since the confirmation",
		},
		{
			name:    "branch switched since the confirmation",
			setup:   func(t *testing.T, dir string) { gitTest(t, dir, "switch", "-q", "-c", "other") },
			push:    mainPush,
			wantErr: "the checked out branch changed from main to other; nothing pushed",
		},
		{
			name: "upstream changed since the confirmation",
			setup: func(t *testing.T, dir string) {
				gitTest(t, dir, "config", "branch.main.merge", "refs/heads/release")
			},
			push:    mainPush,
			wantErr: "the upstream of main changed to origin/release; nothing pushed",
		},
		{
			name:    "no origin remote",
			setup:   func(t *testing.T, dir string) { gitTest(t, dir, "remote", "remove", "origin") },
			push:    mainPush,
			wantErr: "main has no upstream and the project has no origin remote",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origin := filepath.Join(t.TempDir(), "origin.git")
			dir := filepath.Join(t.TempDir(), "project")
			gitTest(t, "", "init", "-q", "--bare", "-b", "main", origin)
			gitTest(t, "", "clone", "-q", origin, dir)
			gitTest(t, dir, "commit", "-q", "--allow-empty", "-m", "initial")
			gitTest(t, dir, "push", "-q", "-u", "origin", "main")
			tt.setup(t, dir)
			head := gitTest(t, dir, "rev-parse", "HEAD")
			if tt.push.Head == "" {
				tt.push.Head = head
			}

			cmd, err := gitPushCommand(dir, tt.push)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			var want []string
			for _, arg := range tt.wantArgs {
				want = append(want, strings.Replace(arg, "HEAD", head, 1))
			}
			assert.Equal(t, append([]string{"git", "push"}, want...), cmd.Args)
			assert.Equal(t, dir, cmd.Dir)
			assert.NotContains(t, cmd.Env, "GIT_TERMINAL_PROMPT=0", "git may ask for credentials")
			assert.Nil(t, cmd.SysProcAttr, "keeps the terminal for ssh prompts")

			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
			assert.Equal(t, head, gitTest(t, "", "--git-dir", origin, "rev-parse", tt.wantRef))
			if strings.Contains(tt.name, "matching") {
				_, otherErr := exec.Command("git", "--git-dir", origin, "rev-parse", "--verify", "-q", "refs/heads/other").Output()
				assert.Error(t, otherErr, "other branches are not pushed")
			}
			// Afterwards the branch tracks its upstream of the same name.
			branch := strings.TrimPrefix(tt.wantRef, "refs/heads/")
			again, err := gitPushCommand(dir, tui.GitPush{Branch: branch, Remote: "origin", Upstream: "origin/" + branch, Head: head})
			require.NoError(t, err)
			assert.Equal(t, []string{"git", "push", "origin", head + ":" + tt.wantRef}, again.Args)
		})
	}
}

// gitTest runs git in dir (the current directory if empty) with a fixed identity and
// returns the trimmed output.
func gitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %s: %s", strings.Join(args, " "), out)
	return strings.TrimSpace(string(out))
}

func TestMountInfos(t *testing.T) {
	writable := false
	mounts := []config.Mount{
		{Source: "bin", Target: "bin", ReadOnly: &writable},
		{Source: "data", Target: "/srv/data"},
	}
	assert.Equal(t, []tui.MountInfo{
		{Source: "bin", Target: "~/src/proj/bin", ReadOnly: false},
		{Source: "data", Target: "/srv/data", ReadOnly: true},
	}, mountInfos(mounts, "/work/proj"))
	assert.Empty(t, mountInfos(nil, "/work/proj"))
}

func TestRemoteUICommand(t *testing.T) {
	tests := []struct {
		name    string
		host    string
		wantErr bool
	}{
		{name: "alias", host: "desktop"},
		{name: "user and host", host: "me@desktop.lan"},
		{name: "IPv6 address", host: "fe80::1%eth0"},
		{name: "empty", host: "", wantErr: true},
		{name: "option", host: "-oProxyCommand=sh", wantErr: true},
		{name: "whitespace", host: "desktop evil", wantErr: true},
		{name: "control character", host: "desktop\x1b[2J", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd, err := remoteUICommand(tt.host)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, []string{"ssh", "-t", "--", tt.host, remoteUIScript}, cmd.Args)
		})
	}
}

func TestSSHSessionWithoutDisplay(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want bool
	}{
		{name: "local terminal", env: map[string]string{"WAYLAND_DISPLAY": "wayland-0"}, want: false},
		{name: "local without display", env: map[string]string{}, want: false},
		{name: "ssh", env: map[string]string{"SSH_CONNECTION": "10.0.0.2 5000 10.0.0.1 22"}, want: true},
		{name: "ssh tty only", env: map[string]string{"SSH_TTY": "/dev/pts/3"}, want: true},
		{name: "ssh with X forwarding", env: map[string]string{"SSH_CONNECTION": "x", "DISPLAY": "localhost:10.0"}, want: false},
		{name: "ssh with wayland", env: map[string]string{"SSH_CONNECTION": "x", "WAYLAND_DISPLAY": "wayland-0"}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			getenv := func(key string) string { return tt.env[key] }
			assert.Equal(t, tt.want, sshSessionWithoutDisplay(getenv))
		})
	}
}

func TestUIBackendStartCommand(t *testing.T) {
	dir := t.TempDir()
	vm := inventory.VM{Name: "proj", Workspace: dir}
	tests := []struct {
		name     string
		opts     tui.StartOptions
		wantArgs []string
	}{
		{name: "start", wantArgs: []string{"--vm", "proj", "start"}},
		{name: "restart", opts: tui.StartOptions{Restart: true}, wantArgs: []string{"--vm", "proj", "restart"}},
		{name: "restart with rebuild", opts: tui.StartOptions{Restart: true, Rebuild: true},
			wantArgs: []string{"--vm", "proj", "restart", "--rebuild"}},
		{name: "rebuild and grow", opts: tui.StartOptions{Restart: true, Rebuild: true, GrowDataDisk: 1024},
			wantArgs: []string{"--vm", "proj", "restart", "--grow-data-disk", "1024", "--rebuild"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd, err := uiBackend{self: "/bin/kastl"}.StartCommand(vm, tt.opts)
			require.NoError(t, err)
			assert.Equal(t, tt.wantArgs, cmd.Args[1:])
			assert.Equal(t, dir, cmd.Dir)
		})
	}
}

func TestReviewBranch(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
	}
	run("init", "-q", "-b", "main")
	run("commit", "-q", "--allow-empty", "-m", "initial")
	run("update-ref", gitsync.RemoteRef("main"), "HEAD")
	repo := gitsync.Repo{Dir: dir}
	assert.Equal(t, "main", reviewBranch(ctx, repo, "main"), "nothing anywhere")

	// A VM branch the host has: never merged into main.
	run("commit", "-q", "--allow-empty", "-m", "feature work")
	run("update-ref", gitsync.RemoteRef("feature"), "HEAD")
	run("branch", "feature", "HEAD~1")
	run("reset", "-q", "--hard", "HEAD~1")
	assert.Equal(t, "main", reviewBranch(ctx, repo, "main"))
	others, unchecked, err := otherVMBranches(ctx, repo, "main")
	require.NoError(t, err)
	assert.Zero(t, unchecked)
	assert.Equal(t, []tui.BranchCommits{{Branch: "feature", Commits: 1, OnHost: true}}, others)

	// A VM branch the host deleted: m reviews it.
	run("commit", "-q", "--allow-empty", "-m", "vm work")
	run("update-ref", gitsync.RemoteRef("develop"), "HEAD")
	run("reset", "-q", "--hard", "HEAD~1")
	assert.Equal(t, "develop", reviewBranch(ctx, repo, "main"))

	// Commits on vm/main come first.
	run("commit", "-q", "--allow-empty", "-m", "main work")
	run("update-ref", gitsync.RemoteRef("main"), "HEAD")
	run("reset", "-q", "--hard", "HEAD~1")
	assert.Equal(t, "main", reviewBranch(ctx, repo, "main"))

	// The host moves on: vm/develop no longer contains main, a fast-forward would fail.
	run("update-ref", gitsync.RemoteRef("main"), "HEAD")
	assert.Equal(t, "develop", reviewBranch(ctx, repo, "main"))
	run("commit", "-q", "--allow-empty", "-m", "host work")
	assert.Equal(t, "main", reviewBranch(ctx, repo, "main"), "never a diverged branch")
	others, _, err = otherVMBranches(ctx, repo, "main")
	require.NoError(t, err)
	assert.Equal(t, []tui.BranchCommits{
		{Branch: "develop", Commits: 1, Diverged: true},
		{Branch: "feature", Commits: 1, OnHost: true},
	}, others)

	hint := otherBranchesHint(ctx, repo, "main")
	assert.Contains(t, hint, "not based on your main (diverged)")
	assert.Contains(t, hint, "rebase develop onto it there, then 'kastl merge develop'")
}
