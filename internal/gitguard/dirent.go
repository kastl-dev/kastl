package gitguard

import (
	"encoding/binary"
	"errors"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Offsets in struct linux_dirent64 (getdents64(2)): d_ino, d_off, d_reclen, d_type, d_name.
const (
	direntInoOffset    = 0
	direntReclenOffset = 16
	direntTypeOffset   = 18
	direntNameOffset   = 19
)

// getdents reads the next entries of the directory fd into buf and returns the bytes read,
// 0 at the end.
func getdents(fd int, buf []byte) (int, error) {
	for {
		n, err := unix.Getdents(fd, buf)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return n, err
	}
}

// nextDirent decodes the first entry of buf and returns its name, its type (DT_*) and the
// rest of buf. ok is false if buf holds no complete entry. Entries without inode (deleted)
// have an empty name.
func nextDirent(buf []byte) (name string, typ byte, rest []byte, ok bool) {
	if len(buf) < direntNameOffset {
		return "", 0, nil, false
	}
	reclen := int(binary.NativeEndian.Uint16(buf[direntReclenOffset:]))
	if reclen < direntNameOffset || reclen > len(buf) {
		return "", 0, nil, false
	}
	rest = buf[reclen:]
	if binary.NativeEndian.Uint64(buf[direntInoOffset:]) == 0 {
		return "", 0, rest, true
	}
	raw := buf[direntNameOffset:reclen]
	for i, b := range raw {
		if b == 0 {
			raw = raw[:i]
			break
		}
	}
	return string(raw), buf[direntTypeOffset], rest, true
}

// direntType returns the file type of a DT_* value and whether the filesystem reported
// one (DT_UNKNOWN: ask fstatat).
func direntType(typ byte) (os.FileMode, bool) {
	switch typ {
	case unix.DT_UNKNOWN:
		return 0, false
	case unix.DT_DIR:
		return os.ModeDir, true
	case unix.DT_LNK:
		return os.ModeSymlink, true
	case unix.DT_REG:
		return 0, true
	default:
		return os.ModeIrregular, true
	}
}

// statType returns the file type of the entry name of the directory fd (without following
// a symlink), false if it cannot be determined (gone, directory not searchable).
func statType(fd int, name string) (os.FileMode, bool) {
	var stat unix.Stat_t
	err := unix.Fstatat(fd, name, &stat, unix.AT_SYMLINK_NOFOLLOW)
	if err != nil {
		return 0, false
	}
	return fileType(stat.Mode), true
}

// The decoding above assumes the layout of struct linux_dirent64.
var _ = [1]struct{}{}[unsafe.Offsetof(unix.Dirent{}.Type)-direntTypeOffset]
