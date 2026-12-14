// Package version reports the version of the kastl binary.
package version

import (
	"runtime/debug"
)

// version is set at build time (task build: -ldflags "-X …/internal/version.version=<git describe>").
// It is the only package-level variable that changes, and only through the linker.
var version string

// Unknown is the version of a build without version information (go test, go run outside a
// Git work tree).
const Unknown = "devel"

// String returns the version of this binary: the one set at build time, otherwise the Git
// commit recorded by the Go toolchain (with "-dirty" for uncommitted changes), otherwise Unknown.
func String() string {
	if version != "" {
		return version
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return Unknown
	}
	return fromBuildSettings(info.Settings)
}

// fromBuildSettings derives the version from the VCS settings of the Go build info.
func fromBuildSettings(settings []debug.BuildSetting) string {
	var revision string
	var modified bool
	for _, setting := range settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			modified = setting.Value == "true"
		}
	}
	if revision == "" {
		return Unknown
	}
	if len(revision) > 12 {
		revision = revision[:12]
	}
	if modified {
		revision += "-dirty"
	}
	return revision
}
