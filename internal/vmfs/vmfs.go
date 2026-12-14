// Package vmfs shares host directories into the guest with virtiofsd.
package vmfs

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
)

// Share describes one host directory exported to the guest.
type Share struct {
	// Tag is the virtiofs tag the guest mounts.
	Tag string `json:"tag"`
	// Socket is the vhost-user socket shared with cloud-hypervisor.
	Socket string `json:"socket"`
	// Source is the host directory.
	Source   string `json:"source"`
	ReadOnly bool   `json:"readOnly"`
	// GuestUID and GuestGID are mapped to the invoking host user, so the guest
	// login user owns the files of the host user.
	GuestUID int `json:"guestUid"`
	GuestGID int `json:"guestGid"`
}

// virtiofsdCandidates are locations of virtiofsd outside PATH (e.g. Arch Linux, Fedora).
func virtiofsdCandidates() []string {
	return []string{"/usr/lib/virtiofsd", "/usr/libexec/virtiofsd", "/usr/lib/qemu/virtiofsd"}
}

// FindVirtiofsd returns the path of the virtiofsd binary.
func FindVirtiofsd() (string, error) {
	path, err := exec.LookPath("virtiofsd")
	if err == nil {
		return path, nil
	}
	for _, candidate := range virtiofsdCandidates() {
		info, statErr := os.Stat(candidate)
		if statErr == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", errors.New("virtiofsd not found in PATH or " + fmt.Sprint(virtiofsdCandidates()))
}

// Command returns the argv to run virtiofsd for the share.
//
// virtiofsd runs inside a user namespace created by 'unshare -r', where the invoking
// host user is root. This allows the chroot sandbox (blocks '..' and symlink escapes
// out of the shared directory) without real root privileges. --translate-uid/gid map
// the guest login user to that namespace root, i.e. to the host user.
func (s Share) Command(virtiofsd string) []string {
	args := []string{
		"unshare", "--user", "--map-root-user", "--",
		virtiofsd,
		"--socket-path", s.Socket,
		"--shared-dir", s.Source,
		"--sandbox", "chroot",
		"--log-level", "warn",
	}
	if s.GuestUID != 0 {
		args = append(args, "--translate-uid", fmt.Sprintf("map:%d:0:1", s.GuestUID))
	}
	if s.GuestGID != 0 {
		args = append(args, "--translate-gid", fmt.Sprintf("map:%d:0:1", s.GuestGID))
	}
	if s.ReadOnly {
		args = append(args, "--readonly")
	}
	return args
}
