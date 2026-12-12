package main

// Free-space pre-check (WP2b). Ask the filesystem that will hold the download how
// much room it has — once per run, after the file list is known and before any
// byte is written — and turn that into "say nothing / warn / refuse". The
// per-platform syscalls live in freespace_unix.go, freespace_windows.go and
// freespace_other.go; this file holds the platform-independent part.

import (
	"fmt"
	"os"
	"path/filepath"
)

// freeSpaceMargin is the headroom we want on top of the bytes still to download.
// A filesystem that is exactly big enough is a corrupt-resume waiting to happen.
const freeSpaceMargin = int64(1 << 30) // 1 GiB

// freeBytes reports the bytes available to the current user on the filesystem
// holding dir. ok is false when the platform has no implementation or the call
// failed; callers must then say nothing rather than guess.
func freeBytes(dir string) (int64, bool) {
	if dir == "" {
		dir = "."
	}
	return diskFreeBytes(existingAncestor(dir))
}

// existingAncestor walks up from dir to the first path that exists, so a
// --local-dir that has not been created yet still reports the free space of the
// filesystem that will contain it.
func existingAncestor(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	for p := abs; ; {
		if _, err := os.Stat(p); err == nil {
			return p
		}
		parent := filepath.Dir(p)
		if parent == p { // reached the root without finding anything existing
			return abs
		}
		p = parent
	}
}

// freeSpacePolicy turns the numbers into a verdict. It returns the message to
// print ("" means say nothing) and whether the run must abort. The hard limit is
// a single pending file that cannot fit at all; anything else is a warning,
// because the reported numbers are estimates (sparse files, quotas, other
// processes writing at the same time).
func freeSpacePolicy(free, needed, largestSize int64, largestPath string) (msg string, abort bool) {
	if largestSize > 0 && free < largestSize {
		return fmt.Sprintf("not enough free space for the largest pending file %s: it needs %s, only %s is free. "+
			"Note: .part files are pre-allocated (sparse), so filesystems without sparse support commit the whole size immediately.",
			largestPath, human(largestSize), human(free)), true
	}
	if needed > 0 && free < needed+freeSpaceMargin {
		return fmt.Sprintf("low on free space: %s free, %s still to download (wanted %s of headroom) — continuing.",
			human(free), human(needed), human(freeSpaceMargin)), false
	}
	return "", false
}
