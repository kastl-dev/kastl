// Command kastl manages per-project development VMs based on cloud-hypervisor.
//
// The same binary also serves as the host daemon (hidden first argument).
// The guest init process is the separate command kastl-agent.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/desertbit/grumble"

	"github.com/kastl-dev/kastl/internal/daemon"
	"github.com/kastl-dev/kastl/internal/egress"
	"github.com/kastl-dev/kastl/internal/netfilter"
	"github.com/kastl-dev/kastl/internal/sshcfg"
	"github.com/kastl-dev/kastl/internal/termsafe"
	"github.com/kastl-dev/kastl/internal/vmnet"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == daemon.Arg {
		os.Exit(runDaemon(os.Args[2]))
	}
	if len(os.Args) == 3 && os.Args[1] == vmnet.SandboxArg {
		// Returns when passt ended, with its exit code; the output goes to the daemon log.
		code, err := netfilter.Run(os.Args[2])
		if err != nil {
			slog.Error("passt sandbox failed", "err", err)
			os.Exit(1)
		}
		os.Exit(code)
	}
	if len(os.Args) == 3 && os.Args[1] == egress.Arg {
		// Started by the passt sandbox in its network namespace instead of passt (proxy mode).
		err := egress.Run(os.Args[2])
		if err != nil {
			slog.Error("egress proxy failed", "err", err)
			os.Exit(1)
		}
		return
	}
	// Hidden commands run over SSH by kastl on another computer (see remote.go).
	if len(os.Args) == 5 && os.Args[1] == sshcfg.ProxyArg {
		os.Exit(exitCode(runProxy(os.Args[2], os.Args[3], os.Args[4], os.Stdin, os.Stdout), os.Stderr))
	}
	if len(os.Args) == 2 && os.Args[1] == authorizeArg {
		os.Exit(exitCode(runAuthorize(os.Stdin, os.Stdout), os.Stderr))
	}

	app := newApp()
	os.Args = defaultArgs(os.Args, stdinIsTerminal() && stdoutIsTerminal(), describeCommands(app))
	// Like grumble.Main, but the error goes through termsafe: errors embed strings from
	// the VM and the untrusted config (branch names, git and ssh output, paths).
	code := exitCode(app.Run(), os.Stderr)
	if code != 0 {
		os.Exit(code)
	}
}

// exitCodeError reports that a command run in the VM ('kastl shell', 'kastl exec') exited
// with a non-zero status. kastl exits with the same status and prints nothing more: the
// command printed its own error, if any.
type exitCodeError struct {
	code int
}

// Error implements error.
func (e exitCodeError) Error() string {
	return fmt.Sprintf("command exited with status %d", e.code)
}

// exitCode prints err (neutralized) to stderr in grumble's format and returns the exit
// code of the process: 0 without error, the status of an exitCodeError (silently),
// otherwise 1.
func exitCode(err error, stderr io.Writer) int {
	if err == nil {
		return 0
	}
	var exitErr exitCodeError
	if errors.As(err, &exitErr) && exitErr.code > 0 && exitErr.code < 256 {
		return exitErr.code
	}
	_, _ = fmt.Fprintf(stderr, "error: %s\n", termsafe.String(err.Error())) // Nothing left to report a failure to.
	return 1
}

// defaultArgs returns the command line to run. commands describes the registered commands
// (see describeCommands).
//
// The global --vm/-v flag may be given after the command ('kastl status --vm x' as well as
// 'kastl --vm x status'); grumble only parses app flags in front of the command, so it is moved
// there. Like grumble, it only counts as a flag before the first positional argument of the
// command: in 'kastl exec grep -v foo' the -v belongs to grep. Arguments after "--" are never
// touched.
//
// Without a command, 'kastl' opens the overview UI in a terminal and prints the help otherwise
// (instead of grumble's interactive shell, which would wait for input in scripts and pipes).
func defaultArgs(args []string, terminal bool, commands cliCommand) []string {
	if len(args) == 0 {
		return args
	}

	var vm, rest []string
	current := commands
	for i := 1; i < len(args); i++ {
		arg := args[i]
		takesValue, isCommandFlag := current.flags[flagName(arg)]
		switch {
		case arg == "--":
			rest = append(rest, args[i:]...)
			i = len(args)
		case isCommandFlag:
			// A flag of the command itself (it may shadow -v), with its value if it takes one.
			rest = append(rest, arg)
			if takesValue && !strings.Contains(arg, "=") && i+1 < len(args) {
				rest = append(rest, args[i+1])
				i++
			}
		case (arg == "--"+flagVM || arg == "-"+flagVMShort) && i+1 < len(args):
			vm = append(vm, arg, args[i+1])
			i++
		case strings.HasPrefix(arg, "--"+flagVM+"=") || strings.HasPrefix(arg, "-"+flagVMShort+"="):
			vm = append(vm, arg)
		case strings.HasPrefix(arg, "-"):
			rest = append(rest, arg) // Unknown flag: grumble reports it.
		default:
			sub, ok := current.subcommands[arg]
			if !ok {
				// The first positional argument: everything from here on belongs to the
				// command, e.g. the command line of 'kastl exec'.
				rest = append(rest, args[i:]...)
				i = len(args)
				break
			}
			rest = append(rest, arg)
			current = sub
		}
	}

	out := append(append([]string{args[0]}, vm...), rest...)
	if len(rest) > 0 {
		return out
	}
	if terminal {
		return append(out, "ui")
	}
	return append(out, "help")
}

// stdoutIsTerminal reports whether stdout is a terminal.
func stdoutIsTerminal() bool {
	return isTerminal(os.Stdout)
}

// Help groups of the commands. grumble sorts them alphabetically by headline.
const (
	groupAccess     = "Access:"
	groupLifecycle  = "Lifecycle:"
	groupOverview   = "Overview:"
	groupRepository = "Repository:"
	groupSetup      = "Setup:"
)

// newApp creates the CLI application with all commands registered.
func newApp() *grumble.App {
	app := grumble.New(&grumble.Config{
		Name:        "kastl",
		Description: "per-project development VMs (cloud-hypervisor)",
		Flags: func(f *grumble.Flags) {
			f.String(flagVMShort, flagVM, "",
				"work on the VM with this ID (see 'kastl list') instead of the project in the current directory")
		},
	})

	// Lifecycle
	registerStart(app)
	registerStop(app)
	registerBuild(app)
	registerStatus(app)
	registerDestroy(app)
	registerPrune(app)
	// Access
	registerShell(app)
	registerExec(app)
	registerCopy(app)
	registerMount(app)
	registerZed(app)
	registerSSHConfig(app)
	// Repository
	registerSync(app)
	registerReview(app)
	registerBackups(app)
	// Overview
	registerUI(app)
	registerList(app)
	// Setup
	registerSetup(app)
	registerConfig(app)
	registerGPU(app)
	registerRemote(app)
	registerVersion(app)
	return app
}

// runDaemon loads the daemon spec and runs the VM supervisor. It returns the exit code;
// errors go to the daemon log.
func runDaemon(specPath string) int {
	spec, err := readDaemonSpec(specPath)
	if err != nil {
		slog.Error("daemon failed", "err", err) // Before the capture: straight to the log file.
		return 1
	}

	if spec.Log != "" {
		stop, err := daemon.CaptureOutput(spec.Log)
		if err != nil {
			slog.Error("daemon failed", "err", err)
			return 1
		}
		// After the last log line: stop waits until it is written.
		defer stop()
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil)).With("vm", spec.Name)
	err = daemon.Run(spec, logger)
	if err != nil {
		logger.Error("daemon failed", "err", err)
		return 1
	}
	return 0
}

// readDaemonSpec reads the daemon spec written by kastl start.
func readDaemonSpec(specPath string) (daemon.Spec, error) {
	data, err := os.ReadFile(specPath)
	if err != nil {
		return daemon.Spec{}, fmt.Errorf("read daemon spec: %w", err)
	}
	var spec daemon.Spec
	err = json.Unmarshal(data, &spec)
	if err != nil {
		return daemon.Spec{}, fmt.Errorf("decode daemon spec: %w", err)
	}
	return spec, nil
}
