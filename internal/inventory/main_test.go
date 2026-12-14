package inventory

import (
	"fmt"
	"os"
	"testing"
)

// TestMain isolates the tests from the user's local VM overrides in ~/.config/kastl.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "kastl-config-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create config home:", err)
		os.Exit(1)
	}
	err = os.Setenv("XDG_CONFIG_HOME", dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "set XDG_CONFIG_HOME:", err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir) // Best effort cleanup of the temporary directory.
	os.Exit(code)
}
