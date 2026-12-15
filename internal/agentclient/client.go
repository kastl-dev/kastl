// Package agentclient talks to the guest agent control API over vsock.
package agentclient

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
	"strings"
	"time"
	"unicode"

	"github.com/kastl-dev/kastl/internal/fswatch"
	"github.com/kastl-dev/kastl/internal/seed"
	"github.com/kastl-dev/kastl/internal/termsafe"
	"github.com/kastl-dev/kastl/internal/vsock"
)

// ErrChangesNotSupported is returned by ReportChanges if the guest cannot apply host
// changes to the share: a guest kernel without the virtiofs notify patch or a share that
// is not mounted.
var ErrChangesNotSupported = errors.New("host change notifications not supported by the guest")

// StatusError is returned for a response of the agent with an error status.
type StatusError struct {
	Method string
	Path   string
	Code   int
	Status string
	// Message is the start of the response body, neutralized for terminals (termsafe.Line):
	// the agent's reason, untrusted. Error does not include it.
	Message string
}

// Error returns a description of the failed request.
func (e *StatusError) Error() string {
	return fmt.Sprintf("agent %s %s: %s", e.Method, e.Path, e.Status)
}

const (
	// requestTimeout bounds a single control request unless ctx ends earlier.
	requestTimeout = 5 * time.Second
	// repoStatusTimeout bounds a repository status request unless ctx ends earlier: the
	// agent allows git 30 s, a cold or large repository takes a while.
	repoStatusTimeout = 15 * time.Second
	// maxResponseBytes bounds a response body; the guest is untrusted.
	maxResponseBytes = 1 << 20
	// maxResponseHeaderBytes bounds the response headers; the agent sends a few short ones.
	maxResponseHeaderBytes = 64 << 10
	// maxErrorMessageBytes bounds StatusError.Message.
	maxErrorMessageBytes = 200
)

// Client is a client for the agent control API. Every request waits at most 5 s (the
// repository status 15 s) unless its context ends earlier.
type Client struct {
	http *http.Client
	// requestTimeout and repoStatusTimeout bound the requests (see do); fields so tests can
	// shorten them.
	requestTimeout    time.Duration
	repoStatusTimeout time.Duration
}

// New returns a client using the cloud-hypervisor vsock socket at socketPath.
func New(socketPath string) *Client {
	dialer := vsock.Dialer{SocketPath: socketPath}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, seed.ControlPort)
		},
		DisableKeepAlives: true,
		// The guest is untrusted: headers are bounded like the body (maxResponseBytes),
		// not by the 10 MiB default.
		MaxResponseHeaderBytes: maxResponseHeaderBytes,
	}
	return &Client{
		// No client-wide timeout: every request has its own deadline (see do).
		http:              &http.Client{Transport: transport},
		requestTimeout:    requestTimeout,
		repoStatusTimeout: repoStatusTimeout,
	}
}

// Health is the agent health state.
type Health struct {
	// Ready reports whether sshd has been started.
	Ready bool `json:"ready"`
	// Warnings lists non-fatal setup problems, e.g. failed mounts.
	Warnings []string `json:"warnings"`
}

// Health returns the agent health state.
func (c *Client) Health(ctx context.Context) (Health, error) {
	body, err := c.do(ctx, c.requestTimeout, http.MethodGet, "/v1/health", nil)
	if err != nil {
		return Health{}, err
	}

	var health Health
	err = json.Unmarshal(body, &health)
	if err != nil {
		return Health{}, fmt.Errorf("decode agent health: %w", err)
	}
	return health, nil
}

// RepoStatus is the state of the guest repository copy, read without fetching.
type RepoStatus struct {
	// Available is false if the VM has no repository (yet) or the agent could not read it.
	Available bool `json:"available"`
	// Heads maps the guest branch names to their commit hashes.
	Heads map[string]string `json:"heads"`
	// Tags maps the guest tag names to the object they point to. nil if unknown (too many
	// tags), empty if the guest has none.
	Tags map[string]string `json:"tags"`
	// Dirty counts the changed and untracked files in the guest working tree.
	Dirty int `json:"dirty"`
	// DirtyUnknown is set if the agent could not count the uncommitted files: Dirty is
	// then at most a lower bound (0, or a count the daemon saved earlier).
	DirtyUnknown bool `json:"dirtyUnknown,omitempty"`
	// Fresh is set by FreshRepoStatus if the agent read the status after the request.
	Fresh bool `json:"fresh,omitempty"`
	// AtStop is set by the daemon (never taken from the guest) on a fresh status it saved
	// right before the guest shut down: a stopped VM cannot have changed it since.
	AtStop bool `json:"atStop,omitempty"`
}

// RepoStatus returns the status of the guest repository, at most maxAge old. It waits up
// to 15 s unless ctx ends earlier. The response comes from the untrusted guest and is
// validated.
func (c *Client) RepoStatus(ctx context.Context, maxAge time.Duration) (RepoStatus, error) {
	status, err := c.repoStatus(ctx, url.Values{"maxAge": {maxAge.String()}})
	status.Fresh = false
	return status, err
}

// FreshRepoStatus returns a status of the guest repository that the agent read after this
// request, bypassing its cache. Fresh is false if the agent is too old to support that (it
// then answers from its cache like RepoStatus with maxAge 0).
func (c *Client) FreshRepoStatus(ctx context.Context) (RepoStatus, error) {
	return c.repoStatus(ctx, url.Values{"maxAge": {"0s"}, "fresh": {"1"}})
}

// repoStatus requests the repository status with query and validates it.
func (c *Client) repoStatus(ctx context.Context, query url.Values) (RepoStatus, error) {
	body, err := c.do(ctx, c.repoStatusTimeout, http.MethodGet, "/v1/repo-status?"+query.Encode(), nil)
	if err != nil {
		return RepoStatus{}, err
	}

	var status RepoStatus
	err = json.Unmarshal(body, &status)
	if err != nil {
		return RepoStatus{}, fmt.Errorf("decode agent repository status: %w", err)
	}
	status.AtStop = false // Only the daemon may claim that.
	err = status.Validate()
	if err != nil {
		return RepoStatus{}, fmt.Errorf("agent repository status: %w", err)
	}
	return status, nil
}

// Validate checks the untrusted status fields (from the guest, or saved from it on the host).
func (s RepoStatus) Validate() error {
	if s.Dirty < 0 {
		return fmt.Errorf("invalid dirty count %d", s.Dirty)
	}
	for name, hash := range s.Heads {
		if name == "" || strings.ContainsFunc(name, unicode.IsControl) {
			return fmt.Errorf("invalid branch name %q", name)
		}
		if !isCommitHash(hash) {
			return fmt.Errorf("invalid commit hash %q of branch %q", hash, name)
		}
	}
	for name, hash := range s.Tags {
		if name == "" || strings.ContainsFunc(name, unicode.IsControl) {
			return fmt.Errorf("invalid tag name %q", name)
		}
		if !isCommitHash(hash) {
			return fmt.Errorf("invalid object hash %q of tag %q", hash, name)
		}
	}
	return nil
}

// isCommitHash reports whether s is a full SHA-1 or SHA-256 object name.
func isCommitHash(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	return !strings.ContainsFunc(s, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'f')
	})
}

// Shutdown asks the agent to power off the guest.
func (c *Client) Shutdown(ctx context.Context) error {
	_, err := c.do(ctx, c.requestTimeout, http.MethodPost, "/v1/shutdown", nil)
	return err
}

// timeRequest is the body of the agent time endpoint.
type timeRequest struct {
	UnixNano int64 `json:"unixNano"`
}

// SetTime sets the guest wall clock to t.
func (c *Client) SetTime(ctx context.Context, t time.Time) error {
	_, err := c.do(ctx, c.requestTimeout, http.MethodPost, "/v1/time", timeRequest{UnixNano: t.UnixNano()})
	return err
}

// ChangesRequest is the body of the agent endpoint applying host changes to a share.
type ChangesRequest struct {
	// Tag is the virtiofs tag of the share.
	Tag    string          `json:"tag"`
	Events []fswatch.Event `json:"events"`
}

// ReportChanges reports changes the host made on the share with the given tag, so the
// guest drops its cached state and notifies its file watchers.
func (c *Client) ReportChanges(ctx context.Context, tag string, events []fswatch.Event) error {
	_, err := c.do(ctx, c.requestTimeout, http.MethodPost, "/v1/fs/changes", ChangesRequest{Tag: tag, Events: events})
	var statusErr *StatusError
	if errors.As(err, &statusErr) &&
		(statusErr.Code == http.StatusNotFound || statusErr.Code == http.StatusNotImplemented) {
		return fmt.Errorf("%w: %w", ErrChangesNotSupported, err)
	}
	return err
}

// do performs a request against the agent and returns the body. A non-nil payload is
// sent as JSON. The request, including reading the response, ends after timeout or when
// ctx ends, whichever comes first.
func (c *Client) do(ctx context.Context, timeout time.Duration, method, path string, payload any) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var reqBody io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("encode agent request %s: %w", path, err)
		}
		reqBody = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, "http://agent"+path, reqBody)
	if err != nil {
		return nil, fmt.Errorf("create agent request %s: %w", path, err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("agent %s %s: %w", method, path, err)
	}
	defer func() {
		_ = resp.Body.Close() // Body is read below.
	}()

	// Read one byte more than allowed to detect oversized responses.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read agent response %s: %w", path, err)
	}
	if len(body) > maxResponseBytes {
		return nil, fmt.Errorf("agent response %s exceeds %d bytes", path, maxResponseBytes)
	}
	if resp.StatusCode >= 300 {
		message := strings.TrimSpace(string(body[:min(len(body), maxErrorMessageBytes)]))
		return nil, &StatusError{Method: method, Path: path, Code: resp.StatusCode, Status: resp.Status, Message: termsafe.Line(message)}
	}
	return body, nil
}
