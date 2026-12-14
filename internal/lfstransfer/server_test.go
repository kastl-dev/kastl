package lfstransfer

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// client builds a request stream in pkt-line format.
type client struct {
	buf bytes.Buffer
}

func (c *client) text(s string) *client {
	fmt.Fprintf(&c.buf, "%04x%s\n", len(s)+5, s)
	return c
}

func (c *client) data(b []byte) *client {
	fmt.Fprintf(&c.buf, "%04x", len(b)+4)
	c.buf.Write(b)
	return c
}

func (c *client) flush() *client { c.buf.WriteString("0000"); return c }
func (c *client) delim() *client { c.buf.WriteString("0001"); return c }

// session runs the server on the client stream and returns the decoded response packets.
// Flush and delim packets are returned as "<flush>" and "<delim>".
func session(t *testing.T, repo string, op Operation, c *client) []string {
	t.Helper()
	var out bytes.Buffer
	require.NoError(t, Serve(&c.buf, &out, repo, op))

	var packets []string
	pl := newPktline(&out, nil)
	for {
		data, kind, err := pl.read()
		if err != nil {
			break
		}
		switch kind {
		case kindFlush:
			packets = append(packets, "<flush>")
		case kindDelim:
			packets = append(packets, "<delim>")
		default:
			packets = append(packets, text(data))
		}
	}
	return packets
}

func newRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	out, err := exec.Command("git", "init", "-q", dir).CombinedOutput()
	require.NoError(t, err, "%s", out)
	return dir
}

func oidOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestHandshake(t *testing.T) {
	repo := newRepo(t)
	got := session(t, repo, Upload, new(client).text("version 1").flush().text("quit").flush())
	assert.Equal(t, []string{"version=1", "<flush>", "status 200", "<flush>", "status 200", "<flush>"}, got)

	got = session(t, repo, Upload, new(client).text("version 2").flush())
	assert.Equal(t, "status 400", got[2])
}

func TestUploadAndDownload(t *testing.T) {
	repo := newRepo(t)
	content := bytes.Repeat([]byte("x"), maxPacketData+100) // Spans two packets.
	oid := oidOf(content)
	size := fmt.Sprint(len(content))

	// Batch before upload: object is missing.
	got := session(t, repo, Upload, new(client).
		text("version 1").flush().
		text("batch").text("transfer=ssh").text("hash-algo=sha256").delim().text(oid+" "+size).flush())
	assert.Contains(t, got, oid+" "+size+" upload")

	// Upload in two packets, then verify.
	c := new(client).text("version 1").flush().
		text("put-object " + oid).text("size=" + size).delim().
		data(content[:maxPacketData]).data(content[maxPacketData:]).flush().
		text("verify-object " + oid).text("size=" + size).flush()
	got = session(t, repo, Upload, c)
	assert.Equal(t, []string{"version=1", "<flush>", "status 200", "<flush>", "status 200", "<flush>", "status 200", "<flush>"}, got)

	stored, err := os.ReadFile(filepath.Join(repo, ".git", "lfs", "objects", oid[0:2], oid[2:4], oid))
	require.NoError(t, err)
	assert.Equal(t, content, stored, "git-lfs object layout")

	// Batch again: nothing to upload.
	got = session(t, repo, Upload, new(client).text("batch").delim().text(oid+" "+size).flush())
	assert.Contains(t, got, oid+" "+size+" noop")

	// Download returns size and the data.
	var out bytes.Buffer
	require.NoError(t, Serve(&new(client).text("batch").delim().text(oid+" "+size).flush().
		text("get-object "+oid).flush().buf, &out, repo, Download))
	pl := newPktline(&out, nil)
	var (
		received []byte
		inData   bool
		texts    []string
	)
	for {
		data, kind, err := pl.read()
		if err != nil {
			break
		}
		switch {
		case kind == kindDelim && len(texts) > 0 && strings.HasPrefix(texts[len(texts)-1], "size="):
			inData = true
		case kind == kindFlush:
			inData = false
		case inData:
			received = append(received, data...)
		case kind == kindData:
			texts = append(texts, text(data))
		}
	}
	assert.Contains(t, texts, oid+" "+size+" download")
	assert.Contains(t, texts, "size="+size)
	assert.Equal(t, content, received)
}

func TestRejectedRequests(t *testing.T) {
	repo := newRepo(t)
	content := []byte("hello")
	oid := oidOf(content)

	tests := []struct {
		name   string
		op     Operation
		client *client
		status string
	}{
		{
			name:   "hash mismatch",
			op:     Upload,
			client: new(client).text("put-object " + oidOf([]byte("other"))).text("size=5").delim().data(content).flush(),
			status: "status 400",
		},
		{
			name:   "size mismatch",
			op:     Upload,
			client: new(client).text("put-object " + oid).text("size=99").delim().data(content).flush(),
			status: "status 400",
		},
		{
			name:   "path traversal oid",
			op:     Upload,
			client: new(client).text("put-object ../../../../etc/passwd").text("size=5").delim().data(content).flush(),
			status: "status 400",
		},
		{
			name:   "upload on download session",
			op:     Download,
			client: new(client).text("put-object " + oid).text("size=5").delim().data(content).flush(),
			status: "status 400",
		},
		{
			name:   "download on upload session",
			op:     Upload,
			client: new(client).text("get-object " + oid).flush(),
			status: "status 400",
		},
		{
			name:   "missing object",
			op:     Download,
			client: new(client).text("get-object " + oid).flush(),
			status: "status 404",
		},
		{
			name:   "verify missing object",
			op:     Upload,
			client: new(client).text("verify-object " + oid).text("size=5").flush(),
			status: "status 404",
		},
		{
			name:   "unsupported hash algorithm",
			op:     Upload,
			client: new(client).text("batch").text("hash-algo=sha1").delim().text(oid + " 5").flush(),
			status: "status 409",
		},
		{
			name:   "unknown command",
			op:     Upload,
			client: new(client).text("lock").text("path=a").flush(),
			status: "status 400",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := session(t, repo, tt.op, tt.client)
			require.GreaterOrEqual(t, len(got), 3)
			assert.Equal(t, tt.status, got[2])
		})
	}

	// Nothing was stored by the rejected uploads.
	entries, err := os.ReadDir(filepath.Join(repo, ".git", "lfs", "objects"))
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestOpenStore(t *testing.T) {
	_, err := OpenStore(t.TempDir())
	assert.Error(t, err, "not a git repository")

	repo := newRepo(t)
	_, err = OpenStore(repo)
	require.NoError(t, err)
	_, err = OpenStore(filepath.Join(repo, ".git"))
	require.NoError(t, err)

	err = Serve(strings.NewReader(""), &bytes.Buffer{}, repo, Operation("delete"))
	assert.Error(t, err)
}
