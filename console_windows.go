//go:build windows

package main

// Legacy Windows consoles (and every console before Windows 10 1511) ignore ANSI escapes
// unless the handle is switched into virtual-terminal mode. Doing it here through
// kernel32 keeps the promise of the whole project: stdlib only, no cgo, no
// golang.org/x/sys — the same syscall.NewLazyDLL approach freespace_windows.go uses, and
// the same already-loaded `modkernel32` handle it declares.
//
// Colors are only claimed when the switch actually succeeded, so a run writing into a
// pipe or an old conhost simply gets plain text instead of literal "[31m".

import (
	"runtime"
	"unsafe"
)

// ENABLE_VIRTUAL_TERMINAL_PROCESSING, the console mode bit that turns escape parsing on.
const enableVirtualTerminalProcessing = 0x0004

var (
	procGetStdHandle   = modkernel32.NewProc("GetStdHandle")
	procGetConsoleMode = modkernel32.NewProc("GetConsoleMode")
	procSetConsoleMode = modkernel32.NewProc("SetConsoleMode")
)

// enableVirtualTerminal flips the bit on the standard output handle and reports whether
// ANSI can be trusted now. It is called once, from applyColorPolicy.
func enableVirtualTerminal() bool {
	// STD_OUTPUT_HANDLE is (HANDLE)-11. It goes through an int variable because a
	// negative *constant* would not convert to uintptr at compile time; the sign-extended
	// bits are exactly what the API's low DWORD reads.
	stdOutputHandle := -11
	h, _, _ := procGetStdHandle.Call(uintptr(stdOutputHandle))
	if h == 0 || h == ^uintptr(0) { // NULL / INVALID_HANDLE_VALUE
		return false
	}
	var mode uint32
	// GetConsoleMode fails for a redirected handle (a pipe, a file), which is the common
	// "piping to a log" case: no console, no colors.
	if r, _, _ := procGetConsoleMode.Call(h, uintptr(unsafe.Pointer(&mode))); r == 0 {
		runtime.KeepAlive(&mode)
		return false
	}
	if mode&enableVirtualTerminalProcessing != 0 {
		return true // somebody (or an earlier call) already turned it on
	}
	set := mode | enableVirtualTerminalProcessing
	r, _, _ := procSetConsoleMode.Call(h, uintptr(unsafe.Pointer(&set)))
	// Both buffers are passed as uintptrs, so nothing in the dataflow proves they are
	// still live for the duration of the call (WP5/13 discipline).
	runtime.KeepAlive(&mode)
	runtime.KeepAlive(&set)
	return r != 0
}
