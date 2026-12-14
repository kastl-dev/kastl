package gitguard

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// marker is a name that makes a directory a Git repository.
type marker int

const (
	noMarker marker = iota
	gitMarker
	headMarker
	objectsMarker
	refsMarker
	commondirMarker
	markerCount
)

// markerNames are the names Git uses for the markers.
var markerNames = [markerCount]string{
	gitMarker:       gitDir,
	headMarker:      "HEAD",
	objectsMarker:   "objects",
	refsMarker:      "refs",
	commondirMarker: "commondir",
}

// markerOf returns the marker that a case-insensitive filesystem may resolve name to:
// names are equal under Unicode simple case folding (ſ is s, the Kelvin sign k), ignoring
// default ignorable code points (zero width characters, which older ext4 casefold ignores).
// On a case-sensitive filesystem this matches harmless names as well, which is the safe
// side.
func markerOf(name string) marker {
	if len(name) > 255 || len(name) < 4 {
		return noMarker // Longer than a file name (NAME_MAX), shorter than any marker.
	}
	folded := name
	if !isASCII(name) {
		folded = strings.Map(func(r rune) rune {
			if ignorable(r) {
				return -1
			}
			return r
		}, name)
	}
	for kind := gitMarker; kind < markerCount; kind++ {
		if strings.EqualFold(folded, markerNames[kind]) {
			return kind
		}
	}
	return noMarker
}

// ignorable reports whether r is a default ignorable code point (or close to one: format
// characters, variation selectors, Hangul fillers). Removing more than the filesystem
// ignores only matches more names.
func ignorable(r rune) bool {
	return unicode.In(r, unicode.Cf, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point)
}

// isASCII reports whether s holds only ASCII characters.
func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// IsGitDirName reports whether name is .git for a case-insensitive filesystem (see
// markerOf).
func IsGitDirName(name string) bool {
	return markerOf(name) == gitMarker
}

// MayBeMarker reports whether an entry called name can make its directory a repository:
// .git, HEAD, objects, refs or commondir for a case-insensitive filesystem (see markerOf),
// or any name with non-ASCII characters, which a filesystem with its own case mapping
// (exFAT, NTFS: dotless ı as I) may resolve to one of them. A Guard asks every directory
// for the exact names, so checking the directory finds those as well.
func MayBeMarker(name string) bool {
	return markerOf(name) != noMarker || !isASCII(name)
}
