// Package fswatch watches directory trees with inotify and coalesces their changes.
//
// The host watches every share to report changes made on the host to the guest, which
// cannot see them through virtiofs. The guest agent watches writable shares to recognize
// the echo of its own changes coming back from the host.
package fswatch

import (
	"path"

	"golang.org/x/sys/unix"
)

const (
	// Events are the inotify events reported for entries of a tree. They are the
	// events the patched guest kernel can replay (FUSE_IOC_REMOTE_NOTIFY).
	Events uint32 = unix.IN_MODIFY | unix.IN_ATTRIB | unix.IN_CLOSE_WRITE |
		unix.IN_MOVED_FROM | unix.IN_MOVED_TO | unix.IN_CREATE | unix.IN_DELETE

	// Rescan is the mask of an event telling that anything below the directory Path
	// may have changed, because events were lost or too many were coalesced.
	Rescan uint32 = unix.IN_Q_OVERFLOW
)

// Event is a change of an entry below a watched tree.
type Event struct {
	// Path is relative to the tree root and slash separated. "" is the root itself,
	// which only occurs with Rescan.
	Path string `json:"path"`
	// Mask holds inotify IN_* bits: one or more of Events, optionally with IN_ISDIR,
	// or Rescan.
	Mask uint32 `json:"mask"`
	// Cookie pairs IN_MOVED_FROM and IN_MOVED_TO of a rename.
	Cookie uint32 `json:"cookie,omitempty"`
}

// IsRescan reports whether the event is a Rescan of a directory.
func (e Event) IsRescan() bool {
	return e.Mask == Rescan
}

// Coalesce removes repeated events and bounds the number of events to maxEvents.
//
// Of identical events only the last one is kept, so the order still ends with the
// latest change of every path (create, delete, create stays delete, create). If more
// than maxEvents events remain, they are replaced by a Rescan of each affected directory,
// and if those are still too many, by a Rescan of the root.
func Coalesce(events []Event, maxEvents int) []Event {
	seen := make(map[Event]bool, len(events))
	kept := make([]Event, 0, len(events))
	for i := len(events) - 1; i >= 0; i-- {
		if seen[events[i]] {
			continue
		}
		seen[events[i]] = true
		kept = append(kept, events[i])
	}
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	if len(kept) <= maxEvents {
		return kept
	}

	var (
		dirs    = make(map[string]bool)
		rescans []Event
	)
	for _, ev := range kept {
		dir := ev.Path
		if !ev.IsRescan() {
			dir = parentDir(ev.Path)
		}
		if dirs[dir] {
			continue
		}
		dirs[dir] = true
		rescans = append(rescans, Event{Path: dir, Mask: Rescan})
	}
	if len(rescans) <= maxEvents {
		return rescans
	}
	return []Event{{Path: "", Mask: Rescan}}
}

// parentDir returns the directory of the slash separated relative path p, "" for the root.
func parentDir(p string) string {
	dir := path.Dir(p)
	if dir == "." {
		return ""
	}
	return dir
}

// Split returns the parent directory and the name of the slash separated relative path p.
// The parent of an entry of the root is "".
func Split(p string) (dir, name string) {
	return parentDir(p), path.Base(p)
}
