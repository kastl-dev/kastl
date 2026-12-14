package agent

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/agentclient"
	"github.com/kastl-dev/kastl/internal/fswatch"
)

// handshakeListener emulates the cloud-hypervisor hybrid vsock socket: it answers the
// "CONNECT <port>" line of every connection before handing it to the server.
type handshakeListener struct {
	net.Listener
}

func (l handshakeListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	// Read byte-wise up to the newline, so no request bytes are consumed.
	reader := bufio.NewReaderSize(conn, 16)
	line, err := reader.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "CONNECT ") {
		_ = conn.Close()
		return nil, fmt.Errorf("bad handshake %q: %w", line, err)
	}
	_, err = conn.Write([]byte("OK 1\n"))
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("write handshake: %w", err)
	}
	return bufferedConn{Conn: conn, reader: reader}, nil
}

// bufferedConn reads through the reader used for the handshake.
type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c bufferedConn) Read(p []byte) (int, error) {
	return c.reader.Read(p)
}

// TestReportChangesReachesHandler sends changes with the host client to the agent handler,
// checking that both sides agree on path, encoding and status codes.
func TestReportChangesReachesHandler(t *testing.T) {
	notifier := &fakeNotifier{}
	changes, share := newTestChanges(notifier, nil)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/fs/changes", changes.handler())

	socket := filepath.Join(t.TempDir(), "vsock.sock")
	ln, err := net.Listen("unix", socket)
	require.NoError(t, err)
	server := &http.Server{Handler: mux}
	go func() {
		_ = server.Serve(handshakeListener{Listener: ln}) // Ends with Close below.
	}()
	t.Cleanup(func() {
		_ = server.Close()
	})

	client := agentclient.New(socket)
	events := []fswatch.Event{
		{Path: "dir/a", Mask: unix.IN_MOVED_TO, Cookie: 3},
		{Path: "dir", Mask: fswatch.Rescan},
	}

	err = client.ReportChanges(context.Background(), "tag", events)
	require.NoError(t, err)
	assert.Equal(t, []notifyCall{
		{Dir: "dir", Name: "a", Mask: unix.IN_MOVED_TO, Cookie: 3},
		{Dir: "dir", Name: "", Mask: unix.IN_ATTRIB},
	}, notifier.calls)

	tests := []struct {
		name        string
		tag         string
		unsupported bool
	}{
		{name: "unknown share", tag: "other"},
		{name: "unsupported kernel", tag: "tag", unsupported: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			share.mx.Lock()
			share.unsupported = tt.unsupported
			share.mx.Unlock()

			err := client.ReportChanges(context.Background(), tt.tag, events)
			assert.ErrorIs(t, err, agentclient.ErrChangesNotSupported)
		})
	}

	// A malformed event is rejected, but does not stop the forwarding.
	err = client.ReportChanges(context.Background(), "tag", []fswatch.Event{{Path: "../x", Mask: unix.IN_CREATE}})
	require.Error(t, err)
	assert.NotErrorIs(t, err, agentclient.ErrChangesNotSupported)
}
