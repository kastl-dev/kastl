// Package filecopy is the transfer format of 'kastl cp': a header naming the destination,
// followed by a tar stream the host builds from its files. The host writes it to the stdin
// of the receiver in the VM (kastl-agent receive), which runs as the login user.
package filecopy

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	// magic starts every transfer, so the receiver rejects anything else (and a future
	// format can be told apart).
	magic = "KASTLCP1"
	// maxFieldLength bounds a header field: a Linux path is at most 4096 bytes.
	maxFieldLength = 4096

	flagMultiple = 1 << 0
	flagDirDest  = 1 << 1
)

// Header describes where the receiver puts the archive that follows it.
type Header struct {
	// Dest is the absolute, clean destination path in the VM.
	Dest string
	// Repo is the absolute path of the repository copy in the VM, whose .git the receiver
	// does not write into ("" if unknown).
	Repo string
	// Multiple is set with more than one source: Dest must then be a directory.
	Multiple bool
	// DirDest is set if the destination was given with a trailing slash: Dest is a
	// directory, created if missing.
	DirDest bool
}

// WriteHeader writes the header. Its fields are length-prefixed, so a path may contain any
// byte, newlines included.
func WriteHeader(w io.Writer, h Header) error {
	buf := []byte(magic)
	for _, field := range []string{h.Dest, h.Repo} {
		if len(field) > maxFieldLength {
			return fmt.Errorf("path too long (%d bytes, at most %d)", len(field), maxFieldLength)
		}
		buf = binary.BigEndian.AppendUint32(buf, uint32(len(field)))
		buf = append(buf, field...)
	}
	var flags byte
	if h.Multiple {
		flags |= flagMultiple
	}
	if h.DirDest {
		flags |= flagDirDest
	}
	buf = append(buf, flags)

	_, err := w.Write(buf)
	if err != nil {
		return fmt.Errorf("write header: %w", err)
	}
	return nil
}

// ReadHeader reads the header written by WriteHeader and leaves r at the archive.
func ReadHeader(r io.Reader) (Header, error) {
	var h Header
	start := make([]byte, len(magic))
	_, err := io.ReadFull(r, start)
	if err != nil {
		return h, fmt.Errorf("read header: %w", err)
	}
	if string(start) != magic {
		return h, errors.New("read header: not a kastl cp transfer")
	}

	fields := make([]string, 2)
	for i := range fields {
		var length uint32
		err = binary.Read(r, binary.BigEndian, &length)
		if err != nil {
			return h, fmt.Errorf("read header: %w", err)
		}
		if length > maxFieldLength {
			return h, fmt.Errorf("read header: field of %d bytes exceeds %d", length, maxFieldLength)
		}
		value := make([]byte, length)
		_, err = io.ReadFull(r, value)
		if err != nil {
			return h, fmt.Errorf("read header: %w", err)
		}
		fields[i] = string(value)
	}

	flags := make([]byte, 1)
	_, err = io.ReadFull(r, flags)
	if err != nil {
		return h, fmt.Errorf("read header: %w", err)
	}
	if flags[0]&^(flagMultiple|flagDirDest) != 0 {
		return h, fmt.Errorf("read header: unknown flags %#x", flags[0])
	}

	h.Dest, h.Repo = fields[0], fields[1]
	h.Multiple = flags[0]&flagMultiple != 0
	h.DirDest = flags[0]&flagDirDest != 0
	return h, nil
}
