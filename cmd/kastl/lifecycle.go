package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/desertbit/grumble"

	"github.com/kastl-dev/kastl/internal/agentclient"
	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/daemon"
	"github.com/kastl-dev/kastl/internal/gitsync"
	"github.com/kastl-dev/kastl/internal/inventory"
	"github.com/kastl-dev/kastl/internal/sshcfg"
	"github.com/kastl-dev/kastl/internal/state"
	"github.com/kastl-dev/kastl/internal/termsafe"
)

const (
	flagForce    = "force"
	flagRecreate = "recreate"
	// destroyGitTimeout bounds each git phase of a destroy: fetching and inspecting the VM
	// commits before the confirmation, and backing them up after the VM was stopped.
	destroyGitTimeout = 2 * time.Minute
	// stopTimeout bounds a graceful VM shutdown.
	stopTimeout = 90 * time.Second
)

// registerStop adds the stop command.
func registerStop(app *grumble.App) {
	app.AddCommand(&grumble.Command{
		Name:      "stop",
		Help:      "shut down the kastl VM",
		HelpGroup: groupLifecycle,
		Run: func(c *grumble.Context) error {
			ws, err := loadWorkspace(vmFlag(c))
			if err != nil {
				return err
			}
			return ws.stop()
		},
	})
}

// stop stops the daemon and thereby the VM.
func (w *workspace) stop() error {
	fmt.Println("Shutting down kastl VM...")
	stopped, err := daemon.Stop(w.Paths.PIDFile(), stopTimeout)
	if err != nil {
		return err
	}
	if !stopped {
		fmt.Println("VM is not running.")
		return nil
	}
	fmt.Println("VM stopped.")
	return nil
}

// registerDestroy adds the destroy command.
func registerDestroy(app *grumble.App) {
	app.AddCommand(&grumble.Command{
		Name:      "destroy",
		Aliases:   []string{"rm"},
		Help:      "delete the kastl VM including its data disk and images (VM commits are backed up)",
		HelpGroup: groupLifecycle,
		Flags: func(f *grumble.Flags) {
			f.Bool("f", flagForce, false, "do not ask for confirmation")
			f.Bool("r", flagRecreate, false, "start a fresh VM afterwards (start from scratch)")
		},
		Run: func(c *grumble.Context) error {
			recreate := c.Flags.Bool(flagRecreate)
			ws, err := loadWorkspace(vmFlag(c))
			if err != nil && vmFlag(c) != "" {
				// The project of the VM may be gone or unreachable: destroy the VM by its ID.
				return destroyWithoutProject(vmFlag(c), c.Flags.Bool(flagForce), recreate, err)
			}
			if err != nil {
				return err
			}
			err = ws.destroy(c.Flags.Bool(flagForce), recreate)
			if err != nil || !recreate {
				return err
			}

			// The VM state is gone: load the workspace again, like a new 'kastl start'. The
			// workspace binding was deleted with it, so --vm cannot be resolved anymore:
			// load from the project folder instead.
			fresh, err := loadWorkspaceDir(ws.Roots, ws.Dir, "")
			if err != nil {
				return err
			}
			// Another VM still bound to the project (see state.ErrSeveralVMs) would be
			// started instead of a fresh one.
			bound, err := fresh.Paths.Workspace()
			if err != nil {
				return err
			}
			if bound != "" {
				return fmt.Errorf("the project still uses VM %q: nothing recreated (start it with 'kastl start --vm %s', or destroy it as well)",
					fresh.ID, fresh.ID)
			}
			ctx, cancel := signalContext()
			defer cancel()
			fmt.Println()
			return fresh.start(ctx, startOptions{})
		},
	})
}

// destroy stops the VM and deletes all of its host state. VM commits missing on the host
// are saved under refs/kastl-backup/ first: removing the vm remote also deletes the vm/*
// refs, so fetched but unmerged commits would otherwise become unreachable.
//
// The VM may commit while the confirmation prompt is open. With the VM lock held, destroy
// therefore fetches again right before the stop (a failure aborts if the VM was reachable
// before), stops the VM and then compares the branch heads the daemon saved at the stop
// with the fetched ones: a commit made between the fetch and the stop aborts the destroy
// with the VM stopped and nothing deleted. The branches to back up are determined after
// the stop.
func (w *workspace) destroy(force, recreate bool) (err error) {
	// What the prompt shows. Each git phase gets its own timeout: the confirmation prompt
	// and the shutdown in between may take arbitrarily long and must not eat into the time
	// of the backup.
	var fetched bool
	var fetchErr error
	if !force {
		inspectCtx, cancelInspect := context.WithTimeout(context.Background(), destroyGitTimeout)
		var repo gitsync.Repo
		repo, fetched, fetchErr = w.fetchFromVM(inspectCtx)
		if fetchErr != nil {
			fmt.Fprintf(os.Stderr, "warning: could not fetch from the VM, commits not fetched before are lost: %s\n", termsafe.String(fetchErr.Error()))
		}
		_, commits, err := vmOnlyBranches(inspectCtx, repo)
		if err != nil {
			// Only what the prompt shows: the branches to save are determined again, strictly,
			// after the stop.
			fmt.Fprintf(os.Stderr, "warning: could not check for VM commits: %s\n", termsafe.String(err.Error()))
		}
		dirty := w.uncommittedInVM(inspectCtx)
		var unfetched []string
		if !fetched && fetchErr == nil {
			// Stopped: what the daemon saved at the stop tells about commits never fetched.
			unfetched, _ = w.savedUnfetchedBranches(inspectCtx, repo, false)
		}
		cancelInspect()

		fmt.Printf("This deletes the VM %q including its data disk (%s).\n", w.ID, w.Paths.Data)
		fmt.Println("Uncommitted changes and files outside the repository in the VM are lost.")
		if dirty > 0 {
			fmt.Printf("WARNING: the VM repository has %d uncommitted file(s); commit them in the VM and run 'kastl fetch' to keep them.\n", dirty)
		}
		if len(unfetched) > 0 {
			fmt.Printf("WARNING: VM commits on %s were never fetched and are lost; start the VM and run 'kastl fetch' to keep them.\n",
				displayRefs(unfetched))
		}
		if commits > 0 {
			fmt.Printf("%d VM commit(s) missing on the host are saved under %s<time>/<branch>.\n", commits, gitsync.BackupPrefix)
		}
		if recreate {
			fmt.Println("Afterwards a fresh VM is started.")
		}
		err = confirmTyped("Type the VM name to confirm:", w.ID)
		if err != nil {
			return err
		}
	}

	lock, err := w.Paths.LockVM()
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, lock.Release())
	}()
	// A destroy and a start of another project that held the lock before may have rebound
	// the ID. An unbound ID (destroyed meanwhile, or never bound) holds nothing of another
	// project: destroying it again only removes leftovers.
	bound, err := w.Paths.Workspace()
	if err != nil {
		return err
	}
	if bound != "" && state.CanonicalWorkspace(bound) != w.Dir {
		return fmt.Errorf("VM %q was claimed by another project meanwhile; nothing deleted", w.ID)
	}

	// Fetch (again) with the lock held: the VM may have committed, or been started, while
	// the prompt was open. If it was reachable before, a failure now must not lose its
	// commits; a VM that could not be fetched before (broken) is destroyed anyway.
	fetchCtx, cancelFetch := context.WithTimeout(context.Background(), destroyGitTimeout)
	repo, verify, err := w.fetchFromVM(fetchCtx)
	cancelFetch()
	switch {
	case err != nil && fetched:
		return fmt.Errorf("fetch from the VM again: %w (nothing deleted; run 'kastl destroy' again)", err)
	case err != nil && fetchErr == nil:
		fmt.Fprintf(os.Stderr, "warning: could not fetch from the VM, commits not fetched before are lost: %s\n", termsafe.String(err.Error()))
	}
	if verify {
		// The status of an earlier stop must not count for this one. The daemon saves one
		// marked AtStop at the stop, read by the agent after the request (not from its
		// cache), so it is newer than this fetch.
		err = os.Remove(w.Paths.RepoStatusFile())
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove the saved repository status: %w (nothing deleted)", err)
		}
	}

	err = w.stop()
	if err != nil {
		return fmt.Errorf("%w (nothing deleted)", err)
	}
	err = w.requireNoStrayVMM()
	if err != nil {
		return fmt.Errorf("%w (nothing deleted)", err)
	}

	backupCtx, cancelBackup := context.WithTimeout(context.Background(), destroyGitTimeout)
	defer cancelBackup()
	if verify {
		// The daemon saved the guest branch heads right before the guest shut down.
		late, saved := w.savedUnfetchedBranches(backupCtx, repo, true)
		switch {
		case !saved:
			fmt.Fprintln(os.Stderr, "warning: no usable fresh repository status was saved at the stop (e.g. the agent did not answer "+
				"or git took over 5 s), so commits made after the last fetch cannot be ruled out")
		case len(late) > 0:
			return fmt.Errorf("VM commits on %s were made after the last fetch (the VM is stopped, nothing was deleted): "+
				"run 'kastl start', then 'kastl destroy' again", displayRefs(late))
		}
	}

	branches, _, err := vmOnlyBranches(backupCtx, repo)
	switch {
	case err == nil:
	case backupCtx.Err() == nil && !repo.InWorkTree(backupCtx):
		// No repository any more (deleted since the start): no vm/* refs to save either.
		fmt.Fprintf(os.Stderr, "warning: %s is not in a git repository any more, no VM commits to save\n", w.Dir)
	default:
		// Not knowing which branches hold VM commits must not count as "none".
		return fmt.Errorf("find the VM commits to save: %w (the VM is stopped, but nothing was deleted; "+
			"run 'kastl destroy' again)", err)
	}
	stamp := time.Now().Format("20060102-150405")
	for _, branch := range branches {
		ref, err := repo.Backup(backupCtx, branch, stamp)
		if err != nil {
			return fmt.Errorf("back up %s: %w (the VM is stopped, but nothing was deleted; run 'kastl destroy' again)",
				displayRef(branch), err)
		}
		fmt.Printf("Saved %s as %s (see 'kastl backups')\n", displayRef(branch), termsafe.Line(ref)) // Branch from the VM.
	}

	// Only the alias is needed for cleanup. It must not depend on image.json or the SSH
	// port, which may be missing after a failed build (and would be allocated otherwise).
	host := sshcfg.Host{Alias: sshcfg.Alias(w.ID)}
	err = host.RemoveUserConfig()
	if err != nil {
		return err
	}
	w.removeRemote(host.Alias)

	// Images first and the data directory last: it holds the VM lock file, and a start
	// waiting for the lock must not get a new lock while this destroy still deletes.
	err = removeImages(w.ID)
	if err != nil {
		return err
	}
	for _, dir := range []string{w.Paths.Runtime, w.Paths.Data} {
		err = os.RemoveAll(dir)
		if err != nil {
			return fmt.Errorf("remove %s: %w", dir, err)
		}
	}

	fmt.Println("VM destroyed.")
	return nil
}

// destroyWithoutProject destroys the VM id whose project folder is gone, has no config or
// is unreachable, like 'kastl prune' but for this VM only and also if it runs. loadErr is
// why its workspace could not be loaded; it is returned for VMs of a reachable project.
// Commits of the VM cannot be backed up without the project; the git remote and the vm/*
// refs in the project (if it still exists) are left alone.
func destroyWithoutProject(id string, force, recreate bool, loadErr error) (err error) {
	if config.ValidateName(id) != nil {
		return loadErr // Never becomes a path; loadErr explains it.
	}
	inv, err := scanInventory()
	if err != nil {
		return err
	}
	index := slices.IndexFunc(inv.VMs, func(vm inventory.VM) bool { return vm.Name == id })
	if index < 0 {
		return loadErr
	}
	vm := inv.VMs[index]
	if vm.Err == nil && vm.State == inventory.StateActive {
		return loadErr
	}
	err = inventory.CheckDestroyWithoutProject(vm)
	if err != nil {
		return err
	}
	if recreate {
		return fmt.Errorf("VM %q has no reachable project to start a fresh VM for: destroy it without --%s", id, flagRecreate)
	}

	if !force {
		fmt.Printf("The project of VM %q is not reachable: %s.\n", id, vm.Reason)
		fmt.Printf("This deletes the VM including its data disk (%s, %s), %d image(s) and its local override.\n",
			vm.Paths.Data, humanBytes(vm.DiskBytes), len(vm.Images))
		fmt.Println("Without the project, VM commits cannot be backed up: commits not fetched before are lost.")
		if vm.Running() {
			fmt.Println("The VM is running and is shut down first.")
		}
		err = confirmTyped("Type the VM name to confirm:", id)
		if err != nil {
			return err
		}
	}

	if vm.Running() {
		err = stopLocked(vm.Paths)
		if err != nil {
			return fmt.Errorf("%w (nothing deleted)", err)
		}
	}

	// Plan again: the VM may have been started or stopped meanwhile. Execute checks it
	// once more with the VM lock held.
	inv, err = scanInventory()
	if err != nil {
		return err
	}
	plan, err := inv.PlanDestroy(id)
	if err != nil {
		return fmt.Errorf("%w (nothing deleted)", err)
	}
	sshDir, err := sshConfigDir()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	skipped, err := plan.Execute(ctx, inv.Roots, inventory.PodmanImages{}, sshDir)
	if err != nil {
		return err
	}
	if len(skipped) > 0 {
		return fmt.Errorf("VM %s: %s (nothing deleted)", skipped[0].Name, skipped[0].Reason)
	}
	fmt.Println("VM destroyed.")
	return nil
}

// stopLocked stops the VM daemon with the VM lock held.
func stopLocked(paths state.Paths) (err error) {
	lock, err := paths.LockVM()
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, lock.Release())
	}()
	fmt.Println("Shutting down kastl VM...")
	_, err = daemon.Stop(paths.PIDFile(), stopTimeout)
	return err
}

// fetchFromVM fetches the VM branches into vm/* if the VM runs and returns the repository
// to read them from. fetched reports whether a fetch succeeded; it is false without error
// for a stopped VM, whose vm/* refs are those fetched before. No pruning: vm/* refs of
// branches deleted in the VM must survive until they are backed up.
func (w *workspace) fetchFromVM(ctx context.Context) (repo gitsync.Repo, fetched bool, err error) {
	repo = gitsync.Repo{Dir: w.Dir, Output: os.Stderr}
	if w.requireRunning() != nil {
		return repo, false, nil
	}
	host, err := w.sshHost()
	if err != nil {
		return repo, false, err
	}
	repo = w.hostRepo(host)
	err = repo.EnsureRemote(ctx)
	if err != nil {
		return repo, false, err
	}
	err = repo.FetchKeep(ctx)
	if err != nil {
		return repo, false, err
	}
	return repo, true, nil
}

// vmOnlyBranches returns the fetched VM branches to back up before the vm/* refs go, and
// the number of their commits missing on the host. A branch whose commits cannot be
// compared is among them (warning): saving one ref too many costs nothing, missing one
// loses commits. It fails if the branches cannot be listed: nothing is known then, and
// "no branches" would mean "nothing to save".
func vmOnlyBranches(ctx context.Context, repo gitsync.Repo) ([]string, int, error) {
	names, err := repo.RemoteBranches(ctx)
	if err != nil {
		return nil, 0, err
	}
	var (
		branches []string
		count    int
	)
	for _, branch := range names {
		commits, err := repo.OnlyInVM(ctx, branch)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: could not check %s, it is saved as it is: %s\n",
				displayRef(branch), termsafe.String(err.Error()))
			branches = append(branches, branch)
			continue
		}
		if len(commits) > 0 {
			branches = append(branches, branch)
			count += len(commits)
		}
	}
	return branches, count, nil
}

// savedUnfetchedBranches returns the guest branches whose head in the repository status
// the daemon saved differs from the fetched vm/<branch>. saved is false if there is no
// usable status, or if atStop is set and the status was not read fresh right before the
// guest shut down (agentclient.RepoStatus.AtStop): a periodic or cached one may predate
// the last fetch.
func (w *workspace) savedUnfetchedBranches(ctx context.Context, repo gitsync.Repo, atStop bool) (unfetched []string, saved bool) {
	var status agentclient.RepoStatus
	err := state.ReadJSON(w.Paths.RepoStatusFile(), &status)
	if err != nil || status.Validate() != nil || !status.Available || (atStop && !status.AtStop) {
		return nil, false
	}
	unfetched, err = repo.UnfetchedBranches(ctx, status.Heads)
	if err != nil {
		return nil, false
	}
	return unfetched, true
}

// displayRefs returns the VM branches as a neutralized, comma-separated list of vm/<branch>.
func displayRefs(branches []string) string {
	refs := make([]string, 0, len(branches))
	for _, branch := range branches {
		refs = append(refs, displayRef(branch))
	}
	return strings.Join(refs, ", ")
}

// removeRemote deletes the vm git remote if it points to this VM. Failures are reported only.
func (w *workspace) removeRemote(alias string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	repo := gitsync.Repo{Dir: w.Dir}
	err := repo.RemoveRemote(ctx, alias+":")
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: %s\n", termsafe.String(err.Error()))
	}
}

// removeImages deletes the container images built for the VM, if they exist.
func removeImages(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	store := inventory.PodmanImages{}
	images, err := store.List(ctx)
	if err != nil {
		return err
	}

	return store.Remove(ctx, inventory.ImagesOf(images, name))
}

// uncommittedInVM returns the number of uncommitted files in the VM repository: from the
// agent while the VM runs, otherwise as saved when it stopped. -1 if unknown.
func (w *workspace) uncommittedInVM(ctx context.Context) int {
	var status agentclient.RepoStatus
	if w.requireRunning() == nil {
		var err error
		status, err = agentclient.New(w.Paths.VsockSocket()).RepoStatus(ctx, 0)
		if err != nil {
			return -1
		}
	} else {
		err := state.ReadJSON(w.Paths.RepoStatusFile(), &status)
		if err != nil || status.Validate() != nil {
			return -1
		}
	}
	if !status.Available || (status.DirtyUnknown && status.Dirty == 0) {
		return -1
	}
	return status.Dirty
}
