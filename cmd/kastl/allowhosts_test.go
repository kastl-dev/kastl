package main

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveAllowHosts(t *testing.T) {
	lookup := func(_ context.Context, network, host string) ([]netip.Addr, error) {
		assert.Equal(t, "ip", network)
		switch host {
		case "git.intern":
			return []netip.Addr{
				netip.MustParseAddr("100.92.1.5"),
				netip.MustParseAddr("::ffff:100.92.1.5"), // The same address, IPv4-mapped.
				netip.MustParseAddr("fd7a::5"),
				netip.MustParseAddr("127.0.0.1"), // Unusable, left out with a warning.
			}, nil
		case "blocked.intern":
			return []netip.Addr{netip.MustParseAddr("0.0.0.0"), netip.MustParseAddr("::")}, nil
		case "empty.intern":
			return nil, nil
		default:
			return nil, errors.New("no such host")
		}
	}

	hosts := []string{"git.intern", "gone.intern", "empty.intern", "blocked.intern"}
	resolved, warnings, err := resolveAllowHosts(context.Background(), hosts, lookup)
	require.NoError(t, err)
	assert.Equal(t, map[string][]netip.Addr{
		"git.intern":     {netip.MustParseAddr("100.92.1.5"), netip.MustParseAddr("fd7a::5")},
		"gone.intern":    {},
		"empty.intern":   {},
		"blocked.intern": {},
	}, resolved)
	const suffix = "; the VM cannot reach it until 'kastl restart'"
	var messages []string
	for _, warning := range warnings {
		messages = append(messages, warning.Error())
	}
	assert.Equal(t, []string{
		"git.intern resolves to 127.0.0.1, which the VM cannot reach; ignored",
		"cannot resolve gone.intern: no such host" + suffix,
		"cannot resolve empty.intern: no usable addresses" + suffix,
		"blocked.intern resolves to 0.0.0.0, which the VM cannot reach; ignored",
		"blocked.intern resolves to ::, which the VM cannot reach; ignored",
		"cannot resolve blocked.intern: no usable addresses" + suffix,
	}, messages)

	resolved, warnings, err = resolveAllowHosts(context.Background(), nil, lookup)
	require.NoError(t, err)
	assert.Nil(t, resolved)
	assert.Empty(t, warnings)
}

func TestResolveAllowHostsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Ctrl-C during kastl start.
	lookup := func(ctx context.Context, _, _ string) ([]netip.Addr, error) {
		return nil, ctx.Err()
	}
	_, warnings, err := resolveAllowHosts(ctx, []string{"git.intern"}, lookup)
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, warnings, "no misleading warning about the name")
}
