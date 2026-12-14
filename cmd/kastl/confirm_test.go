package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestConfirmFrom(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr error
		readErr bool
	}{
		{name: "yes", input: "y\n"},
		{name: "long yes with spaces", input: "  YES \n"},
		{name: "yes without newline", input: "y"},
		{name: "no", input: "n\n", wantErr: errAborted},
		{name: "empty answer", input: "\n", wantErr: errAborted},
		{name: "closed stdin", input: "", readErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			err := confirmFrom(strings.NewReader(tt.input), &out, "Continue?")
			assert.Equal(t, "Continue? [y/N] ", out.String())
			switch {
			case tt.readErr:
				assert.Error(t, err)
				assert.NotErrorIs(t, err, errAborted)
			case tt.wantErr != nil:
				assert.ErrorIs(t, err, tt.wantErr)
			default:
				assert.NoError(t, err)
			}
		})
	}
}

func TestConfirmTypedFrom(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr error
		readErr bool
	}{
		{name: "exact name", input: "myvm\n"},
		{name: "name with surrounding spaces", input: "  myvm \n"},
		{name: "name without newline", input: "myvm"},
		{name: "yes is not enough", input: "y\n", wantErr: errAborted},
		{name: "wrong case", input: "MyVM\n", wantErr: errAborted},
		{name: "prefix only", input: "my\n", wantErr: errAborted},
		{name: "empty answer", input: "\n", wantErr: errAborted},
		{name: "closed stdin", input: "", readErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			err := confirmTypedFrom(strings.NewReader(tt.input), &out, "Type the VM name to confirm:", "myvm")
			assert.Equal(t, "Type the VM name to confirm: ", out.String())
			switch {
			case tt.readErr:
				assert.Error(t, err)
				assert.NotErrorIs(t, err, errAborted)
			case tt.wantErr != nil:
				assert.ErrorIs(t, err, tt.wantErr)
			default:
				assert.NoError(t, err)
			}
		})
	}
}
