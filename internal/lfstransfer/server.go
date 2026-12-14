package lfstransfer

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Operation is the transfer direction requested by the client.
type Operation string

const (
	// Upload allows put-object and verify-object.
	Upload Operation = "upload"
	// Download allows get-object.
	Download Operation = "download"
)

// oidRe matches a SHA256 object ID. Validating it also prevents path traversal.
var oidRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Store keeps LFS objects in <gitdir>/lfs/objects/<o[0:2]>/<o[2:4]>/<oid> (git-lfs layout).
type Store struct {
	dir string
}

// OpenStore returns the object store of the repository at path (worktree or .git directory).
func OpenStore(path string) (*Store, error) {
	gitDir := path
	if filepath.Base(path) != ".git" {
		candidate := filepath.Join(path, ".git")
		info, err := os.Stat(candidate)
		if err == nil && info.IsDir() {
			gitDir = candidate
		}
	}

	info, err := os.Stat(filepath.Join(gitDir, "objects"))
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("%s is not a git repository", path)
	}

	dir := filepath.Join(gitDir, "lfs")
	for _, sub := range []string{"objects", "tmp"} {
		err = os.MkdirAll(filepath.Join(dir, sub), 0o755)
		if err != nil {
			return nil, fmt.Errorf("create %s: %w", sub, err)
		}
	}
	return &Store{dir: dir}, nil
}

// path returns the file of an object.
func (s *Store) path(oid string) string {
	return filepath.Join(s.dir, "objects", oid[0:2], oid[2:4], oid)
}

// size returns the size of a stored object, or -1 if it does not exist.
func (s *Store) size(oid string) int64 {
	info, err := os.Stat(s.path(oid))
	if err != nil || !info.Mode().IsRegular() {
		return -1
	}
	return info.Size()
}

// put stores data as object oid after verifying its hash and size.
func (s *Store) put(oid string, size int64, data io.Reader) error {
	tmp, err := os.CreateTemp(filepath.Join(s.dir, "tmp"), oid+"-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	defer func() {
		_ = os.Remove(tmp.Name()) // No-op after a successful rename.
	}()

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), data)
	if err != nil {
		_ = tmp.Close() // The copy error takes precedence.
		return fmt.Errorf("receive object: %w", err)
	}
	err = tmp.Close()
	if err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}

	if n != size {
		return fmt.Errorf("size mismatch: got %d bytes, expected %d", n, size)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != oid {
		return fmt.Errorf("hash mismatch: got %s", got)
	}

	err = os.MkdirAll(filepath.Dir(s.path(oid)), 0o755)
	if err != nil {
		return fmt.Errorf("create object directory: %w", err)
	}
	err = os.Chmod(tmp.Name(), 0o644)
	if err != nil {
		return fmt.Errorf("chmod object: %w", err)
	}
	return os.Rename(tmp.Name(), s.path(oid))
}

// request is a parsed client command.
type request struct {
	command string
	args    map[string]string
	// lines are the text lines after the delimiter (batch).
	lines []string
}

// server handles one git-lfs-transfer session.
type server struct {
	pl    *pktline
	store *Store
	op    Operation
}

// Serve runs the protocol on r/w for the repository at path until the client quits.
func Serve(r io.Reader, w io.Writer, path string, op Operation) error {
	if op != Upload && op != Download {
		return fmt.Errorf("unknown operation %q", op)
	}
	store, err := OpenStore(path)
	if err != nil {
		return err
	}

	s := &server{pl: newPktline(r, w), store: store, op: op}
	// Locking is not advertised: kastl configures lfs.<url>.locksverify=false for the VM remote.
	err = s.pl.writeText("version=1")
	if err != nil {
		return err
	}
	err = s.pl.writeFlush()
	if err != nil {
		return err
	}

	for {
		quit, err := s.handle()
		if err != nil || quit {
			return err
		}
	}
}

// handle reads and answers one request. It reports whether the session ended.
func (s *server) handle() (bool, error) {
	req, body, err := s.readRequest()
	if errors.Is(err, io.EOF) {
		return true, nil // Client closed the connection.
	}
	if err != nil {
		return true, err
	}

	cmd, arg, _ := strings.Cut(req.command, " ")
	switch {
	case cmd == "version":
		if arg != "1" {
			return false, s.status(400, "unsupported version "+arg)
		}
		return false, s.status(200, "")
	case cmd == "quit":
		return true, s.status(200, "")
	case cmd == "batch":
		return false, s.batch(req)
	case cmd == "put-object" && s.op == Upload:
		return false, s.putObject(arg, req, body)
	case cmd == "verify-object" && s.op == Upload:
		return false, s.verifyObject(arg, req)
	case cmd == "get-object" && s.op == Download:
		return false, s.getObject(arg)
	default:
		if body != nil {
			_, _ = io.Copy(io.Discard, body) // Skip unused binary data.
		}
		return false, s.status(400, fmt.Sprintf("command %q not supported for %s", cmd, s.op))
	}
}

// readRequest reads a command with its arguments. For put-object the body is returned
// as a stream of binary packets that must be consumed before the next request.
func (s *server) readRequest() (request, io.Reader, error) {
	req := request{args: make(map[string]string)}

	data, kind, err := s.pl.read()
	if err != nil {
		return req, nil, err
	}
	if kind != kindData {
		return req, nil, fmt.Errorf("%w: expected command", errProtocol)
	}
	req.command = text(data)

	for {
		data, kind, err = s.pl.read()
		if err != nil {
			return req, nil, err
		}
		switch kind {
		case kindFlush:
			return req, nil, nil
		case kindDelim:
			if strings.HasPrefix(req.command, "put-object ") {
				return req, &bodyReader{pl: s.pl}, nil
			}
			req.lines, err = s.readLines()
			return req, nil, err
		default:
			key, value, _ := strings.Cut(text(data), "=")
			req.args[key] = value
		}
	}
}

// readLines reads text packets until a flush packet.
func (s *server) readLines() ([]string, error) {
	var lines []string
	for {
		data, kind, err := s.pl.read()
		if err != nil {
			return nil, err
		}
		switch kind {
		case kindFlush:
			return lines, nil
		case kindDelim:
			return nil, fmt.Errorf("%w: unexpected delimiter", errProtocol)
		default:
			lines = append(lines, text(data))
		}
	}
}

// status writes a status response with an optional error message.
func (s *server) status(code int, message string) error {
	err := s.pl.writeText("status " + strconv.Itoa(code))
	if err != nil {
		return err
	}
	if message != "" {
		err = s.pl.writeDelim()
		if err != nil {
			return err
		}
		// Messages may embed client input of up to a full packet; keep them protocol-conform.
		err = s.pl.writeText(truncateText(message))
		if err != nil {
			return err
		}
	}
	return s.pl.writeFlush()
}

// batch answers which objects need to be transferred.
func (s *server) batch(req request) error {
	if algo, ok := req.args["hash-algo"]; ok && algo != "sha256" {
		return s.status(409, "unsupported hash algorithm "+algo)
	}

	var out []string
	for _, line := range req.lines {
		fields := strings.Fields(line)
		if len(fields) < 2 || !oidRe.MatchString(fields[0]) {
			return s.status(400, "malformed batch line "+line)
		}
		oid := fields[0]
		size, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || size < 0 {
			return s.status(400, "invalid size in batch line "+line)
		}

		have := s.store.size(oid) == size
		action := "noop"
		switch {
		case s.op == Upload && !have:
			action = "upload"
		case s.op == Download && have:
			action = "download"
		}
		out = append(out, fmt.Sprintf("%s %d %s", oid, size, action))
	}

	err := s.pl.writeText("status 200")
	if err != nil {
		return err
	}
	err = s.pl.writeText("hash-algo=sha256")
	if err != nil {
		return err
	}
	err = s.pl.writeDelim()
	if err != nil {
		return err
	}
	for _, line := range out {
		err = s.pl.writeText(line)
		if err != nil {
			return err
		}
	}
	return s.pl.writeFlush()
}

// putObject receives and stores an object.
func (s *server) putObject(oid string, req request, body io.Reader) error {
	if body == nil {
		return s.status(400, "missing object data")
	}
	size, err := strconv.ParseInt(req.args["size"], 10, 64)
	if !oidRe.MatchString(oid) || err != nil || size < 0 {
		_, _ = io.Copy(io.Discard, body) // Keep the stream in sync.
		return s.status(400, "invalid object id or size")
	}

	err = s.store.put(oid, size, body)
	if err != nil {
		_, _ = io.Copy(io.Discard, body) // Keep the stream in sync.
		return s.status(400, err.Error())
	}
	return s.status(200, "")
}

// verifyObject confirms that an uploaded object is stored with the expected size.
func (s *server) verifyObject(oid string, req request) error {
	size, err := strconv.ParseInt(req.args["size"], 10, 64)
	if !oidRe.MatchString(oid) || err != nil {
		return s.status(400, "invalid object id or size")
	}
	if s.store.size(oid) != size {
		return s.status(404, "object "+oid+" not found")
	}
	return s.status(200, "")
}

// getObject sends an object.
func (s *server) getObject(oid string) error {
	if !oidRe.MatchString(oid) {
		return s.status(400, "invalid object id")
	}
	f, err := os.Open(s.store.path(oid))
	if err != nil {
		return s.status(404, "object "+oid+" not found")
	}
	defer func() {
		_ = f.Close() // Read-only file.
	}()

	info, err := f.Stat()
	if err != nil {
		return s.status(500, "stat object")
	}

	err = s.pl.writeText("status 200")
	if err != nil {
		return err
	}
	err = s.pl.writeText("size=" + strconv.FormatInt(info.Size(), 10))
	if err != nil {
		return err
	}
	err = s.pl.writeDelim()
	if err != nil {
		return err
	}

	buf := make([]byte, maxPacketData)
	for {
		n, readErr := f.Read(buf)
		if n > 0 {
			err = s.pl.writeData(buf[:n])
			if err != nil {
				return err
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return fmt.Errorf("read object %s: %w", oid, readErr)
		}
	}
	return s.pl.writeFlush()
}

// bodyReader streams binary data packets until the flush packet.
type bodyReader struct {
	pl   *pktline
	buf  []byte
	done bool
}

// Read implements io.Reader.
func (b *bodyReader) Read(p []byte) (int, error) {
	for len(b.buf) == 0 {
		if b.done {
			return 0, io.EOF
		}
		data, kind, err := b.pl.read()
		if err != nil {
			return 0, err
		}
		switch kind {
		case kindFlush:
			b.done = true
		case kindDelim:
			return 0, fmt.Errorf("%w: unexpected delimiter in object data", errProtocol)
		default:
			b.buf = data
		}
	}
	n := copy(p, b.buf)
	b.buf = b.buf[n:]
	return n, nil
}
