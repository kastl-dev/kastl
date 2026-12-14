package tui

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// terminalHelperEnv makes the test binary run TestTerminalCommandHelper (inside a pty).
const terminalHelperEnv = "KASTL_TEST_TERMINAL_HELPER"

func TestTerminalCommandOnTerminal(t *testing.T) {
	script, err := exec.LookPath("script")
	if err != nil {
		t.Skip("needs script (util-linux) for a pseudo terminal")
	}
	// script gives the helper a pty as controlling terminal, its process group in front.
	cmd := exec.Command(script, "-qec", `exec "$KASTL_TEST_BINARY" -test.run='^TestTerminalCommandHelper$' -test.v`, "/dev/null")
	cmd.Env = append(os.Environ(), terminalHelperEnv+"=1", "KASTL_TEST_BINARY="+os.Args[0])
	out, err := cmd.CombinedOutput()
	text := string(out)
	if err != nil && !strings.Contains(text, "=== RUN   TestTerminalCommandHelper") {
		t.Skipf("no pseudo terminal (script: %v): %s", err, text)
	}
	require.NoError(t, err, "%s", out)
	assert.Contains(t, text, "child: own foreground group, SIGTSTP ignored")
	assert.Contains(t, text, "parent: survived Ctrl-C of the child, in the foreground again")
	assert.Contains(t, text, "--- PASS: TestTerminalCommandHelper")
}

func TestTerminalCommandHelper(t *testing.T) {
	if os.Getenv(terminalHelperEnv) == "" {
		t.Skip("run by TestTerminalCommandOnTerminal")
	}
	pgrp := unix.Getpgrp()
	// The child checks its process group (stat field 5) against the terminal's foreground
	// group (field 8) and the UI's, and SIGTSTP (20) in its ignored signals, then sends
	// SIGINT to its whole process group like Ctrl-C.
	check := fmt.Sprintf(`set -- $(sed 's/^.*) //' /proc/$$/stat)
ign=$(awk '/^SigIgn/ {print $2}' /proc/$$/status)
if [ "$3" = "$6" ] && [ "$3" != %d ] && [ $(( 0x$ign >> 19 & 1 )) = 1 ]; then
  echo "child: own foreground group, SIGTSTP ignored"
fi
kill -INT 0`, pgrp)
	run := &terminalCommand{cmd: exec.Command("sh", "-c", check), title: "$ check"}
	run.SetStdin(os.Stdin)
	run.SetStdout(os.Stdout)
	err := run.Run()
	require.Error(t, err, "the child ended by its SIGINT")
	assert.Contains(t, err.Error(), "signal: interrupt")
	assert.Contains(t, strings.Join(run.lines(), "\n"), "child: own foreground group")

	foreground, err := unix.IoctlGetInt(int(os.Stdin.Fd()), unix.TIOCGPGRP)
	require.NoError(t, err)
	require.Equal(t, pgrp, foreground)
	fmt.Println("parent: survived Ctrl-C of the child, in the foreground again")
}

func TestTerminalCommandLeftoverHelper(t *testing.T) {
	tests := []struct {
		name    string
		script  string
		wantErr string
	}{
		{name: "success", script: "sleep 3 & echo pushed"},
		{name: "failure", script: "sleep 3 & echo rejected; exit 1", wantErr: "sh: exit status 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The background sleep keeps the output pipe open after sh ended.
			run := &terminalCommand{cmd: exec.Command("sh", "-c", tt.script), title: "$ push", outputDelay: 100 * time.Millisecond}
			start := time.Now()
			err := run.Run()
			assert.Less(t, time.Since(start), 2*time.Second, "does not wait for the helper")
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
			} else {
				require.NoError(t, err, "only the helper held the output")
			}
			assert.NotEmpty(t, run.lines())
		})
	}
}
