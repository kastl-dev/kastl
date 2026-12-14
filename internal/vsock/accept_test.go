package vsock

import (
	"errors"
	"net"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsTemporaryAcceptError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "emfile", err: &net.OpError{Op: "accept", Err: os.NewSyscallError("accept4", syscall.EMFILE)}, want: true},
		{name: "enfile", err: syscall.ENFILE, want: true},
		{name: "enobufs", err: syscall.ENOBUFS, want: true},
		{name: "enomem", err: syscall.ENOMEM, want: true},
		{name: "econnaborted", err: syscall.ECONNABORTED, want: true},
		{name: "eproto", err: &net.OpError{Op: "accept", Err: os.NewSyscallError("accept4", syscall.EPROTO)}, want: true},
		{name: "enetdown", err: syscall.ENETDOWN, want: true},
		{name: "enoprotoopt", err: syscall.ENOPROTOOPT, want: true},
		{name: "ehostdown", err: syscall.EHOSTDOWN, want: true},
		{name: "enonet", err: syscall.ENONET, want: true},
		{name: "ehostunreach", err: syscall.EHOSTUNREACH, want: true},
		{name: "eopnotsupp", err: syscall.EOPNOTSUPP, want: true},
		{name: "enetunreach", err: syscall.ENETUNREACH, want: true},
		{name: "timeout", err: os.ErrDeadlineExceeded, want: true},
		{name: "closed", err: &net.OpError{Op: "accept", Err: net.ErrClosed}, want: false},
		{name: "other", err: errors.New("boom"), want: false},
		{name: "einval", err: syscall.EINVAL, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsTemporaryAcceptError(tt.err))
		})
	}
}
