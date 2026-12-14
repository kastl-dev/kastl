package sshcfg

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func validRemote() RemoteHost {
	return RemoteHost{
		Host:         "desktop",
		User:         "dev",
		KastlPath:    "/home/me/.local/bin/kastl",
		IdentityFile: "/home/me/.local/share/kastl/remote/id_ed25519",
	}
}

func TestRemoteHostConfig(t *testing.T) {
	cfg, err := validRemote().Config()
	require.NoError(t, err)
	assert.Equal(t, GeneratedHeader+`
Host *.desktop
  User dev
  ProxyCommand ssh -T -- desktop /home/me/.local/bin/kastl __proxy %n desktop %r
  IdentityFile "/home/me/.local/share/kastl/remote/id_ed25519"
  IdentitiesOnly yes
  StrictHostKeyChecking no
  UserKnownHostsFile /dev/null
  ForwardAgent no
  ForwardX11 no
  ServerAliveInterval 30
  LogLevel ERROR
`, cfg)
}

func TestRemoteHostConfigRejectsUnsafeValues(t *testing.T) {
	tests := []struct {
		name   string
		change func(r *RemoteHost)
	}{
		{name: "host option", change: func(r *RemoteHost) { r.Host = "-oProxyCommand=sh" }},
		{name: "host with user", change: func(r *RemoteHost) { r.Host = "me@desktop" }},
		{name: "host with space", change: func(r *RemoteHost) { r.Host = "desk top" }},
		{name: "host with token", change: func(r *RemoteHost) { r.Host = "desk%h" }},
		{name: "dotted host", change: func(r *RemoteHost) { r.Host = "home.example.com" }},
		{name: "empty user", change: func(r *RemoteHost) { r.User = "" }},
		{name: "user with newline", change: func(r *RemoteHost) { r.User = "kastl\nProxyCommand sh" }},
		{name: "relative kastl", change: func(r *RemoteHost) { r.KastlPath = "bin/kastl" }},
		{name: "kastl with space", change: func(r *RemoteHost) { r.KastlPath = "/home/me/my bin/kastl" }},
		{name: "kastl with shell", change: func(r *RemoteHost) { r.KastlPath = "/home/me/$(x)/dev" }},
		{name: "kastl with token", change: func(r *RemoteHost) { r.KastlPath = "/home/%u/kastl" }},
		{name: "kastl with dotdot", change: func(r *RemoteHost) { r.KastlPath = "/home/../kastl" }},
		{name: "identity with quote", change: func(r *RemoteHost) { r.IdentityFile = `/home/"x` }},
		{name: "exception with wildcard", change: func(r *RemoteHost) { r.Users = map[string]string{"*": "root"} }},
		{name: "exception user", change: func(r *RemoteHost) { r.Users = map[string]string{"proj": "a b"} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := validRemote()
			tt.change(&r)
			_, err := r.Config()
			require.Error(t, err)
		})
	}
}

func TestRemoteHostWriteConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	path, err := validRemote().WriteConfig()
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, ".ssh", "config.d", "kastl-remote@desktop.conf"), path)
	generated, err := IsGenerated(path)
	require.NoError(t, err)
	assert.True(t, generated)

	_, err = validRemote().WriteConfig()
	require.NoError(t, err, "its own file is overwritten")

	require.NoError(t, os.WriteFile(path, []byte("Host mine\n"), 0o600))
	_, err = validRemote().WriteConfig()
	require.ErrorContains(t, err, "not written by kastl")
}

func TestRemoteHostConfigExceptions(t *testing.T) {
	r := validRemote()
	r.Users = map[string]string{"zeta": "root", "alpha.web": "alice"}
	cfg, err := r.Config()
	require.NoError(t, err)

	// The VM blocks come first, sorted: ssh takes the first value of an option.
	want := GeneratedHeader + "\nHost alpha.web.desktop\n  User alice\n\nHost zeta.desktop\n  User root\n\nHost *.desktop\n  User dev\n"
	assert.True(t, strings.HasPrefix(cfg, want), cfg)
}

func TestReadUser(t *testing.T) {
	dir := t.TempDir()
	host := Host{
		Alias: "kastl-proj", Port: 2222, User: "alice",
		IdentityFile: "/k", KnownHosts: filepath.Join(dir, "known_hosts"), ConfigPath: filepath.Join(dir, "ssh_config"),
	}

	_, err := ReadUser(host.ConfigPath)
	require.ErrorIs(t, err, os.ErrNotExist, "a VM that never started has no config")

	require.NoError(t, host.WriteFiles("ssh-ed25519 AAAA"))
	user, err := ReadUser(host.ConfigPath)
	require.NoError(t, err)
	assert.Equal(t, "alice", user)

	require.NoError(t, os.WriteFile(host.ConfigPath, []byte("Host x\n  User mallory\n"), 0o600))
	_, err = ReadUser(host.ConfigPath)
	require.ErrorContains(t, err, "not written by kastl")
}

func TestValidateRemoteHost(t *testing.T) {
	require.NoError(t, ValidateRemoteHost("desktop"))
	require.NoError(t, ValidateRemoteHost("work-pc_2"))
	require.ErrorContains(t, ValidateRemoteHost("home.example.com"), "contains a dot")
	require.ErrorContains(t, ValidateRemoteHost("-oProxyCommand=sh"), "invalid SSH host")
	require.ErrorContains(t, ValidateRemoteHost("desk\x1btop"), "invalid SSH host")
}
