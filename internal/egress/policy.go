package egress

import (
	"slices"
	"strings"

	"github.com/kastl-dev/kastl/internal/config"
)

// Policy decides which hosts the guest may reach.
type Policy struct {
	// Lists are the host lists of network.internet; a host must match each. None: open.
	Lists [][]string
	// Always are hosts allowed regardless of Lists: the hosts of credentials (the host
	// user chose to send a secret there).
	Always []string
}

// Open reports whether every host is allowed (no lists).
func (p Policy) Open() bool {
	return len(p.Lists) == 0
}

// Allowed reports whether host may be reached.
func (p Policy) Allowed(host string) bool {
	host = normalizeHost(host)
	if host == "" {
		return false
	}
	if slices.Contains(p.Always, host) {
		return true
	}
	for _, list := range p.Lists {
		matched := slices.ContainsFunc(list, func(pattern string) bool {
			return config.MatchHostPattern(pattern, host)
		})
		if !matched {
			return false
		}
	}
	return true
}

// normalizeHost lowercases host and removes a trailing dot.
func normalizeHost(host string) string {
	return strings.ToLower(strings.TrimSuffix(host, "."))
}
