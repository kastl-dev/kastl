package agent

import (
	"net"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDialFirstFallsBackToIPv6Loopback(t *testing.T) {
	ln, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback: %v", err)
	}
	defer func() {
		_ = ln.Close() // Test listener.
	}()
	port := ln.Addr().(*net.TCPAddr).Port

	// Only ::1 listens (a development server bound to "localhost" with IPv6 first).
	conn, err := dialFirst(forwardTargets(port))
	require.NoError(t, err)
	assert.Equal(t, "::1", conn.RemoteAddr().(*net.TCPAddr).IP.String())
	_ = conn.Close() // Test connection.
}

func TestDialFirstPrefersIPv4(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() {
		_ = ln.Close() // Test listener.
	}()
	port := ln.Addr().(*net.TCPAddr).Port

	conn, err := dialFirst(forwardTargets(port))
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1", conn.RemoteAddr().(*net.TCPAddr).IP.String())
	_ = conn.Close() // Test connection.
}

func TestDialFirstReportsFirstError(t *testing.T) {
	// A port nobody listens on: both targets refuse.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	_, err = dialFirst(forwardTargets(port))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "127.0.0.1:"+strconv.Itoa(port))
}
