package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"syscall"
	"time"

	"github.com/mdlayher/vsock"
	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/seed"
	kastlvsock "github.com/kastl-dev/kastl/internal/vsock"
)

const (
	// listenRetryDelay throttles retries when a vsock listener cannot be created.
	listenRetryDelay = time.Second
	// dialTimeout bounds connecting to a guest-local TCP port.
	dialTimeout = 5 * time.Second
)

// listenVsock listens on the given vsock port, retrying until it succeeds.
func listenVsock(logger *slog.Logger, port uint32) net.Listener {
	for {
		ln, err := vsock.Listen(port, nil)
		if err == nil {
			return ln
		}
		logger.Error("vsock listen failed, retrying", "port", port, "err", err)
		time.Sleep(listenRetryDelay)
	}
}

const (
	// acceptBackoffMin and acceptBackoffMax bound the wait before retrying a temporary
	// accept error (e.g. EMFILE), like net/http's Server.Serve.
	acceptBackoffMin = 5 * time.Millisecond
	acceptBackoffMax = time.Second
)

// serveForward forwards host connections on the vsock port of tcpPort to the guest-local
// tcpPort. Temporary accept errors (e.g. no free file descriptors) are retried with a
// backoff while the listener stays open; the listener is recreated after other errors.
func serveForward(logger *slog.Logger, tcpPort int) {
	targets := forwardTargets(tcpPort)
	for {
		ln := listenVsock(logger, seed.VsockPort(tcpPort))
		var backoff time.Duration
		for {
			conn, err := ln.Accept()
			if err != nil && kastlvsock.IsTemporaryAcceptError(err) {
				if backoff == 0 {
					backoff = acceptBackoffMin
					// Logged once per burst of errors.
					logger.Warn("vsock accept failed, retrying", "port", tcpPort, "err", err)
				} else {
					backoff = min(2*backoff, acceptBackoffMax)
				}
				time.Sleep(backoff)
				continue
			}
			if err != nil {
				logger.Error("vsock accept failed, recreating listener", "port", tcpPort, "err", err)
				break
			}
			backoff = 0
			go forwardConn(logger, conn, targets)
		}

		_ = ln.Close() // The listener is broken; a new one is created below.
		time.Sleep(listenRetryDelay)
	}
}

// forwardTargets returns the guest-local addresses of tcpPort in the order they are
// tried: IPv4 loopback, then IPv6 loopback. Servers bound to "localhost" listen on ::1
// only if the resolver prefers IPv6 (Node.js 17+, Vite).
func forwardTargets(tcpPort int) []string {
	port := strconv.Itoa(tcpPort)
	return []string{net.JoinHostPort("127.0.0.1", port), net.JoinHostPort("::1", port)}
}

// forwardConn connects conn to the first guest-local target that accepts and copies data
// in both directions.
func forwardConn(logger *slog.Logger, conn net.Conn, targets []string) {
	upstream, err := dialFirst(targets)
	if err != nil {
		logger.Warn("forward dial failed", "targets", targets, "err", err)
		_ = conn.Close() // Reject the host connection.
		return
	}
	kastlvsock.Pipe(conn, upstream)
}

// dialFirst connects to the first of targets that accepts a TCP connection. Only a refused
// connection moves on to the next target; the error of the first target is returned if
// none accepts.
func dialFirst(targets []string) (net.Conn, error) {
	var firstErr error
	for _, target := range targets {
		conn, err := net.DialTimeout("tcp", target, dialTimeout)
		if err == nil {
			return conn, nil
		}
		if firstErr == nil {
			firstErr = err
		}
		if !errors.Is(err, syscall.ECONNREFUSED) && !errors.Is(err, syscall.EADDRNOTAVAIL) {
			break
		}
	}
	return nil, firstErr
}

// HealthResponse is returned by the agent health endpoint.
type HealthResponse struct {
	Ready bool `json:"ready"`
	// Warnings lists non-fatal setup problems, e.g. failed mounts.
	Warnings []string `json:"warnings,omitempty"`
}

// TimeRequest is the body of the time endpoint: the host's current wall clock time.
type TimeRequest struct {
	UnixNano int64 `json:"unixNano"`
}

const (
	// maxTimeRequestBytes bounds the body of the time endpoint.
	maxTimeRequestBytes = 1 << 10
	// clockTolerance is the deviation from the host clock that is left uncorrected.
	clockTolerance = 100 * time.Millisecond
	// clockLogThreshold is the correction above which the agent logs it.
	clockLogThreshold = time.Second
)

// serveControl serves the agent control API on the control vsock port.
// requestShutdown is called for every shutdown request. repo may be nil if the VM has no
// repository copy.
func serveControl(
	logger *slog.Logger,
	sv *supervisor,
	warnings *warningList,
	repo *repoStatus,
	changes *hostChanges,
	runtimeMounts *runtimeMounts,
	requestShutdown func(),
) {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		err := json.NewEncoder(w).Encode(HealthResponse{Ready: sv.Ready(), Warnings: warnings.snapshot()})
		if err != nil {
			logger.Warn("write health response", "err", err)
		}
	})

	mux.HandleFunc("GET /v1/repo-status", repoStatusHandler(logger, repo))

	mux.HandleFunc("POST /v1/shutdown", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		requestShutdown()
	})

	mux.HandleFunc("POST /v1/time", timeHandler(logger, func(host time.Time) error {
		return syncClock(logger, host)
	}))

	mux.HandleFunc("POST /v1/fs/changes", changes.handler())
	runtimeMounts.handlers(mux)

	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	for {
		ln := listenVsock(logger, seed.ControlPort)
		err := server.Serve(ln)
		logger.Error("control server stopped, restarting", "err", fmt.Errorf("serve control api: %w", err))
		time.Sleep(listenRetryDelay)
	}
}

// timeHandler returns the handler of the time endpoint, which passes the host time to setClock.
func timeHandler(logger *slog.Logger, setClock func(host time.Time) error) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		var body TimeRequest
		err := json.NewDecoder(http.MaxBytesReader(w, req.Body, maxTimeRequestBytes)).Decode(&body)
		if err != nil || body.UnixNano <= 0 {
			http.Error(w, "invalid time request", http.StatusBadRequest)
			return
		}

		err = setClock(time.Unix(0, body.UnixNano))
		if err != nil {
			logger.Error("set clock", "err", err)
			http.Error(w, "set clock failed", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// syncClock sets the guest wall clock to the host time if it deviates by more than
// clockTolerance. kvm-clock keeps the guest in sync while running, but the guest clock
// falls behind while the host is suspended; the host corrects it through this endpoint.
func syncClock(logger *slog.Logger, host time.Time) error {
	offset, needed := clockCorrection(host, time.Now())
	if !needed {
		return nil
	}

	ts := unix.NsecToTimespec(host.UnixNano())
	err := unix.ClockSettime(unix.CLOCK_REALTIME, &ts)
	if err != nil {
		return fmt.Errorf("set realtime clock: %w", err)
	}
	if offset.Abs() > clockLogThreshold {
		logger.Info("clock corrected from host", "offset", offset.String())
	}
	return nil
}

// clockCorrection returns the offset of host relative to guest and whether it exceeds
// clockTolerance.
func clockCorrection(host, guest time.Time) (time.Duration, bool) {
	offset := host.Sub(guest)
	return offset, offset.Abs() > clockTolerance
}
