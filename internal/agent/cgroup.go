package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	// cgroupRoot is the mount point of the cgroup v2 hierarchy.
	cgroupRoot = "/sys/fs/cgroup"
	// userCgroup is the cgroup delegated to the login user.
	userCgroup = "kastl.user"
	// sessionCgroup is the leaf below userCgroup that sshd and all sessions run in.
	sessionCgroup = "session"
)

// delegatedFiles are the files of a delegated cgroup the delegatee must own, see
// "Delegation Containment" in the kernel's cgroup-v2 documentation.
func delegatedFiles() []string {
	return []string{"cgroup.procs", "cgroup.threads", "cgroup.subtree_control"}
}

// setupCgroups delegates a cgroup subtree to the login user, as systemd does with
// user@<uid>.service, so rootless podman can apply resource limits. It returns the opened
// session cgroup directory, to be used with CLONE_INTO_CGROUP.
//
// Layout:
//
//	/                     PID 1 (the root cgroup is exempt from the no-internal-process rule)
//	/kastl.user           delegated to the user, no processes, all controllers enabled
//	/kastl.user/session   owned by the user, sshd and all sessions
//
// A cgroup with processes cannot enable controllers for its children, so kastl.user must stay
// empty and sshd sits in the leaf. Sessions inherit sshd's cgroup; because the user owns
// kastl.user, they may create sibling cgroups and move their processes there (podman does
// this). sshd itself runs as root in a user-owned cgroup: the user can then only limit or
// move it, which affects nobody but themselves.
func setupCgroups(root string, uid, gid int) (*os.File, error) {
	data, err := os.ReadFile(filepath.Join(root, "cgroup.controllers"))
	if err != nil {
		return nil, fmt.Errorf("read available controllers: %w", err)
	}
	controllers := strings.Fields(string(data))

	var errs []error
	errs = append(errs, enableControllers(root, controllers)...)

	user := filepath.Join(root, userCgroup)
	err = mkdirCgroup(user)
	if err != nil {
		return nil, errors.Join(append(errs, err)...)
	}

	data, err = os.ReadFile(filepath.Join(user, "cgroup.controllers"))
	if err != nil {
		return nil, errors.Join(append(errs, fmt.Errorf("read controllers of %s: %w", user, err))...)
	}
	errs = append(errs, enableControllers(user, strings.Fields(string(data)))...)

	session := filepath.Join(user, sessionCgroup)
	err = mkdirCgroup(session)
	if err != nil {
		return nil, errors.Join(append(errs, err)...)
	}

	for _, dir := range []string{user, session} {
		err = chownCgroup(dir, uid, gid)
		if err != nil {
			return nil, errors.Join(append(errs, err)...)
		}
	}

	f, err := os.Open(session)
	if err != nil {
		return nil, errors.Join(append(errs, fmt.Errorf("open %s: %w", session, err))...)
	}
	// Controller errors are not fatal: the cgroup is usable, just with fewer controllers.
	return f, errors.Join(errs...)
}

// enableControllers enables each controller for the children of dir. They are written one by
// one, so a single unsupported controller does not prevent the others.
func enableControllers(dir string, controllers []string) []error {
	var errs []error
	path := filepath.Join(dir, "cgroup.subtree_control")
	for _, c := range controllers {
		err := writeExisting(path, "+"+c)
		if err != nil {
			errs = append(errs, fmt.Errorf("enable controller %s in %s: %w", c, dir, err))
		}
	}
	return errs
}

// mkdirCgroup creates a cgroup directory; an existing one is reused.
func mkdirCgroup(dir string) error {
	err := os.Mkdir(dir, 0o755)
	if err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("create cgroup %s: %w", dir, err)
	}
	return nil
}

// chownCgroup hands a cgroup directory and its delegation files to uid:gid.
func chownCgroup(dir string, uid, gid int) error {
	err := os.Chown(dir, uid, gid)
	if err != nil {
		return fmt.Errorf("chown %s: %w", dir, err)
	}
	for _, name := range delegatedFiles() {
		path := filepath.Join(dir, name)
		err = os.Chown(path, uid, gid)
		if err != nil {
			return fmt.Errorf("chown %s: %w", path, err)
		}
	}
	return nil
}

// writeExisting writes content to an existing file such as a cgroup or proc file.
func writeExisting(path, content string) error {
	// The errors are *os.PathError values that already name the operation and the path;
	// wrapping them again would repeat both ("open p: open p: ...").
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteString(content)
	if err != nil {
		_ = f.Close() // The write error takes precedence.
		return err
	}
	return f.Close()
}
