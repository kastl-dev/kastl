package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"time"
)

const (
	// syslogSocket is the local syslog socket programs log to via syslog(3).
	syslogSocket = "/dev/log"
	// syslogMaxMessage bounds a single message; longer datagrams are truncated.
	syslogMaxMessage = 8 << 10
	// syslogRate and syslogBurst limit the messages per second written to the console.
	syslogRate  = 100
	syslogBurst = 200
)

// startSyslog listens on /dev/log and writes received messages to the agent log (the
// serial console), replacing journald/syslogd. It returns after the socket is set up.
func startSyslog(logger *slog.Logger, path string) error {
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale %s: %w", path, err)
	}

	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		return fmt.Errorf("listen on %s: %w", path, err)
	}
	err = os.Chmod(path, 0o666)
	if err != nil {
		_ = conn.Close() // The chmod error takes precedence.
		return fmt.Errorf("chmod %s: %w", path, err)
	}

	go serveSyslog(logger.With("component", "syslog"), conn)
	return nil
}

// serveSyslog logs datagrams received on conn, rate limited.
func serveSyslog(logger *slog.Logger, conn *net.UnixConn) {
	var (
		buf     = make([]byte, syslogMaxMessage)
		limiter = newTokenBucket(syslogRate, syslogBurst, time.Now())
		dropped int
	)
	for {
		n, _, err := conn.ReadFromUnix(buf)
		if err != nil {
			logger.Error("syslog socket failed", "err", err)
			return
		}
		if !limiter.allow(time.Now()) {
			dropped++
			continue
		}
		if dropped > 0 {
			logger.Warn("syslog messages dropped (rate limit)", "count", dropped)
			dropped = 0
		}

		msg := parseSyslog(buf[:n])
		logger.Log(context.Background(), msg.level(), msg.text, "facility", msg.facility, "severity", msg.severity)
	}
}

// syslogMessage is a parsed syslog datagram.
type syslogMessage struct {
	facility int
	severity int
	text     string
}

// level maps the syslog severity to a slog level.
func (m syslogMessage) level() slog.Level {
	switch {
	case m.severity <= 3:
		return slog.LevelError
	case m.severity == 4:
		return slog.LevelWarn
	case m.severity == 7:
		return slog.LevelDebug
	default:
		return slog.LevelInfo
	}
}

// parseSyslog splits the "<PRI>" prefix off a datagram. Without a valid prefix the message
// gets facility user (1) and severity notice (5), as syslog(3) would use.
func parseSyslog(data []byte) syslogMessage {
	msg := syslogMessage{facility: 1, severity: 5}

	data = bytes.TrimRight(data, "\x00\n")
	if len(data) > 2 && data[0] == '<' {
		end := bytes.IndexByte(data[:min(len(data), 5)], '>')
		if end > 1 {
			pri, err := strconv.Atoi(string(data[1:end]))
			if err == nil && pri >= 0 && pri <= 191 {
				msg.facility, msg.severity = pri/8, pri%8
				data = data[end+1:]
			}
		}
	}
	msg.text = string(data)
	return msg
}

// tokenBucket is a simple rate limiter. It is not safe for concurrent use.
type tokenBucket struct {
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
}

// newTokenBucket returns a full bucket refilled with rate tokens per second up to burst.
func newTokenBucket(rate, burst float64, now time.Time) *tokenBucket {
	return &tokenBucket{rate: rate, burst: burst, tokens: burst, last: now}
}

// allow consumes a token if one is available at now.
func (b *tokenBucket) allow(now time.Time) bool {
	elapsed := now.Sub(b.last).Seconds()
	if elapsed > 0 {
		b.tokens = min(b.burst, b.tokens+elapsed*b.rate)
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
