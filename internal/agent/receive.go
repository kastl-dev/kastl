package agent

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/kastl-dev/kastl/internal/filecopy"
	"github.com/kastl-dev/kastl/internal/seed"
)

// Receive is the receiver of 'kastl cp' (kastl-agent receive): it reads a transfer
// (filecopy.Header and a tar archive) from in and unpacks it. It runs as the login user in
// an SSH session, never as init. Errors go to errOut; the result is the exit status.
//
// The host built the archive, so there is no privilege boundary here: the checks keep the
// archive at its destination and out of the repository's .git, against mistakes, not
// against the login user, who can write there anyway.
func Receive(in io.Reader, errOut io.Writer) int {
	err := receive(in)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "kastl-agent %s: %v\n", seed.ReceiveArg, err) // The exit status reports it too.
		return 1
	}
	return 0
}

// receive unpacks the transfer read from in.
func receive(in io.Reader) error {
	h, err := filecopy.ReadHeader(in)
	if err != nil {
		return err
	}
	u, err := newUnpacker(h)
	if err != nil {
		return err
	}

	tr := tar.NewReader(in)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read archive: %w", err)
		}
		err = u.entry(hdr, tr)
		if err != nil {
			return err
		}
	}
	// Directory modes are applied even if the transfer was cut off: what arrived stays,
	// like with an interrupted cp.
	return errors.Join(filecopy.ReadTrailer(in), u.finish())
}

// unpacker places the entries of an archive.
type unpacker struct {
	h Header
	// base is the directory the entries are unpacked into; rename is set instead if the
	// single top entry of the archive becomes h.Dest itself.
	base   string
	rename bool
	dirs   []dirAttrs
}

// Header is filecopy.Header; an alias keeps the unpacker's fields short.
type Header = filecopy.Header

// dirAttrs are applied to directories after their content is in place: a read-only
// directory would refuse its own entries.
type dirAttrs struct {
	path    string
	mode    os.FileMode
	modTime time.Time
}

// newUnpacker decides where the entries go, like cp: into Dest if it is a directory (or must
// be one), else the single source becomes Dest.
func newUnpacker(h Header) (*unpacker, error) {
	if !path.IsAbs(h.Dest) || path.Clean(h.Dest) != h.Dest {
		return nil, fmt.Errorf("destination %q is not an absolute clean path", h.Dest)
	}
	if h.Repo != "" && (!path.IsAbs(h.Repo) || path.Clean(h.Repo) != h.Repo) {
		return nil, fmt.Errorf("repository %q is not an absolute clean path", h.Repo)
	}
	u := &unpacker{h: h}
	err := u.checkTarget(h.Dest)
	if err != nil {
		return nil, err
	}

	info, err := os.Stat(h.Dest)
	switch {
	case err == nil && info.IsDir():
		u.base = h.Dest
	case err == nil:
		if h.Multiple || h.DirDest {
			return nil, fmt.Errorf("%s is not a directory", h.Dest)
		}
		u.rename = true
	case errors.Is(err, fs.ErrNotExist):
		if h.Multiple || h.DirDest {
			err = os.MkdirAll(h.Dest, 0o755)
			if err != nil {
				return nil, fmt.Errorf("create %s: %w", h.Dest, err)
			}
			u.base = h.Dest
		} else {
			u.rename = true
		}
	default:
		return nil, fmt.Errorf("stat %s: %w", h.Dest, err)
	}
	return u, nil
}

// target returns the VM path of the archive entry name.
func (u *unpacker) target(name string) (string, error) {
	if name == "" || path.IsAbs(name) || path.Clean(name) != name || name == "." ||
		slices.Contains(strings.Split(name, "/"), "..") {
		return "", fmt.Errorf("archive entry %q: not a clean relative path", name)
	}
	target := path.Join(u.base, name)
	if u.rename {
		_, rest, _ := strings.Cut(name, "/")
		target = path.Join(u.h.Dest, rest)
	}
	err := u.checkTarget(target)
	if err != nil {
		return "", err
	}
	return target, nil
}

// checkTarget refuses a path in the repository's .git (lexically; see Receive).
func (u *unpacker) checkTarget(target string) error {
	if u.h.Repo == "" {
		return nil
	}
	rel, ok := strings.CutPrefix(target, u.h.Repo+"/")
	if !ok {
		return nil
	}
	first, _, _ := strings.Cut(rel, "/")
	if strings.EqualFold(first, ".git") {
		return fmt.Errorf("%s is in the repository's .git: kastl cp does not write there", target)
	}
	return nil
}

// entry places one archive entry.
func (u *unpacker) entry(hdr *tar.Header, content io.Reader) error {
	target, err := u.target(hdr.Name)
	if err != nil {
		return err
	}
	err = os.MkdirAll(path.Dir(target), 0o755)
	if err != nil {
		return fmt.Errorf("create %s: %w", path.Dir(target), err)
	}
	existing, err := os.Lstat(target)
	exists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("stat %s: %w", target, err)
	}
	mode := os.FileMode(hdr.Mode).Perm()

	switch hdr.Typeflag {
	case tar.TypeDir:
		if exists && !existing.IsDir() {
			return fmt.Errorf("cannot overwrite %s with a directory: it is not one", target)
		}
		if exists {
			return nil // Like cp: an existing directory keeps its mode.
		}
		err = os.Mkdir(target, 0o700)
		if err != nil {
			return fmt.Errorf("create %s: %w", target, err)
		}
		u.dirs = append(u.dirs, dirAttrs{path: target, mode: mode, modTime: hdr.ModTime})
		return nil

	case tar.TypeReg:
		err = removeNonDir(target, existing, exists)
		if err != nil {
			return err
		}
		return writeReceivedFile(target, mode, hdr.ModTime, content)

	case tar.TypeSymlink:
		err = removeNonDir(target, existing, exists)
		if err != nil {
			return err
		}
		err = os.Symlink(hdr.Linkname, target)
		if err != nil {
			return fmt.Errorf("create symlink %s: %w", target, err)
		}
		return nil

	default:
		return fmt.Errorf("archive entry %q: unsupported type %q", hdr.Name, hdr.Typeflag)
	}
}

// removeNonDir removes an existing file or symlink at target, so the new one never writes
// through a link (symlink or hard link) or into a read-only file. A directory stays and is
// an error.
func removeNonDir(target string, existing os.FileInfo, exists bool) error {
	if !exists {
		return nil
	}
	if existing.IsDir() {
		return fmt.Errorf("cannot overwrite the directory %s with a file", target)
	}
	err := os.Remove(target)
	if err != nil {
		return fmt.Errorf("replace %s: %w", target, err)
	}
	return nil
}

// writeReceivedFile creates the regular file target with the content.
func writeReceivedFile(target string, mode os.FileMode, modTime time.Time, content io.Reader) error {
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("create %s: %w", target, err)
	}
	_, err = io.Copy(f, content)
	if err != nil {
		_ = f.Close() // The copy error is the one to report.
		return fmt.Errorf("write %s: %w", target, err)
	}
	err = f.Chmod(mode) // Not affected by the umask, unlike the mode of OpenFile.
	if err != nil {
		_ = f.Close() // The chmod error is the one to report.
		return fmt.Errorf("chmod %s: %w", target, err)
	}
	err = f.Close()
	if err != nil {
		return fmt.Errorf("write %s: %w", target, err)
	}
	err = os.Chtimes(target, modTime, modTime)
	if err != nil {
		return fmt.Errorf("set times of %s: %w", target, err)
	}
	return nil
}

// finish applies the directory modes and times, deepest first.
func (u *unpacker) finish() error {
	for _, dir := range slices.Backward(u.dirs) {
		err := os.Chmod(dir.path, dir.mode)
		if err != nil {
			return fmt.Errorf("chmod %s: %w", dir.path, err)
		}
		err = os.Chtimes(dir.path, dir.modTime, dir.modTime)
		if err != nil {
			return fmt.Errorf("set times of %s: %w", dir.path, err)
		}
	}
	return nil
}
