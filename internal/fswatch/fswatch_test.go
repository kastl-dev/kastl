package fswatch

import (
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/desertbit/closer/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestCoalesce(t *testing.T) {
	var (
		create = Event{Path: "a", Mask: unix.IN_CREATE}
		modify = Event{Path: "a", Mask: unix.IN_MODIFY}
		del    = Event{Path: "a", Mask: unix.IN_DELETE}
		other  = Event{Path: "dir/b", Mask: unix.IN_MODIFY}
	)

	tests := []struct {
		name      string
		events    []Event
		maxEvents int
		want      []Event
	}{
		{
			name:      "empty",
			events:    nil,
			maxEvents: 10,
			want:      []Event{},
		},
		{
			name:      "repeated modifications collapse",
			events:    []Event{modify, modify, other, modify},
			maxEvents: 10,
			want:      []Event{other, modify},
		},
		{
			name:      "last occurrence wins",
			events:    []Event{create, del, create},
			maxEvents: 10,
			want:      []Event{del, create},
		},
		{
			name:      "rename pairs differ by cookie",
			events:    []Event{{Path: "a", Mask: unix.IN_MOVED_FROM, Cookie: 1}, {Path: "a", Mask: unix.IN_MOVED_FROM, Cookie: 2}},
			maxEvents: 10,
			want:      []Event{{Path: "a", Mask: unix.IN_MOVED_FROM, Cookie: 1}, {Path: "a", Mask: unix.IN_MOVED_FROM, Cookie: 2}},
		},
		{
			name:      "too many become directory rescans",
			events:    []Event{create, other, {Path: "dir/c", Mask: unix.IN_CREATE}},
			maxEvents: 2,
			want:      []Event{{Path: "", Mask: Rescan}, {Path: "dir", Mask: Rescan}},
		},
		{
			name:      "too many directories become a root rescan",
			events:    []Event{create, other, {Path: "x/c", Mask: unix.IN_CREATE}},
			maxEvents: 2,
			want:      []Event{{Path: "", Mask: Rescan}},
		},
		{
			name:      "rescans keep their directory",
			events:    []Event{{Path: "dir", Mask: Rescan}, other, {Path: "x/c", Mask: unix.IN_CREATE}},
			maxEvents: 2,
			want:      []Event{{Path: "dir", Mask: Rescan}, {Path: "x", Mask: Rescan}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, Coalesce(tt.events, tt.maxEvents))
		})
	}
}

func TestSplit(t *testing.T) {
	tests := []struct {
		path     string
		wantDir  string
		wantName string
	}{
		{path: "a", wantDir: "", wantName: "a"},
		{path: "dir/a", wantDir: "dir", wantName: "a"},
		{path: "x/y/z", wantDir: "x/y", wantName: "z"},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			dir, name := Split(tt.path)
			assert.Equal(t, tt.wantDir, dir)
			assert.Equal(t, tt.wantName, name)
		})
	}
}

// startTree watches root and waits until the initial walk has finished.
func startTree(t *testing.T, root string) *Tree {
	t.Helper()
	cl := closer.New()
	t.Cleanup(func() {
		_ = cl.Close()
	})

	tree, err := NewTree(cl, root, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)

	// The walk runs in the background: rewrite a marker until its change is reported.
	marker := filepath.Join(root, ".walked")
	deadline := time.Now().Add(5 * time.Second)
	for {
		require.NoError(t, os.WriteFile(marker, nil, 0o600))
		if hasEvent(tree, Event{Path: ".walked", Mask: unix.IN_CLOSE_WRITE}, 100*time.Millisecond) {
			break
		}
		require.True(t, time.Now().Before(deadline), "initial walk did not finish")
	}
	return tree
}

// hasEvent reads events of tree for up to timeout and reports whether want arrived.
func hasEvent(tree *Tree, want Event, timeout time.Duration) bool {
	expired := time.After(timeout)
	for {
		select {
		case batch := <-tree.Events():
			for _, ev := range batch {
				if ev == want {
					return true
				}
			}
		case <-expired:
			return false
		}
	}
}

// waitFor reads events of tree until want arrives.
func waitFor(t *testing.T, tree *Tree, want Event) {
	t.Helper()
	waitForMatch(t, tree, fmt.Sprintf("%+v", want), func(ev Event) bool {
		return ev == want
	})
}

// waitForMatch reads events of tree until one satisfies match.
func waitForMatch(t *testing.T, tree *Tree, desc string, match func(Event) bool) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case batch, ok := <-tree.Events():
			require.True(t, ok, "tree stopped before %s", desc)
			for _, ev := range batch {
				if match(ev) {
					return
				}
			}
		case <-timeout:
			require.FailNow(t, "event not reported: "+desc)
		}
	}
}

func TestTreeReportsChanges(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "existing", "deep"), 0o755))
	tree := startTree(t, root)

	tests := []struct {
		name   string
		change func() error
		want   Event
	}{
		{
			name: "create in root",
			change: func() error {
				return os.WriteFile(filepath.Join(root, "a"), nil, 0o600)
			},
			want: Event{Path: "a", Mask: unix.IN_CREATE},
		},
		{
			name: "modify in existing subdirectory",
			change: func() error {
				return os.WriteFile(filepath.Join(root, "existing", "deep", "f"), []byte("x"), 0o600)
			},
			want: Event{Path: "existing/deep/f", Mask: unix.IN_MODIFY},
		},
		{
			name: "directory creation",
			change: func() error {
				return os.Mkdir(filepath.Join(root, "new"), 0o755)
			},
			want: Event{Path: "new", Mask: unix.IN_CREATE | unix.IN_ISDIR},
		},
		{
			name: "file in new directory",
			change: func() error {
				return os.WriteFile(filepath.Join(root, "new", "g"), nil, 0o600)
			},
			want: Event{Path: "new/g", Mask: unix.IN_CREATE},
		},
		{
			name: "delete",
			change: func() error {
				return os.Remove(filepath.Join(root, "a"))
			},
			want: Event{Path: "a", Mask: unix.IN_DELETE},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, tt.change())
			waitFor(t, tree, tt.want)
		})
	}
}

func TestTreeFollowsMovedDirectories(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "old", "sub"), 0o755))
	tree := startTree(t, root)

	require.NoError(t, os.Rename(filepath.Join(root, "old"), filepath.Join(root, "renamed")))
	waitForMatch(t, tree, "rename", func(ev Event) bool {
		return ev.Path == "renamed" && ev.Mask == unix.IN_MOVED_TO|unix.IN_ISDIR && ev.Cookie != 0
	})

	// Changes below the moved directory carry the new path.
	require.NoError(t, os.WriteFile(filepath.Join(root, "renamed", "sub", "f"), nil, 0o600))
	waitFor(t, tree, Event{Path: "renamed/sub/f", Mask: unix.IN_CREATE})
}

func TestTreeRescansNewDirectoriesWithEntries(t *testing.T) {
	root := t.TempDir()
	tree := startTree(t, root)

	tests := []struct {
		name   string
		change func() error
		want   []Event
		absent *Event
	}{
		{
			name: "directory moved in from outside",
			change: func() error {
				outside := filepath.Join(t.TempDir(), "moved")
				err := os.MkdirAll(filepath.Join(outside, "b"), 0o755)
				if err != nil {
					return err
				}
				err = os.WriteFile(filepath.Join(outside, "b", "f"), nil, 0o600)
				if err != nil {
					return err
				}
				return os.Rename(outside, filepath.Join(root, "moved"))
			},
			want: []Event{
				{Path: "moved", Mask: unix.IN_MOVED_TO | unix.IN_ISDIR},
				{Path: "moved", Mask: Rescan},
			},
		},
		{
			name: "empty directory",
			change: func() error {
				return os.Mkdir(filepath.Join(root, "empty"), 0o755)
			},
			want:   []Event{{Path: "empty", Mask: unix.IN_CREATE | unix.IN_ISDIR}},
			absent: &Event{Path: "empty", Mask: Rescan},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, tt.change())

			// The events arrive in one batch, the Rescan right after the directory event.
			timeout := time.After(5 * time.Second)
			for {
				var batch []Event
				select {
				case batch = <-tree.Events():
				case <-timeout:
					require.FailNow(t, "directory event not reported")
				}
				idx := slices.IndexFunc(batch, func(ev Event) bool { return ev.Path == tt.want[0].Path })
				if idx < 0 {
					continue
				}
				require.GreaterOrEqual(t, len(batch), idx+len(tt.want))
				got := slices.Clone(batch[idx : idx+len(tt.want)])
				for i := range got {
					got[i].Cookie = 0 // Set by the kernel for moves.
				}
				assert.Equal(t, tt.want, got)
				if tt.absent != nil {
					assert.NotContains(t, batch, *tt.absent)
				}
				return
			}
		})
	}
}

func TestTreeStopsOnClose(t *testing.T) {
	cl := closer.New()
	tree, err := NewTree(cl, t.TempDir(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)

	require.NoError(t, cl.Close())
	select {
	case _, ok := <-tree.Events():
		assert.False(t, ok)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "events channel not closed")
	}
}

// newIdleTree returns a tree without its read routine, so a test can call its methods.
func newIdleTree(t *testing.T, root string) *Tree {
	t.Helper()
	rootFD, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	require.NoError(t, err)
	tree := &Tree{
		root:        root,
		rootFD:      rootFD,
		logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		file:        os.NewFile(uintptr(fd), "inotify"),
		watches:     map[int32]string{},
		dirs:        map[string]int32{},
		unwatchable: map[string]bool{},
		maxWatches:  defaultMaxWatches,
	}
	t.Cleanup(func() {
		_ = tree.file.Close()
		_ = unix.Close(rootFD)
	})
	return tree
}

func TestTreeNeverFollowsSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(outside, ".ssh", "keys"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "a"), 0o755))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "link")))
	require.NoError(t, os.Symlink("../../"+filepath.Base(outside), filepath.Join(root, "a", "rel")))

	tree := newIdleTree(t, root)
	tree.addTree("")
	assert.ElementsMatch(t, []string{"", "a"}, slices.Collect(maps.Keys(tree.dirs)), "symlinks are not walked")

	// The guest swapped a watched directory for a symlink before its event was handled:
	// the event names a directory below the symlink.
	require.NoError(t, os.Rename(filepath.Join(root, "a"), filepath.Join(root, "a2")))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "a")))
	assert.False(t, tree.addTree("a/.ssh"))
	assert.False(t, tree.addTree("link/.ssh"))
	assert.False(t, tree.addTree("../"+filepath.Base(outside)))
	for dir := range tree.dirs {
		assert.NotContains(t, dir, ".ssh")
	}
	assert.Len(t, tree.dirs, 2)
}

func TestTreeCapsWatches(t *testing.T) {
	root := t.TempDir()
	for i := range 10 {
		require.NoError(t, os.MkdirAll(filepath.Join(root, fmt.Sprint("d", i)), 0o755))
	}
	tree := newIdleTree(t, root)
	tree.maxWatches = 4
	assert.True(t, tree.addTree(""), "the consumer must rescan what is not watched")
	assert.Len(t, tree.watches, 4)
	assert.True(t, tree.limitReported)
	assert.True(t, tree.Incomplete(), "consumers relying on complete events must know")
}

func TestTreeWatchesDirectoryMadeReadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	root := t.TempDir()
	tree := startTree(t, root)
	assert.False(t, tree.Incomplete())

	// Created unreadable, it cannot be watched; the guest makes it readable afterwards.
	locked := filepath.Join(root, "locked")
	require.NoError(t, os.Mkdir(locked, 0o000))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	waitFor(t, tree, Event{Path: "locked", Mask: unix.IN_CREATE | unix.IN_ISDIR})
	assert.True(t, tree.Incomplete(), "changes in the unreadable directory are missed")
	require.NoError(t, os.Chmod(locked, 0o755))
	waitFor(t, tree, Event{Path: "locked", Mask: unix.IN_ATTRIB | unix.IN_ISDIR})
	assert.False(t, tree.Incomplete(), "watched once readable")

	require.NoError(t, os.WriteFile(filepath.Join(locked, "f"), nil, 0o600))
	waitFor(t, tree, Event{Path: "locked/f", Mask: unix.IN_CLOSE_WRITE})
}

func TestTreeUnwatchableDirectories(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	tests := []struct {
		name string
		// change acts on the unreadable directory a (below root) and returns the event of it.
		change func(t *testing.T, root string) (name string, mask uint32)
		want   bool
	}{
		{
			name: "removed",
			change: func(t *testing.T, root string) (string, uint32) {
				require.NoError(t, os.Remove(filepath.Join(root, "a", "b")))
				require.NoError(t, os.Remove(filepath.Join(root, "a")))
				return "a", unix.IN_DELETE | unix.IN_ISDIR
			},
		},
		{
			name: "moved out",
			change: func(t *testing.T, root string) (string, uint32) {
				target := filepath.Join(t.TempDir(), "a")
				require.NoError(t, os.Rename(filepath.Join(root, "a"), target))
				t.Cleanup(func() { _ = os.Chmod(target, 0o755) })
				return "a", unix.IN_MOVED_FROM | unix.IN_ISDIR
			},
		},
		{
			name: "still unreadable",
			change: func(t *testing.T, root string) (string, uint32) {
				return "a", unix.IN_ATTRIB | unix.IN_ISDIR
			},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(root, "a", "b"), 0o755))
			require.NoError(t, os.Chmod(filepath.Join(root, "a"), 0o300))
			t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "a"), 0o755) })

			tree := newIdleTree(t, root)
			assert.True(t, tree.addTree(""))
			assert.True(t, tree.Incomplete(), "a exists but is not watched")

			name, mask := tt.change(t, root)
			tree.handle(nil, tree.dirs[""], mask, 0, name)
			assert.Equal(t, tt.want, tree.Incomplete())
		})
	}
}

func TestTreeUnreadableRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	root := t.TempDir()
	require.NoError(t, os.Chmod(root, 0o000))
	t.Cleanup(func() { _ = os.Chmod(root, 0o755) })

	tree := newIdleTree(t, root)
	assert.True(t, tree.addTree(""))
	assert.Empty(t, tree.dirs)
	assert.True(t, tree.Incomplete(), "nothing is watched")
}

func TestNewTreeAt(t *testing.T) {
	root := t.TempDir()
	fd, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	// The tree watches the opened directory, wherever its path leads later.
	moved := filepath.Join(t.TempDir(), "moved")
	require.NoError(t, os.Rename(root, moved))
	require.NoError(t, os.Mkdir(root, 0o755))

	cl := closer.New()
	t.Cleanup(func() { _ = cl.Close() })
	tree, err := NewTreeAt(cl, fd, root, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)
	assert.Eventually(t, func() bool {
		require.NoError(t, os.WriteFile(filepath.Join(moved, "f"), nil, 0o600))
		return hasEvent(tree, Event{Path: "f", Mask: unix.IN_CLOSE_WRITE}, 100*time.Millisecond)
	}, 5*time.Second, 10*time.Millisecond)

	require.NoError(t, cl.Close())
	_, err = unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	assert.ErrorIs(t, err, unix.EBADF, "the tree closes the descriptor")
}

func TestNewTreeAtFails(t *testing.T) {
	fd, err := unix.Open(t.TempDir(), unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	cl := closer.New()
	require.NoError(t, cl.Close())

	_, err = NewTreeAt(cl, fd, "closed", slog.New(slog.NewTextHandler(io.Discard, nil)))
	assert.Error(t, err)

	_, err = NewTree(closer.New(), filepath.Join(t.TempDir(), "missing"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	assert.Error(t, err)
}

func TestTreeRetriesBelowDirectoryMadeSearchable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "x", "c", "d"), 0o755))
	// Readable without search permission: x is watched, its subdirectories cannot be opened.
	require.NoError(t, os.Chmod(filepath.Join(root, "x"), 0o600))
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "x"), 0o755) })

	tree := newIdleTree(t, root)
	assert.True(t, tree.addTree(""))
	assert.Contains(t, tree.dirs, "x")
	assert.NotContains(t, tree.dirs, "x/c")
	assert.True(t, tree.Incomplete())

	// Still not searchable: nothing changes.
	batch := tree.handle(nil, tree.dirs[""], unix.IN_ATTRIB|unix.IN_ISDIR, 0, "x")
	assert.Equal(t, Event{Path: "x", Mask: unix.IN_ATTRIB | unix.IN_ISDIR}, batch[0])
	assert.True(t, tree.Incomplete())

	require.NoError(t, os.Chmod(filepath.Join(root, "x"), 0o700))
	batch = tree.handle(nil, tree.dirs[""], unix.IN_ATTRIB|unix.IN_ISDIR, 0, "x")
	assert.Equal(t, []Event{
		{Path: "x", Mask: unix.IN_ATTRIB | unix.IN_ISDIR},
		{Path: "x", Mask: Rescan}, // Entries below x may have been missed.
	}, batch)
	assert.Contains(t, tree.dirs, "x/c")
	assert.Contains(t, tree.dirs, "x/c/d")
	assert.False(t, tree.Incomplete(), "watched once reachable")
}

func TestTreeSkipsTooDeepDirectories(t *testing.T) {
	root := t.TempDir()
	// Deeper than PATH_MAX (4096 bytes), built relative to descriptors as the guest can.
	fd, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	const depth = 2100
	for range depth {
		require.NoError(t, unix.Mkdirat(fd, "d", 0o755))
		next, err := unix.Openat(fd, "d", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		require.NoError(t, err)
		require.NoError(t, unix.Close(fd))
		fd = next
	}
	require.NoError(t, unix.Close(fd))

	tree := newIdleTree(t, root)
	tree.maxWatches = 1 << 20
	assert.True(t, tree.addTree(""))
	assert.False(t, tree.Incomplete(), "no program on the host can use directories beyond PATH_MAX")
	assert.Empty(t, tree.unwatchable)
	assert.Len(t, tree.dirs, MaxDirPath/2+1, "every directory up to the bound is watched")
	for dir := range tree.dirs {
		assert.Less(t, len(dir), MaxDirPath)
	}
}

func TestTreeLogsOverflowsRarely(t *testing.T) {
	root := t.TempDir()
	var logs strings.Builder
	tree := newIdleTree(t, root)
	tree.logger = slog.New(slog.NewTextHandler(&logs, nil))
	for range 100 {
		batch := tree.handle(nil, 0, unix.IN_Q_OVERFLOW, 0, "")
		assert.Equal(t, []Event{{Path: "", Mask: Rescan}}, batch)
	}
	assert.Equal(t, 1, strings.Count(logs.String(), "overflowed"), "the guest decides how often")

	tree.lastOverflowLog = time.Now().Add(-overflowLogInterval)
	tree.handle(nil, 0, unix.IN_Q_OVERFLOW, 0, "")
	assert.Equal(t, 2, strings.Count(logs.String(), "overflowed"))
	assert.Contains(t, logs.String(), "times=100", "counts the ones not logged")
}

func TestTreeReady(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "a", "b"), 0o755))
	cl := closer.New()
	t.Cleanup(func() { _ = cl.Close() })
	tree, err := NewTree(cl, root, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)

	select {
	case <-tree.Ready():
	case <-time.After(5 * time.Second):
		require.FailNow(t, "initial walk not reported as finished")
	}
	// Every directory is watched once ready.
	require.NoError(t, os.WriteFile(filepath.Join(root, "a", "b", "f"), nil, 0o600))
	waitFor(t, tree, Event{Path: "a/b/f", Mask: unix.IN_CLOSE_WRITE})
}
