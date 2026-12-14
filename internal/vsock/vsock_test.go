package vsock

import (
	"bufio"
	"context"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeHybridVsock emulates the cloud-hypervisor side of the handshake.
func fakeHybridVsock(t *testing.T, reply string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "vsock.sock")
	ln, err := net.Listen("unix", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		line, err := bufio.NewReader(conn).ReadString('\n')
		if err != nil || line != "CONNECT 65558\n" {
			return
		}
		_, _ = io.WriteString(conn, reply+"payload")
	}()
	return path
}

func TestDial(t *testing.T) {
	tests := []struct {
		name    string
		reply   string
		wantErr bool
	}{
		{name: "accepted", reply: "OK 1073741824\n"},
		{name: "refused", reply: "ERR\n", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := Dialer{SocketPath: fakeHybridVsock(t, tt.reply)}
			conn, err := d.DialContext(context.Background(), 65558)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			defer conn.Close()

			// Bytes after the handshake line must not be swallowed.
			buf := make([]byte, 7)
			_, err = io.ReadFull(conn, buf)
			require.NoError(t, err)
			assert.Equal(t, "payload", string(buf))
		})
	}
}

// silentHybridVsock accepts connections but never answers the handshake.
func silentHybridVsock(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "vsock.sock")
	ln, err := net.Listen("unix", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		var conns []net.Conn
		for {
			conn, err := ln.Accept()
			if err != nil {
				for _, c := range conns {
					_ = c.Close() // Test teardown.
				}
				return
			}
			conns = append(conns, conn)
		}
	}()
	return path
}

func TestDialHandshakeHonoursContext(t *testing.T) {
	tests := []struct {
		name    string
		ctx     func() (context.Context, context.CancelFunc)
		wantErr error
	}{
		{
			name: "cancelled",
			ctx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				time.AfterFunc(50*time.Millisecond, cancel)
				return ctx, cancel
			},
			wantErr: context.Canceled,
		},
		{
			name: "deadline before the handshake timeout",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 50*time.Millisecond)
			},
			wantErr: context.DeadlineExceeded,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := Dialer{SocketPath: silentHybridVsock(t)}
			ctx, cancel := tt.ctx()
			defer cancel()

			start := time.Now()
			_, err := d.DialContext(ctx, 65558)
			require.ErrorIs(t, err, tt.wantErr)
			assert.Less(t, time.Since(start), 2*time.Second, "the handshake must not wait for its own timeout")
		})
	}
}

func TestDialMissingSocket(t *testing.T) {
	d := Dialer{SocketPath: filepath.Join(t.TempDir(), "missing")}
	_, err := d.DialContext(context.Background(), 1)
	assert.Error(t, err)
}
