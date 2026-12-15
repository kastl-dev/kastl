package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"time"

	"github.com/vishvananda/netlink"

	"github.com/kastl-dev/kastl/internal/netfilter"
)

const (
	// hostRoutePollInterval is how often the routes of the host are compared even without
	// a route event (missed events, a subscription that failed).
	hostRoutePollInterval = 10 * time.Second
	// hostRouteSettle waits for further events after a route event: connecting a VPN or a
	// network changes many routes at once.
	hostRouteSettle = 500 * time.Millisecond
)

// hostRouteWatcher keeps the blocked host routes of the passt sandbox (see
// netfilter.HostRoutePrefixes) in sync with the routing tables of the host, so a VPN
// connected or a network joined after the start is blocked too.
type hostRouteWatcher struct {
	// list returns the current host routes to block (netfilter.HostRoutePrefixes).
	list func() ([]netip.Prefix, error)
	// subscribe returns route events of the host until done is closed, then closes the
	// channel (netlink.RouteSubscribe).
	subscribe func(done <-chan struct{}) (<-chan netlink.RouteUpdate, error)
	// send hands new routes to the sandbox (netfilter.SendUpdate).
	send func(ctx context.Context, block []netip.Prefix) error
	// warn records a warning for kastl status.
	warn         func(string)
	logger       *slog.Logger
	pollInterval time.Duration
	settle       time.Duration
}

// newHostRouteWatcher returns a watcher that updates the sandbox listening on socketPath.
func (d *Daemon) newHostRouteWatcher(socketPath string) *hostRouteWatcher {
	return &hostRouteWatcher{
		list:      netfilter.HostRoutePrefixes,
		subscribe: subscribeRoutes,
		send: func(ctx context.Context, block []netip.Prefix) error {
			return netfilter.SendUpdate(ctx, socketPath, block)
		},
		warn:         d.warnings.add,
		logger:       d.logger.With("component", "hostroutes"),
		pollInterval: hostRoutePollInterval,
		settle:       hostRouteSettle,
	}
}

// subscribeRoutes subscribes to the IPv4 and IPv6 route changes of all routing tables of the
// host (also local routes, which change with the host's addresses).
func subscribeRoutes(done <-chan struct{}) (<-chan netlink.RouteUpdate, error) {
	updates := make(chan netlink.RouteUpdate, 256)
	err := netlink.RouteSubscribeWithOptions(updates, done, netlink.RouteSubscribeOptions{})
	if err != nil {
		return nil, fmt.Errorf("subscribe to host routes: %w", err)
	}
	return updates, nil
}

// run watches the host routes until done is closed. current is what the sandbox blocks
// now. A failed update is retried with the next comparison and reported once as a warning
// until an update succeeds: until then, networks the host gained may be reachable.
func (w *hostRouteWatcher) run(done <-chan struct{}, current []netip.Prefix) error {
	events, err := w.subscribe(done)
	if err != nil {
		w.logger.Warn("host route events unavailable, comparing periodically only", "err", err)
	}
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()

	warned := false
	for {
		select {
		case <-done:
			return nil
		case <-ticker.C:
		case _, ok := <-events:
			if !ok {
				events = nil // Subscription ended: keep polling.
				continue
			}
			if !w.settleEvents(done, events) {
				return nil
			}
		}

		next, err := w.list()
		if err != nil {
			w.logger.Warn("list host routes failed", "err", err)
			continue
		}
		if slices.Equal(next, current) {
			continue
		}
		err = w.send(context.Background(), next) // Bounded by the timeout of SendUpdate.
		if err != nil {
			w.logger.Error("update network filter failed", "err", err, "hostRoutes", next)
			if !warned {
				w.warn(fmt.Sprintf("network filter not updated after a change of the host routes (%v): "+
					"networks the host reaches since may be reachable from the VM; run 'kastl restart'", err))
				warned = true
			}
			continue
		}
		w.logger.Info("host routes changed, network filter updated", "hostRoutes", next)
		current = next
		warned = false
	}
}

// settleEvents waits until no route event came for w.settle and drains the events, at most
// for w.pollInterval: routes that never stop changing (a flapping link, a routing daemon)
// must not postpone the comparison for good. It returns false if done was closed meanwhile.
func (w *hostRouteWatcher) settleEvents(done <-chan struct{}, events <-chan netlink.RouteUpdate) bool {
	timer := time.NewTimer(w.settle)
	defer timer.Stop()
	latest := time.NewTimer(w.pollInterval)
	defer latest.Stop()
	for {
		select {
		case <-done:
			return false
		case <-timer.C:
			return true
		case <-latest.C:
			return true
		case _, ok := <-events:
			if !ok {
				return true
			}
			timer.Reset(w.settle)
		}
	}
}
