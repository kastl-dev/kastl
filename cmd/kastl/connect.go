package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/desertbit/grumble"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/daemon"
	"github.com/kastl-dev/kastl/internal/sshcfg"
	"github.com/kastl-dev/kastl/internal/state"
	"github.com/kastl-dev/kastl/internal/termsafe"
)

const zedFlatpak = "dev.zed.Zed"

// registerShell adds the shell command.
func registerShell(app *grumble.App) {
	app.AddCommand(&grumble.Command{
		Name:      "shell",
		Help:      "open a login shell in the VM repository (default: the VM of the current project)",
		HelpGroup: groupAccess,
		Args: func(a *grumble.Args) {
			a.String("name", "VM name (see 'kastl list')", grumble.Default(""))
		},
		Run: func(c *grumble.Context) error {
			host, repoPath, err := shellTarget(c.Args.String("name"), vmFlag(c))
			if err != nil {
				return err
			}

			ctx, cancel := signalContext()
			defer cancel()

			script := `exec "$SHELL" -l`
			if repoPath != "" {
				script = "cd " + config.ShellQuote(repoPath) + " 2>/dev/null; " + script
			}
			return runInteractive(host.Command(ctx, true, script))
		},
	})
}

// shellTarget resolves the SSH host and the guest repository path of the named VM, or of
// the current project if name is empty. It relies only on the files in the VM's data
// directory, so it also works outside the project folder. The repository path is empty
// if the guest info is missing.
func shellTarget(name, vmID string) (sshcfg.Host, string, error) {
	if name != "" && vmID != "" && name != vmID {
		return sshcfg.Host{}, "", fmt.Errorf("VM name %q and --%s %q differ; give only one of them", name, flagVM, vmID)
	}
	if name == "" {
		ws, err := loadWorkspace(vmID)
		if err != nil {
			return sshcfg.Host{}, "", fmt.Errorf("%w (or pass a VM name, see 'kastl list')", err)
		}
		name = ws.ID
	}

	err := config.ValidateName(name)
	if err != nil {
		return sshcfg.Host{}, "", err
	}

	paths, err := state.NewPaths(name)
	if err != nil {
		return sshcfg.Host{}, "", err
	}

	pid, err := daemon.RunningPID(paths.PIDFile())
	if err != nil {
		return sshcfg.Host{}, "", err
	}
	if pid == 0 {
		return sshcfg.Host{}, "", fmt.Errorf("VM %q is not running, run 'kastl start' in its project", name)
	}

	_, err = os.Stat(paths.SSHConfig())
	if err != nil {
		return sshcfg.Host{}, "", fmt.Errorf("SSH config of VM %q missing: %w", name, err)
	}
	host := sshcfg.Host{Alias: sshcfg.Alias(name), ConfigPath: paths.SSHConfig()}

	var info state.GuestInfo
	err = state.ReadJSON(paths.GuestInfo(), &info)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return sshcfg.Host{}, "", fmt.Errorf("read guest info of VM %q: %w", name, err)
	}
	return host, info.RepoPath, nil
}

// registerExec adds the exec command.
func registerExec(app *grumble.App) {
	app.AddCommand(&grumble.Command{
		Name:      "exec",
		Help:      "run a command in the VM repository",
		HelpGroup: groupAccess,
		Args: func(a *grumble.Args) {
			a.StringList("cmd", "command and arguments to run", grumble.Min(1))
		},
		Run: func(c *grumble.Context) error {
			_, host, repoPath, err := loadRunning(vmFlag(c))
			if err != nil {
				return err
			}

			ctx, cancel := signalContext()
			defer cancel()

			quoted := make([]string, 0, len(c.Args.StringList("cmd")))
			for _, arg := range c.Args.StringList("cmd") {
				quoted = append(quoted, config.ShellQuote(arg))
			}
			script := "cd " + config.ShellQuote(repoPath) + " && exec " + strings.Join(quoted, " ")
			return runInteractive(host.Command(ctx, stdinIsTerminal(), "sh -c "+config.ShellQuote(script)))
		},
	})
}

// registerZed adds the zed command.
func registerZed(app *grumble.App) {
	app.AddCommand(&grumble.Command{
		Name:      "zed",
		Help:      "open the VM repository in Zed over SSH",
		HelpGroup: groupAccess,
		Run: func(c *grumble.Context) error {
			ws, host, repoPath, err := loadRunning(vmFlag(c))
			if err != nil {
				return err
			}
			if sshSessionWithoutDisplay(os.Getenv) {
				// Path reported by the guest.
				return fmt.Errorf("zed would open on this host, not on your computer (SSH session without a display); "+
					"on your computer, after 'kastl remote add <this host>': zed ssh://%s.<this host>%s", ws.ID, termsafe.Line(repoPath))
			}

			installed, err := sshcfg.IncludeInstalled()
			if err != nil {
				return err
			}
			if !installed {
				return fmt.Errorf("zed resolves %q via ~/.ssh/config; run 'kastl setup' first", host.Alias)
			}

			url := "ssh://" + host.Alias + repoPath
			fmt.Printf("Opening %s in Zed...\n", termsafe.Line(url)) // Path reported by the guest.

			cmd := exec.Command("flatpak", "run", zedFlatpak, url)
			err = cmd.Start()
			if err != nil {
				return fmt.Errorf("start zed: %w", err)
			}
			err = cmd.Process.Release()
			if err != nil {
				return fmt.Errorf("release zed process: %w", err)
			}
			return nil
		},
	})
}

// loadRunning loads the workspace and ensures the VM is running.
// It returns the SSH host and the guest repository path.
func loadRunning(vmID string) (*workspace, sshcfg.Host, string, error) {
	ws, err := loadWorkspace(vmID)
	if err != nil {
		return nil, sshcfg.Host{}, "", err
	}

	err = ws.requireRunning()
	if err != nil {
		return nil, sshcfg.Host{}, "", err
	}

	host, err := ws.sshHost()
	if err != nil {
		return nil, sshcfg.Host{}, "", err
	}

	info, err := ws.guestInfo()
	if err != nil {
		return nil, sshcfg.Host{}, "", err
	}
	return ws, host, info.RepoPath, nil
}

// registerSSHConfig adds the ssh-config command.
func registerSSHConfig(app *grumble.App) {
	app.AddCommand(&grumble.Command{
		Name:      "ssh-config",
		Help:      "print the SSH config of the VM",
		HelpGroup: groupAccess,
		Run: func(c *grumble.Context) error {
			ws, err := loadWorkspace(vmFlag(c))
			if err != nil {
				return err
			}
			host, err := ws.sshHost()
			if err != nil {
				return err
			}
			cfg, err := host.Config()
			if err != nil {
				return err
			}
			fmt.Print(cfg)
			return nil
		},
	})
}
