//go:build windows

package main

// GetDiskFreeSpaceExW through kernel32 (stdlib only: syscall.NewLazyDLL, no cgo,
// no golang.org/x/sys). The three out-parameters are ULARGE_INTEGERs; on the
// supported architectures a 64-bit integer fits the argument slot exactly.

import (
	"runtime"
	"syscall"
	"unsafe"
)

var (
	modkernel32             = syscall.NewLazyDLL("kernel32.dll")
	procGetDiskFreeSpaceExW = modkernel32.NewProc("GetDiskFreeSpaceExW")
)

func diskFreeBytes(dir string) (int64, bool) {
	// Accepted knowingly (WP5/13): this calls kernel32 directly, so it does not go through
	// os.fixLongPath. A path over MAX_PATH would make the call fail, and every caller of
	// freeBytes treats a failure as "unknown capacity, say nothing" — the run still
	// downloads, it just loses the pre-check.
	p, err := syscall.UTF16PtrFromString(dir)
	if err != nil {
		return 0, false
	}
	var bytesFreeAvailable, totalBytes, totalBytesFree int64
	r, _, _ := procGetDiskFreeSpaceExW.Call(
		uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&bytesFreeAvailable)),
		uintptr(unsafe.Pointer(&totalBytes)),
		uintptr(unsafe.Pointer(&totalBytesFree)),
	)
	// Keep the UTF-16 buffer alive until the call has consumed it: the Call arguments are
	// uintptrs, so nothing else in the dataflow proves `p` is still needed (WP5/13).
	runtime.KeepAlive(p)
	if r == 0 {
		return 0, false
	}
	return bytesFreeAvailable, true
}
