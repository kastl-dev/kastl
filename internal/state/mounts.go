package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// mountInfoPath lists the mounts of the kastl process's mount namespace.
const mountInfoPath = "/proc/self/mountinfo"

// removableRoots returns the usual parents of removable and network drives. A missing
// workspace below them is assumed to be on an unmounted drive if its VM recorded no
// mount point (recording it is best effort, see BindWorkspace).
func removableRoots() []string {
	return []string{"/media", "/mnt", "/run/media"}
}

// WorkspaceMountFile returns the file recording the mount point of the filesystem that
// held the workspace when it was bound (see BindWorkspace).
func (p Paths) WorkspaceMountFile() string { return filepath.Join(p.Data, "workspace.mount") }

// recordWorkspaceMount records the mount point of the filesystem holding workspaceDir.
func (p Paths) recordWorkspaceMount(workspaceDir string) error {
	mountinfo, err := os.ReadFile(mountInfoPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", mountInfoPath, err)
	}
	mount := mountPointOf(parseMountPoints(mountinfo), workspaceDir)
	if mount == "" {
		return fmt.Errorf("no mount point contains %s", workspaceDir)
	}
	return WriteFileAtomic(p.WorkspaceMountFile(), []byte(mount+"\n"), 0o600)
}

// WorkspaceUnmounted reports whether the missing workspace of the VM is probably on a
// filesystem that is not mounted now (an unmounted drive), and returns its mount point:
// the recorded mount point is not mounted, or, without a record, the workspace is below
// one of the usual mount roots for removable drives. A workspace on such a filesystem is
// not gone, so its VM must not be pruned.
func (p Paths) WorkspaceUnmounted(workspace string) (string, bool, error) {
	data, err := os.ReadFile(p.WorkspaceMountFile())
	if errors.Is(err, os.ErrNotExist) {
		for _, root := range removableRoots() {
			if isBelow(workspace, root) {
				return root, true, nil
			}
		}
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read %s: %w", p.WorkspaceMountFile(), err)
	}
	mount := strings.TrimSuffix(string(data), "\n") // A mount point may end in whitespace.
	if mount == "" || mount == "/" || !isBelow(workspace, mount) {
		return "", false, nil // Unusable record (the binding changed since).
	}

	mountinfo, err := os.ReadFile(mountInfoPath)
	if err != nil {
		return "", false, fmt.Errorf("read %s: %w", mountInfoPath, err)
	}
	for _, mounted := range parseMountPoints(mountinfo) {
		if mounted == mount {
			return "", false, nil
		}
	}
	return mount, true, nil
}

// parseMountPoints returns the mount points listed in mountinfo (proc_pid_mountinfo(5)).
func parseMountPoints(mountinfo []byte) []string {
	var mounts []string
	for _, line := range strings.Split(string(mountinfo), "\n") {
		// Single spaces separate the fields; the kernel escapes space, tab, newline and
		// backslash in paths, nothing else. strings.Fields would also split at other white
		// space, e.g. a no-break space in the name of a drive.
		fields := strings.Split(line, " ")
		if len(fields) < 5 {
			continue
		}
		mounts = append(mounts, unescapeMountPath(fields[4]))
	}
	return mounts
}

// unescapeMountPath decodes the octal escapes (\040 for a space, …) of a mountinfo path.
func unescapeMountPath(path string) string {
	if !strings.Contains(path, `\`) {
		return path
	}
	var b strings.Builder
	for i := 0; i < len(path); i++ {
		if path[i] == '\\' && i+4 <= len(path) {
			code, err := strconv.ParseUint(path[i+1:i+4], 8, 8)
			if err == nil {
				b.WriteByte(byte(code))
				i += 3
				continue
			}
		}
		b.WriteByte(path[i])
	}
	return b.String()
}

// mountPointOf returns the longest mount point containing path, "" if none does.
func mountPointOf(mounts []string, path string) string {
	best := ""
	for _, mount := range mounts {
		if isBelow(path, mount) && len(mount) > len(best) {
			best = mount
		}
	}
	return best
}

// isBelow reports whether path is dir or below it. Both must be clean and absolute.
func isBelow(path, dir string) bool {
	if dir == "/" {
		return strings.HasPrefix(path, "/")
	}
	return path == dir || strings.HasPrefix(path, dir+"/")
}
