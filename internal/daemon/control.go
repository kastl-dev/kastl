package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/desertbit/closer/v4"
)

const (
	// maxControlRequestBytes bounds a request body of the control API.
	maxControlRequestBytes = 16 << 10
	// controlRequestTimeout bounds a request of the control client: a mount waits for the
	// agent (15 s) and the hypervisor (10 s).
	controlRequestTimeout = time.Minute
)

// ErrNoControlSocket is returned by ControlClient if the daemon has no control socket: the
// VM was started by an older kastl.
var ErrNoControlSocket = errors.New("the VM was started by an older kastl without runtime mounts: restart it ('kastl restart')")

// MountRequest is the body of POST /v1/mounts of the control API.
type MountRequest struct {
	// Source is the absolute host directory.
	Source string `json:"source"`
	Name   string `json:"name"`
}

// serveControl serves the control API on the socket until the daemon closes. Only the
// host user can connect: the runtime directory and the socket are theirs alone, and the
// guest has no path to it (see state.Paths.DaemonControlSocket).
func (d *Daemon) serveControl(h closer.H, mounts *runtimeMounts) error {
	path := d.spec.ControlSocket
	err := removeStale(path)
	if err != nil {
		return err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return fmt.Errorf("listen on control socket: %w", err)
	}
	err = os.Chmod(path, 0o600)
	if err != nil {
		_ = ln.Close() // Not served yet.
		return fmt.Errorf("restrict control socket: %w", err)
	}

	server := &http.Server{Handler: controlHandler(d.Closer, mounts), ReadHeaderTimeout: 10 * time.Second}
	h.OnClosing(func() {
		_ = server.Close() // Ends Serve; requests in flight end with the daemon's context.
		_ = os.Remove(path)
	})
	closer.Routine(d.Closer, func() error {
		err := server.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		d.logger.Error("control server stopped", "err", err)
		return nil // Runtime mounts are an extra; the VM keeps running.
	})
	return nil
}

// controlHandler returns the handler of the control API. Requests end when the daemon
// closes (cl).
func controlHandler(cl closer.Closer, mounts *runtimeMounts) http.Handler {
	mux := http.NewServeMux()
	requestContext := func(req *http.Request) (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(req.Context())
		go func() {
			select {
			case <-cl.ClosingChan():
				cancel()
			case <-ctx.Done():
			}
		}()
		return ctx, cancel
	}

	mux.HandleFunc("GET /v1/mounts", func(w http.ResponseWriter, _ *http.Request) {
		writeControlJSON(w, http.StatusOK, mounts.list())
	})
	mux.HandleFunc("POST /v1/mounts", func(w http.ResponseWriter, req *http.Request) {
		var body MountRequest
		err := json.NewDecoder(http.MaxBytesReader(w, req.Body, maxControlRequestBytes)).Decode(&body)
		if err != nil {
			http.Error(w, "invalid mount request", http.StatusBadRequest)
			return
		}
		ctx, cancel := requestContext(req)
		defer cancel()
		m, err := mounts.mount(ctx, body.Source, body.Name)
		if err != nil {
			writeControlError(w, err)
			return
		}
		writeControlJSON(w, http.StatusCreated, m)
	})
	mux.HandleFunc("DELETE /v1/mounts/{name}", func(w http.ResponseWriter, req *http.Request) {
		ctx, cancel := requestContext(req)
		defer cancel()
		err := mounts.unmount(ctx, req.PathValue("name"), req.URL.Query().Get("force") == "1")
		if err != nil {
			writeControlError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

// writeControlError answers with the error text and a status that tells its kind.
func writeControlError(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, errRuntimeMountInvalid):
		code = http.StatusBadRequest
	case errors.Is(err, errRuntimeMountUnknown):
		code = http.StatusNotFound
	case errors.Is(err, ErrRuntimeMountBusy):
		code = http.StatusConflict
	}
	http.Error(w, err.Error(), code)
}

func writeControlJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v) // The client sees a broken body.
}

// ControlClient talks to the control API of a running daemon.
type ControlClient struct {
	http *http.Client
}

// NewControlClient returns a client for the control socket at path.
func NewControlClient(path string) *ControlClient {
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			conn, err := dialer.DialContext(ctx, "unix", path)
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
				return nil, ErrNoControlSocket
			}
			return conn, err
		},
	}
	return &ControlClient{http: &http.Client{Transport: transport, Timeout: controlRequestTimeout}}
}

// Mount adds the absolute host directory source to the running VM as name.
func (c *ControlClient) Mount(ctx context.Context, source, name string) (RuntimeMount, error) {
	var m RuntimeMount
	err := c.do(ctx, http.MethodPost, "/v1/mounts", MountRequest{Source: source, Name: name}, &m)
	return m, err
}

// Unmount takes the runtime mount name down; force ignores the VM's report of a mount in use.
func (c *ControlClient) Unmount(ctx context.Context, name string, force bool) error {
	path := "/v1/mounts/" + url.PathEscape(name)
	if force {
		path += "?force=1"
	}
	return c.do(ctx, http.MethodDelete, path, nil, nil)
}

// List returns the runtime mounts.
func (c *ControlClient) List(ctx context.Context) ([]RuntimeMount, error) {
	var mounts []RuntimeMount
	err := c.do(ctx, http.MethodGet, "/v1/mounts", nil, &mounts)
	return mounts, err
}

func (c *ControlClient) do(ctx context.Context, method, path string, payload, result any) error {
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://daemon"+path, body)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	resp, err := c.http.Do(req)
	if errors.Is(err, ErrNoControlSocket) {
		return ErrNoControlSocket
	}
	if err != nil {
		return fmt.Errorf("daemon %s %s: %w", method, path, err)
	}
	defer func() {
		_ = resp.Body.Close() // Read below.
	}()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read daemon response: %w", err)
	}
	if resp.StatusCode >= 300 {
		message := strings.TrimSpace(string(data))
		if resp.StatusCode == http.StatusConflict {
			return ErrRuntimeMountBusy
		}
		return errors.New(message)
	}
	if result == nil {
		return nil
	}
	err = json.Unmarshal(data, result)
	if err != nil {
		return fmt.Errorf("decode daemon response: %w", err)
	}
	return nil
}
