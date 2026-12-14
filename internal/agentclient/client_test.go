package agentclient

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRepoStatusValidate(t *testing.T) {
	hash := strings.Repeat("a", 40)
	tests := []struct {
		name    string
		status  RepoStatus
		wantErr bool
	}{
		{name: "valid", status: RepoStatus{Available: true, Heads: map[string]string{"main": hash, "a/b": hash}, Dirty: 2}},
		{name: "sha256", status: RepoStatus{Heads: map[string]string{"main": strings.Repeat("b", 64)}}},
		{name: "empty", status: RepoStatus{}},
		{name: "negative dirty", status: RepoStatus{Dirty: -1}, wantErr: true},
		{name: "empty name", status: RepoStatus{Heads: map[string]string{"": hash}}, wantErr: true},
		{name: "control character", status: RepoStatus{Heads: map[string]string{"main\x1b[2J": hash}}, wantErr: true},
		{name: "short hash", status: RepoStatus{Heads: map[string]string{"main": "abc"}}, wantErr: true},
		{name: "upper case hash", status: RepoStatus{Heads: map[string]string{"main": strings.Repeat("A", 40)}}, wantErr: true},
		{name: "tags", status: RepoStatus{Available: true, Tags: map[string]string{"v1.0.0": hash}}},
		{name: "empty tag name", status: RepoStatus{Tags: map[string]string{"": hash}}, wantErr: true},
		{name: "tag control character", status: RepoStatus{Tags: map[string]string{"v1\x1b]52;c;x\a": hash}}, wantErr: true},
		{name: "invalid tag hash", status: RepoStatus{Tags: map[string]string{"v1": "v1"}}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.status.Validate()
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
		})
	}
}

// bufferedConn reads through the reader that consumed the vsock handshake.
type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c bufferedConn) Read(p []byte) (int, error) {
	return c.reader.Read(p)
}

// hybridListener emulates cloud-hypervisor's hybrid vsock socket: it answers the CONNECT
// handshake before handing the connection to the HTTP server.
type hybridListener struct {
	net.Listener
}

func (l hybridListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	reader := bufio.NewReader(conn)
	_, err = reader.ReadString('\n')
	if err == nil {
		_, err = io.WriteString(conn, "OK 1\n")
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return bufferedConn{Conn: conn, reader: reader}, nil
}

// fakeAgent serves handler on a hybrid vsock socket and returns a client for it with short
// timeouts.
func fakeAgent(t *testing.T, handler http.Handler) *Client {
	t.Helper()
	path := filepath.Join(t.TempDir(), "vsock.sock")
	ln, err := net.Listen("unix", path)
	require.NoError(t, err)
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		_ = server.Serve(hybridListener{Listener: ln}) // Ends with Close.
	}()
	t.Cleanup(func() { _ = server.Close() })

	client := New(path)
	client.requestTimeout = 100 * time.Millisecond
	client.repoStatusTimeout = 2 * time.Second
	return client
}

func TestRequestTimeouts(t *testing.T) {
	hash := strings.Repeat("b", 40)
	slow := func(w http.ResponseWriter, req *http.Request) {
		select {
		case <-time.After(300 * time.Millisecond): // Longer than a control request may take.
		case <-req.Context().Done():
			return
		}
		switch req.URL.Path {
		case "/v1/repo-status":
			_, _ = fmt.Fprintf(w, `{"available":true,"heads":{"main":%q},"dirty":1}`, hash)
		default:
			_, _ = io.WriteString(w, `{"ready":true}`)
		}
	}
	client := fakeAgent(t, http.HandlerFunc(slow))

	tests := []struct {
		name    string
		ctx     func() (context.Context, context.CancelFunc)
		request func(ctx context.Context) error
		wantErr bool
	}{
		{
			name: "repository status may take longer than a control request",
			ctx:  func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
			request: func(ctx context.Context) error {
				status, err := client.RepoStatus(ctx, 0)
				if err == nil {
					assert.Equal(t, RepoStatus{Available: true, Heads: map[string]string{"main": hash}, Dirty: 1}, status)
				}
				return err
			},
		},
		{
			name:    "control request is bounded",
			ctx:     func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
			request: func(ctx context.Context) error { _, err := client.Health(ctx); return err },
			wantErr: true,
		},
		{
			name: "an earlier context deadline wins",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 50*time.Millisecond)
			},
			request: func(ctx context.Context) error { _, err := client.RepoStatus(ctx, 0); return err },
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := tt.ctx()
			defer cancel()
			err := tt.request(ctx)
			if tt.wantErr {
				assert.ErrorIs(t, err, context.DeadlineExceeded)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestRepoStatusFreshness(t *testing.T) {
	hash := strings.Repeat("c", 40)
	var queries []string
	var mx sync.Mutex
	client := fakeAgent(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mx.Lock()
		queries = append(queries, req.URL.RawQuery)
		mx.Unlock()
		// A guest claiming atStop itself must not be believed.
		_, _ = fmt.Fprintf(w, `{"available":true,"heads":{"main":%q},"fresh":true,"atStop":true}`, hash)
	}))

	status, err := client.FreshRepoStatus(context.Background())
	require.NoError(t, err)
	assert.True(t, status.Fresh)
	assert.False(t, status.AtStop, "only the daemon sets AtStop")

	status, err = client.RepoStatus(context.Background(), time.Second)
	require.NoError(t, err)
	assert.False(t, status.Fresh, "a cached request is never fresh")
	assert.False(t, status.AtStop)

	mx.Lock()
	defer mx.Unlock()
	assert.Equal(t, []string{"fresh=1&maxAge=0s", "maxAge=1s"}, queries)
}
