package vsock

import (
	"io"
	"net"
)

// closeWriter is implemented by connections supporting half-close.
type closeWriter interface {
	CloseWrite() error
}

// Pipe copies data in both directions between a and b until both sides are done,
// then closes both connections.
func Pipe(a, b net.Conn) {
	done := make(chan struct{}, 2)
	copyHalf := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src) // Errors end the stream; nothing to report.
		cw, ok := dst.(closeWriter)
		if ok {
			_ = cw.CloseWrite() // Signal EOF to the peer; failure only means it is gone.
		} else {
			_ = dst.Close() // No half-close support: close fully.
		}
		done <- struct{}{}
	}

	go copyHalf(a, b)
	go copyHalf(b, a)
	<-done
	<-done

	_ = a.Close() // Both directions finished.
	_ = b.Close()
}
