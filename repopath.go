package main

// Repo-path safety: reject paths that must never be materialized under localDir.
// Semantics mirror huggingface_hub's _validate_relative_filename
// (_local_folder.py:196-228): the POSIX rules (dot-dot traversal, rooted paths,
// drive prefixes, NUL) are evaluated on *every* platform, so a repo pulled on
// Linux cannot become an escape when the directory is later opened on Windows.
// The rules that would be over-strict on POSIX names (reserved device names,
// trailing dot/space, illegal characters) apply only when running on Windows.

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
)

// errUnsafePath marks the errors returned by repoPathProblem (and surfaced by
// finalPath) for a repo path that must not be written to disk.
var errUnsafePath = errors.New("unsafe repository path")

// windowsReservedNames are the device names Windows rejects in file names,
// case-insensitively, in the plain and name.ext form.
var windowsReservedNames = func() map[string]bool {
	m := map[string]bool{"CON": true, "PRN": true, "AUX": true, "NUL": true}
	for i := 1; i <= 9; i++ {
		m[fmt.Sprintf("COM%d", i)] = true
		m[fmt.Sprintf("LPT%d", i)] = true
	}
	return m
}()

// repoPathProblem returns a non-nil error (wrapping errUnsafePath) when rel — a
// path as listed by the repo tree API, '/'- or '\' separated — must not be
// created under the download directory.
func repoPathProblem(rel string) error {
	if strings.IndexByte(rel, 0) >= 0 {
		return fmt.Errorf("%w %q: contains a NUL byte", errUnsafePath, rel)
	}
	// Rooted under either OS's rules. A leading '\' that is not a UNC pair is
	// still drive-rooted on Windows ("\\x" resolves against the current drive).
	if strings.HasPrefix(rel, `\`) {
		if strings.HasPrefix(rel, `\\`) {
			// UNC: on Windows, resolving this makes the client authenticate to
			// the attacker's SMB server, leaking a NetNTLMv2 hash.
			return fmt.Errorf("%w %q: UNC path", errUnsafePath, rel)
		}
		return fmt.Errorf("%w %q: rooted path", errUnsafePath, rel)
	}
	if strings.HasPrefix(rel, `/`) {
		return fmt.Errorf("%w %q: rooted path", errUnsafePath, rel)
	}
	for _, seg := range strings.FieldsFunc(rel, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return fmt.Errorf("%w %q: '..' path segment", errUnsafePath, rel)
		}
		if isDrivePrefix(seg) {
			return fmt.Errorf("%w %q: Windows drive prefix %q", errUnsafePath, rel, seg[:2])
		}
		if runtime.GOOS == "windows" {
			if isWindowsDeviceName(seg) {
				return fmt.Errorf("%w %q: reserved Windows device name %q", errUnsafePath, rel, seg)
			}
			if c := seg[len(seg)-1]; c == '.' || c == ' ' {
				return fmt.Errorf("%w %q: segment %q ends in dot or space", errUnsafePath, rel, seg)
			}
			if i := strings.IndexAny(seg, `<>"|?*`); i >= 0 {
				return fmt.Errorf("%w %q: illegal character %q in segment %q", errUnsafePath, rel, string(seg[i]), seg)
			}
			// ':' deliberately not rejected here: its drive-prefix form
			// ("C:foo") is rejected unconditionally above, and real HF repos
			// use multi-character prefixes before a colon
			// ("v1.0:pytorch/model.bin"), which must stay valid on every
			// platform (PLAN_GAP_FIXES WP1/1a).
		}
	}
	return nil
}

// isDrivePrefix reports whether seg starts with a single ASCII letter followed
// by ':' (the "C:" in C:foo / C:/x). Two-or-more-letter prefixes like the real
// repo directory "v1.0:pytorch" are NOT drives and must pass.
func isDrivePrefix(seg string) bool {
	if len(seg) < 2 || seg[1] != ':' {
		return false
	}
	c := seg[0]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// isWindowsDeviceName reports whether seg is reserved ("NUL") or reserved with
// an extension ("NUL.txt", case-insensitive, name.ext form).
func isWindowsDeviceName(seg string) bool {
	name := seg
	if i := strings.IndexByte(name, '.'); i >= 0 {
		name = name[:i]
	}
	return windowsReservedNames[strings.ToUpper(name)]
}
