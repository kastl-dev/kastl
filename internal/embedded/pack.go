package embedded

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
)

// digestPrefix starts the gzip header comment of a packed asset; the hex encoded SHA256 of the
// uncompressed content follows. It lets kastl name and prune cache entries without decompressing.
const digestPrefix = "sha256:"

// Pack writes data gzip compressed to w, with the SHA256 of data in the gzip header comment.
// The header carries no name and no modification time, so packing is reproducible.
func Pack(w io.Writer, data []byte) error {
	sum := sha256.Sum256(data)
	zw, err := gzip.NewWriterLevel(w, gzip.BestCompression)
	if err != nil {
		return fmt.Errorf("create gzip writer: %w", err)
	}
	zw.Comment = digestPrefix + hex.EncodeToString(sum[:])

	_, err = zw.Write(data)
	if err != nil {
		return fmt.Errorf("compress: %w", err)
	}
	err = zw.Close()
	if err != nil {
		return fmt.Errorf("finish compression: %w", err)
	}
	return nil
}

// packedDigest returns the SHA256 of the uncompressed content recorded by Pack in the gzip
// header of packed. Only the header is read.
func packedDigest(packed []byte) (string, error) {
	zr, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return "", fmt.Errorf("read gzip header: %w", err)
	}
	digest, ok := strings.CutPrefix(zr.Comment, digestPrefix)
	if !ok || !digestRe.MatchString(digest) {
		return "", fmt.Errorf("gzip header has no %s digest", strings.TrimSuffix(digestPrefix, ":"))
	}
	return digest, nil
}

// unpack decompresses packed into w and returns the hex encoded SHA256 of the written content.
// Errors name their cause: a corrupt packed asset ("decompress") or a failed write (as
// returned by w, for files with the path).
func unpack(w io.Writer, packed []byte) (string, error) {
	zr, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return "", fmt.Errorf("decompress: read gzip header: %w", err)
	}
	hash := sha256.New()
	_, err = io.Copy(io.MultiWriter(w, hash), decompressReader{zr})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// decompressReader marks read errors of the gzip reader, so unpack can tell them from write
// errors, which io.Copy returns unchanged.
type decompressReader struct {
	r io.Reader
}

// Read reads from the gzip reader and wraps errors other than io.EOF.
func (d decompressReader) Read(p []byte) (int, error) {
	n, err := d.r.Read(p)
	if err != nil && err != io.EOF {
		// A truncated stream reports io.ErrUnexpectedEOF, which says nothing without context.
		return n, fmt.Errorf("decompress: %w", err)
	}
	return n, err
}
