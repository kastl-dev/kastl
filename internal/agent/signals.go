package agent

import (
	"os"
	"os/signal"
)

// dropSignals catches the given signals and discards them, so they cannot terminate the agent.
//
// The signals are caught rather than ignored (signal.Ignore) on purpose: an ignored
// disposition is inherited by every child across fork and exec, so sshd, login shells and
// everything started from them would ignore SIGINT (Ctrl+C), SIGHUP and SIGPIPE too.
// A caught signal is reset to its default action on exec, so children behave normally.
func dropSignals(sigs ...os.Signal) {
	ch := make(chan os.Signal, 16)
	signal.Notify(ch, sigs...)
	go func() {
		for range ch {
			// Discard: the agent has nothing to do for these signals.
		}
	}()
}
