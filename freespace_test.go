package main

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestFreeBytesSmoke(t *testing.T) {
	dir := t.TempDir()
	free, ok := freeBytes(dir)
	if !ok {
		t.Skipf("freeBytes is not implemented for %s", runtime.GOOS)
	}
	const eib = int64(1) << 60
	if free <= 0 || free >= eib {
		t.Fatalf("implausible free space on %s: %d bytes", dir, free)
	}
}

func TestFreeBytesMissingDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "not", "created", "yet")
	free, ok := freeBytes(dir)
	if !ok {
		t.Skipf("freeBytes is not implemented for %s", runtime.GOOS)
	}
	if free <= 0 {
		t.Fatalf("walking up to an existing ancestor failed: %d bytes", free)
	}
}

func TestExistingAncestor(t *testing.T) {
	tmp := t.TempDir()
	deep := filepath.Join(tmp, "a", "b", "c")
	got := existingAncestor(deep)
	if got != tmp && !strings.HasPrefix(deep, got) {
		t.Errorf("existingAncestor(%q) = %q, want %q or one of its ancestors", deep, got, tmp)
	}
	if got := existingAncestor(tmp); got != tmp {
		t.Errorf("existingAncestor of an existing dir = %q, want %q", got, tmp)
	}
}

func TestFreeSpacePolicy(t *testing.T) {
	const gib = int64(1) << 30
	cases := []struct {
		name        string
		free        int64
		needed      int64
		largestSize int64
		largestPath string
		wantMsg     bool
		wantAbort   bool
		wantSub     string
	}{
		{"plenty of room", 500 * gib, 10 * gib, 5 * gib, "model.safetensors", false, false, ""},
		{"nothing pending", gib, 0, 0, "", false, false, ""},
		{"inside the margin", 10 * gib, 9_500 * mib, 5 * gib, "model.safetensors", true, false, "low on free space"},
		{"exactly needed plus margin", 11 * gib, 10 * gib, 5 * gib, "a.bin", false, false, ""},
		{"largest file does not fit", 4 * gib, 3 * gib, 5 * gib, "big/model.bin", true, true, "big/model.bin"},
		{"largest file exactly fits", 5 * gib, 5 * gib, 5 * gib, "a.bin", true, false, "low on free space"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			msg, abort := freeSpacePolicy(c.free, c.needed, c.largestSize, c.largestPath)
			if abort != c.wantAbort {
				t.Errorf("abort = %v, want %v (msg %q)", abort, c.wantAbort, msg)
			}
			if (msg != "") != c.wantMsg {
				t.Fatalf("msg = %q, want a message: %v", msg, c.wantMsg)
			}
			if c.wantSub != "" && !strings.Contains(msg, c.wantSub) {
				t.Errorf("msg %q does not mention %q", msg, c.wantSub)
			}
		})
	}
}

const mib = int64(1) << 20

func TestFreeSpacePolicyMentionsSparse(t *testing.T) {
	msg, abort := freeSpacePolicy(1<<30, 3<<30, 3<<30, "big.bin")
	if !abort {
		t.Fatalf("a file larger than the free space must abort, msg: %q", msg)
	}
	for _, want := range []string{"big.bin", "sparse", "pre-allocated", "3.22GB", "1.07GB"} {
		if !strings.Contains(msg, want) {
			t.Errorf("abort message missing %q: %s", want, msg)
		}
	}
}
