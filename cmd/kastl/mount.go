package main

import (
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/desertbit/grumble"

	"github.com/kastl-dev/kastl/internal/daemon"
	"github.com/kastl-dev/kastl/internal/seed"
	"github.com/kastl-dev/kastl/internal/termsafe"
)

const (
	flagMountName = "name"
	// mountFeature names runtime mounts in the message of requireAgentLevel.
	mountFeature = "kastl mount"
)

// registerMount adds the mount and unmount commands.
func registerMount(app *grumble.App) {
	app.AddCommand(&grumble.Command{
		Name: "mount",
		Help: "mount a host directory read-only into the running VM until it stops",
		LongHelp: "Mounts a host directory read-only at " + seed.RuntimeMountDir + "/<name> in the running VM, e.g.\n" +
			"references for an agent. Nothing is stored: the mount is gone when the VM stops or\n" +
			"restarts. The name defaults to the directory's name. Without a path it lists these mounts.\n" +
			"At most " + fmt.Sprint(seed.MaxRuntimeMounts) + " at a time. The same rules as for mounts of the local override apply:\n" +
			"never the project folder, its .git or .kastl, kastl's own directories or a writable\n" +
			"mount of the VM. Persistent mounts belong in the config or the local override.",
		HelpGroup: groupAccess,
		Flags: func(f *grumble.Flags) {
			f.String("n", flagMountName, "", "name of the mount in "+seed.RuntimeMountDir+" (default: the directory's name)")
		},
		Args: func(a *grumble.Args) {
			a.String("path", "host directory", grumble.Default(""))
		},
		Run: func(c *grumble.Context) error {
			source := c.Args.String("path")
			if source == "" {
				return listRuntimeMounts(vmFlag(c))
			}
			return runMount(vmFlag(c), source, c.Flags.String(flagMountName))
		},
	})
	app.AddCommand(&grumble.Command{
		Name: "unmount",
		Help: "remove a mount of 'kastl mount' from the running VM",
		LongHelp: "Unmounts a mount of 'kastl mount' (its name or " + seed.RuntimeMountDir + "/<name>) and removes it from the VM.\n" +
			"A mount the VM reports in use is kept unless --force is given, which detaches it\n" +
			"(programs using it get errors). The in-use check runs in the VM and is advisory.",
		HelpGroup: groupAccess,
		Flags: func(f *grumble.Flags) {
			f.Bool("f", flagForce, false, "detach the mount even if the VM reports it in use")
		},
		Args: func(a *grumble.Args) {
			a.String("name", "name of the mount (see 'kastl mount')")
		},
		Run: func(c *grumble.Context) error {
			return runUnmount(vmFlag(c), c.Args.String("name"), c.Flags.Bool(flagForce))
		},
	})
}

// runtimeMountClient returns the control client of the running VM after checking that its
// image supports runtime mounts.
func runtimeMountClient(vmID string) (*daemon.ControlClient, error) {
	ws, err := loadWorkspace(vmID)
	if err != nil {
		return nil, err
	}
	err = ws.requireRunning()
	if err != nil {
		return nil, err
	}
	info, err := ws.imageInfo()
	if err != nil {
		return nil, err
	}
	err = requireAgentLevel(info, seed.MountAgentLevel, mountFeature)
	if err != nil {
		return nil, err
	}
	return daemon.NewControlClient(ws.Paths.DaemonControlSocket()), nil
}

// runMount mounts the host directory source into the running VM.
func runMount(vmID, source, name string) error {
	client, err := runtimeMountClient(vmID)
	if err != nil {
		return err
	}
	abs, err := filepath.Abs(source)
	if err != nil {
		return fmt.Errorf("resolve %q: %w", source, err)
	}
	if name == "" {
		name = defaultMountName(abs)
	}
	err = seed.ValidateRuntimeMountName(name)
	if err != nil {
		return fmt.Errorf("%w (choose one with --%s)", err, flagMountName)
	}

	ctx, cancel := signalContext()
	defer cancel()
	m, err := client.Mount(ctx, abs, name)
	if err != nil {
		return fmt.Errorf("mount %s: %s", abs, termsafe.Line(err.Error()))
	}
	fmt.Printf("Mounted %s read-only at %s in the VM (until it stops).\n", termsafe.Line(m.Source), m.Target)
	return nil
}

// runUnmount removes the runtime mount name (or its mount point) from the running VM.
func runUnmount(vmID, name string, force bool) error {
	client, err := runtimeMountClient(vmID)
	if err != nil {
		return err
	}
	name = strings.TrimPrefix(path.Clean(name), seed.RuntimeMountDir+"/")
	err = seed.ValidateRuntimeMountName(name)
	if err != nil {
		return err
	}

	ctx, cancel := signalContext()
	defer cancel()
	err = client.Unmount(ctx, name, force)
	if errors.Is(err, daemon.ErrRuntimeMountBusy) {
		return fmt.Errorf("%s is in use in the VM: %w", name, err)
	}
	if err != nil {
		return fmt.Errorf("unmount %s: %s", name, termsafe.Line(err.Error()))
	}
	fmt.Printf("Unmounted %s.\n", path.Join(seed.RuntimeMountDir, name))
	return nil
}

// listRuntimeMounts prints the mounts of 'kastl mount' of the running VM.
func listRuntimeMounts(vmID string) error {
	client, err := runtimeMountClient(vmID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	mounts, err := client.List(ctx)
	if err != nil {
		return err
	}
	if len(mounts) == 0 {
		fmt.Println("No mounts of 'kastl mount'.")
		return nil
	}
	for _, m := range mounts {
		fmt.Printf("%s -> %s (ro)\n", termsafe.Line(m.Source), m.Target)
	}
	return nil
}

// defaultMountName derives a mount name from the directory's name: lowercase, other
// characters than letters, digits and '-' replaced by '-', at most 32 bytes.
func defaultMountName(dir string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(filepath.Base(dir)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	name := strings.Trim(b.String(), "-")
	if len(name) > 32 {
		name = strings.TrimRight(name[:32], "-")
	}
	if name == "" {
		return "mount"
	}
	return name
}
