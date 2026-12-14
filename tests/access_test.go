//go:build e2e

package tests

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

// remoteKeyFile names the key of the "other computer" in testProxy, authorized by
// 'kastl __remote-authorize' and accepted by the VM after its next start (testProxyNewKey).
const remoteKeyFile = "remote_id_ed25519"

// proxySSH runs script in the VM with plain ssh through 'kastl __proxy <id>.desktop', the
// way 'kastl remote add' configures it on another computer (there through an SSH login).
func proxySSH(t *testing.T, p *project, user, keyFile, script string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "ssh", "-F", "/dev/null",
		"-o", "ProxyCommand="+p.bin+" __proxy %n desktop %r",
		"-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "-o", "LogLevel=ERROR",
		"-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes", "-i", keyFile,
		user+"@"+p.ID+".desktop", script)
	out, err := cmd.CombinedOutput()
	t.Logf("$ ssh %s.desktop %s\n%s", p.ID, script, out)
	return strings.TrimSpace(string(out)), err
}

// testProxy reaches the sshd of the VM through 'kastl __proxy' (vsock, no TCP port) and
// authorizes the key of another computer with 'kastl __remote-authorize'.
func testProxy(t *testing.T, p *project) {
	out, err := proxySSH(t, p, "dev", filepath.Join(p.DataDir(), "id_ed25519"), "hostname")
	require.NoError(t, err)
	assert.Equal(t, p.ID, out)

	// A VM that does not run is reported on stderr, which ssh shows.
	cmd := exec.Command(p.bin, "__proxy", "no-such-vm.desktop", "desktop", "dev")
	stderr, err := cmd.CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(stderr), `VM "no-such-vm" is not running`)

	// A wrong login user is explained instead of being refused by sshd.
	out, err = proxySSH(t, p, "root", filepath.Join(p.DataDir(), "id_ed25519"), "true")
	require.Error(t, err)
	assert.Contains(t, out, `VM "`+p.ID+`" uses the login user "dev", not "root": ssh dev@`+p.ID+`.desktop`)

	// The other computer's key: added to the authorized keys of kastl, not yet in the VM.
	keyFile := remoteKeyPath(p)
	pub := writeTestKey(t, keyFile)

	cmd = exec.Command(p.bin, "__remote-authorize")
	cmd.Stdin = strings.NewReader(pub + " e2e-laptop\n")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Run())
	var reply struct {
		Kastl   string            `json:"kastl"`
		Added   bool              `json:"added"`
		Restart []string          `json:"restart"`
		Users   map[string]string `json:"users"`
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &reply))
	assert.True(t, reply.Added)
	assert.Contains(t, reply.Restart, p.ID, "the running VM needs a restart for the key")
	assert.True(t, filepath.IsAbs(reply.Kastl))
	assert.Equal(t, "dev", reply.Users[p.ID], "the login user of the VM for the SSH config of the other computer")

	_, err = proxySSH(t, p, "dev", keyFile, "true")
	require.Error(t, err, "the running VM does not know the new key yet")
}

// testProxyNewKey checks that the VM accepts the key of testProxy after its restart.
func testProxyNewKey(t *testing.T, p *project) {
	keyFile := remoteKeyPath(p)
	out, err := proxySSH(t, p, "dev", keyFile, "id -un")
	require.NoError(t, err)
	assert.Equal(t, "dev", out)
}

// writeTestKey writes a new ed25519 private key to path and returns its public key line.
func writeTestKey(t *testing.T, path string) string {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	block, err := ssh.MarshalPrivateKey(priv, "")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(block), 0o600))
	sshPub, err := ssh.NewPublicKey(pub)
	require.NoError(t, err)
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
}

// remoteKeyPath returns the key file of testProxy in the test home (TestMain), which outlives
// the steps.
func remoteKeyPath(p *project) string {
	return filepath.Join(os.Getenv("HOME"), p.ID+"-"+remoteKeyFile)
}
