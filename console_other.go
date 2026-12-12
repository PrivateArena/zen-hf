//go:build !windows

package main

// Nothing to enable outside Windows: a POSIX terminal either interprets ANSI or the tty
// probe in console.go already decided we are looking at a pipe. Returning true keeps
// colorDecision's Windows clause inert here.
func enableVirtualTerminal() bool { return true }
