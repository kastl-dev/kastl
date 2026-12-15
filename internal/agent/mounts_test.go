package agent

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/seed"
)

// newHomeTree creates a small /home-like tree with a file, a directory and a symlink.
func newHomeTree(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(src, "dev", ".config"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "dev", ".bashrc"), []byte("rc"), 0o644))
	require.NoError(t, os.Symlink(".bashrc", filepath.Join(src, "dev", ".profile")))
	return src
}

func TestInitDataDisk(t *testing.T) {
	tests := []struct {
		name string
		// prepare simulates the state left behind by an interrupted earlier run.
		prepare func(t *testing.T, dst string)
	}{
		{
			name:    "fresh disk",
			prepare: func(*testing.T, string) {},
		},
		{
			name: "interrupted copy",
			prepare: func(t *testing.T, dst string) {
				partial := filepath.Join(dst, dataInitTemp, "dev")
				require.NoError(t, os.MkdirAll(partial, 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(partial, ".bashrc"), []byte("partial"), 0o600))
			},
		},
		{
			name: "interrupted move",
			prepare: func(t *testing.T, dst string) {
				tmp := filepath.Join(dst, dataInitTemp)
				require.NoError(t, os.MkdirAll(filepath.Join(dst, "dev"), 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(dst, "dev", ".bashrc"), []byte("rc"), 0o644))
				require.NoError(t, os.MkdirAll(filepath.Join(tmp, "other"), 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(tmp, dataInitComplete), nil, 0o600))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := newHomeTree(t)
			dst := t.TempDir()
			tt.prepare(t, dst)

			err := initDataDisk(src, dst)
			require.NoError(t, err)

			data, err := os.ReadFile(filepath.Join(dst, "dev", ".bashrc"))
			require.NoError(t, err)
			assert.Equal(t, "rc", string(data))
			assert.FileExists(t, filepath.Join(dst, dataInitMarker))
			assert.NoDirExists(t, filepath.Join(dst, dataInitTemp))
		})
	}
}

func TestInitDataDiskResumedMoveKeepsRemainingEntries(t *testing.T) {
	dst := t.TempDir()
	tmp := filepath.Join(dst, dataInitTemp)
	require.NoError(t, os.MkdirAll(filepath.Join(tmp, "other"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(tmp, dataInitComplete), nil, 0o600))

	err := initDataDisk(t.TempDir(), dst)
	require.NoError(t, err)
	assert.DirExists(t, filepath.Join(dst, "other"), "entries of a complete copy are moved, not copied again")
}

func TestInitDataDiskMissingSource(t *testing.T) {
	dst := t.TempDir()
	err := initDataDisk(filepath.Join(t.TempDir(), "missing"), dst)
	require.NoError(t, err)
	assert.FileExists(t, filepath.Join(dst, dataInitMarker))
}

func TestMountsBelow(t *testing.T) {
	mountinfo := `22 1 254:0 / / rw,relatime - ext4 /dev/vda rw
30 22 254:16 / /home rw,noatime - ext4 /dev/vdb rw
31 30 0:40 / /home/dev/.claude rw - virtiofs t0 rw
32 31 0:41 / /home/dev/.claude/sub\040dir rw - virtiofs t1 rw
33 30 0:42 / /home/dev/cache rw - virtiofs t2 rw
34 22 0:43 / /homework rw - tmpfs tmpfs rw
35 22 0:25 / /sys/fs/cgroup rw - cgroup2 cgroup2 rw
`
	points := parseMountPoints(mountinfo)
	assert.Contains(t, points, "/home/dev/.claude/sub dir")

	got := mountsBelow(points, "/home")
	assert.Equal(t, []string{"/home/dev/.claude/sub dir", "/home/dev/.claude", "/home/dev/cache"}, got)
}

func TestShutdownTargets(t *testing.T) {
	tests := []struct {
		name   string
		points []string
		want   []string
	}{
		{
			name:   "running system",
			points: []string{"/", "/home", "/home/dev/cache", "/sys/fs/cgroup"},
			want:   []string{"/home/dev/cache", "/home", "/sys/fs/cgroup"},
		},
		{
			name:   "data disk left at its temporary mount point",
			points: []string{"/", "/run", dataMountTemp, "/sys/fs/cgroup"},
			want:   []string{dataMountTemp, "/home", "/sys/fs/cgroup"},
		},
		{
			name: "no mounts",
			want: []string{"/home", "/sys/fs/cgroup"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, shutdownTargets(tt.points))
		})
	}
}

func TestUnmountAll(t *testing.T) {
	type call struct {
		target string
		flags  int
	}
	tests := []struct {
		name      string
		errs      map[call]error
		wantCalls []call
	}{
		{
			name:      "unmounted",
			wantCalls: []call{{"/a", 0}, {"/b", 0}},
		},
		{
			name:      "busy target is detached",
			errs:      map[call]error{{"/a", 0}: unix.EBUSY},
			wantCalls: []call{{"/a", 0}, {"/a", unix.MNT_DETACH}, {"/b", 0}},
		},
		{
			name:      "failed detach does not stop the others",
			errs:      map[call]error{{"/a", 0}: unix.EBUSY, {"/a", unix.MNT_DETACH}: unix.EPERM},
			wantCalls: []call{{"/a", 0}, {"/a", unix.MNT_DETACH}, {"/b", 0}},
		},
		{
			name:      "not mounted or missing",
			errs:      map[call]error{{"/a", 0}: unix.EINVAL, {"/b", 0}: unix.ENOENT},
			wantCalls: []call{{"/a", 0}, {"/b", 0}},
		},
		{
			name:      "other errors are not retried",
			errs:      map[call]error{{"/a", 0}: unix.EPERM},
			wantCalls: []call{{"/a", 0}, {"/b", 0}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls []call
			unmount := func(target string, flags int) error {
				c := call{target, flags}
				calls = append(calls, c)
				return tt.errs[c]
			}
			unmountAll(slog.New(slog.NewTextHandler(io.Discard, nil)), []string{"/a", "/b"}, unmount)
			assert.Equal(t, tt.wantCalls, calls)
		})
	}
}

func TestUnescapeMountinfo(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{input: "/plain", want: "/plain"},
		{input: `/a\040b`, want: "/a b"},
		{input: `/tab\011x`, want: "/tab\tx"},
		{input: `/back\134slash`, want: `/back\slash`},
		{input: `/trailing\04`, want: `/trailing\04`},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			assert.Equal(t, tt.want, unescapeMountinfo(tt.input))
		})
	}
}

func TestPrepareMountPoint(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()

	tests := []struct {
		name    string
		mount   func(root string) seed.Mount
		prepare func(t *testing.T, home string)
		want    func(root, home string) string
		wantErr string
	}{
		{
			name:  "absolute target",
			mount: func(root string) seed.Mount { return seed.Mount{Target: filepath.Join(root, "srv", "data")} },
			want:  func(root, _ string) string { return filepath.Join(root, "srv", "data") },
		},
		{
			name:  "home target creates missing directories",
			mount: func(string) seed.Mount { return seed.Mount{HomeTarget: "src/proj/bin"} },
			want:  func(_, home string) string { return filepath.Join(home, "src", "proj", "bin") },
		},
		{
			name:  "home target below existing repository",
			mount: func(string) seed.Mount { return seed.Mount{HomeTarget: "src/proj/bin"} },
			prepare: func(t *testing.T, home string) {
				require.NoError(t, os.MkdirAll(filepath.Join(home, "src", "proj", ".git"), 0o755))
			},
			want: func(_, home string) string { return filepath.Join(home, "src", "proj", "bin") },
		},
		{
			name:    "relative target",
			mount:   func(string) seed.Mount { return seed.Mount{Target: "bin"} },
			wantErr: "not absolute",
		},
		{
			name:    "escaping home target",
			mount:   func(string) seed.Mount { return seed.Mount{HomeTarget: "../other/bin"} },
			wantErr: "leaves the home directory",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			home := filepath.Join(root, "home", "dev")
			require.NoError(t, os.MkdirAll(home, 0o755))
			if tt.prepare != nil {
				tt.prepare(t, home)
			}
			user := &guestUser{Name: "dev", UID: uid, GID: gid, Home: home}

			got, fd, err := prepareMountPoint(tt.mount(root), user)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Equal(t, -1, fd)
				return
			}
			require.NoError(t, err)
			defer func() {
				_ = unix.Close(fd) // O_PATH descriptor.
			}()
			assert.Equal(t, tt.want(root, home), got)
			assert.DirExists(t, got)
			assertSameFile(t, got, fd)
		})
	}
}

// assertSameFile asserts that the descriptor fd refers to the file at path.
func assertSameFile(t *testing.T, path string, fd int) {
	t.Helper()
	var byPath, byFd unix.Stat_t
	require.NoError(t, unix.Stat(path, &byPath))
	require.NoError(t, unix.Fstat(fd, &byFd))
	assert.Equal(t, byPath.Dev, byFd.Dev)
	assert.Equal(t, byPath.Ino, byFd.Ino)
}

func TestPrepareMountPointRelativeHome(t *testing.T) {
	user := &guestUser{Name: "dev", Home: "home/dev"}
	_, _, err := prepareMountPoint(seed.Mount{HomeTarget: "bin"}, user)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not absolute")
}

func TestOpenDirOwned(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()

	tests := []struct {
		name    string
		rel     string
		prepare func(t *testing.T, home, outside string)
		wantErr string
	}{
		{name: "creates missing directories", rel: "src/proj/bin"},
		{name: "single component", rel: "bin"},
		{
			name: "existing directories",
			rel:  "src/proj",
			prepare: func(t *testing.T, home, _ string) {
				require.NoError(t, os.MkdirAll(filepath.Join(home, "src", "proj"), 0o700))
			},
		},
		{
			name: "symlink in the middle",
			rel:  "src/proj/bin",
			prepare: func(t *testing.T, home, outside string) {
				require.NoError(t, os.Symlink(outside, filepath.Join(home, "src")))
			},
			wantErr: "too many levels of symbolic links",
		},
		{
			name: "symlink as last component",
			rel:  "src/bin",
			prepare: func(t *testing.T, home, outside string) {
				require.NoError(t, os.Mkdir(filepath.Join(home, "src"), 0o755))
				require.NoError(t, os.Symlink(outside, filepath.Join(home, "src", "bin")))
			},
			wantErr: "too many levels of symbolic links",
		},
		{
			name: "relative symlink",
			rel:  "src/bin",
			prepare: func(t *testing.T, home, _ string) {
				require.NoError(t, os.Mkdir(filepath.Join(home, "other"), 0o755))
				require.NoError(t, os.Symlink("other", filepath.Join(home, "src")))
			},
			wantErr: "too many levels of symbolic links",
		},
		{
			name: "file component",
			rel:  "src/bin",
			prepare: func(t *testing.T, home, _ string) {
				require.NoError(t, os.WriteFile(filepath.Join(home, "src"), nil, 0o644))
			},
			wantErr: "not a directory",
		},
		{name: "leaves base", rel: "../outside", wantErr: "leaves"},
		{name: "absolute", rel: "/etc", wantErr: "leaves"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			home := filepath.Join(root, "home")
			outside := filepath.Join(root, "outside")
			require.NoError(t, os.Mkdir(home, 0o755))
			require.NoError(t, os.Mkdir(outside, 0o755))
			if tt.prepare != nil {
				tt.prepare(t, home, outside)
			}

			fd, err := openDirOwned(home, tt.rel, uid, gid)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Equal(t, -1, fd)
				entries, err := os.ReadDir(outside)
				require.NoError(t, err)
				assert.Empty(t, entries, "nothing created outside the base")
				return
			}
			require.NoError(t, err)
			defer func() {
				_ = unix.Close(fd) // O_PATH descriptor.
			}()
			assertSameFile(t, filepath.Join(home, tt.rel), fd)

			var st unix.Stat_t
			require.NoError(t, unix.Fstat(fd, &st))
			assert.Equal(t, uint32(uid), st.Uid)
			assert.Equal(t, uint32(gid), st.Gid)
		})
	}
}

func TestOpenDirOwnedMissingBase(t *testing.T) {
	_, err := openDirOwned(filepath.Join(t.TempDir(), "missing"), "bin", os.Getuid(), os.Getgid())
	require.Error(t, err)
	assert.ErrorIs(t, err, unix.ENOENT)
}

func TestProcFdPath(t *testing.T) {
	assert.Equal(t, "/proc/self/fd/7", procFdPath(7))
}

func TestInitDataDiskIgnoresPlantedSymlinks(t *testing.T) {
	dst := t.TempDir()
	elsewhere := t.TempDir()
	// The login user prepared a "complete" copy elsewhere and links the temporary name to it,
	// and links the marker to a file root would create.
	require.NoError(t, os.MkdirAll(filepath.Join(elsewhere, "evil"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(elsewhere, dataInitComplete), nil, 0o600))
	require.NoError(t, os.Symlink(elsewhere, filepath.Join(dst, dataInitTemp)))
	target := filepath.Join(elsewhere, "nologin")
	require.NoError(t, os.Symlink(target, filepath.Join(dst, dataInitMarker)))

	src := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(src, "dev"), 0o755))
	require.NoError(t, initDataDisk(src, dst))

	assert.DirExists(t, filepath.Join(dst, "dev"), "copied from the image")
	assert.NoDirExists(t, filepath.Join(dst, "evil"), "nothing taken from the planted directory")
	assert.DirExists(t, filepath.Join(elsewhere, "evil"), "and nothing deleted there")
	assert.NoFileExists(t, target, "no file created through the symlinked marker")
	info, err := os.Lstat(filepath.Join(dst, dataInitMarker))
	require.NoError(t, err)
	assert.True(t, info.Mode().IsRegular())
}

func TestPrepareMountPointAbsoluteTargetRefusesSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "outside")
	require.NoError(t, os.Mkdir(outside, 0o755))
	// The login user replaced a directory on the way to the target with a symlink.
	require.NoError(t, os.Mkdir(filepath.Join(root, "var"), 0o755))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "var", "cache")))
	user := &guestUser{Name: "dev", UID: os.Getuid(), GID: os.Getgid(), Home: filepath.Join(root, "home", "dev")}

	_, fd, err := prepareMountPoint(seed.Mount{Target: filepath.Join(root, "var", "cache", "x")}, user)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "too many levels of symbolic links")
	assert.Equal(t, -1, fd)
	entries, err := os.ReadDir(outside)
	require.NoError(t, err)
	assert.Empty(t, entries, "nothing created through the symlink")
}

func TestCheckShareTarget(t *testing.T) {
	tests := []struct {
		name    string
		mount   seed.Mount
		home    string
		repoDir string
		wantErr string
	}{
		{name: "in the repository", mount: seed.Mount{HomeTarget: "src/proj/bin"}, home: "/home/dev", repoDir: "/home/dev/src/proj"},
		{name: "elsewhere", mount: seed.Mount{Target: "/srv/data"}, home: "/home/dev", repoDir: "/home/dev/src/proj"},
		{name: "beside the repository", mount: seed.Mount{Target: "/home/dev/cache"}, home: "/home/dev", repoDir: "/home/dev/src/proj"},
		{name: "repository unknown", mount: seed.Mount{Target: "/workspace/src/proj"}, home: "/workspace"},
		{name: "a .git file name prefix", mount: seed.Mount{HomeTarget: "src/proj/.github"}, home: "/home/dev", repoDir: "/home/dev/src/proj"},
		// Homes outside /home are unknown to the host's config validation.
		{name: "home itself", mount: seed.Mount{Target: "/workspace"}, home: "/workspace", repoDir: "/workspace/src/proj", wantErr: "hide the home directory"},
		{name: "above home", mount: seed.Mount{Target: "/opt"}, home: "/opt/dev", wantErr: "hide the home directory"},
		{name: "repository parent", mount: seed.Mount{Target: "/workspace/src"}, home: "/workspace", repoDir: "/workspace/src/proj", wantErr: "hide the repository copy"},
		{name: "repository itself", mount: seed.Mount{Target: "/workspace/src/proj/"}, home: "/workspace", repoDir: "/workspace/src/proj", wantErr: "hide the repository copy"},
		{name: "repository .git", mount: seed.Mount{Target: "/workspace/src/proj/.git/hooks"}, home: "/workspace", repoDir: "/workspace/src/proj", wantErr: "repository's .git directory"},
		{name: "repository .kastl", mount: seed.Mount{Target: "/workspace/src/proj/.kastl"}, home: "/workspace", repoDir: "/workspace/src/proj", wantErr: "repository's .kastl directory"},
		{name: "runtime mounts", mount: seed.Mount{Target: "/mnt/host"}, home: "/home/dev", wantErr: "where 'kastl mount' mounts"},
		{name: "a runtime mount", mount: seed.Mount{Target: "/mnt/host/docs"}, home: "/home/dev", wantErr: "where 'kastl mount' mounts"},
		{name: "above runtime mounts", mount: seed.Mount{Target: "/mnt"}, home: "/home/dev", wantErr: "where 'kastl mount' mounts"},
		{name: "beside runtime mounts", mount: seed.Mount{Target: "/mnt/data"}, home: "/home/dev"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkShareTarget(tt.mount, tt.home, tt.repoDir)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestE2fsckKilledError(t *testing.T) {
	err := error(e2fsckKilledError{signal: unix.SIGSEGV})
	var killed e2fsckKilledError
	require.ErrorAs(t, err, &killed)
	assert.Equal(t, unix.SIGSEGV, killed.signal)
	assert.Contains(t, err.Error(), "e2fsck killed by segmentation fault")
}
