package main

// Revision pinning (WP2a). The revision a user asks for is normally a branch
// name, and a branch can move while a run is in flight or between two runs; a
// 40-hex commit cannot. Once the run knows the commit it downloads everything —
// tree listing, size and every file URL — from that single commit. The helpers
// here decide which string is safe to interpolate into a URL and which one is
// worth showing to the user.

import (
	"strconv"
	"strings"
	"time"
)

// pickPinnedRevision decides which revision identifier the whole run uses.
// Precedence:
//
//  1. requested — when it is already a full commit sha, the user pinned it
//     themselves and we trust that without asking the API;
//  2. fromMetadata — the "sha" field of the repo metadata (fetched every run);
//  3. fromResolve — the X-Repo-Commit header of the first successful resolve,
//     the fallback for endpoints whose metadata API has no "sha".
//
// Candidates that are not a full 40-hex sha are ignored, so a branch or tag name
// can never be mistaken for a pin. The empty result means "unpinned": the caller
// keeps using the requested revision name and stays best-effort.
func pickPinnedRevision(requested, fromMetadata, fromResolve string) string {
	for _, cand := range []string{requested, fromMetadata, fromResolve} {
		if isFullSHA(cand) {
			return strings.ToLower(cand)
		}
	}
	return ""
}

// isFullSHA reports whether s is a complete git commit hash (40 hex digits,
// either case). Short forms are deliberately rejected: they are ambiguous and
// are not accepted by the /resolve/ path.
func isFullSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
		case c >= 'a' && c <= 'f':
		case c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return true
}

// shortSHA renders the 7-character abbreviation used in messages.
func shortSHA(sha string) string {
	if len(sha) <= 7 {
		return sha
	}
	return sha[:7]
}

// revisionDisplay is the revision text shown to the user: the name they asked
// for, plus the pinned commit when it adds information. The requested name is
// never replaced — error messages must keep quoting what the user typed.
func revisionDisplay(requested, commit string) string {
	switch {
	case commit == "" || commit == requested:
		return requested
	default:
		return requested + " → " + shortSHA(commit)
	}
}

// agoString renders a cache age compactly ("45s", "12m", "3h", "9d").
func agoString(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return strconv.Itoa(int(d.Seconds())) + "s"
	case d < time.Hour:
		return strconv.Itoa(int(d.Minutes())) + "m"
	case d < 24*time.Hour:
		return strconv.Itoa(int(d.Hours())) + "h"
	default:
		return strconv.Itoa(int(d.Hours()/24)) + "d"
	}
}
