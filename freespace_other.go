//go:build !linux && !darwin && !freebsd && !dragonfly && !windows

package main

// No portable stdlib call for free space on this platform (plan9, js, wasip1,
// solaris, aix, ...). Reporting "unknown" keeps the pre-check silent instead of
// guessing, and every GOOS still builds.

func diskFreeBytes(dir string) (int64, bool) { return 0, false }
