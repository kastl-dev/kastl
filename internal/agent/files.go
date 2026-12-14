package agent

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/kastl-dev/kastl/internal/seed"
)

var (
	// machineIDRe matches a valid /etc/machine-id value.
	machineIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)
	// timezoneRe matches IANA time zone names such as "Europe/Vienna" or "Etc/GMT+1".
	timezoneRe = regexp.MustCompile(`^[A-Za-z0-9_+-]+(/[A-Za-z0-9_+-]+)*$`)
)

// setupFiles creates the runtime files systemd-tmpfiles, systemd-machine-id-setup and
// timedated provide on regular systems. root is the filesystem root. Failures are
// returned as warnings.
func setupFiles(root, machineID, timezone string, timezoneData []byte) []string {
	var warnings []string

	utmpGID := 0
	group, err := user.LookupGroup("utmp")
	if err == nil {
		gid, parseErr := strconv.Atoi(group.Gid)
		if parseErr == nil {
			utmpGID = gid
		}
	}
	warnings = append(warnings, setupTmpfiles(root, utmpGID)...)

	err = writeMachineID(root, machineID)
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("machine-id: %v", err))
	}

	err = setTimezone(root, timezone, timezoneData)
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("timezone: %v", err))
	}
	return warnings
}

// setupTmpfiles creates the standard runtime paths below root that container images often
// lack because systemd-tmpfiles creates them at boot. Existing paths are left alone.
func setupTmpfiles(root string, utmpGID int) []string {
	var warnings []string
	addErr := func(err error) {
		if err != nil {
			warnings = append(warnings, err.Error())
		}
	}

	addErr(ensureSymlink(root, "etc/mtab", "../proc/self/mounts"))
	addErr(ensureDir(root, "run/lock", 0o755))
	addErr(ensureDir(root, "var", 0o755))
	addErr(ensureSymlink(root, "var/run", "../run"))
	addErr(ensureSymlink(root, "var/lock", "../run/lock"))
	addErr(ensureDir(root, "var/tmp", os.ModeSticky|0o777))
	addErr(ensureDir(root, "var/log", 0o755))
	addErr(ensureUtmp(root, utmpGID))
	return warnings
}

// ensureSymlink creates root/rel as a symlink to target unless the path exists.
func ensureSymlink(root, rel, target string) error {
	path := filepath.Join(root, rel)
	_, err := os.Lstat(path)
	if err == nil {
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	err = os.Symlink(target, path)
	if err != nil {
		return fmt.Errorf("link %s: %w", path, err)
	}
	return nil
}

// ensureDir creates root/rel with mode unless the path exists. The mode is set explicitly
// because the umask would clear the sticky and write bits.
func ensureDir(root, rel string, mode os.FileMode) error {
	path := filepath.Join(root, rel)
	_, err := os.Lstat(path)
	if err == nil {
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	err = os.Mkdir(path, mode.Perm())
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	err = os.Chmod(path, mode)
	if err != nil {
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	return nil
}

// ensureUtmp creates an empty root/run/utmp owned by root:utmp, needed by who and w.
func ensureUtmp(root string, gid int) error {
	path := filepath.Join(root, "run", "utmp")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o664)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	err = f.Close()
	if err != nil {
		return fmt.Errorf("close %s: %w", path, err)
	}

	err = os.Chmod(path, 0o664)
	if err != nil {
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	err = os.Chown(path, -1, gid)
	if err != nil {
		return fmt.Errorf("chown %s: %w", path, err)
	}
	return nil
}

// writeMachineID writes root/etc/machine-id. A valid id from the host is always written,
// because images may bake in an id that would then be shared by all VMs. Without one,
// a valid existing id is kept and otherwise a random id is generated.
func writeMachineID(root, id string) error {
	path := filepath.Join(root, "etc", "machine-id")

	if !machineIDRe.MatchString(id) {
		data, err := os.ReadFile(path)
		if err == nil && machineIDRe.MatchString(strings.TrimSpace(string(data))) {
			return nil
		}
		id, err = randomMachineID()
		if err != nil {
			return err
		}
	}

	// Remove first: the file is usually read-only or a symlink (e.g. to /run/machine-id).
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	err = os.WriteFile(path, []byte(id+"\n"), 0o444)
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// randomMachineID returns a random machine id.
func randomMachineID() (string, error) {
	buf := make([]byte, 16)
	_, err := rand.Read(buf)
	if err != nil {
		return "", fmt.Errorf("generate machine id: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// validTimezone reports whether tz is a safe IANA time zone name.
func validTimezone(tz string) bool {
	return timezoneRe.MatchString(tz)
}

// setTimezone points root/etc/localtime to the zoneinfo file of tz and writes
// root/etc/timezone. If the image lacks the zone (no tzdata), data, the zone's TZif
// content from the host, is installed as /etc/localtime instead. An empty tz keeps the
// image setting.
func setTimezone(root, tz string, data []byte) error {
	if tz == "" {
		return nil
	}
	if !validTimezone(tz) {
		return fmt.Errorf("invalid time zone %q", tz)
	}

	zoneinfo := filepath.Join("/usr/share/zoneinfo", tz)
	info, err := os.Stat(filepath.Join(root, zoneinfo))
	useHostData := false
	switch {
	case err == nil && !info.Mode().IsRegular():
		return fmt.Errorf("time zone %q is not a zoneinfo file", tz)
	case errors.Is(err, os.ErrNotExist) && seed.IsTZif(data):
		useHostData = true
	case errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("time zone %q not available in the image (install tzdata)", tz)
	case err != nil:
		return fmt.Errorf("stat zoneinfo of %q: %w", tz, err)
	}

	localtime := filepath.Join(root, "etc", "localtime")
	err = os.Remove(localtime)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", localtime, err)
	}
	if useHostData {
		err = writeFile(localtime, string(data), 0o644)
	} else {
		err = os.Symlink(zoneinfo, localtime)
	}
	if err != nil {
		return fmt.Errorf("set %s: %w", localtime, err)
	}

	return writeFile(filepath.Join(root, "etc", "timezone"), tz+"\n", 0o644)
}
