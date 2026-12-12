//go:build linux || darwin || freebsd || dragonfly

package main

// statfs(2) based free-space query. The field types differ between the BSDs,
// Linux and Darwin (Bavail is signed on Darwin, unsigned on Linux; Bsize is
// uint32 on the BSDs, int64 on Linux), hence the explicit int64 conversions —
// they keep one file working for every GOOS listed in the build tag.

import "syscall"

func diskFreeBytes(dir string) (int64, bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, false
	}
	// Bavail counts blocks available to the *unprivileged* caller, which is what
	// matters here (root's reserved blocks are not ours to fill).
	return int64(st.Bavail) * int64(st.Bsize), true
}
