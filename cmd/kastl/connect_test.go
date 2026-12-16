package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestShellTarget(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	tests := []struct {
		name    string
		vm      string
		vmFlag  string
		wantErr string
	}{
		{name: "path traversal", vm: "../etc", wantErr: "invalid name"},
		{name: "unknown VM", vm: "nope", wantErr: "not running"},
		{name: "name and --vm differ", vm: "one", vmFlag: "other", wantErr: "give only one"},
		{name: "same name and --vm", vm: "nope", vmFlag: "nope", wantErr: "not running"},
		{name: "--vm only", vmFlag: "nope", wantErr: "not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := shellTarget(tt.vm, tt.vmFlag)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}
