package gitsync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/kastl-dev/kastl/internal/termsafe"
)

// tagPushBatch is the number of tags per git push, which keeps the command line short in
// repositories with thousands of tags.
const tagPushBatch = 500

// TagsOn maps the host tags that point into the history of the local branch (the tag or
// its commit is reachable from it) to the object they point to: the tag object of an
// annotated tag, the commit of a lightweight one, like git for-each-ref in the guest.
func (r Repo) TagsOn(ctx context.Context, branch string) (map[string]string, error) {
	out, err := r.quiet().git(ctx, "for-each-ref", "--format=%(objectname) %(refname)",
		"--merged=refs/heads/"+branch, "refs/tags/")
	if err != nil {
		return nil, fmt.Errorf("list tags on %s: %w", branch, err)
	}
	tags := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		hash, ref, ok := strings.Cut(line, " ")
		name, isTag := strings.CutPrefix(ref, "refs/tags/")
		if ok && isTag && name != "" {
			tags[name] = hash
		}
	}
	return tags, nil
}

// CompareTags compares the host tags with the guest's, both as name → object maps. missing
// are the host tags the guest lacks (a push sends them), differing those the guest has
// pointing elsewhere (a push keeps the guest's), both sorted.
func CompareTags(host, guest map[string]string) (missing, differing []string) {
	for name, hash := range host {
		guestHash, inGuest := guest[name]
		switch {
		case !inGuest:
			missing = append(missing, name)
		case guestHash != hash:
			differing = append(differing, name)
		}
	}
	slices.Sort(missing)
	slices.Sort(differing)
	return missing, differing
}

// rejectedTag is a tag the VM did not take, with git's reason, e.g. "[rejected] (already
// exists)" or "[remote rejected] (hook declined)" (the latter quotes the VM).
type rejectedTag struct {
	Name, Reason string
}

// alreadyExists reports whether the VM has a tag of the same name pointing elsewhere.
func (t rejectedTag) alreadyExists() bool {
	return t.Reason == "[rejected] (already exists)"
}

// pushTags pushes the host tags on the local branches among branches (arguments may also
// be refspecs or commits) to the VM. Tags the VM has already are left alone, and so are
// tags of the same name pointing elsewhere: kastl never replaces a tag in the VM. Rejected
// tags are a warning, not an error, since the branches are in the VM already. The new and
// rejected tags are reported on r.Output.
func (r Repo) pushTags(ctx context.Context, branches []string) error {
	tags := make(map[string]bool)
	for _, branch := range branches {
		_, err := r.quiet().git(ctx, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
		if err != nil {
			continue // Not a local branch.
		}
		onBranch, err := r.TagsOn(ctx, branch)
		if err != nil {
			return err
		}
		for name := range onBranch {
			tags[name] = true
		}
	}
	names := make([]string, 0, len(tags))
	for name := range tags {
		names = append(names, name)
	}
	slices.Sort(names)

	var pushed []string
	var rejected []rejectedTag
	for batch := range slices.Chunk(names, tagPushBatch) {
		// No '+': a tag the VM has under the same name is never replaced. --no-verify: the
		// pre-push hook (the user's tests or lint, git-lfs) ran for the branch push of the
		// same commits already, the LFS objects are uploaded (pushLFS), and its output would
		// be swallowed here.
		args := []string{"push", "--porcelain", "--no-verify", RemoteName}
		for _, name := range batch {
			args = append(args, "refs/tags/"+name+":refs/tags/"+name)
		}
		out, err := r.quiet().git(ctx, args...)
		if err != nil {
			var gitErr *GitError
			if !errors.As(err, &gitErr) {
				return fmt.Errorf("push tags to vm: %w", err)
			}
			out = gitErr.Stdout
		}
		batchPushed, batchRejected := parseTagPush(out)
		pushed = append(pushed, batchPushed...)
		rejected = append(rejected, batchRejected...)
		if err != nil && len(batchRejected) == 0 {
			// Not a rejection of single tags (connection, VM repository): a real failure.
			return fmt.Errorf("push tags to vm: %w", err)
		}
	}

	if r.Output == nil {
		return nil
	}
	if len(pushed) > 0 {
		_, _ = fmt.Fprintf(r.Output, "Pushed tag(s) %s to the VM.\n", safeList(pushed)) // Only a note.
	}
	_, _ = io.WriteString(r.Output, rejectedTagsWarning(rejected)) // Only a note.
	return nil
}

// rejectedTagsWarning explains the tags the VM did not take, "" if there are none.
func rejectedTagsWarning(rejected []rejectedTag) string {
	var exists []string
	var warning strings.Builder
	for _, tag := range rejected {
		if tag.alreadyExists() {
			exists = append(exists, tag.Name)
			continue
		}
		fmt.Fprintf(&warning, "Warning: the VM did not take tag %s: %s.\n",
			termsafe.Line(tag.Name), termsafe.Line(tag.Reason))
	}
	if len(exists) > 0 {
		fmt.Fprintf(&warning, "Warning: the VM has other tags named %s and keeps them. To take the host's, "+
			"delete them there ('git tag -d %s' in 'kastl shell') and push again.\n",
			safeList(exists), strings.Join(safeNames(exists), " "))
	}
	return warning.String()
}

// safeNames neutralizes names with termsafe.
func safeNames(names []string) []string {
	safe := make([]string, len(names))
	for i, name := range names {
		safe[i] = termsafe.Line(name)
	}
	return safe
}

// safeList neutralizes names with termsafe and joins them with commas.
func safeList(names []string) string {
	return strings.Join(safeNames(names), ", ")
}

// parseTagPush returns the tags that 'git push --porcelain' created in the VM and those it
// rejected, from its ref lines like "*\trefs/tags/v1:refs/tags/v1\t[new tag]" or
// "!\trefs/tags/v1:refs/tags/v1\t[rejected] (already exists)".
func parseTagPush(out string) (pushed []string, rejected []rejectedTag) {
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) < 3 {
			continue
		}
		source, _, _ := strings.Cut(fields[1], ":")
		name, isTag := strings.CutPrefix(source, "refs/tags/")
		if !isTag {
			continue
		}
		switch fields[0] {
		case "*":
			pushed = append(pushed, name)
		case "!":
			rejected = append(rejected, rejectedTag{Name: name, Reason: fields[2]})
		}
	}
	return pushed, rejected
}
