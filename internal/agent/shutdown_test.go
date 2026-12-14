package agent

import (
	"bytes"
	"encoding/binary"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// inputEvent encodes a struct input_event with the given type, code and value.
func inputEvent(eventType, code uint16, value int32) []byte {
	event := make([]byte, inputEventSize)
	binary.NativeEndian.PutUint16(event[16:18], eventType)
	binary.NativeEndian.PutUint16(event[18:20], code)
	binary.NativeEndian.PutUint32(event[20:24], uint32(value))
	return event
}

func TestIsPowerKeyPress(t *testing.T) {
	tests := []struct {
		name  string
		event []byte
		want  bool
	}{
		{name: "power press", event: inputEvent(evKey, keyPower, 1), want: true},
		{name: "power release", event: inputEvent(evKey, keyPower, 0)},
		{name: "power repeat", event: inputEvent(evKey, keyPower, 2)},
		{name: "other key", event: inputEvent(evKey, 30, 1)},
		{name: "sync event", event: inputEvent(0, 0, 0)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isPowerKeyPress(tt.event))
		})
	}
}

func TestReadPowerButton(t *testing.T) {
	var stream bytes.Buffer
	stream.Write(inputEvent(evKey, keyPower, 1))
	stream.Write(inputEvent(0, 0, 0))
	stream.Write(inputEvent(evKey, keyPower, 0))
	stream.Write(inputEvent(evKey, keyPower, 1))
	stream.Write([]byte{1, 2, 3}) // Truncated event.

	presses := 0
	err := readPowerButton(&stream, func() { presses++ })
	require.Error(t, err)
	assert.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assert.Equal(t, 2, presses)
}

func TestWatchPowerButton(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	err := watchPowerButton(logger, t.TempDir(), func() {})
	assert.Error(t, err, "no devices must be reported")

	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "event0"), string(inputEvent(evKey, keyPower, 1)))
	shutdown := newShutdownRequest()
	require.NoError(t, watchPowerButton(logger, dir, shutdown.Request))
	select {
	case <-shutdown.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("power key press must request a shutdown")
	}
}

func TestShutdownRequest(t *testing.T) {
	shutdown := newShutdownRequest()
	select {
	case <-shutdown.Done():
		t.Fatal("must not be done before a request")
	default:
	}

	shutdown.Request()
	shutdown.Request() // A second request must not panic.
	select {
	case <-shutdown.Done():
	default:
		t.Fatal("must be done after a request")
	}
}

func TestConmonOwners(t *testing.T) {
	proc := t.TempDir()
	writeConmon := func(pid, comm, status string) {
		writeTestFile(t, filepath.Join(proc, pid, "comm"), comm)
		writeTestFile(t, filepath.Join(proc, pid, "status"), status)
	}
	writeConmon("10", "conmon\n", "Name:\tconmon\nUid:\t1000\t1000\t1000\t1000\n")
	writeConmon("11", "conmon\n", "Name:\tconmon\nUid:\t0\t0\t0\t0\n")
	writeConmon("12", "sshd\n", "Name:\tsshd\nUid:\t2000\t2000\t2000\t2000\n")
	writeConmon("self", "conmon\n", "Uid:\t3000\t3000\t3000\t3000\n")
	writeConmon("13", "conmon\n", "Name:\tconmon\n")
	writeTestFile(t, filepath.Join(proc, "14", "status"), "Uid:\t4000\n")

	got := conmonOwners(proc)
	assert.Equal(t, map[int]bool{0: true, 1000: true}, got)

	assert.Empty(t, conmonOwners(filepath.Join(proc, "missing")))
}

func TestPodmanCommands(t *testing.T) {
	root := podmanCommands("/usr/bin/podman", []string{"stop", "--all"}, &guestUser{Name: "root"}, nil, nil)
	require.Len(t, root, 1)
	assert.Equal(t, "root", root[0].as)
	assert.Equal(t, 0, root[0].uid)
	assert.Equal(t, []string{"/usr/bin/podman", "stop", "--all"}, root[0].cmd.Args)

	u := &guestUser{Name: "dev", UID: 1000, GID: 1000, Home: "/home/dev"}
	commands := podmanCommands("/usr/bin/podman", []string{"stop"}, u, []string{"FOO=bar"}, nil)
	require.Len(t, commands, 2)
	userCmd := commands[1]
	assert.Equal(t, 1000, userCmd.uid)
	assert.Equal(t, "/home/dev", userCmd.cmd.Dir)
	require.NotNil(t, userCmd.cmd.SysProcAttr)
	require.NotNil(t, userCmd.cmd.SysProcAttr.Credential)
	assert.Equal(t, uint32(1000), userCmd.cmd.SysProcAttr.Credential.Uid)
	assert.Contains(t, userCmd.cmd.Env, "XDG_RUNTIME_DIR="+runtimeDir(1000))
	assert.Contains(t, userCmd.cmd.Env, "FOO=bar")
	assert.Equal(t, uint32(1000), userCmd.cmd.SysProcAttr.Credential.Gid)
}
