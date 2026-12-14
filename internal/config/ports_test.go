package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestForwardPortRanges(t *testing.T) {
	tests := []struct {
		name    string
		ports   string
		want    Ports
		wantErr string
	}{
		{name: "single ports", ports: "[8080, 5173]", want: Ports{8080, 5173}},
		{name: "range", ports: `[8080, "3000-3003"]`, want: Ports{8080, 3000, 3001, 3002, 3003}},
		{name: "unquoted range", ports: "[3000-3001]", want: Ports{3000, 3001}},
		{name: "block list", ports: "\n    - 1\n    - 65534-65535", want: Ports{1, 65534, 65535}},
		{name: "empty", ports: "[]", want: nil},
		{name: "null", ports: "", want: nil},
		{name: "reversed range", ports: `["3010-3000"]`, wantErr: "below the last"},
		{name: "one port range", ports: `["3000-3000"]`, wantErr: "below the last"},
		{name: "range above 65535", ports: `["65535-65536"]`, wantErr: `invalid port "65536"`},
		{name: "zero", ports: "[0]", wantErr: `invalid port "0"`},
		{name: "negative", ports: "[-1]", wantErr: `invalid port ""`},
		{name: "open range", ports: `["3000-"]`, wantErr: `invalid port ""`},
		{name: "spaces", ports: `["3000 - 3010"]`, wantErr: "invalid port"},
		{name: "plus sign", ports: `["+80"]`, wantErr: "invalid port"},
		{name: "text", ports: "[http]", wantErr: `invalid port "http"`},
		{name: "nested list", ports: "[[80]]", wantErr: "must be a number or a range"},
		{name: "scalar", ports: "8080", wantErr: "must be a list"},
		{name: "overlapping ranges", ports: `["3000-3005", "3005-3010"]`, wantErr: "duplicate port 3005"},
		{name: "too many", ports: `["1000-2024"]`, wantErr: "more than 1024 ports"},
		{name: "too many in all", ports: `["1000-2000", "3000-3100"]`, wantErr: "more than 1024 ports"},
		{name: "huge range", ports: `["1-65535"]`, wantErr: "more than 1024 ports"},
		{name: "range with guest sshd", ports: `["20-30"]`, wantErr: "guest sshd"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Parse([]byte("name: p\nnetwork:\n  forwardPorts: " + tt.ports + "\n"))
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, cfg.Network.ForwardPorts)
		})
	}
}

func TestForwardPortRangesLimitAfterOverride(t *testing.T) {
	repo, err := Parse([]byte("name: p\nnetwork:\n  forwardPorts: [\"1000-1999\"]\n"))
	require.NoError(t, err)
	override, err := ParseOverride([]byte("network:\n  forwardPorts: [\"1500-1600\", \"5000-5030\"]\n"))
	require.NoError(t, err)
	_, err = override.Apply(repo)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "more than 1024 ports")

	override, err = ParseOverride([]byte("network:\n  forwardPorts: [\"1500-1600\", \"5000-5009\"]\n"))
	require.NoError(t, err)
	cfg, err := override.Apply(repo)
	require.NoError(t, err)
	assert.Len(t, cfg.Network.ForwardPorts, 1010, "ports of both lists are merged without duplicates")
	assert.Equal(t, []string{"+ports 1500-1600, 5000-5009"}, override.Summary())
}

func TestFormatPorts(t *testing.T) {
	assert.Equal(t, "", FormatPorts(nil))
	assert.Equal(t, "8080", FormatPorts([]int{8080}))
	assert.Equal(t, "3000-3002, 8080, 5173-5174", FormatPorts([]int{3000, 3001, 3002, 8080, 5173, 5174}))
	assert.Equal(t, "3001, 3000", FormatPorts([]int{3001, 3000}), "keeps the order")
	assert.True(t, strings.HasPrefix(FormatPorts([]int{1, 2, 4}), "1-2, 4"))
}
