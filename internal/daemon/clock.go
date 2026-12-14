package daemon

import (
	"context"
	"log/slog"
	"time"
)

const (
	// clockSyncInterval is the regular interval of guest clock updates.
	clockSyncInterval = 60 * time.Second
	// clockRetryInterval is the interval until the agent answers the first time.
	clockRetryInterval = 2 * time.Second
	// clockCheckInterval is how often a host clock jump (suspend/resume) is checked for.
	clockCheckInterval = 5 * time.Second
	// clockJumpThreshold is the wall clock deviation that counts as a host clock jump.
	clockJumpThreshold = 2 * time.Second
	// clockRequestTimeout bounds a single time update.
	clockRequestTimeout = 5 * time.Second
)

// timeSetter sets the guest wall clock.
type timeSetter interface {
	SetTime(ctx context.Context, t time.Time) error
}

// clockSync keeps the guest wall clock in line with the host. kvm-clock does not advance
// while the host is suspended, so the guest falls behind after a resume.
type clockSync struct {
	setter timeSetter
	logger *slog.Logger

	// Intervals; fields so tests can shorten them.
	syncInterval  time.Duration
	retryInterval time.Duration
	checkInterval time.Duration
}

// newClockSync returns a clockSync with the default intervals.
func newClockSync(setter timeSetter, logger *slog.Logger) *clockSync {
	return &clockSync{
		setter:        setter,
		logger:        logger,
		syncInterval:  clockSyncInterval,
		retryInterval: clockRetryInterval,
		checkInterval: clockCheckInterval,
	}
}

// run updates the guest clock as soon as the agent answers, then every syncInterval and
// immediately after a host clock jump. It returns when closingChan is closed.
func (c *clockSync) run(closingChan <-chan struct{}) error {
	var (
		ticker   = time.NewTicker(c.checkInterval)
		synced   = false
		failing  = false
		lastSync time.Time
		lastTick = time.Now()
	)
	defer ticker.Stop()

	// The first attempt happens right away; until it succeeds, retry every retryInterval.
	nextTry := time.Now()
	for {
		now := time.Now()
		jumped := clockJumped(now.Sub(lastTick), now.Round(0).Sub(lastTick.Round(0)), clockJumpThreshold)
		lastTick = now

		due := (!synced && !now.Before(nextTry)) ||
			(synced && now.Sub(lastSync) >= c.syncInterval) ||
			jumped
		if due {
			if jumped {
				c.logger.Info("host clock jump detected, syncing guest clock")
			}
			err := c.syncOnce(closingChan)
			switch {
			case err == nil:
				if failing {
					c.logger.Info("guest clock sync recovered")
				}
				synced, failing, lastSync = true, false, now
			case !synced:
				// The agent is still booting; this is expected and not worth a warning.
				c.logger.Debug("guest clock sync not possible yet", "err", err)
				nextTry = now.Add(c.retryInterval)
			case !failing:
				c.logger.Warn("guest clock sync failed", "err", err)
				failing, lastSync = true, now
			default:
				c.logger.Debug("guest clock sync still failing", "err", err)
				lastSync = now
			}
		}

		wait := c.checkInterval
		if !synced && c.retryInterval < wait {
			wait = c.retryInterval
		}
		ticker.Reset(wait)

		select {
		case <-closingChan:
			return nil
		case <-ticker.C:
		}
	}
}

// syncOnce sends the current host time to the guest. The request is aborted on closing.
func (c *clockSync) syncOnce(closingChan <-chan struct{}) error {
	ctx, cancel := context.WithTimeout(context.Background(), clockRequestTimeout)
	defer cancel() // Also ends the goroutine below.

	go func() {
		select {
		case <-closingChan:
			cancel()
		case <-ctx.Done():
		}
	}()

	return c.setter.SetTime(ctx, time.Now())
}

// clockJumped reports whether the wall clock advanced by more than threshold more or less
// than the monotonic clock over the same interval. CLOCK_MONOTONIC stops while the host
// is suspended, the wall clock does not; the wall clock also jumps when it is set.
func clockJumped(monotonicElapsed, wallElapsed, threshold time.Duration) bool {
	diff := wallElapsed - monotonicElapsed
	if diff < 0 {
		diff = -diff
	}
	return diff > threshold
}
