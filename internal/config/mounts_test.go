package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseMounts(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		check   func(t *testing.T, cfg *Config)
		wantErr string
	}{
		{
			name: "valid mounts with defaults",
			input: `
name: p
mounts:
  - source: build/cache
    target: /home/dev/cache/
  - source: ./data
    target: /srv/data
    readonly: false
`,
			check: func(t *testing.T, cfg *Config) {
				require.Len(t, cfg.Mounts, 2)
				assert.Equal(t, "build/cache", cfg.Mounts[0].Source)
				assert.Equal(t, "/home/dev/cache", cfg.Mounts[0].Target)
				assert.False(t, cfg.Mounts[0].InRepo())
				assert.True(t, cfg.Mounts[0].IsReadOnly(), "mounts must default to read-only")
				assert.Equal(t, "data", cfg.Mounts[1].Source)
				assert.False(t, cfg.Mounts[1].IsReadOnly())
			},
		},
		{name: "workspace root", input: "name: p\nmounts:\n  - source: .\n    target: /x\n", wantErr: "workspace root"},
		{name: "absolute source", input: "name: p\nmounts:\n  - source: /home/u/.ssh\n    target: /x\n", wantErr: "inside the workspace"},
		{
			// "~" is not expanded: it is a literal directory named "~" inside the workspace.
			name:  "tilde is not expanded",
			input: "name: p\nmounts:\n  - source: ~/.ssh\n    target: /x\n",
			check: func(t *testing.T, cfg *Config) {
				assert.Equal(t, "~/.ssh", cfg.Mounts[0].Source)
			},
		},
		{name: "parent escape", input: "name: p\nmounts:\n  - source: a/../../x\n    target: /x\n", wantErr: "inside the workspace"},
		{name: "git dir", input: "name: p\nmounts:\n  - source: .git/hooks\n    target: /x\n", wantErr: "protected directory .git"},
		{name: "kastl dir", input: "name: p\nmounts:\n  - source: .kastl\n    target: /x\n", wantErr: "protected directory .kastl"},
		// Case-insensitive filesystems (exFAT, NTFS, SMB, casefold) resolve these to .git and .kastl.
		{name: "git dir in upper case", input: "name: p\nmounts:\n  - source: .GIT\n    target: /x\n", wantErr: "protected directory .git"},
		{name: "nested git dir", input: "name: p\nmounts:\n  - source: vendor/lib/.git/hooks\n    target: /x\n", wantErr: "inside the .git directory of a nested repository"},
		{name: "nested git dir in upper case", input: "name: p\nmounts:\n  - source: vendor/.GIT\n    target: /x\n", wantErr: "inside the .git directory of a nested repository"},
		{name: "kastl dir in mixed case", input: "name: p\nmounts:\n  - source: .Kastl\n    target: /x\n    readonly: false\n", wantErr: "protected directory .kastl"},
		{
			name:    "source nested in a writable one",
			input:   "name: p\nmounts:\n  - source: data\n    target: /a\n    readonly: false\n  - source: data/sub/\n    target: /b\n",
			wantErr: `mounts[1].source: "data/sub" overlaps the source "data" of mounts[0]`,
		},
		{
			name:    "writable source around a later one",
			input:   "name: p\nmounts:\n  - source: data/sub\n    target: /a\n  - source: data\n    target: /b\n    readonly: false\n",
			wantErr: `mounts[1].source: "data" overlaps the source "data/sub" of mounts[0]`,
		},
		{
			name:  "writable source nested in a read-only one",
			input: "name: p\nmounts:\n  - source: data\n    target: /a\n  - source: data/sub/\n    target: /b\n    readonly: false\n",
			check: func(t *testing.T, cfg *Config) { assert.Len(t, cfg.Mounts, 2) },
		},
		{
			name:    "same source twice, one writable",
			input:   "name: p\nmounts:\n  - source: data\n    target: /a\n    readonly: false\n  - source: ./data\n    target: /b\n",
			wantErr: "overlaps",
		},
		{
			name:  "read-only sources may overlap",
			input: "name: p\nmounts:\n  - source: data\n    target: /a\n  - source: data/sub\n    target: /b\n",
			check: func(t *testing.T, cfg *Config) { assert.Len(t, cfg.Mounts, 2) },
		},
		{
			name:  "writable siblings",
			input: "name: p\nmounts:\n  - source: data\n    target: /a\n    readonly: false\n  - source: database\n    target: /b\n    readonly: false\n",
			check: func(t *testing.T, cfg *Config) { assert.Len(t, cfg.Mounts, 2) },
		},
		{
			name:  "repository relative target",
			input: "name: p\nmounts:\n  - source: bin\n    target: ./bin/\n  - source: b\n    target: build/out\n",
			check: func(t *testing.T, cfg *Config) {
				require.Len(t, cfg.Mounts, 2)
				assert.Equal(t, "bin", cfg.Mounts[0].Target)
				assert.True(t, cfg.Mounts[0].InRepo())
				assert.Equal(t, "build/out", cfg.Mounts[1].Target)
			},
		},
		{name: "empty target", input: "name: p\nmounts:\n  - source: a\n", wantErr: "relative path inside the repository"},
		{name: "repository target", input: "name: p\nmounts:\n  - source: a\n    target: .\n", wantErr: "repository itself"},
		{name: "escaping target", input: "name: p\nmounts:\n  - source: a\n    target: ../x\n", wantErr: "inside the repository"},
		{name: "guest git target", input: "name: p\nmounts:\n  - source: a\n    target: .git/hooks\n", wantErr: ".git directory"},
		{
			name:    "duplicate repository target",
			input:   "name: p\nmounts:\n  - source: a\n    target: x\n  - source: b\n    target: ./x\n",
			wantErr: "duplicate",
		},
		{name: "root target", input: "name: p\nmounts:\n  - source: a\n    target: /\n", wantErr: "cannot be used"},
		{name: "home target", input: "name: p\nmounts:\n  - source: a\n    target: /home/\n", wantErr: "cannot be used"},
		{name: "reserved target", input: "name: p\nmounts:\n  - source: a\n    target: /etc/ssh\n", wantErr: "reserved"},
		{
			name:    "duplicate target",
			input:   "name: p\nmounts:\n  - source: a\n    target: /x\n  - source: b\n    target: /x/\n",
			wantErr: "duplicate",
		},
		{name: "absolute kernel", input: "name: p\nvm:\n  kernel: /boot/vmlinux\n", wantErr: "vm.kernel"},
		{name: "escaping kernel", input: "name: p\nvm:\n  kernel: ../vmlinux\n", wantErr: "vm.kernel"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Parse([]byte(tt.input))
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			tt.check(t, cfg)
		})
	}
}

func TestValidateTarget(t *testing.T) {
	tests := []struct {
		target  string
		wantErr string
	}{
		// Allowed absolute targets.
		{target: "/opt/tool"},
		{target: "/opt"},
		{target: "/srv/data"},
		{target: "/mnt/x"},
		{target: "/var/cache/build"},
		{target: "/home/dev/.cache/build"},
		{target: "/home/dev/cache/"},
		{target: "/home/dev/src/repo/bin"},
		{target: "/home/dev/src/repo/.github"},
		{target: "/data//x/"},

		// Normalization.
		{target: "/opt/../etc", wantErr: "must not contain '..'"},
		{target: "/home/dev/src/repo/bin/../.git", wantErr: "must not contain '..'"},

		// The root, /home and /var themselves.
		{target: "/", wantErr: "cannot be used"},
		{target: "/home/", wantErr: "cannot be used"},
		{target: "/var", wantErr: "cannot be used"},
		{target: "//var//", wantErr: "cannot be used"},

		// System directories and their subtrees.
		{target: "/etc/ssh", wantErr: "reserved guest path /etc"},
		{target: "/usr/local/bin", wantErr: "reserved guest path /usr"},
		{target: "/boot", wantErr: "reserved guest path /boot"},
		{target: "/root", wantErr: "reserved guest path /root"},
		{target: "/root/src/repo", wantErr: "reserved guest path /root"},
		{target: "/lib32/x", wantErr: "reserved guest path /lib32"},
		{target: "/libx32", wantErr: "reserved guest path /libx32"},
		{target: "/var/lib/containers", wantErr: "reserved guest path /var/lib"},
		{target: "/var/log", wantErr: "reserved guest path /var/log"},
		{target: "/var/run/x", wantErr: "reserved guest path /var/run"},
		{target: "/var/tmp/x", wantErr: "reserved guest path /var/tmp"},
		{target: "/mnt/host", wantErr: "reserved guest path /mnt/host"},
		{target: "/mnt/host/docs", wantErr: "reserved guest path /mnt/host"},
		{target: "/mnt", wantErr: "cannot be used as mount target"},
		{target: "/mnt/data"},
		{target: "/tmp", wantErr: "reserved guest path /tmp"},
		{target: "/run/user/1000", wantErr: "reserved guest path /run"},
		{target: "/proc", wantErr: "reserved guest path /proc"},
		{target: "/libfoo"}, // Only whole path components count.

		// Guest home and repository.
		{target: "/home/dev", wantErr: "may hide the guest repository"},
		{target: "/home/dev/src", wantErr: "may hide the guest repository"},
		{target: "/home/dev/src/repo/", wantErr: "may hide the guest repository"},
		{target: "/home/dev/src/repo/.git", wantErr: "guest repository's .git directory"},
		{target: "/home/dev/src/repo/.git/hooks", wantErr: "guest repository's .git directory"},
		{target: "/home/dev/src/repo/.kastl", wantErr: "guest repository's .kastl directory"},

		// Relative targets.
		{target: "bin"},
		{target: "./build/out/"},
		{target: ".", wantErr: "repository itself"},
		{target: "", wantErr: "relative path inside the repository"},
		{target: "../x", wantErr: "inside the repository"},
		{target: ".git", wantErr: "guest repository's .git directory"},
		{target: "./.git/hooks", wantErr: "guest repository's .git directory"},
		{target: ".kastl", wantErr: "guest repository's .kastl directory"},
		{target: "sub/.git"}, // A nested directory named .git is not the repository's.
	}
	for _, tt := range tests {
		t.Run(tt.target, func(t *testing.T) {
			err := validateTarget(tt.target)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestMountSource(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	realWS, err := filepath.EvalSymlinks(ws)
	require.NoError(t, err)

	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".git", "hooks"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(ws, "sub", ".git"), 0o755))
	require.NoError(t, os.Symlink(outside, filepath.Join(ws, "out")))
	require.NoError(t, os.Symlink(filepath.Join(ws, ".git"), filepath.Join(ws, "gitlink")))
	require.NoError(t, os.Symlink(ws, filepath.Join(ws, "self")))
	require.NoError(t, os.Symlink(filepath.Join("sub", ".git"), filepath.Join(ws, "sublink")))

	tests := []struct {
		name    string
		source  string
		want    string
		wantErr string
	}{
		{name: "creates missing directory", source: "build/cache", want: filepath.Join(realWS, "build", "cache")},
		{name: "symlink outside", source: "out", wantErr: "outside the workspace"},
		{name: "missing dir below symlink outside", source: "out/new", wantErr: "outside the workspace"},
		{name: "symlink into .git", source: "gitlink/hooks", wantErr: "protected directory .git"},
		{name: "symlink to root", source: "self", wantErr: "workspace root"},
		{name: "contains .git", source: "sub", wantErr: "contains .git"},
		{name: "nested .git", source: "sub/.git", wantErr: "inside the .git directory of a nested repository"},
		{name: "missing dir in a nested .GIT", source: "sub/.GIT/new", wantErr: "inside the .git directory of a nested repository"},
		{name: "symlink into a nested .git", source: "sublink", wantErr: "inside the .git directory of a nested repository"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{}
			got, err := cfg.MountSource(ws, Mount{Source: tt.source}, nil)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			assert.DirExists(t, got)
		})
	}

	_, err = os.Stat(filepath.Join(outside, "new"))
	assert.ErrorIs(t, err, os.ErrNotExist, "nothing may be created outside the workspace")
	assert.NoDirExists(t, filepath.Join(ws, "sub", ".GIT", "new"), "nothing may be created in a .git directory")
}

func TestMountSourceNestedRepository(t *testing.T) {
	ws := t.TempDir()
	realWS, err := filepath.EvalSymlinks(ws)
	require.NoError(t, err)

	// A submodule deep inside the mount: .git is a file with a gitdir pointer.
	require.NoError(t, os.MkdirAll(filepath.Join(ws, "vendor", "lib", "deep"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "vendor", "lib", ".git"), []byte("gitdir: ../../.git/modules/lib\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(ws, "clean", "a", "b"), 0o755))

	readOnly, readWrite := true, false
	tests := []struct {
		name    string
		mount   Mount
		want    string
		wantErr string
	}{
		{name: "writable mount with nested repository", mount: Mount{Source: "vendor", ReadOnly: &readWrite}, wantErr: "vendor/lib"},
		{name: "read-only mount with nested repository", mount: Mount{Source: "vendor", ReadOnly: &readOnly}, want: filepath.Join(realWS, "vendor")},
		{name: "default is read-only", mount: Mount{Source: "vendor"}, want: filepath.Join(realWS, "vendor")},
		{name: "writable mount without repository", mount: Mount{Source: "clean", ReadOnly: &readWrite}, want: filepath.Join(realWS, "clean")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{}
			got, err := cfg.MountSource(ws, tt.mount, nil)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestKernelPath(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	realWS, err := filepath.EvalSymlinks(ws)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(ws, "vmlinux"), []byte("k"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret"), []byte("s"), 0o600))
	require.NoError(t, os.Symlink(filepath.Join(outside, "secret"), filepath.Join(ws, "evil")))

	cfg := &Config{}
	got, err := cfg.KernelPath(ws)
	require.NoError(t, err)
	assert.Empty(t, got, "empty kernel selects the default")

	cfg.VM.Kernel = "vmlinux"
	got, err = cfg.KernelPath(ws)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(realWS, "vmlinux"), got)

	cfg.VM.Kernel = "evil"
	_, err = cfg.KernelPath(ws)
	assert.Error(t, err)
}

func TestHostMountSource(t *testing.T) {
	parent := t.TempDir()
	ws := filepath.Join(parent, "project")
	outside := filepath.Join(parent, "datasets")
	repoOutside := filepath.Join(parent, "other-repo")
	for _, dir := range []string{
		filepath.Join(ws, ".git", "hooks"), filepath.Join(ws, ".kastl"), filepath.Join(ws, "build"),
		filepath.Join(outside, "a"), filepath.Join(repoOutside, ".git"), filepath.Join(parent, "deep", "x", ".git"),
	} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(parent, "file"), nil, 0o644))
	require.NoError(t, os.Symlink(ws, filepath.Join(parent, "wslink")))
	require.NoError(t, os.Symlink(outside, filepath.Join(parent, "datalink")))
	realParent, err := filepath.EvalSymlinks(parent)
	require.NoError(t, err)

	// kastl's own directories; the cache directory does not exist yet.
	kastlHome := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(kastlHome, "config", "kastl", "vms"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(kastlHome, "cache"), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(kastlHome, "config"), filepath.Join(kastlHome, "configlink")))
	kastlDirs := []string{filepath.Join(kastlHome, "config", "kastl"), filepath.Join(kastlHome, "cache", "kastl")}

	readWrite := false
	tests := []struct {
		name     string
		source   string
		writable bool
		want     string
		wantErr  string
	}{
		{name: "outside the project", source: outside, want: filepath.Join(realParent, "datasets")},
		{name: "through a symlink", source: filepath.Join(parent, "datalink"), want: filepath.Join(realParent, "datasets")},
		{name: "writable outside", source: outside, writable: true, want: filepath.Join(realParent, "datasets")},
		{name: "inside the project", source: filepath.Join(ws, "build"), want: filepath.Join(realParent, "project", "build")},
		{name: "read-only repository", source: repoOutside, want: filepath.Join(realParent, "other-repo")},
		{name: "read-only .git of a repository", source: filepath.Join(repoOutside, ".git"), wantErr: "inside a .git directory"},
		{name: "writable repository", source: repoOutside, writable: true, wantErr: "contains the git repository"},
		{name: "writable with nested repository", source: filepath.Join(parent, "deep"), writable: true, wantErr: "deep/x/.git"},
		{name: "the project folder", source: ws, wantErr: "is or contains the project folder"},
		{name: "the project through a symlink", source: filepath.Join(parent, "wslink"), wantErr: "is or contains the project folder"},
		{name: "above the project", source: parent, wantErr: "is or contains the project folder"},
		{name: "project .git", source: filepath.Join(ws, ".git", "hooks"), wantErr: "protected directory .git"},
		{name: "project .kastl", source: filepath.Join(ws, ".kastl"), wantErr: "protected directory .kastl"},
		{name: "missing", source: filepath.Join(parent, "missing"), wantErr: "resolve mount source"},
		{name: "not a directory", source: filepath.Join(parent, "file"), wantErr: "not a directory"},
		{name: "kastl directory", source: filepath.Join(kastlHome, "config", "kastl"), wantErr: "kastl's own directory"},
		{name: "inside a kastl directory", source: filepath.Join(kastlHome, "config", "kastl", "vms"), wantErr: "kastl's own directory"},
		{name: "above a kastl directory", source: filepath.Join(kastlHome, "configlink"), wantErr: "kastl's own directory"},
		{name: "above a missing kastl directory", source: filepath.Join(kastlHome, "cache"), wantErr: "kastl's own directory"},
		{name: "above all kastl directories", source: kastlHome, wantErr: "kastl's own directory"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := Mount{Source: tt.source, Target: "/data", Host: true}
			if tt.writable {
				m.ReadOnly = &readWrite
			}
			got, err := (&Config{}).MountSource(ws, m, kastlDirs)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
	assert.NoDirExists(t, filepath.Join(parent, "missing"), "host mount sources are never created")
}

func TestMountSourceOverlap(t *testing.T) {
	parent := t.TempDir()
	ws := filepath.Join(parent, "project")
	for _, dir := range []string{"data/sub", "other", "linked"} {
		require.NoError(t, os.MkdirAll(filepath.Join(ws, dir), 0o755))
	}
	require.NoError(t, os.MkdirAll(filepath.Join(parent, "host", "inner"), 0o755))
	// A symlink in the workspace makes two lexically unrelated sources the same directory.
	require.NoError(t, os.Remove(filepath.Join(ws, "linked")))
	require.NoError(t, os.Symlink("data/sub", filepath.Join(ws, "linked")))

	readWrite := false
	rw := &readWrite
	tests := []struct {
		name    string
		mounts  []Mount
		check   int // Index of the mount passed to MountSource.
		wantErr string
	}{
		{
			name:    "read-only repository mount through a symlink into a writable one",
			mounts:  []Mount{{Source: "data", Target: "/a", ReadOnly: rw}, {Source: "linked", Target: "/b"}},
			check:   1,
			wantErr: `"linked" overlaps the source "data" of mounts[0]`,
		},
		{
			name:    "checked from the other side too",
			mounts:  []Mount{{Source: "data", Target: "/a", ReadOnly: rw}, {Source: "linked", Target: "/b"}},
			check:   0,
			wantErr: `"data" overlaps the source "linked" of mounts[1]`,
		},
		{
			name:   "writable mount through a symlink into a read-only one is fine",
			mounts: []Mount{{Source: "data", Target: "/a"}, {Source: "linked", Target: "/b", ReadOnly: rw}},
			check:  1,
		},
		{
			name:   "read-only mount around a writable one is fine",
			mounts: []Mount{{Source: "data", Target: "/a"}, {Source: "linked", Target: "/b", ReadOnly: rw}},
			check:  0,
		},
		{
			name:    "same directory through a symlink, one writable",
			mounts:  []Mount{{Source: "data/sub", Target: "/a"}, {Source: "linked", Target: "/b", ReadOnly: rw}},
			check:   1,
			wantErr: `"linked" overlaps the source "data/sub" of mounts[0]`,
		},
		{
			name: "override mount inside a writable repository mount",
			mounts: []Mount{
				{Source: "data", Target: "/a", ReadOnly: rw},
				{Source: filepath.Join(ws, "data", "sub"), Target: "/b", Host: true},
			},
			check:   1,
			wantErr: "of mounts[0]",
		},
		{
			name: "writable override mounts nested",
			mounts: []Mount{
				{Source: filepath.Join(parent, "host"), Target: "/a", Host: true, ReadOnly: rw},
				{Source: filepath.Join(parent, "host", "inner"), Target: "/b", Host: true},
			},
			check:   0,
			wantErr: "of override mounts[1]",
		},
		{
			name:    "source not created yet below a writable one",
			mounts:  []Mount{{Source: "data/new", Target: "/a"}, {Source: "data", Target: "/b", ReadOnly: rw}},
			check:   1,
			wantErr: `"data" overlaps the source "data/new" of mounts[0]`,
		},
		{
			name:   "read-only overlaps are fine",
			mounts: []Mount{{Source: "data", Target: "/a"}, {Source: "linked", Target: "/b"}},
			check:  1,
		},
		{
			name:   "writable siblings are fine",
			mounts: []Mount{{Source: "data", Target: "/a", ReadOnly: rw}, {Source: "other", Target: "/b", ReadOnly: rw}},
			check:  1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{Mounts: tt.mounts}
			_, err := cfg.MountSource(ws, tt.mounts[tt.check], nil)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestProtectedAncestor(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".git", "hooks"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "src"), 0o755))
	// An alias of .git under another name, as a case-insensitive filesystem (.GIT) or a bind
	// mount would show it. The paths are passed unresolved, so only identity can tell.
	require.NoError(t, os.Symlink(".git", filepath.Join(root, "alias")))
	gitDir := filepath.Join(root, ".git")
	missing := filepath.Join(root, ".kastl")

	tests := []struct {
		name string
		path string
		want string
	}{
		{name: "the directory itself", path: gitDir, want: gitDir},
		{name: "below it", path: filepath.Join(gitDir, "hooks"), want: gitDir},
		{name: "through another name", path: filepath.Join(root, "alias", "hooks"), want: gitDir},
		{name: "unrelated", path: filepath.Join(root, "src")},
		{name: "missing path", path: filepath.Join(root, "src", "new")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := protectedAncestor(tt.path, missing, gitDir)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	t.Run("unreadable protected directory", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores permissions")
		}
		locked := filepath.Join(t.TempDir(), "locked")
		require.NoError(t, os.MkdirAll(locked, 0o755))
		require.NoError(t, os.Chmod(locked, 0o000))
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) }) // Let TempDir clean up.
		_, err := protectedAncestor(root, filepath.Join(locked, ".git"))
		require.ErrorContains(t, err, "stat")
	})
}

func TestSameOrNested(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "a", "b"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "c"), 0o755))
	require.NoError(t, os.Symlink("a", filepath.Join(root, "alias")))

	tests := []struct {
		name string
		a, b string
		want bool
	}{
		{name: "same", a: filepath.Join(root, "a"), b: filepath.Join(root, "a"), want: true},
		{name: "nested", a: filepath.Join(root, "a", "b"), b: filepath.Join(root, "a"), want: true},
		{name: "nested the other way", a: filepath.Join(root, "a"), b: filepath.Join(root, "a", "b"), want: true},
		{name: "by identity", a: filepath.Join(root, "alias", "b"), b: filepath.Join(root, "a"), want: true},
		{name: "siblings", a: filepath.Join(root, "a"), b: filepath.Join(root, "c")},
		{name: "common prefix only", a: filepath.Join(root, "a"), b: filepath.Join(root, "ab")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := sameOrNested(tt.a, tt.b)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestMountSourceProtectedByIdentity checks that sources reaching the workspace's .git or
// .kastl under another name are refused, as on a case-insensitive filesystem (.GIT) or through
// a bind mount. Symlinked workspace directories stand in for such aliases here.
func TestMountSourceProtectedByIdentity(t *testing.T) {
	ws := t.TempDir()
	for _, dir := range []string{"git-store/hooks", "kastl-store"} {
		require.NoError(t, os.MkdirAll(filepath.Join(ws, dir), 0o755))
	}
	require.NoError(t, os.Symlink("git-store", filepath.Join(ws, ".git")))
	require.NoError(t, os.Symlink("kastl-store", filepath.Join(ws, Dir)))

	readWrite := false
	tests := []struct {
		name  string
		mount Mount
	}{
		{name: "repository mount in .git", mount: Mount{Source: "git-store/hooks", Target: "/a"}},
		{name: "writable repository mount of .kastl", mount: Mount{Source: "kastl-store", Target: "/a", ReadOnly: &readWrite}},
		{name: "override mount in .git", mount: Mount{Source: filepath.Join(ws, "git-store", "hooks"), Target: "/a", Host: true}},
		{name: "override mount of .kastl", mount: Mount{Source: filepath.Join(ws, "kastl-store"), Target: "/a", Host: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := (&Config{}).MountSource(ws, tt.mount, nil)
			require.ErrorContains(t, err, "protected directory")
		})
	}
}

func TestMountSourceRepoMountNotKastlDir(t *testing.T) {
	// A project folder that contains kastl's own directories (a project at $HOME).
	ws := t.TempDir()
	devDir := filepath.Join(ws, ".config", "kastl")
	require.NoError(t, os.MkdirAll(filepath.Join(devDir, "vms"), 0o755))
	kastlDirs := []string{devDir}
	readWrite := false

	for _, source := range []string{".config", ".config/kastl", ".config/kastl/vms"} {
		_, err := (&Config{}).MountSource(ws, Mount{Source: source, Target: "x", ReadOnly: &readWrite}, kastlDirs)
		assert.ErrorContains(t, err, "kastl's own directory", source)
	}
	_, err := (&Config{}).MountSource(ws, Mount{Source: "build", Target: "x", ReadOnly: &readWrite}, kastlDirs)
	assert.NoError(t, err)
}

func TestOutsideKastlDirs(t *testing.T) {
	home := t.TempDir()
	kastlDir := filepath.Join(home, ".local", "share", "kastl")
	require.NoError(t, os.MkdirAll(filepath.Join(kastlDir, "vms"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(home, "docs"), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(kastlDir, "vms"), filepath.Join(home, "docs", "alias")))
	kastlDirs := []string{kastlDir, filepath.Join(home, "missing", "kastl")}

	tests := []struct {
		path string
		want string // Error, or "" for the resolved path.
	}{
		{path: home, want: "kastl's own directory"},                                 // Contains it.
		{path: kastlDir, want: "kastl's own directory"},                             // Is it.
		{path: filepath.Join(kastlDir, "vms"), want: "kastl's own directory"},       // Lies in it.
		{path: filepath.Join(home, "docs", "alias"), want: "kastl's own directory"}, // Through a symlink.
		{path: filepath.Join(home, "missing"), want: "no such file"},
		{path: filepath.Join(home, "docs")},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			got, err := OutsideKastlDirs(tt.path, kastlDirs)
			if tt.want != "" {
				assert.ErrorContains(t, err, tt.want)
				return
			}
			require.NoError(t, err)
			want, err := filepath.EvalSymlinks(tt.path)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

func TestRuntimeMountSource(t *testing.T) {
	base := t.TempDir()
	ws := filepath.Join(base, "proj")
	kastlDir := filepath.Join(base, "kastl")
	for _, dir := range []string{ws + "/.git", ws + "/.kastl", ws + "/out/sub", ws + "/docs", base + "/refs", base + "/other/.git", kastlDir} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	writable := []string{filepath.Join(ws, "out")}

	tests := []struct {
		source string
		want   string // Error, or "" for success.
	}{
		{source: base + "/refs"},
		{source: ws + "/docs"},    // Inside the project is fine, read-only.
		{source: base + "/other"}, // Containing a repository is fine, read-only.
		{source: "refs", want: "not an absolute path"},
		{source: ws, want: "project folder"},
		{source: base, want: "project folder"},
		{source: ws + "/.git", want: "protected directory"},
		{source: ws + "/.kastl", want: "protected directory"},
		{source: base + "/other/.git", want: ".git"},
		{source: kastlDir, want: "kastl's own directory"},
		{source: ws + "/out", want: "writable mount"},
		{source: ws + "/out/sub", want: "writable mount"},
		{source: base + "/missing", want: "no such file"},
	}
	for _, tt := range tests {
		t.Run(tt.source, func(t *testing.T) {
			got, err := RuntimeMountSource(ws, tt.source, []string{kastlDir}, writable)
			if tt.want != "" {
				assert.ErrorContains(t, err, tt.want)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.source, got)
		})
	}
}
