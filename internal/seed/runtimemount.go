package seed

import (
	"fmt"
	"regexp"
)

const (
	// RuntimeMountDir is where the agent mounts the shares added while the VM runs
	// ('kastl mount'): a root-owned tmpfs it creates at boot, one directory per share.
	RuntimeMountDir = "/mnt/host"
	// MaxRuntimeMounts bounds the shares added while the VM runs.
	MaxRuntimeMounts = 8
)

var (
	runtimeMountNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	runtimeMountTagRe  = regexp.MustCompile(`^kastl-rt[1-9][0-9]{0,8}$`)
)

// ValidateRuntimeMountName checks the name of a share added while the VM runs: it becomes a
// directory below RuntimeMountDir.
func ValidateRuntimeMountName(name string) error {
	if !runtimeMountNameRe.MatchString(name) {
		return fmt.Errorf("mount name %q: use 1 to 32 lowercase letters, digits and '-', starting with a letter or digit", name)
	}
	return nil
}

// RuntimeMountTag returns the virtiofs tag (also the device ID in cloud-hypervisor) of the
// n-th share added while the VM runs (n ≥ 1). The daemon never reuses n: a device the guest
// did not release keeps its ID until the VM stops.
func RuntimeMountTag(n int) string {
	return fmt.Sprintf("kastl-rt%d", n)
}

// ValidRuntimeMountTag reports whether tag is a tag of RuntimeMountTag, never one of the
// shares of the seed (MountTag).
func ValidRuntimeMountTag(tag string) bool {
	return runtimeMountTagRe.MatchString(tag)
}
