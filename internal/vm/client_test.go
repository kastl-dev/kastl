package vm

import (
	"context"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// apiServer serves handler on a Unix socket like cloud-hypervisor's API.
func apiServer(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "ch.sock")
	ln, err := net.Listen("unix", socket)
	require.NoError(t, err)
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(ln) }()
	t.Cleanup(func() { _ = server.Close() })
	return socket
}

func TestClientHotplug(t *testing.T) {
	var requests []string
	socket := apiServer(t, func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		requests = append(requests, req.Method+" "+req.URL.Path+" "+string(body))
		if req.URL.Path == "/api/v1/vm.remove-device" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("Failed to find device"))
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	client := NewClient(socket)
	ctx := context.Background()

	require.NoError(t, client.AddFS(ctx, "kastl-rt1", "kastl-rt1", "/run/x/runtime1.sock"))
	err := client.RemoveDevice(ctx, "kastl-rt1")
	assert.ErrorContains(t, err, "404 Not Found: Failed to find device")
	assert.Equal(t, []string{
		`PUT /api/v1/vm.add-fs {"id":"kastl-rt1","socket":"/run/x/runtime1.sock","tag":"kastl-rt1"}`,
		`PUT /api/v1/vm.remove-device {"id":"kastl-rt1"}`,
	}, requests)

	// Its option syntax has no escaping: commas are refused before any request.
	assert.ErrorContains(t, client.AddFS(ctx, "id", "tag", "/run/a,b.sock"), "commas")
	assert.Len(t, requests, 2)
}
