package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/seed"
)

func TestMachineID(t *testing.T) {
	uuidV4 := regexp.MustCompile(`^[0-9a-f]{12}4[0-9a-f]{3}[89ab][0-9a-f]{15}$`)

	first := machineID("myvm")
	assert.Regexp(t, uuidV4, first)
	assert.Equal(t, first, machineID("myvm"), "must be stable")
	assert.NotEqual(t, first, machineID("othervm"), "must differ per VM")
}

func TestTimezoneFrom(t *testing.T) {
	tests := []struct {
		name string
		tz   string
		link string
		want string
	}{
		{name: "TZ name", tz: "Europe/Vienna", want: "Europe/Vienna"},
		{name: "TZ with colon", tz: ":Europe/Berlin", want: "Europe/Berlin"},
		{name: "TZ path", tz: ":/usr/share/zoneinfo/Asia/Tokyo", want: "Asia/Tokyo"},
		{name: "TZ UTC", tz: "UTC", want: "UTC"},
		{name: "TZ Etc offset", tz: "Etc/GMT+1", want: "Etc/GMT+1"},
		{name: "TZ POSIX rule falls back to link", tz: "CET-1CEST,M3.5.0,M10.5.0/3",
			link: "/usr/share/zoneinfo/Europe/Vienna", want: "Europe/Vienna"},
		{name: "link absolute", link: "/usr/share/zoneinfo/America/New_York", want: "America/New_York"},
		{name: "link relative", link: "../usr/share/zoneinfo/Europe/Vienna", want: "Europe/Vienna"},
		{name: "link posix variant", link: "/usr/share/zoneinfo/posix/Europe/Paris", want: "Europe/Paris"},
		{name: "TZ wins over link", tz: "UTC", link: "/usr/share/zoneinfo/Europe/Vienna", want: "UTC"},
		{name: "traversal in TZ", tz: "../../etc/passwd", want: ""},
		{name: "traversal in link", link: "/usr/share/zoneinfo/../../../etc/passwd", want: ""},
		{name: "link without zoneinfo", link: "/etc/static/localtime", want: ""},
		{name: "similar directory name", link: "/opt/myzoneinfo/Europe/Vienna", want: ""},
		{name: "control characters", tz: "Europe/Vienna\nfoo", want: ""},
		{name: "nothing", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, timezoneFrom(tt.tz, tt.link))
		})
	}
}

func TestReadTZif(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
		return path
	}

	tests := []struct {
		name    string
		path    string
		wantErr bool
	}{
		{name: "zoneinfo file", path: write("zone", "TZif2 data")},
		{name: "not a zoneinfo file", path: write("text", "hello"), wantErr: true},
		{name: "too large", path: write("big", "TZif"+strings.Repeat("x", seed.MaxTZifSize)), wantErr: true},
		{name: "missing", path: filepath.Join(dir, "missing"), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := readTZif(tt.path)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "TZif2 data", string(data))
		})
	}

	assert.Nil(t, hostTimezoneData("../../etc/passwd"), "invalid names are not read")
}
