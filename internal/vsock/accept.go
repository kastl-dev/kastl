package vsock

import (
	"errors"
	"net"
	"syscall"
)

// IsTemporaryAcceptError reports whether a failed Accept may succeed when retried,
// e.g. once connections were closed and file descriptors or memory are free again. On
// Linux, accept also passes on errors of the pending connection or the network, which
// only concern that connection (accept(2): "treat them like EAGAIN by retrying").
func IsTemporaryAcceptError(err error) bool {
	if errors.Is(err, net.ErrClosed) {
		return false
	}
	temporary := []syscall.Errno{
		syscall.EMFILE, syscall.ENFILE, syscall.ENOBUFS, syscall.ENOMEM, syscall.ECONNABORTED, syscall.EINTR,
		syscall.EAGAIN, syscall.EPROTO, syscall.ENETDOWN, syscall.ENOPROTOOPT, syscall.EHOSTDOWN, syscall.ENONET,
		syscall.EHOSTUNREACH, syscall.EOPNOTSUPP, syscall.ENETUNREACH, syscall.ECONNRESET,
	}
	for _, errno := range temporary {
		if errors.Is(err, errno) {
			return true
		}
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}
