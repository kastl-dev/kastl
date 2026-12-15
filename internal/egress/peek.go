package egress

import (
	"bufio"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"time"
)

// maxPeek bounds how much of a connection is buffered to find its destination name: a TLS
// ClientHello (post-quantum key shares make it ~1.5 KiB, extensions up to 16 KiB) or an
// HTTP request head.
const maxPeek = 64 << 10

// errNotTLS reports a connection that does not start with a TLS handshake.
var errNotTLS = errors.New("not a TLS connection")

// peekServerName returns the server name (SNI) of the TLS ClientHello at the start of r
// without consuming it: the bytes stay in r for the connection to the destination. An
// empty name means a ClientHello without SNI.
func peekServerName(r *bufio.Reader) (string, error) {
	header, err := r.Peek(5)
	if err != nil {
		return "", fmt.Errorf("read TLS record header: %w", err)
	}
	// A handshake record (22) of TLS 1.0 or later.
	if header[0] != 22 || header[1] != 3 {
		return "", errNotTLS
	}
	length := int(header[3])<<8 | int(header[4])
	if length == 0 || 5+length > maxPeek {
		return "", fmt.Errorf("TLS record of %d bytes", length)
	}
	// The ClientHello may span several records; crypto/tls reads as many as it needs
	// from a reader that never consumes r.
	var name string
	errStop := errors.New("stop after ClientHello")
	server := tls.Server(&peekConn{r: r}, &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			name = hello.ServerName
			return nil, errStop
		},
	})
	err = server.Handshake()
	if !errors.Is(err, errStop) {
		return "", fmt.Errorf("parse TLS ClientHello: %w", err)
	}
	return name, nil
}

// peekConn is a net.Conn that reads from a bufio.Reader by peeking (growing the window
// until maxPeek) and discards writes: crypto/tls parses the ClientHello from it.
type peekConn struct {
	r      *bufio.Reader
	offset int
}

// Read returns the buffered bytes after the ones already read, and waits for more only if
// there are none: the client sends its ClientHello and then waits for an answer.
func (c *peekConn) Read(p []byte) (int, error) {
	data, err := peekMore(c.r, c.offset)
	if err != nil {
		return 0, err
	}
	n := copy(p, data[c.offset:])
	c.offset += n
	return n, nil
}

// peekMore returns the buffered start of r, waiting for at least one byte beyond seen
// (bounded by maxPeek).
func peekMore(r *bufio.Reader, seen int) ([]byte, error) {
	if seen >= maxPeek {
		return nil, errors.New("connection start too large")
	}
	if r.Buffered() <= seen {
		_, err := r.Peek(seen + 1)
		if err != nil {
			return nil, err
		}
	}
	return r.Peek(r.Buffered())
}

// Write discards p: the handshake's answers are not sent anywhere.
func (c *peekConn) Write(p []byte) (int, error) { return len(p), nil }

// Close does nothing: the peeked connection stays with the proxy.
func (c *peekConn) Close() error { return nil }

// LocalAddr returns an empty address (crypto/tls only needs one).
func (c *peekConn) LocalAddr() net.Addr { return &net.TCPAddr{} }

// RemoteAddr returns an empty address (crypto/tls only needs one).
func (c *peekConn) RemoteAddr() net.Addr { return &net.TCPAddr{} }

// SetDeadline does nothing: the proxy sets the deadline of the real connection.
func (c *peekConn) SetDeadline(time.Time) error { return nil }

// SetReadDeadline does nothing: the proxy sets the deadline of the real connection.
func (c *peekConn) SetReadDeadline(time.Time) error { return nil }

// SetWriteDeadline does nothing: writes are discarded.
func (c *peekConn) SetWriteDeadline(time.Time) error { return nil }

// bufferedConn is a net.Conn whose reads come from r (which buffers the start of the
// connection), so peeked bytes are not lost.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

// Read reads the buffered start first, then the connection.
func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

// CloseWrite half-closes the underlying connection if it supports that.
func (c *bufferedConn) CloseWrite() error {
	closer, ok := c.Conn.(interface{ CloseWrite() error })
	if !ok {
		return nil
	}
	return closer.CloseWrite()
}
