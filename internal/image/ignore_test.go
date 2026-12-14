package image

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteIgnoreFile(t *testing.T) {
	tests := []struct {
		name    string
		files   map[string]string // Relative to the context; ".kastl/Containerfile" is always created.
		want    string            // Expected content before gitExclusions.
		wantErr string
	}{
		{name: "no project ignore file", want: ""},
		{
			name:  "context containerignore without trailing newline",
			files: map[string]string{".containerignore": "node_modules\n!.git"},
			want:  "node_modules\n!.git\n",
		},
		{
			name:  "containerignore wins over dockerignore",
			files: map[string]string{".containerignore": "a\n", ".dockerignore": "b\n"},
			want:  "a\n",
		},
		{
			name:  "dockerignore",
			files: map[string]string{".dockerignore": "b\n"},
			want:  "b\n",
		},
		{
			name:  "containerfile specific ignore file wins",
			files: map[string]string{".kastl/Containerfile.dockerignore": "c\n", ".containerignore": "a\n"},
			want:  "c\n",
		},
		{
			name:    "oversized ignore file",
			files:   map[string]string{".containerignore": strings.Repeat("x", maxIgnoreFileSize+1)},
			wantErr: "larger than",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.TempDir()
			containerfile := filepath.Join(ctx, ".kastl", "Containerfile")
			require.NoError(t, os.MkdirAll(filepath.Dir(containerfile), 0o755))
			require.NoError(t, os.WriteFile(containerfile, []byte("FROM x\n"), 0o644))
			for name, content := range tt.files {
				require.NoError(t, os.WriteFile(filepath.Join(ctx, name), []byte(content), 0o644))
			}

			path, err := writeIgnoreFile(t.TempDir(), containerfile, ctx, "")
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, tt.want+gitExclusions, string(got))
			assert.True(t, strings.HasSuffix(string(got), ".git\n**/.git\n"), "the exclusions must come last")
		})
	}
}

func TestWriteIgnoreFileRejectsSpecialFiles(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T, ctx, path string)
		wantErr string
	}{
		{
			name: "symlink to a device",
			setup: func(t *testing.T, _, path string) {
				require.NoError(t, os.Symlink("/dev/zero", path))
			},
			wantErr: "outside the build context and the workspace",
		},
		{
			name: "symlink to a host file",
			setup: func(t *testing.T, _, path string) {
				outside := filepath.Join(t.TempDir(), "secret")
				require.NoError(t, os.WriteFile(outside, []byte("secret\n"), 0o600))
				require.NoError(t, os.Symlink(outside, path))
			},
			wantErr: "outside the build context and the workspace",
		},
		{
			name: "relative symlink out of the context",
			setup: func(t *testing.T, ctx, path string) {
				require.NoError(t, os.Symlink("../../../../../../../../etc/hostname", path))
			},
			wantErr: "outside the build context and the workspace",
		},
		{
			name: "symlink into .git",
			setup: func(t *testing.T, ctx, path string) {
				require.NoError(t, os.MkdirAll(filepath.Join(ctx, ".GIT"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(ctx, ".GIT", "config"), []byte("x\n"), 0o644))
				require.NoError(t, os.Symlink(".GIT/config", path))
			},
			wantErr: "into the .git directory",
		},
		{
			name: "symlink to a fifo in the context",
			setup: func(t *testing.T, ctx, path string) {
				require.NoError(t, syscall.Mkfifo(filepath.Join(ctx, "fifo"), 0o600))
				require.NoError(t, os.Symlink("fifo", path))
			},
			wantErr: "not a regular file",
		},
		{
			name: "fifo",
			setup: func(t *testing.T, _, path string) {
				require.NoError(t, syscall.Mkfifo(path, 0o600))
			},
			wantErr: "not a regular file",
		},
		{
			name: "directory",
			setup: func(t *testing.T, _, path string) {
				require.NoError(t, os.Mkdir(path, 0o755))
			},
			wantErr: "not a regular file",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.TempDir()
			tt.setup(t, ctx, filepath.Join(ctx, ".containerignore"))

			_, err := writeIgnoreFile(t.TempDir(), filepath.Join(ctx, "Containerfile"), ctx, ctx)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestWriteIgnoreFileFollowsSymlinksInside(t *testing.T) {
	tests := []struct {
		name   string
		target string // Relative to the context.
		link   string // Relative to the context.
	}{
		{name: "context ignore file to a file in the context", target: "ignore/patterns", link: ".dockerignore"},
		{name: "containerfile ignore file next to the containerfile", target: ".kastl/patterns", link: ".kastl/Containerfile.containerignore"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(ctx, ".kastl"), 0o755))
			require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(ctx, tt.target)), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(ctx, tt.target), []byte("node_modules\n"), 0o644))
			require.NoError(t, os.Symlink(filepath.Join(ctx, tt.target), filepath.Join(ctx, tt.link)))

			path, err := writeIgnoreFile(t.TempDir(), filepath.Join(ctx, ".kastl", "Containerfile"), ctx, "")
			require.NoError(t, err)
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, "node_modules\n"+gitExclusions, string(got))
		})
	}
}

func TestWriteIgnoreFileWorkspaceSymlink(t *testing.T) {
	tests := []struct {
		name      string
		target    string // Relative to the workspace.
		workspace bool   // Pass the workspace to writeIgnoreFile.
		wantErr   string
	}{
		{name: "ignore file at the workspace root", target: ".dockerignore", workspace: true},
		{name: "without the workspace", target: ".dockerignore", wantErr: "outside the build context and the workspace"},
		{name: "into the workspace .git", target: ".git/info/exclude", workspace: true, wantErr: "into the .git directory"},
		{name: "into a nested .Git", target: "lib/.Git/info/exclude", workspace: true, wantErr: "into the .git directory"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws := t.TempDir()
			ctx := filepath.Join(ws, "src")
			require.NoError(t, os.MkdirAll(filepath.Join(ws, ".kastl"), 0o755))
			require.NoError(t, os.MkdirAll(ctx, 0o755))
			require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(ws, tt.target)), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(ws, tt.target), []byte("node_modules\n"), 0o644))
			require.NoError(t, os.Symlink(filepath.Join("..", tt.target), filepath.Join(ctx, ".dockerignore")))
			workspace := ""
			if tt.workspace {
				workspace = ws
			}

			path, err := writeIgnoreFile(t.TempDir(), filepath.Join(ws, ".kastl", "Containerfile"), ctx, workspace)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, "node_modules\n"+gitExclusions, string(got))
		})
	}
}

func TestHiddenGitArgs(t *testing.T) {
	got := hiddenGitArgs("/tmp/s", "/w", []string{"build", "/tmp/s/context"})
	assert.Equal(t, []string{
		"unshare", "unshare", "--mount", "--propagation", "private", "sh", "-c", hideGitScript, "sh", "/tmp/s", "/w",
		"build", "/tmp/s/context",
	}, got)
	assert.Equal(t, "/tmp/s/context", hiddenGitContext("/tmp/s"))
}

// runHideGitScript runs hideGitScript in a new user and mount namespace (like 'podman
// unshare unshare --mount') with a fake podman that runs its arguments, which get the
// hidden-.git view of contextDir appended. It skips the test without user namespaces.
func runHideGitScript(t *testing.T, contextDir string, command ...string) (string, error) {
	t.Helper()
	err := exec.Command("unshare", "--user", "--map-root-user", "--mount", "true").Run()
	if err != nil {
		t.Skipf("no unprivileged user namespaces: %v", err)
	}
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "podman"), []byte("#!/bin/sh\nexec \"$@\"\n"), 0o755))
	scratch := t.TempDir()

	args := []string{"--user", "--map-root-user", "--mount", "--propagation", "private", "sh", "-c", hideGitScript, "sh", scratch, contextDir}
	args = append(args, command...)
	cmd := exec.Command("unshare", append(args, hiddenGitContext(scratch))...)
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func TestHideGitScript(t *testing.T) {
	ctx := t.TempDir()
	for _, dir := range []string{".git/objects", "sub/.GIT", "deep/a/b", "deep/a/.git/modules/x/.git", "plain", "locked/repo/.Git", "elsewhere"} {
		require.NoError(t, os.MkdirAll(filepath.Join(ctx, dir), 0o755))
	}
	files := map[string]string{
		".git/config":           "secret",
		"sub/.GIT/config":       "secret",
		"deep/a/b/.git":         "gitdir: secret",
		"plain/config":          "kept",
		"plain/.gitignore":      "kept",
		"locked/repo/.Git/HEAD": "secret",
		"elsewhere/config":      "kept",
	}
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(ctx, name), []byte(content), 0o644))
	}
	require.NoError(t, os.Symlink("../elsewhere", filepath.Join(ctx, "plain", ".git")))
	require.NoError(t, os.Chmod(filepath.Join(ctx, "deep", "a"), 0o751))
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	require.NoError(t, os.Chtimes(filepath.Join(ctx, "deep", "a"), old, old))
	// podman reads it in its user namespace (CAP_DAC_OVERRIDE), so the scan must too.
	require.NoError(t, os.Chmod(filepath.Join(ctx, "locked"), 0o000))
	t.Cleanup(func() {
		_ = os.Chmod(filepath.Join(ctx, "locked"), 0o755) // Let t.TempDir remove it.
	})

	output, err := runHideGitScript(t, ctx, "sh", "-c", `cd "$1" && find . | sort && stat -c '%a %Y' deep/a`, "sh")
	require.NoError(t, err, output)
	assert.Equal(t, strings.Join([]string{
		".", "./deep", "./deep/a", "./deep/a/b", "./elsewhere", "./elsewhere/config",
		"./locked", "./locked/repo", "./plain", "./plain/.gitignore", "./plain/config", "./sub",
		"751 " + strconv.FormatInt(old.Unix(), 10), "",
	}, "\n"), output, "every .git is gone, also in unreadable directories; a .git symlink goes too")

	content, err := os.ReadFile(filepath.Join(ctx, ".git", "config"))
	require.NoError(t, err)
	assert.Equal(t, "secret", string(content), "the context itself is unchanged")
}

func TestHideGitScriptMissingContext(t *testing.T) {
	output, err := runHideGitScript(t, filepath.Join(t.TempDir(), "missing"), "echo", "podman ran")
	require.Error(t, err)
	assert.NotContains(t, output, "podman ran")
}

func TestWriteIgnoreFileUnwritableDir(t *testing.T) {
	_, err := writeIgnoreFile(filepath.Join(t.TempDir(), "missing"), filepath.Join(t.TempDir(), "Containerfile"), t.TempDir(), "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "write build ignore file")
}

func TestBaseBuildArgs(t *testing.T) {
	tests := []struct {
		name string
		opts BuildOptions
		want []string
	}{
		{
			name: "plain",
			opts: BuildOptions{Name: "p", Containerfile: "/w/.kastl/Containerfile", Context: "/w"},
			want: []string{
				"build", "-t", "localhost/kastl-p:base", "--label", "kastl.vm=p",
				"-f", "/w/.kastl/Containerfile", "--ignorefile", "/tmp/ign", "/tmp/s/context",
			},
		},
		{
			name: "no cache and pull",
			opts: BuildOptions{Name: "p", Containerfile: "/w/C", Context: "/w", NoCache: true, Pull: true},
			want: []string{
				"build", "-t", "localhost/kastl-p:base", "--label", "kastl.vm=p",
				"-f", "/w/C", "--ignorefile", "/tmp/ign", "--no-cache", "--pull=always", "/tmp/s/context",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, baseBuildArgs(tt.opts, "/tmp/ign", "/tmp/s/context"))
		})
	}
}

// TestBuildExcludesGitWithPodman checks with a real podman that the build context never
// contains .git, even if the project's ignore file tries to re-include it. Opt-in:
// KASTL_E2E_PODMAN_BUILD=1 (builds FROM scratch, no network needed).
func TestBuildExcludesGitWithPodman(t *testing.T) {
	if os.Getenv("KASTL_E2E_PODMAN_BUILD") == "" {
		t.Skip("set KASTL_E2E_PODMAN_BUILD=1 to run")
	}

	ctx := t.TempDir()
	for _, dir := range []string{".git", filepath.Join("sub", ".git"), ".kastl"} {
		require.NoError(t, os.MkdirAll(filepath.Join(ctx, dir), 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(ctx, ".git", "config"), []byte("secret\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(ctx, "sub", ".git", "config"), []byte("secret\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(ctx, "a"), []byte("a\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(ctx, ".containerignore"), []byte("!.git\n!**/.git\n"), 0o644))

	tests := []struct {
		name    string
		copy    string
		wantErr bool
	}{
		{name: "regular file", copy: "a"},
		{name: "top-level .git", copy: ".git/config", wantErr: true},
		{name: "nested .git", copy: "sub/.git/config", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			containerfile := filepath.Join(ctx, ".kastl", "Containerfile")
			require.NoError(t, os.WriteFile(containerfile, []byte("FROM scratch\nCOPY "+tt.copy+" /x\n"), 0o644))

			var output bytes.Buffer
			opts := BuildOptions{Name: "kastlignoretest", Containerfile: containerfile, Context: ctx, Output: &output}
			t.Cleanup(func() {
				_ = exec.Command("podman", "rmi", "--force", BaseImage(opts.Name)).Run() // Best effort.
			})
			err := buildBase(context.Background(), opts)
			t.Logf("podman build output:\n%s", output.String())
			if tt.wantErr {
				assert.Error(t, err)
				// Missing because of the ignore file or covered (see hideGitScript).
				assert.Regexp(t, "filtered out|no such file or directory", output.String())
				return
			}
			assert.NoError(t, err)
		})
	}
}

// TestBuildHidesGitWithPodman checks with a real podman that a Containerfile cannot read the
// host repository through RUN --mount or symlinks, which the ignore file does not filter.
// Opt-in: KASTL_E2E_PODMAN_BUILD=1; needs a base image with a shell, KASTL_E2E_PODMAN_IMAGE
// (default docker.io/library/alpine:3, pulled if missing).
func TestBuildHidesGitWithPodman(t *testing.T) {
	if os.Getenv("KASTL_E2E_PODMAN_BUILD") == "" {
		t.Skip("set KASTL_E2E_PODMAN_BUILD=1 to run")
	}
	base := os.Getenv("KASTL_E2E_PODMAN_IMAGE")
	if base == "" {
		base = "docker.io/library/alpine:3"
	}

	ws := t.TempDir()
	files := map[string]string{
		".git/config":        "[remote \"origin\"]\n\turl = https://user:secret-token@example.com/x.git\n",
		"nested/.git/config": "secret-token\n",
		"sub/.git":           "gitdir: secret-token\n",
		"plain/config":       "secret-token\n", // Control: not a repository.
		".kastl/x":           "",
	}
	for name, content := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(ws, name)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(ws, name), []byte(content), 0o644))
	}
	require.NoError(t, os.Symlink(".git", filepath.Join(ws, "l")))
	require.NoError(t, os.Symlink(filepath.Join(ws, ".git"), filepath.Join(ws, "abs")))
	require.NoError(t, os.Symlink("../.git", filepath.Join(ws, ".kastl", "up")))
	require.NoError(t, os.MkdirAll(filepath.Join(ws, "a", "b"), 0o755))
	require.NoError(t, os.Symlink("../../..", filepath.Join(ws, "a", "b", "up")))
	require.NoError(t, os.Symlink("..", filepath.Join(ws, ".kastl", "top")))

	// leak prints the marker if the secret is readable below dir (both split in the Containerfile,
	// so neither the echoed step nor the Containerfile in the context contains them).
	leak := func(dir string) string {
		return "if grep -rqs secret''-token " + dir + "; then echo LEAK''ED; fi; echo CHECK''ED"
	}
	tests := []struct {
		name       string
		context    string // Relative to ws.
		steps      string
		wantLeaked bool
	}{
		{name: "control: plain directory", steps: "RUN --mount=type=bind,source=plain,target=/g " + leak("/g"), wantLeaked: true},
		{name: "bind mount .git", steps: "RUN --mount=type=bind,source=.git,target=/g " + leak("/g")},
		{name: "bind mount nested .git", steps: "RUN --mount=type=bind,source=nested/.git,target=/g " + leak("/g")},
		{name: "bind mount .git file", steps: "RUN --mount=type=bind,source=sub/.git,target=/g/f " + leak("/g")},
		{name: "bind mount the context", steps: "RUN --mount=type=bind,source=.,target=/g " + leak("/g/.git /g/nested /g/sub")},
		{name: "bind mount through a symlink", steps: "RUN --mount=type=bind,source=l,target=/g " + leak("/g")},
		{name: "bind mount through an absolute symlink", steps: "RUN --mount=type=bind,source=abs,target=/g " + leak("/g")},
		{name: "copy through a symlink", steps: "COPY l/ /x/\nRUN " + leak("/x")},
		{name: "copy a file through a symlink", steps: "COPY l/config /x\nRUN " + leak("/x")},
		{name: "copy through an absolute symlink", steps: "COPY abs/ /x/\nRUN " + leak("/x")},
		{name: "copy the context", steps: "COPY . /x/\nRUN " + leak("/x/.git /x/nested /x/sub /x/l/")},
		{name: "subdirectory context up symlink", context: ".kastl", steps: "COPY up/ /x/\nRUN " + leak("/x")},
		{name: "subdirectory context bind up symlink", context: ".kastl", steps: "RUN --mount=type=bind,source=up,target=/g " + leak("/g")},
		{name: "control: plain directory rw", steps: "RUN --mount=type=bind,source=plain,target=/g,rw " + leak("/g"), wantLeaked: true},
		{name: "bind mount .git rw", steps: "RUN --mount=type=bind,source=.git,target=/g,rw " + leak("/g")},
		{name: "bind mount the context rw", steps: "RUN --mount=type=bind,source=.,target=/g,rw " + leak("/g/.git /g/nested /g/sub")},
		{name: "bind mount a directory with .git rw", steps: "RUN --mount=type=bind,source=nested,target=/g,rw " + leak("/g")},
		{name: "bind mount through .git/.. rw", steps: "RUN --mount=type=bind,source=nested/.git/..,target=/g,rw " + leak("/g")},
		{name: "bind mount through an up symlink rw", steps: "RUN --mount=type=bind,source=a/b/up,target=/g,rw " + leak("/g/.git /g/nested /g/sub")},
		{name: "subdirectory context bind parent symlink rw", context: ".kastl", steps: "RUN --mount=type=bind,source=top,target=/g,rw " + leak("/g")},
		{name: "subdirectory context bind up symlink rw", context: ".kastl", steps: "RUN --mount=type=bind,source=up,target=/g,rw " + leak("/g")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			containerfile := filepath.Join(ws, ".kastl", "Containerfile")
			require.NoError(t, os.WriteFile(containerfile, []byte("FROM "+base+"\n"+tt.steps+"\n"), 0o644))

			var output bytes.Buffer
			opts := BuildOptions{
				Name: "kastlgittest", Containerfile: containerfile, Context: filepath.Join(ws, tt.context),
				NoCache: true, Output: &output,
			}
			t.Cleanup(func() {
				_ = exec.Command("podman", "rmi", "--force", BaseImage(opts.Name)).Run() // Best effort.
			})
			err := buildBase(context.Background(), opts)
			t.Logf("podman build output (error %v):\n%s", err, output.String())
			if tt.wantLeaked {
				require.NoError(t, err)
				assert.Contains(t, output.String(), "LEAKED", "the check must detect a readable secret")
				return
			}
			// A failing build (source not found) is as good as an empty one, but a build
			// must not fail for another reason (as one that cannot mount anything would).
			assert.NotContains(t, output.String(), "LEAKED")
			if err == nil {
				assert.Contains(t, output.String(), "CHECKED")
			} else {
				assert.Regexp(t, "(?i)no such file or directory|not found|does not exist", output.String())
			}
		})
	}

	// The hidden view exists only in the build's mount namespace.
	content, err := os.ReadFile(filepath.Join(ws, ".git", "config"))
	require.NoError(t, err)
	assert.Contains(t, string(content), "secret-token")
}
