// Package vsock connects the host to guest vsock ports through the cloud-hypervisor
// hybrid vsock Unix socket.
package vsock

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"
)

// handshakeTimeout bounds the CONNECT handshake with cloud-hypervisor.
const handshakeTimeout = 5 * time.Second

// Dialer opens connections to guest vsock ports.
type Dialer struct {
	// SocketPath is the cloud-hypervisor vsock Unix socket.
	SocketPath string
}

// DialContext connects to the given guest vsock port. ctx bounds the dial and the
// handshake; the handshake takes at most handshakeTimeout in any case.
func (d Dialer) DialContext(ctx context.Context, port uint32) (net.Conn, error) {
	var nd net.Dialer
	conn, err := nd.DialContext(ctx, "unix", d.SocketPath)
	if err != nil {
		return nil, fmt.Errorf("dial vsock socket %s: %w", d.SocketPath, err)
	}

	err = handshake(ctx, conn, port)
	if err != nil {
		_ = conn.Close() // The handshake error takes precedence.
		return nil, err
	}
	return conn, nil
}

// handshake performs the cloud-hypervisor "CONNECT <port>" / "OK <port>" exchange.
// It ends at the earlier of the deadline of ctx and handshakeTimeout, and when ctx is
// cancelled.
func handshake(ctx context.Context, conn net.Conn, port uint32) error {
	deadline := time.Now().Add(handshakeTimeout)
	ctxDeadline, ok := ctx.Deadline()
	if ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	err := conn.SetDeadline(deadline)
	if err != nil {
		return fmt.Errorf("set handshake deadline: %w", err)
	}

	// An expired deadline unblocks the pending read or write at once.
	stop := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Unix(1, 0)) // Fails only if the connection is closed.
	})
	err = exchange(conn, port)
	if !stop() || ctx.Err() != nil {
		// Cancelled: the deadline was or is being cut short, so the result is unreliable.
		return fmt.Errorf("vsock connect to port %d: %w", port, context.Cause(ctx))
	}
	if err != nil && ok && deadline.Equal(ctxDeadline) && errors.Is(err, os.ErrDeadlineExceeded) {
		// The connection deadline may expire just before ctx reports it.
		return fmt.Errorf("vsock connect to port %d: %w: %w", port, context.DeadlineExceeded, err)
	}
	if err != nil {
		return err
	}

	err = conn.SetDeadline(time.Time{})
	if err != nil {
		return fmt.Errorf("clear handshake deadline: %w", err)
	}
	return nil
}

// exchange sends the CONNECT request for port and checks the reply.
func exchange(conn net.Conn, port uint32) error {
	_, err := fmt.Fprintf(conn, "CONNECT %d\n", port)
	if err != nil {
		return fmt.Errorf("send vsock connect for port %d: %w", port, err)
	}

	// Read byte-wise so no payload bytes after the newline are consumed.
	line, err := readLine(conn)
	if err != nil {
		return fmt.Errorf("read vsock connect reply for port %d: %w", port, err)
	}
	if !strings.HasPrefix(line, "OK ") {
		return fmt.Errorf("vsock connect to port %d refused: %q", port, line)
	}
	return nil
}

// readLine reads up to and excluding the next newline, one byte at a time.
func readLine(conn net.Conn) (string, error) {
	var (
		sb  strings.Builder
		buf = make([]byte, 1)
	)
	for sb.Len() < 128 {
		_, err := conn.Read(buf)
		if err != nil {
			return sb.String(), err
		}
		if buf[0] == '\n' {
			return sb.String(), nil
		}
		sb.WriteByte(buf[0])
	}
	return sb.String(), fmt.Errorf("reply line too long")
}
