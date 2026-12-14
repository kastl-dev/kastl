package gpu

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// managerHint explains how a systemd user manager gets new groups and limits.
const managerHint = "the systemd user manager, which runs the VM, keeps the groups and limits it started with: " +
	"log out of all sessions or reboot"

// ManagerProblems reports why the systemd user manager with PID pid (proc is /proc) could not
// pass the GPUs through although the current process can: a device node (see DeviceNodes) it
// cannot read and write because it lacks the node's group, typically joined after it started
// ('kastl gpu setup' gives the group kvm access), or a locked-memory limit below memory (the
// LimitMEMLOCK of user@.service applies from its next start). Nodes with ACLs are skipped:
// their access depends on more than owner, group and mode.
func ManagerProblems(proc string, pid int, nodes []string, memory int64) ([]string, error) {
	dir := filepath.Join(proc, strconv.Itoa(pid))
	uid, groups, err := processCredentials(filepath.Join(dir, "status"))
	if err != nil {
		return nil, err
	}

	var problems []string
	for _, node := range nodes {
		var stat unix.Stat_t
		err = unix.Stat(node, &stat)
		if err != nil {
			continue // Reported by the checks of the current process.
		}
		if HasACL(node) || canReadWrite(stat, uid, groups) {
			continue
		}
		problems = append(problems, fmt.Sprintf("%s needs the group with ID %d, which the VM's user manager lacks (%s)",
			node, stat.Gid, managerHint))
	}

	limit, err := lockedMemoryLimit(filepath.Join(dir, "limits"))
	if err != nil {
		return nil, err
	}
	if limit >= 0 && memory > 0 && limit < memory {
		problems = append(problems, fmt.Sprintf("the locked-memory limit of the VM's user manager is %d MiB, the VM pins "+
			"%d MiB (%s)", limit>>20, memory>>20, managerHint))
	}
	return problems, nil
}

// canReadWrite reports whether a process with uid and groups may read and write a file with
// stat by its owner, group and mode.
func canReadWrite(stat unix.Stat_t, uid uint32, groups []uint32) bool {
	switch {
	case uid == 0:
		return true
	case stat.Uid == uid:
		return stat.Mode&0o600 == 0o600
	case slices.Contains(groups, stat.Gid):
		return stat.Mode&0o060 == 0o060
	default:
		return stat.Mode&0o006 == 0o006
	}
}

// HasACL reports whether the file at path has a POSIX access ACL (e.g. from logind's uaccess),
// which can grant access beyond what the mode bits show.
func HasACL(path string) bool {
	_, err := unix.Getxattr(path, "system.posix_acl_access", nil)
	return err == nil
}

// processCredentials reads the effective UID and all group IDs (primary and supplementary)
// of a process from its /proc/<pid>/status.
func processCredentials(statusPath string) (uint32, []uint32, error) {
	data, err := os.ReadFile(statusPath)
	if err != nil {
		return 0, nil, fmt.Errorf("read %s: %w", statusPath, err)
	}
	var (
		uid       uint32
		groups    []uint32
		uidFound  bool
		gidsFound bool
	)
	for line := range strings.SplitSeq(string(data), "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields := strings.Fields(value)
		switch key {
		case "Uid", "Gid":
			// Real, effective, saved, filesystem: the effective one counts.
			if len(fields) < 2 {
				return 0, nil, fmt.Errorf("%s: invalid %s line %q", statusPath, key, line)
			}
			id, err := strconv.ParseUint(fields[1], 10, 32)
			if err != nil {
				return 0, nil, fmt.Errorf("%s: invalid %s line %q", statusPath, key, line)
			}
			if key == "Uid" {
				uid, uidFound = uint32(id), true
			} else {
				groups, gidsFound = append(groups, uint32(id)), true
			}
		case "Groups":
			for _, field := range fields {
				id, err := strconv.ParseUint(field, 10, 32)
				if err != nil {
					return 0, nil, fmt.Errorf("%s: invalid Groups line %q", statusPath, line)
				}
				groups = append(groups, uint32(id))
			}
		}
	}
	if !uidFound || !gidsFound {
		return 0, nil, fmt.Errorf("%s: no Uid or Gid line", statusPath)
	}
	return uid, groups, nil
}

// lockedMemoryLimit returns the hard locked-memory limit in bytes from /proc/<pid>/limits,
// -1 if it is unlimited.
func lockedMemoryLimit(limitsPath string) (int64, error) {
	data, err := os.ReadFile(limitsPath)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", limitsPath, err)
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		rest, ok := strings.CutPrefix(line, "Max locked memory")
		if !ok {
			continue
		}
		// Soft limit, hard limit, unit.
		fields := strings.Fields(rest)
		if len(fields) < 2 {
			break
		}
		if fields[1] == "unlimited" {
			return -1, nil
		}
		limit, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			break
		}
		return limit, nil
	}
	return 0, errors.New(limitsPath + ": no valid 'Max locked memory' line")
}
