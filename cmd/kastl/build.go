package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/desertbit/grumble"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/embedded"
	"github.com/kastl-dev/kastl/internal/image"
	"github.com/kastl-dev/kastl/internal/termsafe"
)

const (
	flagNoCache = "no-cache"
	flagPull    = "pull"
	flagRebuild = "rebuild"
)

// registerBuild adds the build command.
func registerBuild(app *grumble.App) {
	app.AddCommand(&grumble.Command{
		Name:      "build",
		Help:      "build the VM root disk from the Containerfile",
		HelpGroup: groupLifecycle,
		Flags: func(f *grumble.Flags) {
			f.Bool("", flagNoCache, false, "build without using cache")
			f.Bool("", flagPull, false, "pull the base image before building")
		},
		Run: func(c *grumble.Context) error {
			ws, err := loadWorkspace(vmFlag(c))
			if err != nil {
				return err
			}

			ctx, cancel := signalContext()
			defer cancel()
			return ws.build(ctx, c.Flags.Bool(flagNoCache), c.Flags.Bool(flagPull))
		},
	})
}

// build claims the VM for the workspace, takes the VM lock and builds the root disk.
func (w *workspace) build(ctx context.Context, noCache, pull bool) (err error) {
	err = w.requireValidOverride()
	if err != nil {
		return err
	}
	err = w.claim()
	if err != nil {
		return err
	}
	lock, err := w.Paths.LockVM()
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, lock.Release())
	}()
	err = w.requireClaimed() // See start.
	if err != nil {
		return err
	}
	return w.buildLocked(ctx, noCache, pull)
}

// buildLocked builds the root disk. The caller holds the VM lock. The VM must not be
// running, because the disk is replaced.
func (w *workspace) buildLocked(ctx context.Context, noCache, pull bool) error {
	pid, err := w.runningPID()
	if err != nil {
		return err
	}
	if pid != 0 {
		return fmt.Errorf("kastl VM is running, run 'kastl stop' before rebuilding")
	}
	err = w.requireNoStrayVMM()
	if err != nil {
		return err
	}

	return w.buildImage(ctx, noCache, pull)
}

// buildImage builds the image and replaces the root disk atomically: a running VM keeps
// using the old one until it stops (restart --rebuild builds before stopping the VM).
func (w *workspace) buildImage(ctx context.Context, noCache, pull bool) error {
	err := checkRequirements(buildRequirements())
	if err != nil {
		return err
	}

	containerfile, err := w.Cfg.ContainerfilePath(w.Dir)
	if err != nil {
		return fmt.Errorf("build.containerfile: %w", err)
	}
	buildContext, err := w.Cfg.ContextPath(w.Dir)
	if err != nil {
		return fmt.Errorf("build.context: %w", err)
	}

	rootBytes, err := config.ParseSize(w.Cfg.VM.RootDisk)
	if err != nil {
		return fmt.Errorf("vm.rootDisk: %w", err)
	}

	agent, err := guestBinary(agentEnv, embedded.Agent, "./cmd/agent")
	if err != nil {
		return err
	}
	lfsTransfer, err := guestBinary(lfsTransferEnv, embedded.LFSTransfer, "./cmd/lfs-transfer")
	if err != nil {
		return err
	}
	e2fsck, err := guestBinary(e2fsckEnv, embedded.E2fsck, "e2fsck (task third-party:build:e2fsprogs)")
	if err != nil {
		return err
	}

	fmt.Println("Building VM image...")
	// The Containerfile is untrusted: its RUN steps print whatever they like.
	output := termsafe.NewWriter(os.Stderr)
	err = image.Build(ctx, w.Paths, image.BuildOptions{
		Name:              w.ID,
		Workspace:         w.Dir,
		Containerfile:     containerfile,
		Context:           buildContext,
		NoCache:           noCache,
		Pull:              pull,
		RootDiskBytes:     rootBytes,
		AgentBinary:       agent,
		LFSTransferBinary: lfsTransfer,
		E2fsckBinary:      e2fsck,
		Output:            output,
	})
	err = errors.Join(err, output.Close())
	if err != nil {
		return err
	}

	fmt.Printf("Root disk ready: %s\n", w.Paths.RootDisk())
	return nil
}

// Overrides for guest binaries, e.g. when kastl is built without embedded assets.
const (
	agentEnv       = "KASTL_AGENT"
	lfsTransferEnv = "KASTL_LFS_TRANSFER"
	e2fsckEnv      = "KASTL_E2FSCK"
)

// guestBinary returns a binary installed into the VM image: $env if set, otherwise
// the binary embedded into kastl.
func guestBinary(env, asset, pkg string) (string, error) {
	override := os.Getenv(env)
	if override != "" {
		_, err := os.Stat(override)
		if err != nil {
			return "", fmt.Errorf("%s: %w", env, err)
		}
		return override, nil
	}

	path, err := embedded.Path(asset)
	if errors.Is(err, embedded.ErrNotEmbedded) {
		return "", fmt.Errorf("%w; or set %s to a statically built %s", err, env, pkg)
	}
	return path, err
}
