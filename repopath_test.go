package main

import (
	"errors"
	"runtime"
	"testing"
)

func TestRepoPathProblem(t *testing.T) {
	// wantProblem: rejected on every platform.
	// windowsOnly: additionally rejected only when running on Windows.
	cases := []struct {
		path        string
		wantProblem bool
		windowsOnly bool
	}{
		// Traversal (rejected everywhere, both separators).
		{path: "../../x", wantProblem: true},
		{path: "a/../../b", wantProblem: true},
		{path: "a/../b", wantProblem: true},
		{path: `a\..\b`, wantProblem: true},
		// Rooted / absolute.
		{path: "/etc/passwd", wantProblem: true},
		{path: `\Windows\x`, wantProblem: true},
		// UNC (NetNTLMv2 leak on Windows).
		{path: `\\host\share\x`, wantProblem: true},
		// Windows drive prefixes (single letter + ':'), rejected everywhere.
		{path: "C:Windows/x", wantProblem: true},
		{path: "c:/x", wantProblem: true},
		{path: `C:\Windows\x`, wantProblem: true},
		// NUL byte.
		{path: "a/b\x00c", wantProblem: true},
		// Real HF repo style: two-or-more-letter prefix before ':' — must stay
		// valid on EVERY platform (POSIX-legal and common in the wild).
		{path: "v1.0:pytorch/model.bin"},
		// Look-alikes that must pass.
		{path: "a/..b"},
		{path: "a/...", windowsOnly: true}, // not a traversal; trailing dot is Windows-illegal
		{path: "数据/config.json"},
		{path: "models/gpt2/config.json"},
		// Windows-only rules: reserved device names (plain and name.ext form).
		{path: "nul.txt", windowsOnly: true},
		{path: "CON", windowsOnly: true},
		{path: "sub/COM1.log/data", windowsOnly: true},
		// Windows-only rules: trailing dot or space.
		{path: "dir./x", windowsOnly: true},
		{path: "name ", windowsOnly: true},
		// Windows-only rules: illegal characters.
		{path: "bad<name>.bin", windowsOnly: true},
		{path: "a/bad|name", windowsOnly: true},
		{path: `a/bad*name"q?`, windowsOnly: true},
	}
	for _, c := range cases {
		want := c.wantProblem || (c.windowsOnly && runtime.GOOS == "windows")
		err := repoPathProblem(c.path)
		if want && err == nil {
			t.Errorf("repoPathProblem(%q): expected rejection, got nil", c.path)
			continue
		}
		if !want && err != nil {
			t.Errorf("repoPathProblem(%q): expected acceptance, got %v", c.path, err)
			continue
		}
		if err != nil && !errors.Is(err, errUnsafePath) {
			t.Errorf("repoPathProblem(%q): error %v does not wrap errUnsafePath", c.path, err)
		}
	}
}

func TestFilterUnsafe(t *testing.T) {
	files := []manifestFile{
		{Path: "config.json", Size: 1},
		{Path: "../../escape.bin", Size: 2},
		{Path: "v1.0:pytorch/model.bin", Size: 3},
		{Path: "/etc/passwd", Size: 4},
	}
	kept, n, first := filterUnsafe(files)
	if n != 2 {
		t.Fatalf("skipped = %d, want 2", n)
	}
	if first != "../../escape.bin" {
		t.Errorf("first offender = %q, want %q", first, "../../escape.bin")
	}
	if len(kept) != 2 || kept[0].Path != "config.json" || kept[1].Path != "v1.0:pytorch/model.bin" {
		t.Errorf("unexpected kept entries: %+v", kept)
	}
}
