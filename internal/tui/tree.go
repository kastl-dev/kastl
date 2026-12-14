package tui

import (
	"cmp"
	"slices"
	"strings"
)

// treeNode is a directory or a file in the files panel.
type treeNode struct {
	// name is the displayed name. Directory chains with a single subdirectory are
	// joined into one node ("internal/agent"), like lazygit does.
	name string
	// dir is the directory path with a trailing slash; it keys the collapsed state.
	// It is "" for files.
	dir string
	// file is the index in the file list, or -1 for directories.
	file int
	// files are the indexes of all files below a directory (or the file itself), in tree order.
	files    []int
	children []*treeNode
}

// isDir reports whether the node is a directory.
func (n *treeNode) isDir() bool { return n.file < 0 }

// treeRow is a visible node of the tree with its depth.
type treeRow struct {
	node  *treeNode
	depth int
}

// buildFileTree builds the directory tree of paths (slash-separated, as git prints them).
// Directories come before files; both are sorted by name.
func buildFileTree(paths []string) *treeNode {
	root := &treeNode{file: -1}
	dirs := map[string]*treeNode{"": root}
	for i, p := range paths {
		parts := strings.Split(p, "/")
		parent := root
		for j, part := range parts[:len(parts)-1] {
			dir := strings.Join(parts[:j+1], "/") + "/"
			node, ok := dirs[dir]
			if !ok {
				node = &treeNode{name: part, dir: dir, file: -1}
				dirs[dir] = node
				parent.children = append(parent.children, node)
			}
			parent = node
		}
		parent.children = append(parent.children, &treeNode{name: parts[len(parts)-1], file: i})
	}
	root.finish()
	return root
}

// finish sorts and compresses the subtree and collects its file indexes.
func (n *treeNode) finish() {
	if !n.isDir() {
		n.files = []int{n.file}
		return
	}
	for i, child := range n.children {
		for child.isDir() && len(child.children) == 1 && child.children[0].isDir() {
			grandchild := child.children[0]
			grandchild.name = child.name + "/" + grandchild.name
			child = grandchild
		}
		n.children[i] = child
	}
	slices.SortFunc(n.children, func(a, b *treeNode) int {
		if a.isDir() != b.isDir() {
			if a.isDir() {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.name, b.name)
	})
	n.files = nil
	for _, child := range n.children {
		child.finish()
		n.files = append(n.files, child.files...)
	}
}

// visibleRows returns the rows of the expanded part of the tree below root.
func visibleRows(root *treeNode, collapsed map[string]bool) []treeRow {
	var rows []treeRow
	var walk func(n *treeNode, depth int)
	walk = func(n *treeNode, depth int) {
		for _, child := range n.children {
			rows = append(rows, treeRow{node: child, depth: depth})
			if child.isDir() && !collapsed[child.dir] {
				walk(child, depth+1)
			}
		}
	}
	walk(root, 0)
	return rows
}

// ancestors returns the directories containing the file, outermost first.
func (n *treeNode) ancestors(file int) []*treeNode {
	var out []*treeNode
	node := n
	for {
		var next *treeNode
		for _, child := range node.children {
			if child.isDir() && slices.Contains(child.files, file) {
				next = child
				break
			}
		}
		if next == nil {
			return out
		}
		out = append(out, next)
		node = next
	}
}
