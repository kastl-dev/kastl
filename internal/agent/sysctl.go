package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	// procSysRoot is where kernel parameters are written.
	procSysRoot = "/proc/sys"
	// maxSysctlWarnings caps the number of individual sysctl errors reported as warnings.
	maxSysctlWarnings = 5
)

// sysctlSetting is a single kernel parameter assignment.
type sysctlSetting struct {
	key   string
	value string
	// ignoreMissing skips keys the kernel does not provide. Set for image sysctl.d files,
	// which often configure features a minimal VM kernel lacks (like systemd-sysctl,
	// which only logs such keys at debug level).
	ignoreMissing bool
	// ignoreErrors is set by a leading '-' in sysctl.d files.
	ignoreErrors bool
	// raiseOnly applies an integer value only if it is larger than the current one.
	raiseOnly bool
}

// defaultSysctls returns the kernel parameters systemd sets on regular systems (via its
// 50-default.conf) plus limits development tools commonly need. Image sysctl.d files are
// applied afterwards and may override them.
func defaultSysctls() []sysctlSetting {
	return []sysctlSetting{
		// Protect against /tmp races with links, FIFOs and regular files of other users.
		{key: "fs.protected_hardlinks", value: "1"},
		{key: "fs.protected_symlinks", value: "1"},
		{key: "fs.protected_regular", value: "1"},
		{key: "fs.protected_fifos", value: "1"},
		// Unprivileged ICMP echo (ping without setuid or capabilities).
		{key: "net.ipv4.ping_group_range", value: "0 2147483647"},
		{key: "kernel.pid_max", value: "4194304"},
		{key: "vm.max_map_count", value: "1048576"},
		// Editors, language servers and file watchers quickly exhaust the default of 128.
		{key: "fs.inotify.max_user_instances", value: "1024"},
		{key: "fs.inotify.max_user_watches", value: "524288", raiseOnly: true},
		// The only swap is zram (see setupZramSwap): swapping an anonymous page costs a
		// compression in RAM, not disk I/O, so it is weighted equal to dropping page cache.
		// Single pages instead of clusters of 8: readahead does not pay off without a disk.
		// Missing with a custom vm.kernel without swap support.
		{key: "vm.swappiness", value: "100", ignoreMissing: true},
		{key: "vm.page-cluster", value: "0", ignoreMissing: true},
	}
}

// sysctlDirs are the sysctl.d directories in order of precedence, as used by systemd-sysctl.
func sysctlDirs() []string {
	return []string{"/etc/sysctl.d", "/run/sysctl.d", "/usr/local/lib/sysctl.d", "/usr/lib/sysctl.d"}
}

// applySysctls applies the default kernel parameters and the image's sysctl configuration.
// root is the filesystem root holding the configuration, procSys the /proc/sys directory.
// Failures are returned as aggregated warnings.
func applySysctls(root, procSys string) []string {
	var errs []string

	errs = append(errs, applySysctlSettings(procSys, defaultSysctls())...)

	for _, file := range sysctlFiles(root) {
		data, err := os.ReadFile(file)
		if err != nil {
			errs = append(errs, fmt.Sprintf("read %s: %v", file, err))
			continue
		}
		settings := parseSysctlConf(string(data))
		for i := range settings {
			settings[i].ignoreMissing = true
		}
		errs = append(errs, applySysctlSettings(procSys, settings)...)
	}

	return summarizeSysctlErrors(errs)
}

// summarizeSysctlErrors returns at most maxSysctlWarnings warnings plus a count of the rest.
func summarizeSysctlErrors(errs []string) []string {
	if len(errs) <= maxSysctlWarnings {
		return errs
	}
	out := append([]string(nil), errs[:maxSysctlWarnings]...)
	return append(out, fmt.Sprintf("sysctl: %d more errors", len(errs)-maxSysctlWarnings))
}

// applySysctlSettings writes the settings to procSys and returns the errors not ignored.
func applySysctlSettings(procSys string, settings []sysctlSetting) []string {
	var errs []string
	for _, s := range settings {
		err := applySysctl(procSys, s)
		if err != nil && s.ignoreMissing && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil && !s.ignoreErrors {
			errs = append(errs, fmt.Sprintf("sysctl %s: %v", s.key, err))
		}
	}
	return errs
}

// applySysctl writes a single setting.
func applySysctl(procSys string, s sysctlSetting) error {
	rel, ok := sysctlPath(s.key)
	if !ok {
		return errors.New("invalid key")
	}
	path := filepath.Join(procSys, rel)

	if s.raiseOnly {
		raise, err := needsRaise(path, s.value)
		if err != nil {
			return err
		}
		if !raise {
			return nil
		}
	}

	return writeExisting(path, s.value+"\n")
}

// needsRaise reports whether the integer value is larger than the current one at path.
func needsRaise(path, value string) (bool, error) {
	want, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return false, fmt.Errorf("parse value %q: %w", value, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false, fmt.Errorf("read: %w", err)
	}
	current, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return false, fmt.Errorf("parse current value: %w", err)
	}
	return want > current, nil
}

// sysctlPath returns the path of key relative to /proc/sys. Keys without '/' use dots as
// separators; keys with '/' are paths in which dots are literal. Glob keys and keys that
// would leave /proc/sys are rejected.
func sysctlPath(key string) (string, bool) {
	key = strings.TrimPrefix(key, "/")
	if key == "" || strings.ContainsAny(key, "*?[") {
		return "", false
	}
	if !strings.Contains(key, "/") {
		key = strings.ReplaceAll(key, ".", "/")
	}
	for _, part := range strings.Split(key, "/") {
		if part == "" || part == "." || part == ".." {
			return "", false
		}
	}
	return key, true
}

// parseSysctlConf parses a sysctl.d file. Comment lines start with '#' or ';'; a leading
// '-' on the key ignores errors when applying the setting. Glob keys are skipped.
func parseSysctlConf(content string) []sysctlSetting {
	var settings []sysctlSetting
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)

		var ignore bool
		if strings.HasPrefix(key, "-") {
			ignore, key = true, strings.TrimSpace(key[1:])
		}
		if key == "" || strings.ContainsAny(key, "*?[") {
			continue
		}
		settings = append(settings, sysctlSetting{key: key, value: value, ignoreErrors: ignore})
	}
	return settings
}

// sysctlFiles returns the image's sysctl configuration files below root in the order
// systemd-sysctl applies them: *.conf files of all sysctl.d directories sorted by name,
// where a name in an earlier directory masks the same name in later ones, followed by
// /etc/sysctl.conf.
func sysctlFiles(root string) []string {
	byName := make(map[string]string)
	for _, dir := range sysctlDirs() {
		entries, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil {
			continue // Missing directories are normal.
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".conf") {
				continue
			}
			_, masked := byName[name]
			if !masked {
				byName[name] = filepath.Join(root, dir, name)
			}
		}
	}

	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)

	files := make([]string, 0, len(names)+1)
	for _, name := range names {
		files = append(files, byName[name])
	}

	conf := filepath.Join(root, "etc", "sysctl.conf")
	_, err := os.Stat(conf)
	if err == nil {
		files = append(files, conf)
	}
	return files
}
