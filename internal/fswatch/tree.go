package fswatch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/desertbit/closer/v4"
	"golang.org/x/sys/unix"
)

const (
	// watchMask is the inotify mask of every watched directory.
	watchMask = Events | unix.IN_ONLYDIR | unix.IN_EXCL_UNLINK
	// readBufferSize holds many events per read; a single event is at most
	// unix.SizeofInotifyEvent + NAME_MAX + 1 bytes.
	readBufferSize = 64 << 10
	// eventQueueSize is the number of read batches buffered for the consumer.
	eventQueueSize = 64
	// defaultMaxWatches caps the inotify watches of one tree if the host limit is unknown.
	defaultMaxWatches = 8192
	// readDirChunk is how many directory entries are read at once.
	readDirChunk = 1024
	// overflowLogInterval bounds how often a lost event queue is logged: the guest can
	// cause it as often as it likes on a writable share.
	overflowLogInterval = time.Minute

	// MaxDirPath is the length (bytes) of a path relative to the root from which on a
	// directory is not watched: its absolute path does not fit into PATH_MAX, so no program
	// on the host can name it in a system call, Git included (see gitguard.MaxDirPath, which
	// must be the same). A directory only gets a shorter path by a rename in a watched
	// directory above it, which reports it. Such directories do not make a tree incomplete.
	MaxDirPath = unix.PathMax - 1
)

// Tree watches a directory and all its subdirectories with inotify. Directories created
// or moved into the tree are watched as they appear; if they already have entries when
// they are watched, their event is followed by a Rescan of the directory.
type Tree struct {
	closer.Closer

	root string
	// rootFD is the root directory (O_PATH), the base of every directory the tree opens.
	rootFD int
	logger *slog.Logger
	file   *os.File
	events chan []Event
	// ready is closed when the initial walk finished (see Ready).
	ready chan struct{}

	// watches maps watch descriptors to directories relative to root, dirs the reverse.
	// Only the read routine accesses them.
	watches map[int32]string
	dirs    map[string]int32
	// maxWatches caps the watches of the tree (see addTree).
	maxWatches int
	// incomplete is set once a watch limit left directories unwatched (see Incomplete).
	incomplete atomic.Bool
	// unwatchable holds the directories that exist but could not be opened (no
	// permission; the root for any reason), so they are not watched (see
	// Incomplete). unwatchableCount is its size for other goroutines. Only the read routine
	// accesses the map.
	unwatchable      map[string]bool
	unwatchableCount atomic.Int64
	// limitReported avoids repeating the warning about the inotify watch limit.
	limitReported bool
	// overflows counts lost event queues since lastOverflowLog, when one was logged last.
	overflows       int
	lastOverflowLog time.Time
}

// NewTree starts watching root. The initial walk runs in the background; changes in
// directories not yet reached are not reported. Closing the closer stops the watch.
// The tree closes cl when it stops on its own (read error), so cl should be dedicated
// to the tree, e.g. a closer.OneWay child.
func NewTree(cl closer.Closer, root string, logger *slog.Logger) (*Tree, error) {
	rootFD, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		cl.AsyncClose() // Like closer.HookWithErr on error: the closer is the tree's.
		return nil, fmt.Errorf("open %s: %w", root, err)
	}
	return NewTreeAt(cl, rootFD, root, logger)
}

// NewTreeAt is NewTree for the directory open as rootFD (e.g. O_PATH), which the tree
// takes over and closes, also if it fails. root is only used in messages. Callers that
// must not follow a symlink swapped in for root open it themselves.
func NewTreeAt(cl closer.Closer, rootFD int, root string, logger *slog.Logger) (t *Tree, err error) {
	err = closer.HookWithErr(cl, func(h closer.H) error {
		fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
		if err != nil {
			_ = unix.Close(rootFD) // Unused.
			return fmt.Errorf("create inotify instance: %w", err)
		}

		t = &Tree{
			Closer:      cl,
			root:        root,
			rootFD:      rootFD,
			logger:      logger,
			file:        os.NewFile(uintptr(fd), "inotify"), // Non-blocking: reads use the poller.
			events:      make(chan []Event, eventQueueSize),
			ready:       make(chan struct{}),
			watches:     make(map[int32]string),
			dirs:        make(map[string]int32),
			unwatchable: make(map[string]bool),
			maxWatches:  maxWatches(),
		}
		h.OnClosing(func() {
			_ = t.file.Close() // Unblocks the read routine.
		})
		// After the routine exited, also if it never ran because the closer closed first.
		h.OnClose(func() {
			close(t.events)
			_ = unix.Close(t.rootFD) // O_PATH, nothing to flush.
		})

		closer.Routine(t.Closer, t.run)
		return nil
	})
	return t, err
}

// Events returns the changes of the tree in the order of their occurrence, in batches as
// read from the kernel. The channel is closed when the tree stops. A lost event queue
// is reported as a Rescan of the root.
func (t *Tree) Events() <-chan []Event {
	return t.events
}

// Ready returns a channel that is closed when the initial walk finished: every directory
// reached is watched from then on. Entries created in a directory before its watch existed
// produce no event, so a consumer that must see every entry checks the whole tree once
// then. The channel is never closed if the tree stops before the walk (see Events).
func (t *Tree) Ready() <-chan struct{} {
	return t.ready
}

// run walks the tree and then reads events until the tree is closed.
func (t *Tree) run() error {
	t.addTree("")
	close(t.ready)

	buf := make([]byte, readBufferSize)
	for {
		n, err := t.file.Read(buf)
		if err != nil {
			if t.IsClosing() || errors.Is(err, os.ErrClosed) {
				return nil
			}
			return fmt.Errorf("read inotify events of %s: %w", t.root, err)
		}

		batch := t.parse(buf[:n])
		if len(batch) == 0 {
			continue
		}
		select {
		case t.events <- batch:
		case <-t.ClosingChan():
			return nil
		}
	}
}

// parse decodes the raw inotify events in buf, updates the watches and returns the
// reported changes.
func (t *Tree) parse(buf []byte) []Event {
	var batch []Event
	for len(buf) >= unix.SizeofInotifyEvent {
		raw := (*unix.InotifyEvent)(unsafe.Pointer(&buf[0]))
		size := unix.SizeofInotifyEvent + int(raw.Len)
		if size > len(buf) {
			break // The kernel only returns whole events.
		}
		name := string(bytes.TrimRight(buf[unix.SizeofInotifyEvent:size], "\x00"))
		buf = buf[size:]

		batch = t.handle(batch, raw.Wd, raw.Mask, raw.Cookie, name)
	}
	return batch
}

// handle processes a single inotify event and appends the resulting change to batch.
func (t *Tree) handle(batch []Event, wd int32, mask, cookie uint32, name string) []Event {
	if mask&unix.IN_Q_OVERFLOW != 0 {
		t.overflows++
		if now := time.Now(); now.Sub(t.lastOverflowLog) >= overflowLogInterval {
			t.logger.Warn("inotify event queue overflowed, rescanning", "root", t.root, "times", t.overflows)
			t.overflows = 0
			t.lastOverflowLog = now
		}
		t.addTree("") // Picks up directories created meanwhile.
		return append(batch, Event{Path: "", Mask: Rescan})
	}

	dir, ok := t.watches[wd]
	if !ok {
		return batch // Watch removed meanwhile.
	}
	if mask&unix.IN_IGNORED != 0 {
		delete(t.watches, wd)
		if t.dirs[dir] == wd {
			delete(t.dirs, dir)
		}
		return batch
	}
	if name == "" {
		return batch // Events of the watched directory itself are not subscribed.
	}

	rel := path.Join(dir, name)
	rescan := false
	if mask&unix.IN_ISDIR != 0 {
		switch {
		case mask&(unix.IN_CREATE|unix.IN_MOVED_TO) != 0:
			// Entries created before the new watches existed (mkdir -p a/b && touch a/b/f,
			// git checkout) or moved in from outside the tree produce no events.
			rescan = t.addTree(rel)
		case mask&unix.IN_MOVED_FROM != 0:
			// Moved within the tree, it is watched again on IN_MOVED_TO; moved out of
			// the tree, its watches would report wrong paths.
			t.removeTree(rel)
			t.forgetUnwatchable(rel)
		case mask&unix.IN_DELETE != 0:
			t.forgetUnwatchable(rel) // Its watch ends by itself (IN_IGNORED).
		case mask&unix.IN_ATTRIB != 0:
			// A directory that could not be watched (no permission when it appeared)
			// may have become readable: watch it now, and rescan what it holds. A watched
			// one may have become searchable, which makes the directories below it that
			// could not be opened reachable.
			_, watched := t.dirs[rel]
			if !watched {
				rescan = t.addTree(rel)
			} else {
				rescan = t.retryUnwatchable(rel)
			}
		}
	}

	events := mask & Events
	if events == 0 {
		return batch
	}
	batch = append(batch, Event{Path: rel, Mask: events | mask&unix.IN_ISDIR, Cookie: cookie})
	if rescan {
		batch = append(batch, Event{Path: rel, Mask: Rescan})
	}
	return batch
}

// addTree watches the directory rel and all directories below it. It reports whether
// the walk found any entry below rel, whose creation may have been missed.
//
// The tree belongs to the guest (writable mounts): it can replace any directory with a
// symlink at any time, also between an event and its handling. Every directory is
// therefore opened relative to the root without following symlinks (openDir), and the
// watch is added on the opened directory, never by path.
func (t *Tree) addTree(rel string) (hasEntries bool) {
	stack := []string{rel}
	for len(stack) > 0 {
		dir := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		if len(t.watches) >= t.maxWatches {
			// The guest decides how many directories a writable share has, but inotify
			// watches are shared by all programs of the host user (editors, file managers).
			if !t.limitReported {
				t.limitReported = true
				t.incomplete.Store(true)
				t.logger.Warn("too many directories, changes in further directories are not reported",
					"root", t.root, "watches", len(t.watches))
			}
			return true // Entries may exist; let the consumer rescan.
		}

		if len(dir) >= MaxDirPath {
			t.logger.Debug("directory too deep, changes are not reported", "root", t.root)
			continue
		}
		f, err := t.openDir(dir)
		if err != nil {
			// Removed meanwhile, replaced by a symlink or a file, or no permission. The root
			// itself failing means nothing is watched at all (e.g. no openat2).
			level := slog.LevelDebug
			if dir == "" {
				level = slog.LevelWarn
			}
			t.logger.Log(context.Background(), level, "open directory failed, changes are not reported",
				"root", t.root, "dir", dir, "err", err)
			unwatchable := dir == "" || !gone(err)
			// It exists but is not watched (no permission, …): changes in it are missed
			// until it becomes readable (IN_ATTRIB of it or of a directory above it) and is
			// watched.
			t.setUnwatchable(dir, unwatchable)
			if unwatchable {
				hasEntries = true // Entries may exist; let the consumer rescan.
			}
			continue
		}
		t.setUnwatchable(dir, false)
		err = t.addWatch(dir, f)
		if errors.Is(err, unix.ENOSPC) {
			_ = f.Close() // Read-only.
			if !t.limitReported {
				t.limitReported = true
				t.incomplete.Store(true)
				t.logger.Warn("inotify watch limit reached, changes in further directories are not reported "+
					"(raise fs.inotify.max_user_watches)", "root", t.root, "watches", len(t.watches))
			}
			return true // Entries may exist; let the consumer rescan.
		}
		if err != nil {
			_ = f.Close() // Read-only.
			t.logger.Debug("watch directory failed", "root", t.root, "dir", dir, "err", err)
			continue
		}

		// In chunks: a directory may hold millions of entries, only subdirectories matter.
		var subdirs []string
		for {
			entries, err := f.ReadDir(readDirChunk)
			if len(entries) > 0 {
				hasEntries = true
			}
			for _, entry := range entries {
				if entry.IsDir() { // Type from the directory entry: symlinks are not followed.
					subdirs = append(subdirs, path.Join(dir, entry.Name()))
				}
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					t.logger.Debug("read directory failed", "root", t.root, "dir", dir, "err", err)
				}
				break
			}
		}
		_ = f.Close() // Read-only.
		// Reverse order, so the stack visits the entries in directory order.
		for i := len(subdirs) - 1; i >= 0; i-- {
			stack = append(stack, subdirs[i])
		}
	}
	return hasEntries
}

// gone reports whether err of openDir means the directory is not there to watch: removed,
// replaced by a file or a symlink, or a path leaving the root.
func gone(err error) bool {
	return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) ||
		errors.Is(err, unix.ELOOP) || errors.Is(err, unix.EXDEV)
}

// openDir opens the directory rel below the root. No path component may be a symlink and
// the result must stay below the root, whatever the guest did to the tree. Mounts below
// the root are entered (no RESOLVE_NO_XDEV), like gitguard does: virtiofsd serves them to
// the guest as part of the share.
func (t *Tree) openDir(rel string) (*os.File, error) {
	if rel == "" {
		rel = "."
	}
	fd, err := unix.Openat2(t.rootFD, rel, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return nil, fmt.Errorf("open %s below %s: %w", rel, t.root, err)
	}
	return os.NewFile(uintptr(fd), path.Join(t.root, rel)), nil
}

// addWatch watches the opened directory dir (relative to the root). A directory already
// watched under another path (moved) keeps its watch descriptor, which then maps to rel.
func (t *Tree) addWatch(rel string, dir *os.File) error {
	// The magic link names the opened directory itself; inotify has no *at variant.
	// IN_DONT_FOLLOW would watch the link instead.
	link := "/proc/self/fd/" + strconv.Itoa(int(dir.Fd()))

	var (
		wd     int
		addErr error
	)
	conn, err := t.file.SyscallConn()
	if err != nil {
		return fmt.Errorf("access inotify instance: %w", err)
	}
	// Control keeps the descriptor valid even if the tree is closed concurrently.
	err = conn.Control(func(fd uintptr) {
		wd, addErr = unix.InotifyAddWatch(int(fd), link, watchMask)
	})
	if err != nil {
		return fmt.Errorf("access inotify instance: %w", err)
	}
	if addErr != nil {
		return fmt.Errorf("watch %s: %w", dir.Name(), addErr)
	}

	desc := int32(wd)
	if old, ok := t.watches[desc]; ok && old != rel && t.dirs[old] == desc {
		delete(t.dirs, old)
	}
	t.watches[desc] = rel
	t.dirs[rel] = desc
	return nil
}

// removeTree stops watching the directory rel and all watched directories below it.
func (t *Tree) removeTree(rel string) {
	conn, err := t.file.SyscallConn()
	if err != nil {
		return // Closed.
	}

	prefix := rel + "/"
	for dir, wd := range t.dirs {
		if dir != rel && !strings.HasPrefix(dir, prefix) {
			continue
		}
		delete(t.dirs, dir)
		delete(t.watches, wd)
		_ = conn.Control(func(fd uintptr) {
			_, _ = unix.InotifyRmWatch(int(fd), uint32(wd)) // Already gone if the directory was removed.
		})
	}
}

// maxWatches returns the cap of watches for one tree: a quarter of the host user's inotify
// watches (fs.inotify.max_user_watches, 8192 to about a million depending on kernel and
// memory), which all programs of the user share, e.g. the editor watching the project.
func maxWatches() int {
	data, err := os.ReadFile("/proc/sys/fs/inotify/max_user_watches")
	if err != nil {
		return defaultMaxWatches
	}
	limit, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || limit <= 0 {
		return defaultMaxWatches
	}
	return max(limit/4, 1024)
}

// Incomplete reports whether directories of the tree are not watched, so changes in them
// are not reported: a watch limit (the tree's own cap or the host's
// fs.inotify.max_user_watches) left directories unwatched, which stays set for the life of
// the tree, or directories (also the root) could not be opened, e.g. for lack of
// permission, until they are watched or gone.
func (t *Tree) Incomplete() bool {
	return t.incomplete.Load() || t.unwatchableCount.Load() > 0
}

// setUnwatchable records whether the directory rel could not be watched.
func (t *Tree) setUnwatchable(rel string, unwatchable bool) {
	if unwatchable == t.unwatchable[rel] {
		return
	}
	if unwatchable {
		t.unwatchable[rel] = true
	} else {
		delete(t.unwatchable, rel)
	}
	t.unwatchableCount.Store(int64(len(t.unwatchable)))
}

// retryUnwatchable tries again to watch the directories below rel that could not be
// watched. It reports whether any was walked and may hold entries (see addTree).
func (t *Tree) retryUnwatchable(rel string) bool {
	prefix := rel + "/"
	var retry []string
	for dir := range t.unwatchable {
		if strings.HasPrefix(dir, prefix) {
			retry = append(retry, dir)
		}
	}
	slices.Sort(retry) // Parents first: their walk covers the directories below.
	rescan := false
	for _, dir := range retry {
		if !t.unwatchable[dir] {
			continue // Watched by the walk of a parent meanwhile.
		}
		if t.addTree(dir) {
			rescan = true
		}
	}
	return rescan
}

// forgetUnwatchable drops the directory rel and those below it from the unwatchable ones:
// it was removed or moved away (moved within the tree, it is tried again at its new path).
func (t *Tree) forgetUnwatchable(rel string) {
	prefix := rel + "/"
	for dir := range t.unwatchable {
		if dir == rel || strings.HasPrefix(dir, prefix) {
			delete(t.unwatchable, dir)
		}
	}
	t.unwatchableCount.Store(int64(len(t.unwatchable)))
}
