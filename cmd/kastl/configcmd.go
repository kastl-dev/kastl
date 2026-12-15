package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	"github.com/desertbit/grumble"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/termsafe"
)

// registerConfig adds the config command with its subcommands for the local override.
func registerConfig(app *grumble.App) {
	cmd := &grumble.Command{
		Name:      "config",
		Help:      "show the effective config or edit the local override of the VM",
		HelpGroup: groupSetup,
	}
	cmd.AddCommand(&grumble.Command{
		Name: "show",
		Help: "show the effective VM settings and the local override",
		Run: func(c *grumble.Context) error {
			ws, err := loadWorkspace(vmFlag(c))
			if err != nil {
				return err
			}
			ws.printEffectiveConfig()
			return nil
		},
	})
	cmd.AddCommand(&grumble.Command{
		Name: "edit",
		Help: "edit the local override of the VM in $VISUAL or $EDITOR (never part of the repository)",
		Run: func(c *grumble.Context) error {
			ws, err := loadWorkspace(vmFlag(c))
			if err != nil {
				return err
			}
			return ws.editOverride()
		},
	})
	app.AddCommand(cmd)
}

// printEffectiveConfig prints the settings that can be overridden locally, as they apply.
func (w *workspace) printEffectiveConfig() {
	fmt.Printf("VM:        %s\n", w.ID)
	fmt.Printf("Project:   %s\n", filepath.Join(w.Dir, config.File))
	switch {
	case w.OverrideErr != nil:
		fmt.Printf("Override:  INVALID, using the project config: %v\n", w.OverrideErr)
	case w.Override != nil:
		fmt.Printf("Override:  %s\n", w.OverridePath)
	default:
		fmt.Printf("Override:  none (create with 'kastl config edit': %s)\n", w.OverridePath)
	}

	fmt.Println()
	fmt.Printf("CPUs:      %d\n", w.Cfg.VM.CPUs)
	fmt.Printf("Memory:    %s\n", w.Cfg.VM.Memory)
	fmt.Printf("Root disk: %s\n", w.Cfg.VM.RootDisk)
	fmt.Printf("Data disk: %s\n", w.Cfg.VM.DataDisk)
	gpuInfo := gpuSummary(w.Cfg.VM)
	if gpuInfo != "" {
		fmt.Printf("GPU:       %s\n", gpuInfo)
	}
	if w.Cfg.VM.Nested {
		fmt.Println("Nested:    on (VMs inside the VM)")
	}
	sshPort := "allocated automatically"
	if w.Cfg.SSH.Port != 0 {
		sshPort = fmt.Sprint(w.Cfg.SSH.Port)
	}
	fmt.Printf("SSH port:  %s\n", sshPort)
	fmt.Printf("Internet:  %s\n", internetSummary(w.Cfg.Network))
	for _, line := range egressStatusLines(configCredentials(w.Cfg), w.Cfg.Network.HostPorts, nil, time.Now()) {
		fmt.Println(line)
	}
	if len(w.Cfg.Network.ForwardPorts) > 0 {
		fmt.Printf("Forward:   %s\n", config.FormatPorts(w.Cfg.Network.ForwardPorts))
	}
	for _, m := range mountInfos(w.Cfg.Mounts, w.Dir) {
		mode := "rw"
		if m.ReadOnly {
			mode = "ro"
		}
		// Mount paths of the repository config are untrusted.
		fmt.Printf("Mount:     %s -> %s (%s)\n", termsafe.Line(m.Source), termsafe.Line(m.Target), mode)
	}
	for _, key := range slices.Sorted(maps.Keys(w.Cfg.Env)) {
		fmt.Printf("Env:       %s\n", key) // Values may be secrets; only the names are shown.
	}
	if w.Override != nil {
		fmt.Printf("\nOverridden: %s\n", w.overrideSummary())
	}
}

// editOverride opens the local override in the user's editor, creating it from a
// template first, and validates the result. It claims the VM ID for the workspace like
// build and start do, so 'kastl prune' does not treat an override created before the first
// start as orphaned.
func (w *workspace) editOverride() error {
	err := w.claim()
	if err != nil {
		return err
	}
	err = createOverride(w.OverridePath)
	if err != nil {
		return err
	}
	// Editing it makes the override this project's, also one left over from a destroyed
	// VM of another project (see config.LoadBoundOverride).
	err = config.BindOverride(w.ID, w.Dir)
	if err != nil {
		return err
	}

	editor := os.Getenv("VISUAL")
	if editor == "" {
		editor = os.Getenv("EDITOR")
	}
	if editor == "" {
		fmt.Printf("No $VISUAL or $EDITOR set. Edit the file manually:\n  %s\n", w.OverridePath)
		return nil
	}

	// The editor setting may contain arguments (e.g. "code -w"), so let the shell split it.
	// It comes from the host user's environment, not from the repository.
	cmd := exec.Command("sh", "-c", editor+` "$1"`, "sh", w.OverridePath)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err = cmd.Run()
	if err != nil {
		return fmt.Errorf("run editor %q: %w", editor, err)
	}

	w.applyOverride()
	err = w.requireValidOverride()
	if err != nil {
		return err
	}
	if w.Override == nil {
		fmt.Println("Local override saved; it sets nothing yet.")
		return nil
	}
	fmt.Printf("Local override saved: %s\n", w.overrideSummary())
	fmt.Println("Changes apply on the next 'kastl start' or 'kastl restart'.")
	return nil
}

// createOverride writes the override template to path unless the file exists.
func createOverride(path string) error {
	_, err := os.Stat(path)
	if err == nil {
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("check %s: %w", path, err)
	}

	err = os.MkdirAll(filepath.Dir(path), 0o700)
	if err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	err = os.WriteFile(path, []byte(config.OverrideTemplate), 0o600)
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}
