package egress

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/kastl-dev/kastl/internal/config"
)

const (
	// commandTimeout bounds a credential command.
	commandTimeout = 30 * time.Second
	// maxSecret bounds a secret (file or command output).
	maxSecret = 64 << 10
	// maxCommandError bounds the error output of a command kept for messages.
	maxCommandError = 2 << 10
)

// FetchSecret reads the secret of credential c on the host: the file, or the output of the
// command (argv, no shell, no stdin). Surrounding white space is removed; an empty secret
// is an error.
func FetchSecret(ctx context.Context, c config.Credential) (string, error) {
	var secret []byte
	var err error
	switch {
	case c.File != "":
		secret, err = readSecretFile(c.File)
	case len(c.Command) > 0:
		secret, err = runSecretCommand(ctx, c.Command, nil)
	default:
		return "", fmt.Errorf("credential %s has neither file nor command", c.Name)
	}
	if err != nil {
		return "", fmt.Errorf("credential %s: %w", c.Name, err)
	}
	value := strings.TrimSpace(string(secret))
	if value == "" {
		return "", fmt.Errorf("credential %s: empty secret", c.Name)
	}
	if strings.ContainsAny(value, "\r\n") {
		return "", fmt.Errorf("credential %s: the secret has several lines", c.Name)
	}
	return value, nil
}

// RunSecretCommandInteractive runs the command of c once with the terminal attached (stdin
// and stderr), so it can ask to unlock a password manager; the output is discarded. kastl
// start does this before the daemon runs the command without terminal.
func RunSecretCommandInteractive(ctx context.Context, c config.Credential) error {
	if len(c.Command) == 0 {
		return nil
	}
	_, err := runSecretCommand(ctx, c.Command, os.Stdin)
	if err != nil {
		return fmt.Errorf("credential %s: %w", c.Name, err)
	}
	return nil
}

// readSecretFile reads a secret file, at most maxSecret bytes.
func readSecretFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read secret: %w", err)
	}
	defer func() {
		_ = file.Close() // Read only.
	}()
	data, err := io.ReadAll(io.LimitReader(file, maxSecret+1))
	if err != nil {
		return nil, fmt.Errorf("read secret %s: %w", path, err)
	}
	if len(data) > maxSecret {
		return nil, fmt.Errorf("secret file %s is larger than %d bytes", path, maxSecret)
	}
	return data, nil
}

// runSecretCommand runs argv and returns its output. With stdin nil the command reads
// /dev/null and its error output is kept for the message; otherwise it goes to the
// terminal.
func runSecretCommand(ctx context.Context, argv []string, stdin *os.File) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	stdout := &limitedBuffer{limit: maxSecret}
	stderr := &limitedBuffer{limit: maxCommandError}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if stdin != nil {
		cmd.Stdin = stdin
		cmd.Stderr = os.Stderr
	}
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, fmt.Errorf("command %s did not finish within %s", argv[0], commandTimeout)
	}
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return nil, fmt.Errorf("command %s: %w: %s", argv[0], err, detail)
		}
		return nil, fmt.Errorf("command %s: %w", argv[0], err)
	}
	if stdout.overflow {
		return nil, fmt.Errorf("command %s printed more than %d bytes", argv[0], maxSecret)
	}
	return stdout.Bytes(), nil
}

// limitedBuffer keeps at most limit bytes and notes whether more came. The buffer is a
// field, not embedded: its ReadFrom would be promoted, io.Copy (os/exec) prefers that to
// Write, and the limit would not apply.
type limitedBuffer struct {
	buffer   bytes.Buffer
	limit    int
	overflow bool
}

// Write keeps p up to the limit and drops the rest, reporting all of it as written.
func (b *limitedBuffer) Write(p []byte) (int, error) {
	room := b.limit - b.buffer.Len()
	if len(p) > room {
		b.overflow = true
		_, _ = b.buffer.Write(p[:max(room, 0)]) // bytes.Buffer never fails.
		return len(p), nil
	}
	return b.buffer.Write(p)
}

// Bytes returns what was kept.
func (b *limitedBuffer) Bytes() []byte {
	return b.buffer.Bytes()
}

// String returns what was kept.
func (b *limitedBuffer) String() string {
	return b.buffer.String()
}
