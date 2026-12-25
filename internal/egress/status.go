package egress

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kastl-dev/kastl/internal/termsafe"
)

// Status is what the proxy reports about itself in Spec.StatusFile (shown by kastl status).
type Status struct {
	// Blocked are the hosts the guest tried to reach recently but may not, most recent first.
	Blocked []BlockedHost `json:"blocked,omitempty"`
	// Credentials are the states of the credentials, by name.
	Credentials []CredentialStatus `json:"credentials,omitempty"`
}

// BlockedHost is a host the guest was refused.
type BlockedHost struct {
	Host  string    `json:"host"`
	Count int       `json:"count"`
	Last  time.Time `json:"last"`
}

// CredentialStatus is the state of a credential in the proxy.
type CredentialStatus struct {
	Name string `json:"name"`
	// State is one of the Credential* states.
	State string `json:"state"`
	// Detail explains an error or the login.
	Detail string `json:"detail,omitempty"`
	// Used counts the requests the secret was injected into.
	Used int `json:"used"`
}

// Credential states.
const (
	CredentialReady       = "ready"
	CredentialWaiting     = "waiting for the secret"
	CredentialFailed      = "failed"
	CredentialLoggedIn    = "logged in"
	CredentialNotLoggedIn = "not logged in"
)

const (
	// maxBlockedHosts bounds the hosts kept in Status.Blocked.
	maxBlockedHosts = 50
	// statusWriteInterval bounds how often the status file is written.
	statusWriteInterval = 250 * time.Millisecond
)

// statusRecorder collects the Status and writes it to a file at most every
// statusWriteInterval.
type statusRecorder struct {
	path string

	mu          sync.Mutex
	blocked     map[string]*BlockedHost
	credentials map[string]*CredentialStatus
	pending     bool
	lastWrite   time.Time
}

// newStatusRecorder returns a recorder writing to path (empty: none).
func newStatusRecorder(path string) *statusRecorder {
	return &statusRecorder{
		path:        path,
		blocked:     map[string]*BlockedHost{},
		credentials: map[string]*CredentialStatus{},
	}
}

// blockedHost records a refused host.
func (s *statusRecorder) blockedHost(host string) {
	s.mu.Lock()
	entry, ok := s.blocked[host]
	if !ok {
		if len(s.blocked) >= maxBlockedHosts {
			s.dropOldestLocked()
		}
		entry = &BlockedHost{Host: host}
		s.blocked[host] = entry
	}
	entry.Count++
	entry.Last = time.Now()
	s.mu.Unlock()
	s.changed()
}

// dropOldestLocked removes the least recently blocked host.
func (s *statusRecorder) dropOldestLocked() {
	var oldest *BlockedHost
	for _, entry := range s.blocked {
		if oldest == nil || entry.Last.Before(oldest.Last) {
			oldest = entry
		}
	}
	if oldest != nil {
		delete(s.blocked, oldest.Host)
	}
}

// credential sets the state of the credential name.
func (s *statusRecorder) credential(name, state, detail string) {
	s.mu.Lock()
	entry, ok := s.credentials[name]
	if !ok {
		entry = &CredentialStatus{Name: name}
		s.credentials[name] = entry
	}
	changed := entry.State != state || entry.Detail != detail
	entry.State, entry.Detail = state, detail
	s.mu.Unlock()
	if changed {
		s.changed()
	}
}

// used counts a request the credential name was injected into.
func (s *statusRecorder) used(name string) {
	s.mu.Lock()
	entry, ok := s.credentials[name]
	if ok {
		entry.Used++
	}
	s.mu.Unlock()
	s.changed()
}

// snapshot returns the current Status.
func (s *statusRecorder) snapshot() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	var status Status
	for _, entry := range s.blocked {
		status.Blocked = append(status.Blocked, *entry)
	}
	slices.SortFunc(status.Blocked, func(a, b BlockedHost) int {
		return cmp.Or(b.Last.Compare(a.Last), cmp.Compare(a.Host, b.Host))
	})
	for _, entry := range s.credentials {
		status.Credentials = append(status.Credentials, *entry)
	}
	slices.SortFunc(status.Credentials, func(a, b CredentialStatus) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return status
}

// changed writes the status file: at once if the last write is statusWriteInterval ago,
// else when it is (one pending write takes all changes until then).
func (s *statusRecorder) changed() {
	if s.path == "" {
		return
	}
	s.mu.Lock()
	if s.pending {
		s.mu.Unlock()
		return
	}
	s.pending = true
	wait := time.Until(s.lastWrite.Add(statusWriteInterval))
	s.mu.Unlock()
	flush := func() {
		s.mu.Lock()
		s.pending = false
		s.lastWrite = time.Now()
		s.mu.Unlock()
		err := s.write()
		if err != nil {
			logf("write status: %v", err)
		}
	}
	if wait <= 0 {
		go flush() // Not under the caller's locks, and the guest need not wait for the disk.
		return
	}
	time.AfterFunc(wait, flush)
}

// write writes the status file now.
func (s *statusRecorder) write() error {
	if s.path == "" {
		return nil
	}
	data, err := json.Marshal(s.snapshot())
	if err != nil {
		return fmt.Errorf("encode status: %w", err)
	}
	return writeFileAtomic(s.path, data, 0o600)
}

// ReadStatus reads the status file of a running proxy; a missing file yields an empty
// Status.
func ReadStatus(path string) (Status, error) {
	var status Status
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return status, nil
	}
	if err != nil {
		return status, fmt.Errorf("read egress proxy status: %w", err)
	}
	err = json.Unmarshal(data, &status)
	if err != nil {
		return status, fmt.Errorf("decode egress proxy status: %w", err)
	}
	return status, nil
}

// logf writes a line to the daemon log (the proxy's stderr).
func logf(format string, args ...any) {
	_, _ = fmt.Fprintf(os.Stderr, "egress proxy: "+format+"\n", args...) // Best effort.
}

const (
	// guestLogBurst is how many guest-triggered lines reach the daemon log before the
	// rest is only counted.
	guestLogBurst = 20
	// guestLogSummaryInterval is how often the count of suppressed lines is logged.
	guestLogSummaryInterval = time.Minute
)

// GuestLog limits the log lines the guest can trigger (refused or failed connections, DNS
// errors …): the first guestLogBurst go to the log, then a count of the suppressed ones at
// most once per guestLogSummaryInterval, so a guest cannot fill the daemon log or bury the
// host's warnings. The details stay visible in kastl status (blocked hosts, credentials).
type GuestLog struct {
	write func(format string, args ...any)

	mu          sync.Mutex
	logged      int
	suppressed  int
	lastSummary time.Time
}

// NewGuestLog returns a limiter writing through write.
func NewGuestLog(write func(format string, args ...any)) *GuestLog {
	return &GuestLog{write: write}
}

// Logf logs a guest-triggered line, or counts it once the burst is used up. The line may
// quote the guest (paths, host names): control characters are made visible, so it can neither
// forge further lines nor reach the terminal that shows the log.
func (g *GuestLog) Logf(format string, args ...any) {
	line := termsafe.Line(fmt.Sprintf(format, args...))
	g.mu.Lock()
	if g.logged < guestLogBurst {
		g.logged++
		g.mu.Unlock()
		g.write("%s", line)
		return
	}
	g.suppressed++
	now := time.Now()
	if now.Sub(g.lastSummary) < guestLogSummaryInterval {
		g.mu.Unlock()
		return
	}
	suppressed := g.suppressed
	g.suppressed = 0
	g.lastSummary = now
	g.mu.Unlock()
	g.write("%d more guest-triggered messages suppressed (latest: %s)", suppressed, line)
}

// Write logs the lines of the HTTP server's log (TLS handshake errors of the guest …).
func (g *GuestLog) Write(p []byte) (int, error) {
	g.Logf("%s", strings.TrimRight(string(p), "\n"))
	return len(p), nil
}
