package daemon

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
)

// fakeHostRoutes is the host side of a hostRouteWatcher test.
type fakeHostRoutes struct {
	mu       sync.Mutex
	routes   []netip.Prefix
	sendErr  error
	sent     [][]netip.Prefix
	warnings []string
	events   chan netlink.RouteUpdate
}

func (f *fakeHostRoutes) set(routes ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routes = nil
	for _, route := range routes {
		f.routes = append(f.routes, netip.MustParsePrefix(route))
	}
}

func (f *fakeHostRoutes) setSendErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sendErr = err
}

func (f *fakeHostRoutes) sentCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

func (f *fakeHostRoutes) lastSent() []netip.Prefix {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sent) == 0 {
		return nil
	}
	return f.sent[len(f.sent)-1]
}

func (f *fakeHostRoutes) warningList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.warnings...)
}

// start runs a watcher against f until the test ends. subscribeErr fails the subscription.
func (f *fakeHostRoutes) start(t *testing.T, pollInterval time.Duration, subscribeErr error, current ...string) {
	t.Helper()
	f.events = make(chan netlink.RouteUpdate, 16)
	watcher := &hostRouteWatcher{
		list: func() ([]netip.Prefix, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return append([]netip.Prefix(nil), f.routes...), nil
		},
		subscribe: func(<-chan struct{}) (<-chan netlink.RouteUpdate, error) {
			if subscribeErr != nil {
				return nil, subscribeErr
			}
			return f.events, nil
		},
		send: func(_ context.Context, block []netip.Prefix) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.sendErr != nil {
				return f.sendErr
			}
			f.sent = append(f.sent, block)
			return nil
		},
		warn: func(warning string) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.warnings = append(f.warnings, warning)
		},
		logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		pollInterval: pollInterval,
		settle:       20 * time.Millisecond,
	}
	var initial []netip.Prefix
	for _, route := range current {
		initial = append(initial, netip.MustParsePrefix(route))
	}
	done := make(chan struct{})
	ended := make(chan error, 1)
	go func() { ended <- watcher.run(done, initial) }()
	t.Cleanup(func() {
		close(done)
		select {
		case err := <-ended:
			assert.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Error("watcher did not end")
		}
	})
}

func TestHostRouteWatcherEvent(t *testing.T) {
	routes := &fakeHostRoutes{}
	routes.set("203.0.113.0/24")
	routes.start(t, time.Hour, nil, "203.0.113.0/24")

	// A VPN connects: several route events, one update after they settled.
	routes.set("93.184.0.0/16", "203.0.113.0/24")
	for range 3 {
		routes.events <- netlink.RouteUpdate{}
	}
	require.Eventually(t, func() bool { return routes.sentCount() == 1 }, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, []netip.Prefix{netip.MustParsePrefix("93.184.0.0/16"), netip.MustParsePrefix("203.0.113.0/24")}, routes.lastSent())

	// An event without a change sends nothing.
	routes.events <- netlink.RouteUpdate{}
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, 1, routes.sentCount())

	// The VPN disconnects.
	routes.set("203.0.113.0/24")
	routes.events <- netlink.RouteUpdate{}
	require.Eventually(t, func() bool { return routes.sentCount() == 2 }, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}, routes.lastSent())
	assert.Empty(t, routes.warningList())
}

// Route events that never pause must not postpone the comparison for good.
func TestHostRouteWatcherContinuousEvents(t *testing.T) {
	routes := &fakeHostRoutes{}
	routes.start(t, 200*time.Millisecond, nil) // Events settle after 20 ms without one.

	routes.set("93.184.0.0/16")
	stop := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			case routes.events <- netlink.RouteUpdate{}:
				time.Sleep(2 * time.Millisecond)
			}
		}
	}()
	t.Cleanup(func() {
		close(stop)
		<-stopped
	})
	require.Eventually(t, func() bool { return routes.sentCount() == 1 }, 5*time.Second, 10*time.Millisecond,
		"updated while the events go on")
}

func TestHostRouteWatcherPollsWithoutEvents(t *testing.T) {
	routes := &fakeHostRoutes{}
	routes.start(t, 20*time.Millisecond, errors.New("no netlink"))

	routes.set("2a02:8070:1:2::/64") // A network joined; no event arrives.
	require.Eventually(t, func() bool { return routes.sentCount() == 1 }, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, []netip.Prefix{netip.MustParsePrefix("2a02:8070:1:2::/64")}, routes.lastSent())
}

func TestHostRouteWatcherFailedUpdate(t *testing.T) {
	routes := &fakeHostRoutes{}
	routes.setSendErr(errors.New("connect to passt sandbox: refused"))
	routes.start(t, 20*time.Millisecond, nil)

	routes.set("93.184.0.0/16")
	require.Eventually(t, func() bool { return len(routes.warningList()) == 1 }, 5*time.Second, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond) // Several retries meanwhile, still one warning.
	warnings := routes.warningList()
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "network filter not updated after a change of the host routes (connect to passt sandbox: refused)")
	assert.Contains(t, warnings[0], "run 'kastl restart'")

	// The retry succeeds once the sandbox answers again.
	routes.setSendErr(nil)
	require.Eventually(t, func() bool { return routes.sentCount() == 1 }, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, []netip.Prefix{netip.MustParsePrefix("93.184.0.0/16")}, routes.lastSent())
}

func TestHostRouteWatcherSubscriptionEnds(t *testing.T) {
	routes := &fakeHostRoutes{}
	routes.start(t, 20*time.Millisecond, nil)
	close(routes.events) // The subscription ended: polling goes on.

	routes.set("93.184.0.0/16")
	require.Eventually(t, func() bool { return routes.sentCount() == 1 }, 5*time.Second, 10*time.Millisecond)
}
