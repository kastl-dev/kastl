package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/kastl-dev/kastl/internal/seed"
)

// zoneinfoDir holds the zoneinfo files on the host.
const zoneinfoDir = "/usr/share/zoneinfo"

// timezoneRe matches IANA time zone names such as "Europe/Vienna" or "Etc/GMT+1".
var timezoneRe = regexp.MustCompile(`^[A-Za-z0-9_+-]+(/[A-Za-z0-9_+-]+)*$`)

// machineID returns the stable /etc/machine-id of the VM with the given ID. It is derived
// from the ID and formatted like a random UUID v4, as systemd expects of machine IDs.
func machineID(vmID string) string {
	sum := sha256.Sum256([]byte("kastl-machine-id:" + vmID))
	id := sum[:16]
	id[6] = id[6]&0x0f | 0x40 // Version 4.
	id[8] = id[8]&0x3f | 0x80 // RFC 4122 variant.
	return hex.EncodeToString(id)
}

// hostTimezone returns the IANA time zone name of the host, or "" if it is unknown.
func hostTimezone() string {
	link, err := os.Readlink("/etc/localtime")
	if err != nil {
		link = "" // Not a symlink or missing: only $TZ can tell the zone.
	}
	return timezoneFrom(os.Getenv("TZ"), link)
}

// hostTimezoneData returns the TZif content of the named zone on the host, or nil if it
// cannot be read. It is best effort: without it the guest needs the zone in its image.
func hostTimezoneData(name string) []byte {
	if !validTimezone(name) {
		return nil
	}
	data, err := readTZif(filepath.Join(zoneinfoDir, name))
	if err != nil {
		return nil
	}
	return data
}

// readTZif reads a zoneinfo file and checks its format and size.
func readTZif(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open zoneinfo: %w", err)
	}
	defer func() {
		_ = f.Close() // Read-only file.
	}()

	data, err := io.ReadAll(io.LimitReader(f, seed.MaxTZifSize+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if !seed.IsTZif(data) {
		return nil, errors.New(path + " is not a zoneinfo file or too large")
	}
	return data, nil
}

// timezoneFrom returns the time zone name from the TZ variable or, if TZ is unset or not a
// plain zone name, from the target of the /etc/localtime symlink. It returns "" if neither
// yields a valid name.
func timezoneFrom(tzEnv, localtimeLink string) string {
	name := strings.TrimPrefix(tzEnv, ":")
	if strings.HasPrefix(name, "/") {
		name = zoneFromPath(name)
	}
	if validTimezone(name) {
		return name
	}

	return zoneFromPath(localtimeLink)
}

// zoneFromPath returns the zone name after the last "zoneinfo/" path component of path,
// e.g. "Europe/Vienna" for "/usr/share/zoneinfo/Europe/Vienna".
func zoneFromPath(path string) string {
	const marker = "zoneinfo/"
	index := strings.LastIndex(path, marker)
	if index < 0 || (index > 0 && path[index-1] != '/') {
		return ""
	}
	name := path[index+len(marker):]
	// Distributions keep variants in subdirectories such as posix/ and right/.
	name = strings.TrimPrefix(strings.TrimPrefix(name, "posix/"), "right/")
	if !validTimezone(name) {
		return ""
	}
	return name
}

// validTimezone reports whether name is a safe IANA time zone name.
func validTimezone(name string) bool {
	if name == "" || strings.Contains(name, "..") {
		return false
	}
	return timezoneRe.MatchString(name)
}
