package main

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/daemon"
	"github.com/kastl-dev/kastl/internal/vm"
)

func TestInternetSummary(t *testing.T) {
	assert.Equal(t, "disabled", internetSummary(config.Network{Internet: &config.Internet{}}))
	assert.Equal(t, "enabled (private networks blocked)", internetSummary(config.Network{}))
	assert.Equal(t, "enabled (private networks blocked except 100.64.12.34/32, 2a02:8070:1:2::/64)",
		internetSummary(config.Network{AllowPrivate: []netip.Prefix{
			netip.MustParsePrefix("100.64.12.34/32"), netip.MustParsePrefix("2a02:8070:1:2::/64"),
		}}))
}

func TestInternetSummaryWithHosts(t *testing.T) {
	assert.Equal(t, "enabled (private networks blocked except 10.0.0.1/32, git.intern)",
		internetSummary(config.Network{AllowPrivate: []netip.Prefix{netip.MustParsePrefix("10.0.0.1/32")}, AllowHosts: []string{"git.intern"}}))
	assert.Equal(t, "enabled (private networks blocked except git.intern)",
		internetSummary(config.Network{AllowHosts: []string{"git.intern"}}))
}

func TestAllowHostLines(t *testing.T) {
	assert.Empty(t, allowHostLines(nil))
	assert.Equal(t, []string{
		"git.intern → 100.92.1.5, fd7a::5",
		"gone.intern → no usable address at start (blocked)",
	}, allowHostLines(map[string][]netip.Addr{
		"gone.intern": {},
		"git.intern":  {netip.MustParseAddr("100.92.1.5"), netip.MustParseAddr("fd7a::5")},
	}))
}

func TestRunningInternetSummary(t *testing.T) {
	tests := []struct {
		name string
		spec daemon.Spec
		want string
	}{
		{name: "offline", spec: daemon.Spec{}, want: "disabled"},
		{
			name: "exceptions of the running VM",
			spec: daemon.Spec{
				VM:           vm.Spec{PasstSocket: "/run/passt.sock"},
				AllowPrivate: []netip.Prefix{netip.MustParsePrefix("10.1.0.0/16")},
				AllowHosts: map[string][]netip.Addr{
					"z.intern": {netip.MustParseAddr("10.2.0.1")},
					"a.intern": nil,
				},
			},
			want: "enabled (private networks blocked except 10.1.0.0/16, a.intern, z.intern)",
		},
		{
			name: "no exceptions",
			spec: daemon.Spec{VM: vm.Spec{PasstSocket: "/run/passt.sock"}},
			want: "enabled (private networks blocked)",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, runningInternetSummary(test.spec))
		})
	}
}

func TestForwardLines(t *testing.T) {
	forwards := []daemon.Forward{
		{HostPort: 3000, GuestPort: 3000}, {HostPort: 3001, GuestPort: 3001}, {HostPort: 3002, GuestPort: 3002},
		{HostPort: 8080, GuestPort: 8080},
		{HostPort: 9000, GuestPort: 9000}, {HostPort: 9001, GuestPort: 9005},
	}
	assert.Equal(t, []string{
		"127.0.0.1:3000-3002 -> guest:3000-3002",
		"127.0.0.1:8080 -> guest:8080",
		"127.0.0.1:9000 -> guest:9000",
		"127.0.0.1:9001 -> guest:9005",
	}, forwardLines(forwards))
	assert.Empty(t, forwardLines(nil))
}
