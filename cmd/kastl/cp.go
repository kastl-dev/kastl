package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/desertbit/grumble"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/filecopy"
	"github.com/kastl-dev/kastl/internal/seed"
	"github.com/kastl-dev/kastl/internal/termsafe"
)

const flagFollowLinks = "follow-links"

// oldAgentMessage is what the agent of an image older than seed.CopyAgentLevel prints when it
// is started as the receiver: it only runs as init.
const oldAgentMessage = "must run as PID 1"

// registerCopy adds the cp command.
func registerCopy(app *grumble.App) {
	app.AddCommand(&grumble.Command{
		Name: "cp",
		Help: "copy host files and directories into the running VM",
		LongHelp: "Copies host files and directories into the VM, like cp -r: into the destination if it is\n" +
			"a directory (or ends with /, then it is created), else a single source becomes the\n" +
			"destination. A relative destination is relative to the VM repository. Existing files\n" +
			"are overwritten. Symlinks are copied as links, also one named as a source (-L copies the\n" +
			"target of such a source and of links whose target lies inside the copied tree),\n" +
			"permissions without setuid/setgid/sticky bits, no owners; other file types are skipped.\n" +
			"Only host to VM: results come back with 'kastl fetch' and the review.\n" +
			"kastl's own directories (keys, overrides, logins) are never copied.",
		HelpGroup: groupAccess,
		Flags: func(f *grumble.Flags) {
			f.Bool("L", flagFollowLinks, false, "copy the target of a source that is a symlink and of links inside the copied tree")
		},
		Args: func(a *grumble.Args) {
			a.StringList("paths", "host files or directories, then the destination in the VM", grumble.Min(2))
		},
		Run: func(c *grumble.Context) error {
			paths := c.Args.StringList("paths")
			return runCopy(vmFlag(c), paths[:len(paths)-1], paths[len(paths)-1], c.Flags.Bool(flagFollowLinks))
		},
	})
}

// runCopy copies the host paths args to dest in the running VM.
func runCopy(vmID string, args []string, dest string, followLinks bool) error {
	ws, host, repoPath, err := loadRunning(vmID)
	if err != nil {
		return err
	}
	info, err := ws.imageInfo()
	if err != nil {
		return err
	}
	err = requireAgentLevel(info, seed.CopyAgentLevel, "kastl cp")
	if err != nil {
		return err
	}
	kastlDirs, err := ws.kastlDirs()
	if err != nil {
		return err
	}

	header, err := copyHeader(dest, repoPath, len(args) > 1)
	if err != nil {
		return err
	}
	sources, err := copySources(args, kastlDirs, followLinks, os.Stderr)
	if err != nil {
		return err
	}
	opts := filecopy.Options{FollowLinks: followLinks, KastlDirs: kastlDirs}
	// Before anything reaches the VM: a kastl directory deep in the tree must not leave a
	// half-done copy behind.
	_, err = filecopy.Scan(sources, opts)
	if err != nil {
		return err
	}
	opts.Notes = os.Stderr

	ctx, cancel := signalContext()
	defer cancel()

	// A fixed command: the destination travels in the header, never through the guest shell.
	cmd := host.Command(ctx, false, seed.AgentPath+" "+seed.ReceiveArg)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("connect to the VM: %w", err)
	}
	// The VM's output is untrusted; it is kept as well to recognize an old agent.
	var captured cappedBuffer
	sanitizedErr := termsafe.NewWriter(os.Stderr)
	cmd.Stderr = io.MultiWriter(sanitizedErr, &captured)
	cmd.Stdout = &captured
	err = cmd.Start()
	if err != nil {
		return fmt.Errorf("start ssh: %w", err)
	}

	var stats filecopy.Stats
	writeErr := make(chan sendResult, 1)
	go func() {
		pipe := vmPipe{stdin}
		err := filecopy.WriteHeader(pipe, header)
		if err == nil {
			stats, err = filecopy.Write(pipe, sources, opts)
		}
		// Closing ends the archive for the receiver; after an error it fails on the
		// truncated stream.
		closeErr := pipe.Close()
		hostErr := err
		if errors.Is(err, errVMPipe) {
			hostErr = nil
		}
		writeErr <- sendResult{hostErr: hostErr, err: errors.Join(err, closeErr)}
	}()

	waitErr := cmd.Wait()
	sent := <-writeErr
	_ = sanitizedErr.Close() // Flushes a last partial line to stderr; nothing to report.

	// A failure on the host (a source vanished or shrank, no permission) made the receiver
	// fail on the truncated stream: its cause is the host error, not the exit status. A
	// failed write to the VM is the other way round: the VM ended first and said why.
	if sent.hostErr != nil {
		return fmt.Errorf("copy into the VM: %w", sent.hostErr)
	}
	if waitErr != nil {
		if strings.Contains(captured.String(), oldAgentMessage) {
			return errors.New("the guest agent of the VM does not support kastl cp: " +
				"rebuild the image with 'kastl restart --rebuild'")
		}
		return remoteExitError(cmd.Path, waitErr)
	}
	if sent.err != nil {
		return fmt.Errorf("copy into the VM: %w", sent.err)
	}

	fmt.Printf("Copied %s to %s in the VM.\n", copySummary(stats), termsafe.String(header.Dest))
	return nil
}

// copyHeader returns the transfer header for dest: relative to the guest repository repoPath
// if not absolute. A trailing slash makes it a directory.
func copyHeader(dest, repoPath string, multiple bool) (filecopy.Header, error) {
	if dest == "" {
		return filecopy.Header{}, errors.New("the destination in the VM is empty")
	}
	if strings.ContainsRune(dest, 0) {
		return filecopy.Header{}, errors.New("the destination in the VM contains a NUL byte")
	}
	h := filecopy.Header{Repo: repoPath, Multiple: multiple, DirDest: strings.HasSuffix(dest, "/")}
	if path.IsAbs(dest) {
		h.Dest = path.Clean(dest)
		return h, nil
	}
	if repoPath == "" {
		return filecopy.Header{}, errors.New("the VM repository is unknown: give an absolute destination")
	}
	h.Dest = path.Join(repoPath, dest)
	return h, nil
}

// copySources resolves the host paths and refuses kastl's own directories.
//
// A path that is a symlink itself is copied as a link, like the links below a source, and
// noted on notes; only with followLinks (-L) its target is copied, under the link's name.
// The path may lie in a folder a VM writes to (a writable mount, merged files): following
// it unasked would copy whatever host file the VM pointed it at into a VM. The directories
// leading to the path are resolved either way: they are the user's own way to it.
func copySources(args []string, kastlDirs []string, followLinks bool, notes io.Writer) ([]filecopy.Source, error) {
	sources := make([]filecopy.Source, 0, len(args))
	for _, arg := range args {
		name, err := filecopy.SourceName(arg)
		if err != nil {
			return nil, err
		}
		link, err := sourceLink(arg, name)
		if err != nil {
			return nil, err
		}
		if link != "" && !followLinks {
			// Only the link's text is copied, so where it points does not matter.
			_, _ = fmt.Fprintf(notes, "note: %q is a symlink: copied as a link (-L copies its target)\n", arg) // Best effort.
			sources = append(sources, filecopy.Source{Path: link, Name: name})
			continue
		}
		resolved, err := config.OutsideKastlDirs(arg, kastlDirs)
		if err != nil {
			return nil, fmt.Errorf("cannot copy: %w", err)
		}
		sources = append(sources, filecopy.Source{Path: resolved, Name: name})
	}
	return sources, nil
}

// sourceLink returns the path of the source arg (named name) with the directories leading
// to it resolved, if arg is a symlink itself, else "".
func sourceLink(arg, name string) (string, error) {
	abs, err := filepath.Abs(arg)
	if err != nil {
		return "", fmt.Errorf("resolve %q: %w", arg, err)
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", fmt.Errorf("resolve %q: %w", arg, err)
	}
	link := filepath.Join(dir, name)
	info, err := os.Lstat(link)
	if err != nil {
		return "", fmt.Errorf("stat %q: %w", arg, err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return "", nil
	}
	return link, nil
}

// copySummary describes what a copy transferred.
func copySummary(stats filecopy.Stats) string {
	parts := []string{plural(stats.Files, "file") + " (" + humanBytes(stats.Bytes) + ")"}
	if stats.Dirs > 0 {
		parts = append(parts, plural(stats.Dirs, "directory"))
	}
	if stats.Links > 0 {
		parts = append(parts, plural(stats.Links, "symlink"))
	}
	if stats.Skipped > 0 {
		parts = append(parts, fmt.Sprintf("%d skipped", stats.Skipped))
	}
	return strings.Join(parts, ", ")
}

// plural returns "<n> <noun>" with the noun's plural for n != 1 ("directory" → "directories").
func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	if base, ok := strings.CutSuffix(noun, "y"); ok {
		return fmt.Sprintf("%d %sies", n, base)
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// cappedBuffer keeps the first maxCaptured bytes written to it and discards the rest.
type cappedBuffer struct {
	mx  sync.Mutex
	buf bytes.Buffer
}

// maxCaptured bounds cappedBuffer: the VM chooses how much it writes.
const maxCaptured = 16 * 1024

// Write implements io.Writer; it never fails.
func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mx.Lock()
	defer b.mx.Unlock()
	if room := maxCaptured - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// String returns the captured bytes.
func (b *cappedBuffer) String() string {
	b.mx.Lock()
	defer b.mx.Unlock()
	return b.buf.String()
}

// errVMPipe marks a failed write to the receiver in the VM (it ended or the connection
// broke), as opposed to an error reading the sources on the host.
var errVMPipe = errors.New("write to the VM")

// vmPipe is the stdin of the receiver; its errors wrap errVMPipe.
type vmPipe struct{ w io.WriteCloser }

func (p vmPipe) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	if err != nil {
		return n, fmt.Errorf("%w: %w", errVMPipe, err)
	}
	return n, nil
}

func (p vmPipe) Close() error {
	err := p.w.Close()
	if err != nil {
		return fmt.Errorf("%w: %w", errVMPipe, err)
	}
	return nil
}

// sendResult is the outcome of sending the transfer: err is every error, hostErr the one
// that arose on the host (not writing to the VM), nil if none did.
type sendResult struct {
	hostErr, err error
}
