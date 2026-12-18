package gitsync

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// lfsPointerMaxSize is the size limit of LFS pointer files: larger blobs are no pointers.
const lfsPointerMaxSize = 1024

// lfsPointerPrefixes are the first bytes of an LFS pointer file (the second is the legacy
// spec URL git-lfs still accepts).
var lfsPointerPrefixes = [...]string{
	"version https://git-lfs.github.com/spec/v1",
	"version https://hawser.github.com/spec/v1",
}

// lfsFile is an LFS pointer blob at a path in a VM commit.
type lfsFile struct {
	Path string
	Blob string
	// OID is the LFS object ID from the pointer (64 hex digits, checked).
	OID string
}

// fetchLFS downloads the LFS objects of all vm/* branches (via git-lfs-transfer in the VM),
// so that merging VM commits can check out LFS files and a later push of the merged commits
// to another server finds every object it must upload (git-lfs uploads those of every pushed
// commit). Skipped if git-lfs is not installed.
//
// git lfs fetch with refs only downloads the objects in the tree at each ref: an LFS file
// changed twice between two fetches would lack its intermediate version. --all walks the
// whole history and fails on old objects that neither the host (a clone has only those of
// its checkout) nor the VM has. Several refs in one call fail over the pure SSH protocol once
// a second ref needs a transfer (git-lfs 3.7: connection unavailable), and one call per
// commit is slow (each scans a whole tree). So the LFS pointers at the branch tips and in
// the commits the host has on no branch, tag or other remote are collected with their paths
// (lfsPointerFiles). Those whose object the host lacks (lfsMissing) are put into the trees
// of commits made for this purpose, as few as possible (lfsLayers: one per missing version
// of the most changed file, usually one), and git-lfs fetches the objects at each of them.
// The real paths keep lfs.fetchinclude and lfs.fetchexclude working. These commits and
// trees are unreachable objects that git gc removes. When nothing is missing, git-lfs is
// not called at all.
func (r Repo) fetchLFS(ctx context.Context) error {
	_, err := exec.LookPath("git-lfs")
	if err != nil {
		return nil
	}

	names, err := r.remoteBranchNames(ctx)
	if err != nil {
		return fmt.Errorf("list VM branches for LFS fetch: %w", err)
	}
	if len(names) == 0 {
		return nil // No VM branches fetched yet.
	}

	// Full ref names and object IDs only: VM branch names never reach git as arguments.
	refs := make([]string, 0, len(names))
	for _, name := range names {
		refs = append(refs, RemoteRef(name))
	}
	files, err := r.lfsPointerFiles(ctx, refs)
	if err != nil {
		return fmt.Errorf("list LFS pointers of VM commits: %w", err)
	}
	files, err = r.lfsMissing(ctx, files)
	if err != nil {
		return fmt.Errorf("check the LFS objects of VM commits: %w", err)
	}
	for _, layer := range lfsLayers(files) {
		commit, err := r.lfsLayerCommit(ctx, layer)
		if err != nil {
			return fmt.Errorf("collect LFS pointers of VM commits: %w", err)
		}
		_, err = r.git(ctx, "lfs", "fetch", RemoteName, commit)
		if err != nil {
			return fmt.Errorf("fetch LFS objects from vm: %w", err)
		}
	}
	return nil
}

// lfsPointerFiles returns the LFS pointers in the trees at refs and those added or changed
// by the commits reachable from refs that are on no local branch, tag or remote-tracking
// branch of another remote, each path and blob once.
func (r Repo) lfsPointerFiles(ctx context.Context, refs []string) ([]lfsFile, error) {
	var files []lfsFile
	for _, ref := range refs {
		out, err := r.quiet().gitRaw(ctx, "ls-tree", "-r", "-z", "--full-tree", ref, "--")
		if err != nil {
			return nil, err
		}
		files = append(files, parseLsTree(out)...)
	}

	// Merges: diffs against every parent (log.diffMerges, also with older git's -m), so
	// files a merge resolved are listed too. Root commits list all their files.
	args := []string{"-c", "log.diffMerges=separate", "log", "-m", "--root", "--raw", "-z",
		"--no-renames", "--no-abbrev", "--no-color", "--no-show-signature", "--format="}
	args = append(args, refs...)
	args = append(args, "--not", "--branches", "--tags", "--exclude="+RemoteName+"/*", "--remotes", "--")
	out, err := r.quiet().gitRaw(ctx, args...)
	if err != nil {
		return nil, err
	}
	files = append(files, parseRawLog(out)...)

	slices.SortFunc(files, func(a, b lfsFile) int {
		return strings.Compare(a.Path+"\x00"+a.Blob, b.Path+"\x00"+b.Blob)
	})
	files = slices.Compact(files)

	blobs := make([]string, 0, len(files))
	for _, file := range files {
		blobs = append(blobs, file.Blob)
	}
	oids, err := r.lfsPointerOIDs(ctx, blobs)
	if err != nil {
		return nil, err
	}
	pointers := files[:0]
	for _, file := range files {
		oid, ok := oids[file.Blob]
		if ok {
			file.OID = oid
			pointers = append(pointers, file)
		}
	}
	return pointers, nil
}

// lfsMissing returns the files whose LFS object is not in the host's LFS store yet.
func (r Repo) lfsMissing(ctx context.Context, files []lfsFile) ([]lfsFile, error) {
	out, err := r.quiet().git(ctx, "lfs", "env")
	if err != nil {
		return nil, err
	}
	var mediaDir string
	for _, line := range strings.Split(out, "\n") {
		value, ok := strings.CutPrefix(line, "LocalMediaDir=")
		if ok {
			mediaDir = value
		}
	}
	if mediaDir == "" {
		return files, nil // Unknown store: let git-lfs decide for every file.
	}

	var missing []lfsFile
	for _, file := range files {
		_, err := os.Stat(filepath.Join(mediaDir, file.OID[0:2], file.OID[2:4], file.OID))
		if err != nil {
			missing = append(missing, file) // Also on other errors: git-lfs checks again.
		}
	}
	return missing, nil
}

// regularFile reports whether a git file mode is that of a regular file.
func regularFile(mode string) bool {
	return mode == "100644" || mode == "100755"
}

// parseLsTree returns the regular files of 'git ls-tree -r -z' output
// ("<mode> <type> <id>\t<path>\0").
func parseLsTree(out string) []lfsFile {
	var files []lfsFile
	for _, record := range strings.Split(out, "\x00") {
		meta, path, ok := strings.Cut(record, "\t")
		fields := strings.Fields(meta)
		if ok && len(fields) == 3 && fields[1] == "blob" && regularFile(fields[0]) {
			files = append(files, lfsFile{Path: path, Blob: fields[2]})
		}
	}
	return files
}

// parseRawLog returns the regular files added or changed in 'git log --raw -z --no-renames'
// output (":<old mode> <new mode> <old id> <new id> <status>\0<path>\0" per file).
func parseRawLog(out string) []lfsFile {
	var files []lfsFile
	tokens := strings.Split(out, "\x00")
	for i := 0; i+1 < len(tokens); i++ {
		header := strings.TrimLeft(tokens[i], "\n")
		if !strings.HasPrefix(header, ":") {
			continue
		}
		path := tokens[i+1]
		i++
		fields := strings.Fields(header)
		if len(fields) != 5 || !regularFile(fields[1]) || strings.Trim(fields[3], "0") == "" {
			continue // Deleted, or no regular file any more.
		}
		files = append(files, lfsFile{Path: path, Blob: fields[3]})
	}
	return files
}

// lfsPointerOIDs returns the LFS object IDs of those of the given blobs that are LFS pointers.
func (r Repo) lfsPointerOIDs(ctx context.Context, blobs []string) (map[string]string, error) {
	unique := slices.Clone(blobs)
	slices.Sort(unique)
	unique = slices.Compact(unique)
	out, err := r.quiet().gitInput(ctx, strings.Join(unique, "\n"),
		"cat-file", "--batch-check=%(objecttype) %(objectname) %(objectsize)")
	if err != nil {
		return nil, err
	}
	var small []string
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[0] != "blob" {
			continue
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err == nil && size <= lfsPointerMaxSize {
			small = append(small, fields[1])
		}
	}

	oids := map[string]string{}
	if len(small) == 0 {
		return oids, nil
	}
	contents, err := r.blobContents(ctx, small)
	if err != nil {
		return nil, err
	}
	for blob, content := range contents {
		oid, ok := lfsPointerOID(content)
		if ok {
			oids[blob] = oid
		}
	}
	return oids, nil
}

// lfsPointerOID returns the SHA-256 object ID of an LFS pointer file, false if content is
// none. The ID comes from the VM and becomes part of a path: only 64 lowercase hex digits
// are accepted (git-lfs rejects other IDs as well).
func lfsPointerOID(content string) (string, bool) {
	if !slices.ContainsFunc(lfsPointerPrefixes[:], func(prefix string) bool {
		return strings.HasPrefix(content, prefix+"\n")
	}) {
		return "", false
	}
	for _, line := range strings.Split(content, "\n") {
		oid, ok := strings.CutPrefix(line, "oid sha256:")
		if !ok {
			continue
		}
		if len(oid) != 64 || strings.Trim(oid, "0123456789abcdef") != "" {
			return "", false
		}
		return oid, true
	}
	return "", false
}

// blobContents reads the given blobs with 'git cat-file --batch'.
func (r Repo) blobContents(ctx context.Context, blobs []string) (map[string]string, error) {
	out, err := r.quiet().runGit(ctx, strings.NewReader(strings.Join(blobs, "\n")+"\n"),
		[]string{"cat-file", "--batch"})
	if err != nil {
		return nil, err
	}
	contents := map[string]string{}
	reader := bufio.NewReader(strings.NewReader(out))
	for {
		header, err := reader.ReadString('\n')
		if err == io.EOF && header == "" {
			return contents, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read cat-file output: %w", err)
		}
		fields := strings.Fields(header)
		if len(fields) != 3 {
			continue // "<id> missing"
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil || size < 0 {
			return nil, fmt.Errorf("read cat-file output: bad header %q", strings.TrimSpace(header))
		}
		content := make([]byte, size+1) // Content and its terminating newline.
		_, err = io.ReadFull(reader, content)
		if err != nil {
			return nil, fmt.Errorf("read cat-file output: %w", err)
		}
		contents[fields[0]] = string(content[:size])
	}
}

// lfsLayers distributes files over as few trees as possible: a path holds one blob per
// tree, and a path that is a file in one commit and a directory in another (x and x/y)
// cannot share a tree either. Files are taken in order, each into the first tree it fits.
func lfsLayers(files []lfsFile) [][]lfsFile {
	type layer struct {
		files   []lfsFile
		paths   map[string]bool // Files in the tree.
		parents map[string]bool // Directories in the tree.
	}
	var layers []*layer
	for _, file := range files {
		var dirs []string
		for i := range len(file.Path) {
			if file.Path[i] == '/' {
				dirs = append(dirs, file.Path[:i])
			}
		}
		fits := func(l *layer) bool {
			if l.paths[file.Path] || l.parents[file.Path] {
				return false
			}
			for _, dir := range dirs {
				if l.paths[dir] {
					return false
				}
			}
			return true
		}
		index := slices.IndexFunc(layers, fits)
		if index < 0 {
			layers = append(layers, &layer{paths: map[string]bool{}, parents: map[string]bool{}})
			index = len(layers) - 1
		}
		target := layers[index]
		target.files = append(target.files, file)
		target.paths[file.Path] = true
		for _, dir := range dirs {
			target.parents[dir] = true
		}
	}

	result := make([][]lfsFile, 0, len(layers))
	for _, l := range layers {
		result = append(result, l.files)
	}
	return result
}

// lfsLayerCommit writes a tree holding the given files at their paths (via a temporary
// index, never the repository's) and a commit of it with a fixed identity and date (the
// same files give the same commit), and returns the commit ID. Neither is referenced by
// any ref.
func (r Repo) lfsLayerCommit(ctx context.Context, files []lfsFile) (string, error) {
	dir, err := os.MkdirTemp("", "kastl-lfs-index-")
	if err != nil {
		return "", fmt.Errorf("create temporary index directory: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(dir) // Best effort: a leftover in the temp directory is harmless.
	}()

	index := r.quiet()
	index.Env = append(slices.Clone(r.Env), "GIT_INDEX_FILE="+filepath.Join(dir, "index"))
	var entries strings.Builder
	for _, file := range files {
		fmt.Fprintf(&entries, "100644 %s\t%s\x00", file.Blob, file.Path)
	}
	// No split index or fsmonitor for the temporary index: neither may touch the repository.
	indexConfig := []string{"-c", "core.splitIndex=false", "-c", "core.fsmonitor=false"}
	_, err = index.gitInput(ctx, entries.String(), append(indexConfig, "update-index", "-z", "--index-info")...)
	if err != nil {
		return "", err
	}
	tree, err := index.git(ctx, append(indexConfig, "write-tree")...)
	if err != nil {
		return "", err
	}

	fixed := r.quiet()
	fixed.Env = append(slices.Clone(r.Env),
		"GIT_AUTHOR_NAME=kastl", "GIT_AUTHOR_EMAIL=kastl@localhost", "GIT_AUTHOR_DATE=@0 +0000",
		"GIT_COMMITTER_NAME=kastl", "GIT_COMMITTER_EMAIL=kastl@localhost", "GIT_COMMITTER_DATE=@0 +0000")
	// --no-gpg-sign: git versions whose commit-tree honors commit.gpgSign would run gpg.
	return fixed.gitInput(ctx, "", "commit-tree", "--no-gpg-sign", "-m", "kastl: LFS pointers of VM commits", tree)
}
