package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// defaultLang is used when neither the seed nor /etc/environment sets LANG.
	defaultLang = "C.UTF-8"
	// runtimeDirBase holds the per-user runtime directories (XDG_RUNTIME_DIR).
	runtimeDirBase = "/run/user"
)

// runtimeDir returns the XDG runtime directory of uid.
func runtimeDir(uid int) string {
	return filepath.Join(runtimeDirBase, strconv.Itoa(uid))
}

// setupSession prepares what PAM (pam_env, pam_systemd) provides for logins on regular
// systems and returns the session environment. sshd runs without PAM, so the agent applies
// /etc/environment itself and creates the runtime directory that logind would create.
// /etc/security/limits.conf is not applied; the open file limit is set for all processes
// by reexecWithFileLimit instead.
//
// A runtime directory failure is returned as warning; only writing the profile is fatal.
func setupSession(seedEnv []string, user *guestUser) ([]string, []string, error) {
	var warnings []string

	err := ensureRuntimeDir(runtimeDirBase, user.UID, user.GID)
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("runtime directory: %v", err))
	}

	var etcEnv []string
	data, err := os.ReadFile("/etc/environment")
	if err == nil {
		etcEnv = parseEnvironmentFile(string(data))
	} else if !errors.Is(err, os.ErrNotExist) {
		warnings = append(warnings, fmt.Sprintf("read /etc/environment: %v", err))
	}

	env := sessionEnv(etcEnv, seedEnv, runtimeDir(user.UID))

	err = os.MkdirAll("/etc/profile.d", 0o755)
	if err != nil {
		return nil, warnings, fmt.Errorf("create /etc/profile.d: %w", err)
	}
	err = writeFile(envProfile, renderEnvProfile(env), 0o644)
	if err != nil {
		return nil, warnings, err
	}
	return env, warnings, nil
}

// ensureRuntimeDir creates base/<uid> with mode 0700 owned by uid:gid.
func ensureRuntimeDir(base string, uid, gid int) error {
	err := os.MkdirAll(base, 0o755)
	if err != nil {
		return fmt.Errorf("create %s: %w", base, err)
	}

	dir := filepath.Join(base, strconv.Itoa(uid))
	err = os.Mkdir(dir, 0o700)
	if err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	err = os.Chown(dir, uid, gid)
	if err != nil {
		return fmt.Errorf("chown %s: %w", dir, err)
	}
	err = os.Chmod(dir, 0o700)
	if err != nil {
		return fmt.Errorf("chmod %s: %w", dir, err)
	}
	return nil
}

// sessionEnv merges the environment of a login session. Seed variables override
// /etc/environment; LANG defaults to C.UTF-8; XDG_RUNTIME_DIR is always set to xdgRuntime.
func sessionEnv(etcEnv, seedEnv []string, xdgRuntime string) []string {
	var (
		keys   []string
		values = make(map[string]string)
	)
	set := func(kv string) {
		key, value, ok := strings.Cut(kv, "=")
		if !ok || !validEnvKey(key) {
			return
		}
		_, exists := values[key]
		if !exists {
			keys = append(keys, key)
		}
		values[key] = value
	}

	for _, kv := range etcEnv {
		set(kv)
	}
	for _, kv := range seedEnv {
		set(kv)
	}
	_, hasLang := values["LANG"]
	if !hasLang {
		set("LANG=" + defaultLang)
	}
	set("XDG_RUNTIME_DIR=" + xdgRuntime)

	env := make([]string, 0, len(keys))
	for _, key := range keys {
		env = append(env, key+"="+values[key])
	}
	return env
}

// parseEnvironmentFile parses /etc/environment: KEY=VALUE lines with optional matching
// single or double quotes around the value; blank lines and '#' comments are skipped.
// An "export " prefix is tolerated.
func parseEnvironmentFile(content string) []string {
	var env []string
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		line = strings.TrimPrefix(line, "export ")

		key, value, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || !validEnvKey(key) {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		env = append(env, key+"="+value)
	}
	return env
}
