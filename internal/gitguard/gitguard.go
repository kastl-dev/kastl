// Package gitguard keeps Git repositories out of writable mounts.
//
// The VM can write into writable mounts, which are folders of the host project. A Git
// repository it creates there (a .git directory or file, or a bare repository layout)
// would be picked up by Git on the host as soon as a tool runs git in that folder: shell
// prompts, editors (Zed detects nested repositories), file managers. Its config, written
// by the VM, could then run commands on the host (core.fsmonitor, core.pager, …). Owner
// checks (safe.directory) do not help: virtiofsd maps the guest user to the host user.
//
// A Guard holds the root of a writable mount open and renames the marker of every
// repository it finds, so Git no longer recognizes it, and reports it. All access is
// relative to descriptors below the root without following symlinks: the VM may swap
// directories for symlinks at any time, also the root of a mount nested in another one.
// Mounts of the host inside a writable mount are checked as well: virtiofsd serves them
// to the VM, which can write into them.
//
// Permissions do not hide a repository: Git finds <dir>/.git with a stat, which needs only
// search permission on the directories. The VM owns what it creates (as the host user), so
// a Guard adds the missing owner permissions of a directory it cannot read or change. A
// directory it still cannot list, or a marker it cannot rename, is reported as a Problem.
//
// Names are compared the way a case-insensitive filesystem may (exFAT, NTFS, SMB, ext4
// casefold): Unicode simple case folding, ignoring default ignorable code points (older
// ext4 casefold ignores them). Each directory is also asked for the exact names Git uses,
// so whatever the filesystem resolves them to is found as well.
//
// Directories whose path below the root is at least MaxDirPath bytes long are not checked:
// their absolute path exceeds PATH_MAX, so Git on the host cannot use a repository there.
// Git's repository discovery starts from getcwd, which fails there (musl, and the kernel's
// getcwd; git 2.54: "Unable to read current working directory"), or, with glibc's fallback,
// returns a path too long for the stat and access calls Git builds from it (ENAMETOOLONG).
// Only the host user setting GIT_DIR or --git-dir to such a path explicitly would reach it. Such a directory only gets a shorter path by a rename in a directory
// within the bound, whose watch reports it (see fswatch.MaxDirPath).
package gitguard

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	// gitDir is the name Git looks for in every directory (directory or "gitdir:" file).
	gitDir = ".git"
	// blockedSuffix is appended to renamed markers.
	blockedSuffix = ".kastl-blocked"
	// numberedRenameAttempts is how many predictable names (.kastl-blocked, .kastl-blocked-2, …)
	// are tried before random ones: the guest can take any predictable name in advance.
	numberedRenameAttempts = 10
	// randomRenameAttempts bounds the random names tried after the numbered ones. Each has
	// 64 random bits, the guest cannot take them in advance.
	randomRenameAttempts = 10
	// listPermissions are the owner permissions needed to list a directory and open its
	// entries (read, search).
	listPermissions = unix.S_IRUSR | unix.S_IXUSR
	// renamePermissions are the owner permissions needed to rename an entry of a directory
	// (write, search).
	renamePermissions = unix.S_IWUSR | unix.S_IXUSR
	// MaxDirPath is the length (bytes) of a path relative to the root from which on a
	// directory is not checked: even below the root "/" its absolute path would not fit
	// into PATH_MAX (4096 bytes with the terminating NUL), so no system call that Git makes
	// can name it (see the package documentation).
	MaxDirPath = unix.PathMax - 1
	// maxHeldDirs bounds the directory descriptors a walk holds at once (see walker).
	maxHeldDirs = 32
	// direntBufferSize is the buffer of one getdents64 call.
	direntBufferSize = 32 << 10
	// maxOpenAttempts bounds the retries of an openat2 call that a concurrent rename
	// interrupted (EAGAIN).
	maxOpenAttempts = 100
)

// Finding is a repository marker that was renamed.
type Finding struct {
	// Path is the marker relative to the root, slash separated (e.g. "out/x/.git").
	Path string
	// Blocked is its new path relative to the root.
	Blocked string
}

// Problem is a repository marker that could not be renamed, or a directory whose entries
// could not be checked. Git on the host may still find a repository there.
type Problem struct {
	// Path is the marker or directory relative to the root, slash separated ("." for the
	// root).
	Path string
	// Err describes the failure.
	Err error
}

// Error returns a description of the problem.
func (p Problem) Error() string {
	return fmt.Sprintf("%s: %v", p.Path, p.Err)
}

// Unwrap returns the underlying error.
func (p Problem) Unwrap() error {
	return p.Err
}

// Result is the outcome of a check: the renamed markers and the problems that remain.
type Result struct {
	Findings []Finding
	Problems []Problem
	// TooDeep counts the directories that were not checked because their path is too long
	// for Git on the host (MaxDirPath).
	TooDeep int
}

// ErrNotListable is the error of a Problem for a directory that Git can enter (search
// permission) but whose entries cannot be listed, so repositories below it are not found.
var ErrNotListable = errors.New("cannot list the directory (no read permission), repositories below it are not found")

// Guard checks one writable mount for Git repositories. It holds the root directory open,
// so a symlink swapped in for the root by the VM (nested mounts) cannot redirect it. A
// Guard is not safe for concurrent use.
type Guard struct {
	root   string
	rootFD int
	uid    int
}

// Open opens the directory root for a Guard. No component of root may be a symlink: the
// caller validated the resolved path (config.MountSource), and the VM can replace a
// directory inside another writable mount with a symlink later.
func Open(root string) (*Guard, error) {
	fd, err := openRoot(root)
	if err != nil {
		return nil, err
	}
	return &Guard{root: root, rootFD: fd, uid: os.Getuid()}, nil
}

// Root returns the path the guard was opened with, for messages.
func (g *Guard) Root() string {
	return g.root
}

// DupRoot returns a new descriptor (O_PATH, close-on-exec) of the root directory, e.g. to
// watch the same directory the guard checks. The caller owns it.
func (g *Guard) DupRoot() (int, error) {
	fd, err := unix.FcntlInt(uintptr(g.rootFD), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("duplicate descriptor of %s: %w", g.root, err)
	}
	return fd, nil
}

// Close releases the root directory.
func (g *Guard) Close() error {
	err := unix.Close(g.rootFD)
	if err != nil {
		return fmt.Errorf("close %s: %w", g.root, err)
	}
	return nil
}

// Neutralize searches the directory rel below the root (recursively; "" for the root
// itself) for Git repositories and renames their markers: an entry named .git, or the
// HEAD of a directory that looks like a bare repository (HEAD, and objects and refs, or
// commondir). A missing rel is not an error. Markers that cannot be renamed and directories
// that cannot be reached, opened or listed are returned as problems, and the walk goes on;
// the error reports that the root itself could not be checked, or that ctx ended the walk,
// with the partial result.
func (g *Guard) Neutralize(ctx context.Context, rel string) (Result, error) {
	return g.neutralize(ctx, rel, true)
}

// NeutralizeDir is Neutralize for the entries of the directory rel only, without its
// subdirectories (but with the content of a .git directory it renames).
func (g *Guard) NeutralizeDir(ctx context.Context, rel string) (Result, error) {
	return g.neutralize(ctx, rel, false)
}

// neutralize implements Neutralize and NeutralizeDir.
func (g *Guard) neutralize(ctx context.Context, rel string, recursive bool) (Result, error) {
	w := newWalker(ctx, g.rootFD, g.uid, true, recursive)
	err := w.walk(rel)
	if err != nil {
		return w.result, fmt.Errorf("check %s for Git repositories: %w", g.root, err)
	}
	return w.result, nil
}

// Find returns the first repository marker below root (relative, slash separated), "" if
// there is none, with the rules of Neutralize but without changing anything. A missing
// root, a root reached through a symlink, and a directory that Git can enter but Find
// cannot list (ErrNotListable) are errors.
func Find(root string) (string, error) {
	rootFD, err := openRoot(root)
	if err != nil {
		return "", err
	}
	defer func() {
		_ = unix.Close(rootFD) // O_PATH descriptor.
	}()

	w := newWalker(context.Background(), rootFD, os.Getuid(), false, true)
	err = w.walk("")
	if err != nil {
		return "", fmt.Errorf("check %s for Git repositories: %w", root, err)
	}
	if w.first == "" && len(w.result.Problems) > 0 {
		return "", fmt.Errorf("check %s for Git repositories: %w", root, w.result.Problems[0])
	}
	return w.first, nil
}

// openRoot opens the directory root (O_PATH) without following symlinks in any component.
func openRoot(root string) (int, error) {
	fd, err := unix.Openat2(unix.AT_FDCWD, root, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW,
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return -1, fmt.Errorf("open %s without following symlinks: %w", root, err)
	}
	return fd, nil
}

// frame is a directory on the walk's stack.
type frame struct {
	// name is the directory below the one of the previous frame; for the first frame its
	// path relative to the root.
	name string
	// fd is the open directory (O_RDONLY), -1 while closed to bound the descriptors.
	fd int
	// relLen is the length of the path relative to the root.
	relLen int
	// children are the subdirectories still to visit, next the index of the next one.
	children []child
	next     int
	// disarm marks the content of a renamed .git: its markers are renamed but not
	// reported, the finding of the .git covers them.
	disarm bool
}

// child is a subdirectory to visit.
type child struct {
	name string
	// disarm is set for a .git directory just renamed (see frame.disarm).
	disarm bool
}

// walker visits directories below a root depth-first. Every directory is opened with a
// single openat2 call relative to the descriptor of its parent, without following symlinks
// or leaving the root, so neither a symlink swapped in by the VM nor a deep tree can
// redirect it or make it slow. At most maxHeldDirs descriptors are held: the stack keeps
// the descriptors of its deepest directories (and the first one), the others are opened
// again when the walk returns to them.
type walker struct {
	ctx    context.Context
	rootFD int
	// uid is the host user, the owner of what the VM creates.
	uid int
	// rename renames the markers and fixes permissions (Neutralize); otherwise the walk
	// changes nothing and stops at the first marker (Find).
	rename bool
	// recursive visits the subdirectories (the content of renamed .git directories always).
	recursive bool
	result    Result
	// first is the first marker found without rename (Find).
	first string

	frames []frame
	// lowestHeld is the lowest frame above the first one whose descriptor is open: frames
	// 1 to lowestHeld-1 are closed, the ones from lowestHeld on open.
	lowestHeld int
	buf        []byte
}

// newWalker returns a walker below rootFD.
func newWalker(ctx context.Context, rootFD, uid int, rename, recursive bool) *walker {
	return &walker{ctx: ctx, rootFD: rootFD, uid: uid, rename: rename, recursive: recursive, lowestHeld: 1}
}

// walk checks the directory rel and, if recursive, the directories below it. Only a failure
// on the root itself, or the end of ctx, is an error: directories below it that cannot be
// opened or read are recorded as problems and the walk goes on.
func (w *walker) walk(rel string) error {
	defer w.closeAll()
	if len(rel) >= MaxDirPath {
		w.result.TooDeep++
		return nil
	}
	fd, err := w.openStart(rel)
	if err != nil || fd < 0 {
		return err
	}
	w.buf = make([]byte, direntBufferSize)
	w.frames = append(w.frames, frame{name: rel, fd: fd, relLen: len(rel)})
	err = w.list(0)
	if err != nil || w.first != "" {
		return err
	}

	for len(w.frames) > 0 {
		err = w.ctx.Err()
		if err != nil {
			return err
		}
		top := len(w.frames) - 1
		parent := &w.frames[top]
		if parent.next == len(parent.children) {
			w.pop()
			continue
		}
		next := parent.children[parent.next]
		parent.children[parent.next] = child{} // Not needed any more.
		parent.next++

		relLen := parent.relLen + 1 + len(next.name)
		if parent.relLen == 0 {
			relLen = len(next.name)
		}
		if relLen >= MaxDirPath {
			w.result.TooDeep++
			continue
		}
		parentFD, err := w.reopen(top)
		if err != nil {
			// Gone or replaced meanwhile: its remaining subdirectories are skipped, events
			// or the next walk find what took their place.
			if !skippable(err) {
				w.problem(w.relOf(top), fmt.Errorf("open again: %w", err))
			}
			w.frames[top].next = len(w.frames[top].children)
			continue
		}
		disarm := parent.disarm || next.disarm
		fd := w.openChild(parentFD, w.join(top, next.name), next.name)
		if fd < 0 {
			continue
		}
		w.push(frame{name: next.name, fd: fd, relLen: relLen, disarm: disarm})
		_ = w.list(len(w.frames) - 1) // Not the root: failures are problems.
		if w.first != "" {
			return nil
		}
	}
	return nil
}

// openStart opens the directory rel where the walk starts. A directory that vanished or
// became a symlink or a file is skipped (-1 without error). One the host user cannot reach
// or read is made accessible if the user owns it and the directories above it (rename), or
// probed for markers by name. Other failures are problems, errors only for the root.
func (w *walker) openStart(rel string) (int, error) {
	name := dotted(rel)
	fd, err := openat2Beneath(w.rootFD, name, unix.O_RDONLY)
	if isPermission(err) && w.rename {
		fixed, grantErr := w.grantAccess(rel)
		fd, err = openat2Beneath(w.rootFD, name, unix.O_RDONLY)
		if isPermission(err) && (fixed || grantErr != nil) {
			if grantErr == nil {
				grantErr = fmt.Errorf("open: %w", err)
			}
			w.problem(rel, grantErr)
			return -1, nil
		}
	}
	if isPermission(err) {
		return -1, w.probe(w.rootFD, name, rel)
	}
	if skippable(err) {
		return -1, nil
	}
	if err != nil {
		return -1, w.failure(rel, fmt.Errorf("open: %w", err))
	}
	return fd, nil
}

// openChild opens the subdirectory name of the directory parentFD (rel below the root),
// like openStart: a permission problem is fixed for the directory itself (the parent is
// readable and searchable already), or the directory is probed by name. It returns -1 if
// the directory is not to be walked.
func (w *walker) openChild(parentFD int, rel, name string) int {
	fd, err := openat2Beneath(parentFD, name, unix.O_RDONLY)
	if err == nil {
		return fd
	}
	if skippable(err) {
		return -1
	}
	if !isPermission(err) {
		w.problem(rel, fmt.Errorf("open: %w", err))
		return -1
	}
	if w.rename {
		fixed, fixErr := w.grantChild(parentFD, name)
		if fixErr != nil {
			if !skippable(fixErr) {
				w.problem(rel, fixErr)
			}
			return -1
		}
		if fixed {
			fd, err = openat2Beneath(parentFD, name, unix.O_RDONLY)
			if err == nil {
				return fd
			}
			if !skippable(err) {
				w.problem(rel, fmt.Errorf("open: %w", err))
			}
			return -1
		}
	}
	_ = w.probe(parentFD, name, rel) // Never the root.
	return -1
}

// grantChild adds the owner permissions needed to list the directory name of parentFD if
// the host user owns it, and reports whether it changed them.
func (w *walker) grantChild(parentFD int, name string) (bool, error) {
	fd, err := openat2Beneath(parentFD, name, unix.O_PATH)
	if err != nil {
		return false, fmt.Errorf("open: %w", err)
	}
	defer func() {
		_ = unix.Close(fd) // O_PATH descriptor.
	}()
	_, changed, err := w.ensurePermissions(fd, listPermissions)
	return changed, err
}

// push adds f to the stack and closes the descriptor of the lowest held frame (but the
// first) beyond maxHeldDirs.
func (w *walker) push(f frame) {
	w.frames = append(w.frames, f)
	top := len(w.frames) - 1
	if w.lowestHeld > top {
		w.lowestHeld = top
	}
	held := top - w.lowestHeld + 2 // The first frame is always held.
	if top == 0 {
		held = 1
	}
	if held > maxHeldDirs && w.lowestHeld < top {
		w.closeFrame(w.lowestHeld)
		w.lowestHeld++
	}
}

// pop removes the top frame.
func (w *walker) pop() {
	top := len(w.frames) - 1
	w.closeFrame(top)
	w.frames = w.frames[:top]
}

// reopen returns the descriptor of frame i, the top of the stack, opening it again if it
// was closed: together with the frames below it, up to half of maxHeldDirs, so the walk
// back up does not open each again from the first frame.
func (w *walker) reopen(i int) (int, error) {
	if w.frames[i].fd >= 0 {
		return w.frames[i].fd, nil
	}
	// Frames 1 to i are closed (lowestHeld > i); open from the first one.
	start := max(1, i-maxHeldDirs/2+1)
	names := make([]string, 0, start)
	for j := 1; j <= start; j++ {
		names = append(names, w.frames[j].name)
	}
	fd, err := openat2Beneath(w.frames[0].fd, strings.Join(names, "/"), unix.O_RDONLY)
	if err != nil {
		return -1, err
	}
	w.frames[start].fd = fd
	for j := start + 1; j <= i; j++ {
		fd, err = openat2Beneath(fd, w.frames[j].name, unix.O_RDONLY)
		if err != nil {
			for k := start; k < j; k++ {
				w.closeFrame(k)
			}
			return -1, err
		}
		w.frames[j].fd = fd
	}
	w.lowestHeld = start
	return w.frames[i].fd, nil
}

// closeFrame closes the descriptor of frame i if it is open.
func (w *walker) closeFrame(i int) {
	if w.frames[i].fd >= 0 {
		_ = unix.Close(w.frames[i].fd) // Read-only.
		w.frames[i].fd = -1
	}
}

// closeAll closes the descriptors of all frames.
func (w *walker) closeAll() {
	for i := range w.frames {
		w.closeFrame(i)
	}
	w.frames = nil
}

// relOf returns the path of frame i relative to the root.
func (w *walker) relOf(i int) string {
	var b strings.Builder
	b.Grow(w.frames[i].relLen)
	for j := 0; j <= i; j++ {
		if b.Len() > 0 {
			b.WriteByte('/')
		}
		b.WriteString(w.frames[j].name)
	}
	return b.String()
}

// join returns the path of the entry name of frame i relative to the root.
func (w *walker) join(i int, name string) string {
	return path.Join(w.relOf(i), name)
}

// found collects the entries of a directory that may be repository markers.
type found struct {
	// names are the entries per marker, types the type of each .git entry.
	names    [markerCount][]string
	gitTypes []os.FileMode
}

// list lists the directory of frame i, handles its markers and records its subdirectories
// as children of the frame. A directory that vanished meanwhile is skipped. Other failures
// are problems, errors only for the root.
func (w *walker) list(i int) error {
	f := &w.frames[i]
	rel := w.relOf(i)
	if w.rename {
		// Readable without search permission, its entries cannot be opened.
		_, _, err := w.ensurePermissions(f.fd, listPermissions)
		if err != nil {
			w.problem(rel, err)
		}
	}
	descend := w.recursive || f.disarm

	var markers found
	for {
		n, err := getdents(f.fd, w.buf)
		if skippable(err) {
			return nil
		}
		if err != nil {
			return w.failure(rel, fmt.Errorf("read: %w", err))
		}
		if n == 0 {
			break
		}
		for buf := w.buf[:n]; len(buf) > 0; {
			var (
				name string
				typ  byte
				ok   bool
			)
			name, typ, buf, ok = nextDirent(buf)
			if !ok {
				break
			}
			if name == "" || name == "." || name == ".." {
				continue
			}
			kind := markerOf(name)
			if kind != noMarker {
				markers.names[kind] = append(markers.names[kind], name)
			}
			if kind != gitMarker && !descend {
				continue
			}
			mode, known := direntType(typ)
			if !known {
				mode, known = statType(f.fd, name)
				if !known && kind == gitMarker {
					// gitTypes must stay in step with names[gitMarker]: an unknown type is
					// never taken for a directory.
					markers.gitTypes = append(markers.gitTypes, 0)
					continue
				}
				if !known {
					continue // Gone meanwhile, or not searchable: Git cannot reach it.
				}
			}
			switch {
			case kind == gitMarker:
				// Never walked as it is: renamed and disarmed, or a problem.
				markers.gitTypes = append(markers.gitTypes, mode)
			case mode == os.ModeDir: // Symlinks are never followed.
				f.children = append(f.children, child{name: name})
			}
		}
	}
	w.markers(i, rel, &markers)
	return nil
}

// markers renames the markers of the directory of frame i (rel below the root), adding the
// renamed .git directories to the children to disarm them, or records the first one
// (Find).
func (w *walker) markers(i int, rel string, markers *found) {
	f := &w.frames[i]
	report := !f.disarm
	// Git asks for the exact names; a case-insensitive filesystem may resolve them to an
	// entry of another name than the listed ones match.
	headProbe, _ := w.probeName(f.fd, rel, "HEAD")
	present := func(kind marker) bool {
		if len(markers.names[kind]) > 0 {
			return true
		}
		exists, _ := w.probeName(f.fd, rel, markerNames[kind])
		return exists
	}
	if (len(markers.names[headMarker]) > 0 || headProbe) &&
		(present(commondirMarker) || present(objectsMarker) && present(refsMarker)) {
		names := markers.names[headMarker]
		if headProbe && !slices.Contains(names, "HEAD") {
			names = append(names, "HEAD")
		}
		for _, name := range names {
			w.mark(f.fd, rel, name, report)
			if w.first != "" {
				return
			}
		}
	}

	names := markers.names[gitMarker]
	types := markers.gitTypes
	if !slices.Contains(names, gitDir) {
		exists, mode := w.probeName(f.fd, rel, gitDir)
		if exists {
			names = append(names, gitDir)
			types = append(types, mode)
		}
	}
	for j, name := range names {
		blocked := w.mark(f.fd, rel, name, report)
		if w.first != "" {
			return
		}
		if blocked != "" && j < len(types) && types[j] == os.ModeDir {
			// Still a bare repository, and it may hold more (modules, worktrees).
			f.children = append(f.children, child{name: blocked, disarm: true})
		}
	}
}

// probeName reports whether the entry name exists in the directory fd and its type. A
// directory that cannot be searched hides it from Git as well. Other failures are
// problems; the entry is then treated as missing.
func (w *walker) probeName(fd int, rel, name string) (bool, os.FileMode) {
	var stat unix.Stat_t
	err := unix.Fstatat(fd, name, &stat, unix.AT_SYMLINK_NOFOLLOW)
	if err == nil {
		return true, fileType(stat.Mode)
	}
	if !errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.ENOTDIR) && !isPermission(err) {
		w.problem(path.Join(rel, name), fmt.Errorf("stat: %w", err))
	}
	return false, 0
}

// failure handles err of the directory rel: an error for the root, which ends the walk, a
// problem for any other directory, whose siblings are still checked.
func (w *walker) failure(rel string, err error) error {
	if rel == "" {
		return fmt.Errorf("%s: %w", displayPath(rel), err)
	}
	w.problem(rel, err)
	return nil
}

// probe checks the directory name of parentFD (rel below the root), which the host user
// cannot read, for markers by name: Git finds them with a stat, which only needs search
// permission. A directory that cannot be searched either is skipped, Git on the host cannot
// enter it. One that can is reported as not listable: repositories in its subdirectories
// are not found. One that cannot be reached at all is a problem when renaming (never
// silently clean): the directories above it were made searchable before, so the guest may
// make it reachable for Git again later.
func (w *walker) probe(parentFD int, name, rel string) error {
	fd, err := openat2Beneath(parentFD, name, unix.O_PATH)
	if skippable(err) {
		return nil
	}
	if isPermission(err) {
		if w.rename {
			w.problem(rel, fmt.Errorf("open: %w", err))
		}
		return nil
	}
	if err != nil {
		return w.failure(rel, fmt.Errorf("open: %w", err))
	}
	defer func() {
		_ = unix.Close(fd) // O_PATH descriptor.
	}()

	// Case-insensitive filesystems resolve these names to markers of any case.
	var exists [markerCount]bool
	var gitType os.FileMode
	for kind := gitMarker; kind < markerCount; kind++ {
		var stat unix.Stat_t
		err = unix.Fstatat(fd, markerNames[kind], &stat, unix.AT_SYMLINK_NOFOLLOW)
		if isPermission(err) {
			return nil // Not searchable: Git cannot look inside either.
		}
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) {
			continue
		}
		if err != nil {
			w.problem(path.Join(rel, markerNames[kind]), fmt.Errorf("stat: %w", err))
			return nil
		}
		exists[kind] = true
		if kind == gitMarker {
			gitType = fileType(stat.Mode)
		}
	}
	if exists[headMarker] && (exists[commondirMarker] || exists[objectsMarker] && exists[refsMarker]) {
		w.mark(fd, rel, "HEAD", true)
		if w.first != "" {
			return nil
		}
	}
	if exists[gitMarker] {
		blocked := w.mark(fd, rel, gitDir, true)
		if w.first != "" {
			return nil
		}
		if blocked != "" && gitType == os.ModeDir {
			w.disarm(path.Join(rel, blocked))
		}
	}
	w.problem(rel, ErrNotListable)
	return nil
}

// disarm renames the markers inside the renamed .git directory rel, which could not be
// reached through the walk's stack (see probe), with a walk of its own. They are covered by
// the finding of the .git and not reported, problems are.
func (w *walker) disarm(rel string) {
	inner := newWalker(w.ctx, w.rootFD, w.uid, w.rename, true)
	_ = inner.walk(rel) // Never the root, so failures are problems, not errors.
	w.result.Problems = append(w.result.Problems, inner.result.Problems...)
	w.result.TooDeep += inner.result.TooDeep
}

// mark renames the marker name in the directory fd (rel below the root), or records it
// as the first finding without rename. It returns the new name ("" if not renamed). A
// marker that cannot be renamed is recorded as a problem. report records the rename as a
// finding.
func (w *walker) mark(fd int, rel, name string, report bool) string {
	if !w.rename {
		w.first = path.Join(rel, name)
		return ""
	}
	target, err := w.block(fd, name)
	if err != nil {
		w.problem(path.Join(rel, name), err)
		return ""
	}
	if target != "" && report {
		w.result.Findings = append(w.result.Findings, Finding{Path: path.Join(rel, name), Blocked: path.Join(rel, target)})
	}
	return target
}

// block renames name in the directory fd to a free name with blockedSuffix and returns that
// name ("" if name was gone). The rename never replaces an existing entry. A directory the
// host user owns but cannot write is made writable for the rename and gets its permissions
// back afterwards.
func (w *walker) block(fd int, name string) (string, error) {
	target, err := renameFree(fd, name, unix.Renameat2)
	if !isPermission(err) {
		return target, err
	}
	previous, changed, err := w.ensurePermissions(fd, renamePermissions)
	if err != nil {
		return "", fmt.Errorf("rename: %w", err)
	}
	target, err = renameFree(fd, name, unix.Renameat2)
	if changed {
		// Best effort: the rename is what matters, the guest can fix its own directory.
		_ = chmodFD(fd, previous)
	}
	return target, err
}

// renameFree renames name in the directory fd to a free name with blockedSuffix and
// returns it, "" if name is gone. It tries numbered names first, then random ones, which
// the guest cannot take in advance. renameat2 is unix.Renameat2; on a filesystem without
// RENAME_NOREPLACE (EINVAL) a random name is checked to be free and then renamed to
// without the flag.
func renameFree(fd int, name string, renameat2 func(int, string, int, string, uint) error) (string, error) {
	noReplace := true
	for attempt := 1; attempt <= numberedRenameAttempts+randomRenameAttempts; attempt++ {
		target := name + blockedSuffix
		switch {
		case attempt > numberedRenameAttempts || !noReplace:
			suffix, err := randomSuffix()
			if err != nil {
				return "", err
			}
			target += "-" + suffix
		case attempt > 1:
			target += "-" + strconv.Itoa(attempt)
		}

		var err error
		if noReplace {
			err = renameat2(fd, name, fd, target, unix.RENAME_NOREPLACE)
			if errors.Is(err, unix.EINVAL) {
				noReplace = false // Not supported by the filesystem.
				continue
			}
		} else {
			var stat unix.Stat_t
			err = unix.Fstatat(fd, target, &stat, unix.AT_SYMLINK_NOFOLLOW)
			if err == nil {
				continue // Taken.
			}
			if !errors.Is(err, unix.ENOENT) {
				return "", fmt.Errorf("rename: stat %s: %w", target, err)
			}
			err = renameat2(fd, name, fd, target, 0)
		}
		if errors.Is(err, unix.EEXIST) || errors.Is(err, unix.ENOTEMPTY) {
			continue
		}
		if errors.Is(err, unix.ENOENT) {
			return "", nil // Removed since it was listed.
		}
		if err != nil {
			return "", fmt.Errorf("rename: %w", err)
		}
		return target, nil
	}
	return "", errors.New("rename: no free name")
}

// randomSuffix returns 64 random bits in hex.
func randomSuffix() (string, error) {
	var b [8]byte
	_, err := rand.Read(b[:])
	if err != nil {
		return "", fmt.Errorf("rename: random name: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// grantAccess adds the owner permissions needed to list the directory rel below the root
// ("" for the root) and every directory on the way to it, the root included, as far as the
// host user owns them: the guest may have taken the search permission of a directory above
// (mkdir -p a/b/.git; chmod 600 a), which hides rel from the guard but not for long from
// Git. It goes one component at a time, each opened relative to the descriptor of its
// parent without following symlinks, and reports whether it changed anything.
func (w *walker) grantAccess(rel string) (changed bool, err error) {
	fd, err := unix.FcntlInt(uintptr(w.rootFD), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return false, fmt.Errorf("duplicate root descriptor: %w", err)
	}
	defer func() {
		_ = unix.Close(fd) // O_PATH descriptor.
	}()
	// Opening anything below the root needs search permission on it, which may be missing.
	_, changed, err = w.ensurePermissions(fd, listPermissions)
	if err != nil || rel == "" {
		return changed, err
	}
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		next, err := openat2Beneath(fd, part, unix.O_PATH)
		if skippable(err) {
			return changed, nil // Gone meanwhile.
		}
		if err != nil {
			return changed, fmt.Errorf("open %q: %w", strings.Join(parts[:i+1], "/"), err)
		}
		_ = unix.Close(fd) // O_PATH descriptor.
		fd = next
		_, fixed, err := w.ensurePermissions(fd, listPermissions)
		changed = changed || fixed
		if err != nil {
			return changed, fmt.Errorf("%q: %w", strings.Join(parts[:i+1], "/"), err)
		}
	}
	return changed, nil
}

// ensurePermissions adds the owner permissions perm to the directory fd if the host user
// owns it and lacks some of them. It returns the previous mode and whether it changed it.
// The descriptor pins the directory: the VM cannot swap it between the check and the
// change.
func (w *walker) ensurePermissions(fd int, perm uint32) (previous uint32, changed bool, err error) {
	var stat unix.Stat_t
	err = unix.Fstat(fd, &stat)
	if err != nil {
		return 0, false, fmt.Errorf("stat: %w", err)
	}
	previous = stat.Mode & 0o7777
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR || int(stat.Uid) != w.uid || previous&perm == perm {
		return previous, false, nil
	}
	err = chmodFD(fd, previous|perm)
	if err != nil {
		return previous, false, fmt.Errorf("add owner permissions: %w", err)
	}
	return previous, true, nil
}

// chmodFD changes the mode of the file open as fd, also an O_PATH descriptor (fchmod
// refuses those): through its /proc/self/fd magic link, which names the open file itself.
func chmodFD(fd int, mode uint32) error {
	return unix.Fchmodat(unix.AT_FDCWD, "/proc/self/fd/"+strconv.Itoa(fd), mode, 0)
}

// problem records a problem with the entry rel.
func (w *walker) problem(rel string, err error) {
	w.result.Problems = append(w.result.Problems, Problem{Path: displayPath(rel), Err: err})
}

// skippable reports whether an error opening or reading a directory means it is gone,
// no directory (any more) or a symlink.
func skippable(err error) bool {
	return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP)
}

// isPermission reports whether err means the host user lacks a permission.
func isPermission(err error) bool {
	return errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM)
}

// fileType returns the type bits of a stat mode as os.FileMode.
func fileType(mode uint32) os.FileMode {
	switch mode & unix.S_IFMT {
	case unix.S_IFDIR:
		return os.ModeDir
	case unix.S_IFLNK:
		return os.ModeSymlink
	case unix.S_IFREG:
		return 0
	default:
		return os.ModeIrregular
	}
}

// openat2Beneath opens the directory rel below the directory fd with flags (O_RDONLY or
// O_PATH) in a single openat2 call, without following symlinks or leaving fd. Mounts below
// fd are entered: virtiofsd serves them to the VM as well.
func openat2Beneath(fd int, rel string, flags int) (int, error) {
	for attempt := 1; ; attempt++ {
		newFD, err := unix.Openat2(fd, rel, &unix.OpenHow{
			Flags:   uint64(flags | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW),
			Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
		})
		// A rename anywhere during the lookup (RESOLVE_BENEATH asks to retry), or a signal.
		if (errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR)) && attempt < maxOpenAttempts {
			continue
		}
		return newFD, err
	}
}

// dotted returns rel as a path for openat, "." for the root.
func dotted(rel string) string {
	if rel == "" {
		return "."
	}
	return rel
}

// displayPath returns rel for messages, "." for the root.
func displayPath(rel string) string {
	return dotted(rel)
}
