package filecopy

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"syscall"
)

// Options controls which host files go into the archive.
type Options struct {
	// FollowLinks archives the target of a symlink instead of the link, if the target lies
	// inside the tree of the source being copied. Links leading out of it stay links.
	FollowLinks bool
	// KastlDirs are kastl's own host directories. A directory of the tree that is one of
	// them (e.g. through a bind mount) ends the copy with an error. The sources themselves
	// are checked by the caller (config.OutsideKastlDirs).
	KastlDirs []string
	// Notes receives a line per skipped entry (nil: discarded).
	Notes io.Writer
}

// Stats counts what an archive holds.
type Stats struct {
	Files, Dirs, Links int
	Bytes              int64
	Skipped            int
}

// Source is a host file or directory to copy.
type Source struct {
	// Path is the absolute host path, checked by the caller (config.OutsideKastlDirs). A
	// symlink is archived as a link, never followed: the caller passes the resolved path
	// if the target is meant.
	Path string
	// Name is the name of the top entry in the archive, usually the base name of the path
	// as given.
	Name string
}

// SourceName returns the archive name for a source given as arg: its base name. The root
// directory and names that are not a single path element have none.
func SourceName(arg string) (string, error) {
	abs, err := filepath.Abs(arg)
	if err != nil {
		return "", fmt.Errorf("resolve %q: %w", arg, err)
	}
	name := filepath.Base(abs)
	if name == "/" || name == "." || name == ".." {
		return "", fmt.Errorf("cannot copy %q: it has no name", arg)
	}
	return name, nil
}

// Scan walks the sources like Write without reading file contents, so a copy fails on a
// kastl directory before anything reaches the VM.
func Scan(sources []Source, opts Options) (Stats, error) {
	return walkSources(nil, sources, opts)
}

// Write writes a tar archive of the sources to w. Symlinks are archived as links (see
// Options.FollowLinks), regular files and directories with their permission bits (no
// setuid, setgid or sticky bit) and modification time, without owners: the receiver creates
// them as the login user. Other file types are skipped with a note.
func Write(w io.Writer, sources []Source, opts Options) (Stats, error) {
	tw := tar.NewWriter(w)
	stats, err := walkSources(tw, sources, opts)
	if err != nil {
		return stats, err
	}
	err = tw.Close()
	if err != nil {
		return stats, fmt.Errorf("finish archive: %w", err)
	}
	return stats, WriteTrailer(w)
}

// WriteTrailer writes the trailer that follows the archive (Write appends it).
func WriteTrailer(w io.Writer) error {
	_, err := io.WriteString(w, trailer)
	if err != nil {
		return fmt.Errorf("finish archive: %w", err)
	}
	return nil
}

// trailer follows the archive. archive/tar also accepts a stream that ends between two
// entries, so without it a transfer the host aborted could look complete.
const trailer = "KASTLCP-END"

// ReadTrailer reads what follows the archive (after tar.Reader.Next returned io.EOF, which
// consumed its end marker) and fails unless it is the trailer Write appends.
func ReadTrailer(r io.Reader) error {
	got := make([]byte, len(trailer))
	_, err := io.ReadFull(r, got)
	if err != nil || string(got) != trailer {
		return errors.New("the transfer ended early: the host stopped sending")
	}
	return nil
}

// walker archives the entries of one source; tw is nil for Scan.
//
// Every file is reached through fs, never by its path: a directory that is replaced by a
// symlink while the copy runs (the source may be a folder a VM writes to) cannot lead the
// walk out of the source tree.
type walker struct {
	tw    *tar.Writer
	opts  Options
	stats *Stats
	kastl []os.FileInfo
	// root is the host path of the source: -L follows links only within it.
	root string
	// fs is the source directory, or the directory holding a source that is none; single
	// is then the name of the source in it.
	fs      *os.Root
	single  string
	parents []os.FileInfo // Directories being walked, to detect cycles through followed links.
}

func walkSources(tw *tar.Writer, sources []Source, opts Options) (Stats, error) {
	var stats Stats
	var kastl []os.FileInfo
	for _, dir := range opts.KastlDirs {
		info, err := os.Stat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return stats, fmt.Errorf("stat %q: %w", dir, err)
		}
		kastl = append(kastl, info)
	}

	for _, src := range sources {
		if src.Name == "" || src.Name == "." || src.Name == ".." || filepath.Base(src.Name) != src.Name {
			return stats, fmt.Errorf("source %q: invalid name %q", src.Path, src.Name)
		}
		err := walkSource(tw, src, opts, &stats, kastl)
		if err != nil {
			return stats, err
		}
	}
	return stats, nil
}

// walkSource archives one source. The source itself is not followed if it is a symlink: the
// caller resolves it if its target is meant (Source.Path).
func walkSource(tw *tar.Writer, src Source, opts Options, stats *Stats, kastl []os.FileInfo) (err error) {
	info, err := os.Lstat(src.Path)
	if err != nil {
		return fmt.Errorf("stat %q: %w", src.Path, err)
	}
	w := walker{tw: tw, opts: opts, stats: stats, kastl: kastl, root: src.Path}
	dir := src.Path
	if !info.IsDir() {
		dir, w.single = filepath.Dir(src.Path), filepath.Base(src.Path)
	}
	w.fs, err = os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open %q: %w", dir, err)
	}
	defer func() {
		_ = w.fs.Close() // Read-only.
	}()
	if info.IsDir() {
		// OpenRoot follows a symlink put there since the Lstat.
		opened, err := w.fs.Stat(".")
		if err != nil {
			return fmt.Errorf("stat %q: %w", dir, err)
		}
		if !os.SameFile(opened, info) {
			return fmt.Errorf("%q changed while copying: no longer the same directory", dir)
		}
	}
	return w.entry(".", src.Name, info)
}

// host returns the host path of the entry rel (relative to the source) for messages and
// for resolving links; fsName its name in w.fs.
func (w *walker) host(rel string) string {
	return filepath.Join(w.root, rel)
}

func (w *walker) fsName(rel string) string {
	if w.single != "" {
		return w.single // A source that is no directory has no entries below it.
	}
	return rel
}

// entry archives the entry rel of the source under name; info is its Lstat.
func (w *walker) entry(rel, name string, info os.FileInfo) error {
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		return w.symlink(rel, name)
	case info.IsDir():
		return w.dir(rel, name, info)
	case info.Mode().IsRegular():
		return w.file(rel, name)
	default:
		w.skip("skipped %q: not a regular file, directory or symlink (%s)", w.host(rel), info.Mode().Type())
		return nil
	}
}

func (w *walker) symlink(rel, name string) error {
	if w.opts.FollowLinks {
		followed, err := w.follow(rel, name)
		if followed || err != nil {
			return err
		}
		w.note("kept %q as a symlink: its target is outside %q or missing", w.host(rel), w.root)
	}

	link, err := w.fs.Readlink(w.fsName(rel))
	if err != nil {
		return fmt.Errorf("read symlink %q: %w", w.host(rel), err)
	}
	w.stats.Links++
	return w.header(&tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: link, Mode: 0o777})
}

// follow archives the target of the symlink rel under name if it lies inside the source
// (Options.FollowLinks) and reports whether it did. The target is resolved by path, but
// read through w.fs like every entry, so it cannot lie outside either way.
func (w *walker) follow(rel, name string) (bool, error) {
	target, err := filepath.EvalSymlinks(w.host(rel))
	if err != nil || !within(target, w.root) {
		return false, nil
	}
	targetRel, err := filepath.Rel(w.root, target)
	if err != nil {
		return false, nil
	}
	info, err := w.fs.Lstat(w.fsName(targetRel))
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return false, nil // Gone or a link again since it was resolved: the link is kept.
	}
	return true, w.entry(targetRel, name, info)
}

func (w *walker) dir(rel, name string, info os.FileInfo) error {
	hostPath := w.host(rel)
	for _, kastl := range w.kastl {
		if os.SameFile(info, kastl) {
			return fmt.Errorf("%q is kastl's own directory: it is not copied into a VM", hostPath)
		}
	}
	if slices.ContainsFunc(w.parents, func(parent os.FileInfo) bool { return os.SameFile(info, parent) }) {
		w.skip("skipped %q: a followed symlink loops back to a directory being copied", hostPath)
		return nil
	}

	names, err := w.readDir(rel, info)
	if err != nil {
		return err
	}
	w.stats.Dirs++
	err = w.header(&tar.Header{
		Typeflag: tar.TypeDir,
		Name:     name,
		Mode:     int64(info.Mode().Perm()),
		ModTime:  info.ModTime(),
	})
	if err != nil {
		return err
	}

	w.parents = append(w.parents, info)
	defer func() {
		w.parents = w.parents[:len(w.parents)-1]
	}()
	for _, entryName := range names {
		child := filepath.Join(rel, entryName)
		childInfo, err := w.fs.Lstat(child)
		if err != nil {
			return fmt.Errorf("stat %q: %w", w.host(child), err)
		}
		err = w.entry(child, path.Join(name, entryName), childInfo)
		if err != nil {
			return err
		}
	}
	return nil
}

// readDir returns the sorted entry names of the directory rel, which must still be the
// directory info describes: opening follows a symlink put in its place since.
func (w *walker) readDir(rel string, info os.FileInfo) ([]string, error) {
	hostPath := w.host(rel)
	f, err := w.fs.Open(w.fsName(rel))
	if err != nil {
		return nil, fmt.Errorf("read directory %q: %w", hostPath, err)
	}
	defer func() {
		_ = f.Close() // Read-only.
	}()
	opened, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat %q: %w", hostPath, err)
	}
	if !os.SameFile(opened, info) {
		return nil, fmt.Errorf("%q changed while copying: no longer the same directory", hostPath)
	}
	names, err := f.Readdirnames(-1)
	if err != nil {
		return nil, fmt.Errorf("read directory %q: %w", hostPath, err)
	}
	slices.Sort(names)
	return names, nil
}

func (w *walker) file(rel, name string) error {
	hostPath := w.host(rel)
	// O_NOFOLLOW: the entry was a regular file when it was listed.
	f, err := w.fs.OpenFile(w.fsName(rel), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("open %q: %w", hostPath, err)
	}
	defer func() {
		_ = f.Close() // Read-only.
	}()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat %q: %w", hostPath, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%q changed while copying: no longer a regular file", hostPath)
	}

	w.stats.Files++
	w.stats.Bytes += info.Size()
	if w.tw == nil {
		return nil
	}
	err = w.header(&tar.Header{
		Typeflag: tar.TypeReg,
		Name:     name,
		Mode:     int64(info.Mode().Perm()),
		Size:     info.Size(),
		ModTime:  info.ModTime(),
	})
	if err != nil {
		return err
	}
	n, err := io.CopyN(w.tw, f, info.Size())
	if err != nil {
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%q shrank while copying (%d of %d bytes)", hostPath, n, info.Size())
		}
		return fmt.Errorf("copy %q: %w", hostPath, err)
	}
	return nil
}

func (w *walker) header(h *tar.Header) error {
	if w.tw == nil {
		return nil
	}
	h.Format = tar.FormatPAX // Long names, sub-second times.
	err := w.tw.WriteHeader(h)
	if err != nil {
		return fmt.Errorf("write %q: %w", h.Name, err)
	}
	return nil
}

// skip counts an entry left out of the archive and notes why.
func (w *walker) skip(format string, args ...any) {
	w.stats.Skipped++
	w.note(format, args...)
}

// note writes a line to Options.Notes.
func (w *walker) note(format string, args ...any) {
	if w.opts.Notes != nil {
		_, _ = fmt.Fprintf(w.opts.Notes, "note: "+format+"\n", args...) // Best effort.
	}
}

// within reports whether the clean absolute path is dir or below it.
func within(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}
