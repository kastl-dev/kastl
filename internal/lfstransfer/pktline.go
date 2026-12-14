// Package lfstransfer implements the server side of the Git LFS pure SSH transfer
// protocol (git-lfs-transfer). It stores objects in the repository's .git/lfs
// directory, using the same layout as the git-lfs client.
//
// Protocol: https://github.com/git-lfs/git-lfs/blob/main/docs/proposals/ssh_adapter.md
package lfstransfer

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const (
	// maxPacketData is the maximum payload of a pkt-line (65520 minus the 4 byte header).
	maxPacketData = 65516
)

// packetKind distinguishes data packets from the special flush and delim packets.
type packetKind int

const (
	kindData packetKind = iota
	kindFlush
	kindDelim
)

// errProtocol marks malformed input from the client.
var errProtocol = errors.New("protocol error")

// pktline reads and writes git pkt-lines.
type pktline struct {
	r *bufio.Reader
	w *bufio.Writer
}

// newPktline wraps the connection streams.
func newPktline(r io.Reader, w io.Writer) *pktline {
	return &pktline{r: bufio.NewReader(r), w: bufio.NewWriter(w)}
}

// read returns the next packet.
func (p *pktline) read() ([]byte, packetKind, error) {
	var header [4]byte
	_, err := io.ReadFull(p.r, header[:])
	if err != nil {
		return nil, 0, err
	}

	n, err := strconv.ParseUint(string(header[:]), 16, 16)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: invalid packet length %q", errProtocol, header[:])
	}
	switch {
	case n == 0:
		return nil, kindFlush, nil
	case n == 1:
		return nil, kindDelim, nil
	case n < 4 || n > maxPacketData+4:
		return nil, 0, fmt.Errorf("%w: invalid packet length %d", errProtocol, n)
	}

	data := make([]byte, n-4)
	_, err = io.ReadFull(p.r, data)
	if err != nil {
		return nil, 0, fmt.Errorf("read packet: %w", err)
	}
	return data, kindData, nil
}

// errPacketTooLong is returned when a payload exceeds maxPacketData.
var errPacketTooLong = errors.New("packet payload too long")

// writeData writes a data packet. Payloads longer than maxPacketData are rejected:
// their length does not fit into the 4 hex digit header.
func (p *pktline) writeData(data []byte) error {
	if len(data) > maxPacketData {
		return fmt.Errorf("%w: %d bytes", errPacketTooLong, len(data))
	}
	_, err := fmt.Fprintf(p.w, "%04x", len(data)+4)
	if err != nil {
		return err
	}
	_, err = p.w.Write(data)
	return err
}

// writeText writes a text packet terminated by a newline.
func (p *pktline) writeText(s string) error {
	return p.writeData([]byte(s + "\n"))
}

// writeFlush writes a flush packet and flushes the buffer.
func (p *pktline) writeFlush() error {
	_, err := p.w.WriteString("0000")
	if err != nil {
		return err
	}
	return p.w.Flush()
}

// writeDelim writes a delimiter packet.
func (p *pktline) writeDelim() error {
	_, err := p.w.WriteString("0001")
	return err
}

// truncateText shortens s so that it fits into a text packet (payload plus newline).
// The result stays valid UTF-8.
func truncateText(s string) string {
	const maxText = maxPacketData - 1
	if len(s) <= maxText {
		return s
	}
	return strings.ToValidUTF8(s[:maxText-3], "") + "..."
}

// text returns a text packet without its trailing newline.
func text(data []byte) string {
	return strings.TrimSuffix(string(data), "\n")
}
