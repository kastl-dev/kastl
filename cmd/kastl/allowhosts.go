package main

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"time"
)

// resolveTimeout bounds resolving one host name of network.allowPrivate.
const resolveTimeout = 5 * time.Second

// lookupFunc resolves a host name, like net.Resolver.LookupNetIP.
type lookupFunc func(ctx context.Context, network, host string) ([]netip.Addr, error)

// resolveAllowHosts resolves the host names of network.allowPrivate with the resolver of
// the host (e.g. NetBird's DNS), all names at once. A name without usable address maps to
// none and is reported in warnings: the VM starts without that exception, which never
// weakens the filter. Unspecified, loopback and multicast addresses (e.g. 0.0.0.0 from a
// DNS block list) are left out with a warning: the VM cannot reach anything there. The
// error is set only if ctx ended (the start was cancelled).
func resolveAllowHosts(ctx context.Context, hosts []string, lookup lookupFunc) (map[string][]netip.Addr, []error, error) {
	if len(hosts) == 0 {
		return nil, nil, nil
	}
	type result struct {
		addrs []netip.Addr
		err   error
	}
	results := make([]result, len(hosts))
	var wg sync.WaitGroup
	for i, host := range hosts {
		wg.Go(func() {
			lookupCtx, cancel := context.WithTimeout(ctx, resolveTimeout)
			defer cancel()
			results[i].addrs, results[i].err = lookup(lookupCtx, "ip", host)
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, nil, fmt.Errorf("resolve network.allowPrivate: %w", ctx.Err())
	}

	resolved := make(map[string][]netip.Addr, len(hosts))
	var warnings []error
	for i, host := range hosts {
		usable := []netip.Addr{}
		for _, addr := range results[i].addrs {
			addr = addr.Unmap().WithZone("")
			switch {
			case !addr.IsValid() || slices.Contains(usable, addr):
			case addr.IsUnspecified() || addr.IsLoopback() || addr.IsMulticast():
				warnings = append(warnings, fmt.Errorf("%s resolves to %s, which the VM cannot reach; ignored", host, addr))
			default:
				usable = append(usable, addr)
			}
		}
		err := results[i].err
		if err == nil && len(usable) == 0 {
			err = errors.New("no usable addresses")
		}
		if err != nil {
			warnings = append(warnings, fmt.Errorf("cannot resolve %s: %w; the VM cannot reach it until 'kastl restart'", host, err))
			usable = []netip.Addr{}
		}
		resolved[host] = usable
	}
	return resolved, warnings, nil
}
