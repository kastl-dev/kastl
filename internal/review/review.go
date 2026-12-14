// Package review loads the changes of a git range for an interactive review:
// commits, changed files with security-relevant attributes and parsed diffs.
package review

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kastl-dev/kastl/internal/gitsync"
	"github.com/kastl-dev/kastl/internal/termsafe"
)

// Commit is a commit in the reviewed range.
type Commit struct {
	Hash    string
	Short   string
	Author  string
	Email   string
	Date    time.Time
	Subject string
	Body    string
}

// File is a changed file.
type File struct {
	Path    string
	OldPath string
	// Status is the git status letter: A, M, D, R, C or T.
	Status  string
	OldMode string
	NewMode string
	Added   int
	Deleted int
	Binary  bool
	// Sensitive lists reasons why the change deserves a careful review; empty if none.
	Sensitive []string
}

// IsSensitive reports whether the file has at least one sensitivity reason.
func (f File) IsSensitive() bool { return len(f.Sensitive) > 0 }

// Options control how diffs are produced.
type Options struct {
	// Context is the number of context lines (git -U).
	Context int
	// IgnoreWhitespace ignores whitespace changes (git -w).
	IgnoreWhitespace bool
}

// Source describes the reviewed range in a repository.
type Source struct {
	// Dir is the repository working tree.
	Dir string
	// Base is the revision changes are compared against, e.g. HEAD.
	Base string
	// Head is the revision with the changes. Use a commit hash rather than a ref such as
	// refs/remotes/vm/master: a ref can move while the review is open (a concurrent fetch),
	// and then the shown diffs would not match what gets merged.
	Head string
	// SensitivePaths are absolute host paths that are sensitive in this repository beyond
	// the patterns, e.g. a Containerfile outside .kastl (see gitsync.SensitivityFor).
	SensitivePaths []string
}

// Range returns the git revisions to diff for all changes (three-dot) or for a single commit.
// A single commit is compared against its first parent, so merge commits show what they bring
// into the branch instead of an (often empty) combined diff. Root commits are compared against
// the empty tree.
func (s Source) Range(ctx context.Context, commit string) ([]string, error) {
	if commit == "" {
		return []string{s.Base + "..." + s.Head}, nil
	}

	parent, err := s.git(ctx, "rev-parse", "--verify", "--quiet", "--end-of-options", commit+"^1")
	if err == nil {
		return []string{strings.TrimSpace(parent), commit}, nil
	}

	emptyTree, err := s.git(ctx, "hash-object", "-t", "tree", "/dev/null")
	if err != nil {
		return nil, fmt.Errorf("determine empty tree: %w", err)
	}
	return []string{strings.TrimSpace(emptyTree), commit}, nil
}

// Commits returns the commits in Base..Head, newest first.
func (s Source) Commits(ctx context.Context) ([]Commit, error) {
	// With -z, records are NUL-terminated; fields are separated by NUL too (%x00). Commit
	// messages cannot contain NUL bytes, so the format is unambiguous.
	const fieldCount = 7
	format := strings.Join([]string{"%H", "%h", "%an", "%ae", "%at", "%s", "%b"}, "%x00")
	out, err := s.git(ctx, "log", "-z", "--no-color", "--no-show-signature", "--format="+format, s.Base+".."+s.Head, "--")
	if err != nil {
		return nil, err
	}
	out = strings.TrimSuffix(out, "\x00")
	if out == "" {
		return nil, nil
	}

	fields := strings.Split(out, "\x00")
	if len(fields)%fieldCount != 0 {
		return nil, fmt.Errorf("unexpected git log output: %d fields", len(fields))
	}

	commits := make([]Commit, 0, len(fields)/fieldCount)
	for i := 0; i < len(fields); i += fieldCount {
		rec := fields[i : i+fieldCount]
		// %at (seconds) rather than %aI: the VM chooses the time zone, and git accepts
		// offsets like +9959 that time.Parse rejects, which would block the whole review.
		var date time.Time
		seconds, err := strconv.ParseInt(rec[4], 10, 64)
		if err == nil {
			date = time.Unix(seconds, 0)
		}
		commits = append(commits, Commit{
			Hash: rec[0], Short: rec[1], Author: rec[2], Email: rec[3],
			Date: date, Subject: rec[5], Body: strings.TrimSpace(rec[6]),
		})
	}
	return commits, nil
}

// Files returns the changed files of the range (all changes or a single commit).
func (s Source) Files(ctx context.Context, commit string) ([]File, error) {
	revs, err := s.Range(ctx, commit)
	if err != nil {
		return nil, err
	}

	args := append(diffArgs("-M", "-z", "--raw"), revs...)
	raw, err := s.git(ctx, args...)
	if err != nil {
		return nil, err
	}
	files, err := parseRaw(raw)
	if err != nil {
		return nil, err
	}

	args = append(diffArgs("-M", "-z", "--numstat"), revs...)
	num, err := s.git(ctx, args...)
	if err != nil {
		return nil, err
	}
	stats, err := parseNumstat(num)
	if err != nil {
		return nil, err
	}

	sensitive := gitsync.SensitivityFor(ctx, s.Dir, s.SensitivePaths...)
	for i := range files {
		st, ok := stats[files[i].Path]
		if ok {
			files[i].Added, files[i].Deleted, files[i].Binary = st.added, st.deleted, st.binary
		}
		files[i].Sensitive = sensitivity(files[i], sensitive)
	}
	sortFiles(files)
	return files, nil
}

// Diff returns the parsed diff of a single file.
func (s Source) Diff(ctx context.Context, commit string, f File, opts Options) (*FileDiff, error) {
	revs, err := s.Range(ctx, commit)
	if err != nil {
		return nil, err
	}

	args := diffArgs("-M", "-U"+strconv.Itoa(max(opts.Context, 0)))
	if opts.IgnoreWhitespace {
		args = append(args, "-w")
	}
	if f.Binary && slices.Contains(f.Sensitive, reasonHostEvaluated) {
		// git calls a file binary for a NUL byte in its first 8000 bytes or by a
		// .gitattributes that may come from the VM, but make or sh run the text before it:
		// a file host tools run or read is shown as text (the renderer neutralizes what
		// is not printable). Other binary files (images, executables) stay hidden.
		args = append(args, "--text")
	}
	args = append(args, revs...)
	args = append(args, "--", f.Path)
	if f.OldPath != "" && f.OldPath != f.Path {
		args = append(args, f.OldPath)
	}

	out, err := s.git(ctx, args...)
	if err != nil {
		return nil, err
	}
	return ParseDiff(out), nil
}

// diffArgs returns a "git diff" command line with the given options. External diff drivers
// and textconv filters are disabled: they come from repository config or attributes that may
// originate from the VM, and would change what the review shows.
func diffArgs(opts ...string) []string {
	return append([]string{"diff", "--no-color", "--no-ext-diff", "--no-textconv", "--ignore-submodules=none"}, opts...)
}

// git runs git in the repository. Pathspecs are literal, so file names from the VM such as
// "*" or ":!x" never match other files.
func (s Source) git(ctx context.Context, args ...string) (string, error) {
	full := append([]string{"-C", s.Dir, "--literal-pathspecs", "-c", "diff.external=", "-c", "diff.suppressBlankEmpty=false", "-c", "core.pager=cat"}, args...)
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, termsafe.String(strings.TrimSpace(stderr.String())))
	}
	return stdout.String(), nil
}

// parseRaw parses "git diff --raw -z" output.
// Format per entry: ":oldmode newmode oldsha newsha status\0path\0[newpath\0]".
func parseRaw(out string) ([]File, error) {
	parts := strings.Split(out, "\x00")
	var files []File
	for i := 0; i < len(parts); i++ {
		meta := parts[i]
		if meta == "" {
			continue
		}
		if !strings.HasPrefix(meta, ":") {
			return nil, fmt.Errorf("unexpected raw diff entry %q", meta)
		}
		fields := strings.Fields(meta[1:])
		if len(fields) < 5 || i+1 >= len(parts) {
			return nil, fmt.Errorf("malformed raw diff entry %q", meta)
		}

		f := File{OldMode: fields[0], NewMode: fields[1], Status: fields[4][:1]}
		i++
		f.Path = parts[i]
		if f.Status == "R" || f.Status == "C" {
			if i+1 >= len(parts) {
				return nil, fmt.Errorf("rename entry without target %q", meta)
			}
			f.OldPath = f.Path
			i++
			f.Path = parts[i]
		}
		files = append(files, f)
	}
	return files, nil
}

// numstat is the line count of one file.
type numstat struct {
	added, deleted int
	binary         bool
}

// parseNumstat parses "git diff --numstat -z" output keyed by (new) path.
// Renames are encoded as "added\tdeleted\t\0old\0new\0".
func parseNumstat(out string) (map[string]numstat, error) {
	stats := make(map[string]numstat)
	parts := strings.Split(out, "\x00")
	for i := 0; i < len(parts); i++ {
		entry := parts[i]
		if entry == "" {
			continue
		}
		fields := strings.SplitN(entry, "\t", 3)
		if len(fields) != 3 {
			return nil, fmt.Errorf("unexpected numstat entry %q", entry)
		}

		path := fields[2]
		if path == "" { // Rename: old and new path follow.
			if i+2 >= len(parts) {
				return nil, fmt.Errorf("truncated numstat rename entry %q", entry)
			}
			path = parts[i+2]
			i += 2
		}

		var st numstat
		if fields[0] == "-" {
			st.binary = true
		} else {
			st.added, _ = strconv.Atoi(fields[0])   // Validated by git.
			st.deleted, _ = strconv.Atoi(fields[1]) // Validated by git.
		}
		stats[path] = st
	}
	return stats, nil
}

// reasonHostEvaluated is the sensitivity reason of files that host tools run or read.
const reasonHostEvaluated = "executed or evaluated on the host"

// sensitivity returns the reasons why a file change deserves a careful review, given the
// Sensitivity of the host repository.
func sensitivity(f File, sensitive gitsync.Sensitivity) []string {
	var reasons []string
	paths := []string{f.Path}
	if f.OldPath != "" {
		paths = append(paths, f.OldPath)
	}
	if len(sensitive.Files(paths)) > 0 {
		reasons = append(reasons, reasonHostEvaluated)
	}

	switch {
	case f.NewMode == "120000":
		reasons = append(reasons, "symlink")
	case f.NewMode == "160000" || f.OldMode == "160000":
		reasons = append(reasons, "submodule")
	}
	// Any executable result counts, not only a mode change: an added or changed executable
	// (also a rename or a symlink turned into one) can be run on the host after the merge.
	if f.NewMode == "100755" {
		switch f.OldMode {
		case "100644", "120000":
			reasons = append(reasons, "becomes executable")
		default:
			reasons = append(reasons, "executable")
		}
	}
	if f.Binary {
		reasons = append(reasons, "binary")
	}
	return reasons
}

// sortFiles orders sensitive files first, then by path.
func sortFiles(files []File) {
	less := func(a, b File) bool {
		if a.IsSensitive() != b.IsSensitive() {
			return a.IsSensitive()
		}
		return a.Path < b.Path
	}
	for i := 1; i < len(files); i++ {
		for j := i; j > 0 && less(files[j], files[j-1]); j-- {
			files[j], files[j-1] = files[j-1], files[j]
		}
	}
}
