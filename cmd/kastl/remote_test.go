package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/kastl-dev/kastl/internal/sshcfg"
)

// newPublicKey returns a fresh ed25519 key as authorized_keys line without comment, and
// its signer.
func newPublicKey(t *testing.T) (string, ssh.Signer) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	sshPub, err := ssh.NewPublicKey(pub)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))), signer
}

func TestParsePublicKeyLine(t *testing.T) {
	key, signer := newPublicKey(t)
	other, _ := newPublicKey(t)

	cert := &ssh.Certificate{Key: signer.PublicKey(), CertType: ssh.UserCert, ValidPrincipals: []string{"dev"}, ValidBefore: ssh.CertTimeInfinity}
	require.NoError(t, cert.SignCert(rand.Reader, signer))
	certLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(cert)))

	tests := []struct {
		name    string
		text    string
		want    string
		wantErr string
	}{
		{name: "plain key", text: key, want: key},
		{name: "trailing newline", text: key + "\n", want: key},
		{name: "comment kept", text: key + " kastl-remote@laptop", want: key + " kastl-remote@laptop"},
		{name: "odd comment dropped", text: key + " $(evil) comment", want: key},
		{name: "empty", text: " \n", wantErr: "no public key"},
		{name: "options", text: `command="sh" ` + key, wantErr: "options"},
		{name: "restrict", text: "restrict " + key, wantErr: "options"},
		{name: "two lines", text: key + "\n" + other, wantErr: "more than one line"},
		{name: "certificate", text: certLine, wantErr: "certificates"},
		{name: "garbage", text: "ssh-ed25519 notbase64", wantErr: "parse public key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parsePublicKeyLine(tt.text)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestReadRemoteAuthorizedKeys(t *testing.T) {
	key, _ := newPublicKey(t)
	dir := t.TempDir()

	keys, err := readRemoteAuthorizedKeys(filepath.Join(dir, "missing"))
	require.NoError(t, err)
	assert.Nil(t, keys, "a missing file is no error")

	path := filepath.Join(dir, "authorized_keys")
	require.NoError(t, os.WriteFile(path, []byte("# laptop\n\n"+key+" laptop\n"), 0o600))
	keys, err = readRemoteAuthorizedKeys(path)
	require.NoError(t, err)
	assert.Equal(t, []string{key + " laptop"}, keys)

	require.NoError(t, os.WriteFile(path, []byte(key+"\nfrom=\"10.0.0.1\" "+key+"\n"), 0o600))
	_, err = readRemoteAuthorizedKeys(path)
	require.ErrorContains(t, err, "line 2")
	require.ErrorContains(t, err, "options")
}

func TestAddRemoteAuthorizedKey(t *testing.T) {
	first, _ := newPublicKey(t)
	second, _ := newPublicKey(t)
	path := filepath.Join(t.TempDir(), "kastl", "authorized_keys")

	added, err := addRemoteAuthorizedKey(path, first+" laptop")
	require.NoError(t, err)
	assert.True(t, added)

	added, err = addRemoteAuthorizedKey(path, first+" other-comment")
	require.NoError(t, err)
	assert.False(t, added, "the same key with another comment is a duplicate")

	// A file edited by hand without a final newline.
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, bytes.TrimSuffix(data, []byte("\n")), 0o600))

	added, err = addRemoteAuthorizedKey(path, second)
	require.NoError(t, err)
	assert.True(t, added)

	keys, err := readRemoteAuthorizedKeys(path)
	require.NoError(t, err)
	assert.Equal(t, []string{first + " laptop", second}, keys)
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	require.NoError(t, os.WriteFile(path, []byte("broken\n"), 0o600))
	_, err = addRemoteAuthorizedKey(path, second)
	require.Error(t, err, "a broken file is never rewritten")
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "broken\n", string(data))
}

func TestRunAuthorize(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(home, "run"))
	key, _ := newPublicKey(t)
	// Two VMs that started once (their SSH config names the user) and one that never did.
	for name, user := range map[string]string{"proj": "dev", "other": "alice"} {
		dir := filepath.Join(home, "data", "kastl", "vms", name)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		cfg := sshcfg.GeneratedHeader + "\nHost kastl-" + name + "\n  HostName 127.0.0.1\n  User " + user + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "ssh_config"), []byte(cfg), 0o600))
	}
	require.NoError(t, os.MkdirAll(filepath.Join(home, "data", "kastl", "vms", "fresh"), 0o700))

	var out bytes.Buffer
	require.NoError(t, runAuthorize(strings.NewReader(key+" laptop\n"), &out))
	var reply authorizeReply
	require.NoError(t, json.Unmarshal(out.Bytes(), &reply))
	assert.True(t, reply.Added)
	assert.True(t, filepath.IsAbs(reply.Kastl))
	assert.Empty(t, reply.Restart, "no VM runs")
	assert.Equal(t, map[string]string{"proj": "dev", "other": "alice"}, reply.Users)

	data, err := os.ReadFile(filepath.Join(home, "config", "kastl", "authorized_keys"))
	require.NoError(t, err)
	assert.Equal(t, key+" laptop\n", string(data))

	out.Reset()
	require.NoError(t, runAuthorize(strings.NewReader(key), &out))
	require.NoError(t, json.Unmarshal(out.Bytes(), &reply))
	assert.False(t, reply.Added)

	err = runAuthorize(strings.NewReader("restrict "+key), io.Discard)
	require.ErrorContains(t, err, "options")
	err = runAuthorize(strings.NewReader(strings.Repeat("a", maxPublicKeySize+1)), io.Discard)
	require.ErrorContains(t, err, "longer than")
}

func TestParseAuthorizeReply(t *testing.T) {
	reply, err := parseAuthorizeReply([]byte("Welcome!\n{\"kastl\":\"/home/me/.local/bin/kastl\",\"added\":true,\"restart\":[\"proj\"]}\n"))
	require.NoError(t, err, "output of the login profile before the reply is skipped")
	assert.Equal(t, authorizeReply{Kastl: "/home/me/.local/bin/kastl", Added: true, Restart: []string{"proj"}}, reply)

	_, err = parseAuthorizeReply([]byte("unknown command\n"))
	require.ErrorContains(t, err, "unexpected answer")
	_, err = parseAuthorizeReply([]byte(`{"added":true}`))
	require.ErrorContains(t, err, "no path of kastl")
}

func TestVMNameFromAlias(t *testing.T) {
	tests := []struct {
		name    string
		alias   string
		host    string
		want    string
		wantErr bool
	}{
		{name: "plain", alias: "proj.desktop", host: "desktop", want: "proj"},
		{name: "dots in the name", alias: "my.proj.desktop", host: "desktop", want: "my.proj"},
		{name: "dots in the host", alias: "proj-2.desktop.lan", host: "desktop.lan", want: "proj-2"},
		{name: "host case", alias: "proj.Desktop", host: "desktop", wantErr: true},
		{name: "other host", alias: "proj.laptop", host: "desktop", wantErr: true},
		{name: "no name", alias: ".desktop", host: "desktop", wantErr: true},
		{name: "only host", alias: "desktop", host: "desktop", wantErr: true},
		{name: "no host", alias: "proj.", host: "", wantErr: true},
		{name: "dotdot", alias: "...desktop", host: "desktop", wantErr: true},
		{name: "path", alias: "a/b.desktop", host: "desktop", wantErr: true},
		{name: "upper case name", alias: "Proj.desktop", host: "desktop", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := vmNameFromAlias(tt.alias, tt.host)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestRunProxyVMNotRunning(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	err := runProxy("proj.desktop", "desktop", "dev", strings.NewReader(""), io.Discard)
	require.ErrorContains(t, err, `VM "proj" is not running`)
	assert.Contains(t, err.Error(), "kastl looked in", "names where it looked (login and non-login shells may differ)")
}

func TestPipeStdio(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "s")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	defer func() {
		_ = ln.Close() // Test cleanup.
	}()
	// The server answers only after the client half-closed: the reply must still arrive.
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		data, _ := io.ReadAll(conn)
		_, _ = conn.Write(append([]byte("echo: "), data...))
		_ = conn.Close()
	}()

	conn, err := net.Dial("unix", sock)
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, pipeStdio(conn, strings.NewReader("hello"), &out))
	assert.Equal(t, "echo: hello", out.String())
}

func TestRemoteUsers(t *testing.T) {
	tests := []struct {
		name           string
		users          map[string]string
		wantUser       string
		wantExceptions map[string]string
	}{
		{name: "no VMs", users: nil, wantUser: "dev", wantExceptions: map[string]string{}},
		{
			name:           "most common",
			users:          map[string]string{"a": "alice", "b": "alice", "c": "dev"},
			wantUser:       "alice",
			wantExceptions: map[string]string{"c": "dev"},
		},
		{
			name:           "tie prefers dev",
			users:          map[string]string{"a": "root", "b": "dev"},
			wantUser:       "dev",
			wantExceptions: map[string]string{"a": "root"},
		},
		{
			name:           "tie without dev takes the first",
			users:          map[string]string{"a": "root", "b": "alice"},
			wantUser:       "alice",
			wantExceptions: map[string]string{"a": "root"},
		},
		{
			name:           "invalid entries skipped",
			users:          map[string]string{"a": "dev\nProxyCommand sh", "B*": "dev", "c": "root"},
			wantUser:       "root",
			wantExceptions: map[string]string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			user, exceptions := remoteUsers(tt.users)
			assert.Equal(t, tt.wantUser, user)
			assert.Equal(t, tt.wantExceptions, exceptions)
		})
	}
}

func TestRunAuthorizeListsAreBestEffort(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(home, "run"))
	// The VM directory cannot be listed: the key is added and the reply sent anyway.
	vms := filepath.Join(home, "data", "kastl", "vms")
	require.NoError(t, os.MkdirAll(filepath.Dir(vms), 0o700))
	require.NoError(t, os.WriteFile(vms, nil, 0o600))
	key, _ := newPublicKey(t)

	var out bytes.Buffer
	require.NoError(t, runAuthorize(strings.NewReader(key), &out))
	var reply authorizeReply
	require.NoError(t, json.Unmarshal(out.Bytes(), &reply))
	assert.True(t, reply.Added)
	assert.Empty(t, reply.Users)
}

func TestKastlPath(t *testing.T) {
	self, err := os.Executable()
	require.NoError(t, err)

	// Not in PATH: the executable itself.
	t.Setenv("PATH", t.TempDir())
	got, err := kastlPath()
	require.NoError(t, err)
	assert.Equal(t, self, got)

	// A symlink named kastl in PATH that points to this program is kept unresolved.
	bin := t.TempDir()
	require.NoError(t, os.Symlink(self, filepath.Join(bin, "kastl")))
	t.Setenv("PATH", bin)
	got, err = kastlPath()
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(bin, "kastl"), got)

	// Another kastl in PATH is not this program.
	other := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(other, "kastl"), []byte("#!/bin/sh\n"), 0o755))
	t.Setenv("PATH", other)
	got, err = kastlPath()
	require.NoError(t, err)
	assert.Equal(t, self, got)
}
