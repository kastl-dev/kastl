package agent

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/seed"
)

func readAuths(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var config map[string]any
	require.NoError(t, json.Unmarshal(data, &config))
	auths, _ := config["auths"].(map[string]any)
	return auths
}

func basicAuth(user, password string) map[string]any {
	return map[string]any{"auth": base64.StdEncoding.EncodeToString([]byte(user + ":" + password))}
}

func TestSetupRegistryLogins(t *testing.T) {
	home := t.TempDir()
	user := &guestUser{Name: "dev", UID: os.Getuid(), GID: os.Getgid(), Home: home}
	podman := filepath.Join(home, ".config/containers/auth.json")
	docker := filepath.Join(home, ".docker/config.json")

	assert.Empty(t, setupRegistryLogins(user, nil))
	assert.NoDirExists(t, filepath.Join(home, ".docker"), "nothing to do, nothing created")

	logins := []seed.RegistryLogin{{Host: "git.example.com", Username: "kastl", Password: "kastl_gitea_placeholder"}}
	assert.Empty(t, setupRegistryLogins(user, logins))
	for _, path := range []string{podman, docker} {
		assert.Equal(t, map[string]any{"git.example.com": basicAuth("kastl", "kastl_gitea_placeholder")}, readAuths(t, path))
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}

	// The user's own entries and settings stay; kastl's entry of a removed credential goes.
	require.NoError(t, os.WriteFile(docker, []byte(`{"auths":{"docker.io":{"auth":"dXNlcjpwdw=="},`+
		`"git.example.com":{"auth":"`+basicAuth("kastl", "kastl_gitea_placeholder")["auth"].(string)+`"}},"credsStore":"pass"}`), 0o600))
	assert.Empty(t, setupRegistryLogins(user, nil))
	assert.Equal(t, map[string]any{"docker.io": map[string]any{"auth": "dXNlcjpwdw=="}}, readAuths(t, docker))
	data, err := os.ReadFile(docker)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"credsStore": "pass"`)
	assert.Empty(t, readAuths(t, podman))

	// A login of the user's own for the host is replaced by the credential's.
	require.NoError(t, os.WriteFile(podman, []byte(`{"auths":{"git.example.com":{"auth":"bWU6c2VjcmV0"}}}`), 0o600))
	assert.Empty(t, setupRegistryLogins(user, logins))
	assert.Equal(t, map[string]any{"git.example.com": basicAuth("kastl", "kastl_gitea_placeholder")}, readAuths(t, podman))
}

func TestSetupRegistryLoginsUnsafeFiles(t *testing.T) {
	home := t.TempDir()
	user := &guestUser{Name: "dev", UID: os.Getuid(), GID: os.Getgid(), Home: home}
	logins := []seed.RegistryLogin{{Host: "git.example.com", Username: "kastl", Password: "kastl_gitea_placeholder"}}

	// A symlinked directory is not followed (the agent runs as root).
	elsewhere := t.TempDir()
	require.NoError(t, os.Symlink(elsewhere, filepath.Join(home, ".docker")))
	// A file that is no JSON is left alone.
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".config/containers"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".config/containers/auth.json"), []byte("garbage"), 0o600))

	warnings := setupRegistryLogins(user, logins)
	require.Len(t, warnings, 2)
	assert.Contains(t, warnings[0], "not JSON")
	assert.Contains(t, warnings[1], "not a symlink")
	entries, err := os.ReadDir(elsewhere)
	require.NoError(t, err)
	assert.Empty(t, entries)
	data, err := os.ReadFile(filepath.Join(home, ".config/containers/auth.json"))
	require.NoError(t, err)
	assert.Equal(t, "garbage", string(data))

	assert.Empty(t, setupRegistryLogins(user, nil), "only cleaning up: unusable files are no warning")
}

func TestIsKastlAuth(t *testing.T) {
	assert.True(t, isKastlAuth(basicAuth("kastl", "kastl_gitea_placeholder")))
	assert.False(t, isKastlAuth(basicAuth("me", "secret")))
	assert.False(t, isKastlAuth(map[string]any{"auth": "%%%"}))
	assert.False(t, isKastlAuth("x"))
}
