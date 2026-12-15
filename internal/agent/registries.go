package agent

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/kastl-dev/kastl/internal/seed"
)

// registryAuthFiles are the files of the login user's container registry logins, relative
// to the home: podman, buildah and skopeo (a login with `podman login` goes to
// $XDG_RUNTIME_DIR and wins until reboot), docker.
func registryAuthFiles() []string {
	return []string{".config/containers/auth.json", ".docker/config.json"}
}

// setupRegistryLogins writes the registry logins of credentials (placeholders as passwords)
// into the login user's auth files, keeps the user's other entries and removes kastl's
// entries of hosts no longer configured. It returns warnings.
func setupRegistryLogins(user *guestUser, logins []seed.RegistryLogin) []string {
	var warnings []string
	for _, file := range registryAuthFiles() {
		err := updateAuthFile(user, file, logins)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("container registry logins in ~/%s: %v", file, err))
		}
	}
	return warnings
}

// updateAuthFile brings the "auths" of one auth file in line with logins.
func updateAuthFile(user *guestUser, file string, logins []seed.RegistryLogin) error {
	if len(logins) == 0 {
		_, err := os.Lstat(filepath.Join(user.Home, file))
		if errors.Is(err, fs.ErrNotExist) {
			return nil // Nothing to log in, nothing of kastl's to remove.
		}
	}
	dir, err := openUserDir(user, filepath.Dir(file))
	if err != nil {
		if len(logins) == 0 {
			return nil // Only cleaning up: a directory kastl cannot use holds nothing of kastl's.
		}
		return err
	}
	defer func() {
		_ = dir.Close() // Read-only directory descriptor.
	}()
	name := filepath.Base(file)

	config := map[string]any{}
	existing, err := readAt(dir, name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	case len(strings.TrimSpace(string(existing))) > 0:
		err = json.Unmarshal(existing, &config)
		if err != nil && len(logins) == 0 {
			return nil // Only cleaning up: kastl wrote no file it cannot read.
		}
		if err != nil {
			return fmt.Errorf("not JSON, left unchanged: %w", err)
		}
	}
	auths, _ := config["auths"].(map[string]any)
	before := maps.Clone(auths)
	if auths == nil {
		auths = map[string]any{}
	}
	wanted := map[string]string{}
	for _, login := range logins {
		wanted[login.Host] = base64.StdEncoding.EncodeToString([]byte(login.Username + ":" + login.Password))
	}
	for host, entry := range auths {
		_, keep := wanted[host]
		if !keep && isKastlAuth(entry) {
			delete(auths, host)
		}
	}
	for host, auth := range wanted {
		auths[host] = map[string]any{"auth": auth}
	}
	if authsEqual(before, auths) {
		return nil
	}
	config["auths"] = auths
	data, err := json.MarshalIndent(config, "", "\t")
	if err != nil {
		return fmt.Errorf("encode: %w", err)
	}
	return writeUserFileAt(dir, name, append(data, '\n'), user)
}

// isKastlAuth reports whether an auths entry is one kastl wrote (its password is a
// credential placeholder).
func isKastlAuth(entry any) bool {
	fields, _ := entry.(map[string]any)
	auth, _ := fields["auth"].(string)
	decoded, err := base64.StdEncoding.DecodeString(auth)
	if err != nil {
		return false
	}
	_, password, _ := strings.Cut(string(decoded), ":")
	return strings.HasPrefix(password, "kastl_") && strings.HasSuffix(password, "_placeholder")
}

// authsEqual compares two auths maps by their JSON encoding.
func authsEqual(a, b map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	encodedA, errA := json.Marshal(a)
	encodedB, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(encodedA) == string(encodedB)
}
