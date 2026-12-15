package seed

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidateRuntimeMountName(t *testing.T) {
	for _, name := range []string{"docs", "a", "ref-docs", "0", strings.Repeat("a", 32)} {
		assert.NoError(t, ValidateRuntimeMountName(name), name)
	}
	for _, name := range []string{"", "-docs", "Docs", "a_b", "a.b", "..", "a/b", strings.Repeat("a", 33), "a\n"} {
		assert.Error(t, ValidateRuntimeMountName(name), name)
	}
}

func TestRuntimeMountTag(t *testing.T) {
	assert.Equal(t, "kastl-rt7", RuntimeMountTag(7))
	assert.True(t, ValidRuntimeMountTag(RuntimeMountTag(1)))
	assert.True(t, ValidRuntimeMountTag(RuntimeMountTag(123456789)))
	for _, tag := range []string{MountTag(0), "kastl-rt0", "kastl-rt01", "kastl-rt", "kastl-rt1,x", "kastl-rt1234567890"} {
		assert.False(t, ValidRuntimeMountTag(tag), tag)
	}
}
