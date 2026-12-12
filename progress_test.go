package main

import (
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRateSinceExcludesResumedCredits(t *testing.T) {
	cases := []struct {
		name                           string
		now, resumed, prevNow, prevRes int64
		dt                             int64
		want                           int64
	}{
		// The resume bug scenario: doneBytes jumps 100 purely from credited resumed
		// bytes — speed must stay 0.
		{"credit-only jump", 100, 100, 0, 0, 1, 0},
		// Ordinary streaming counts fully.
		{"streaming", 50, 0, 0, 0, 1, 50},
		// Credit arriving mid-interval must not inflate speed.
		{"credit mid-interval", 200, 150, 100, 100, 1, 50},
		// Streaming plus credit in the same interval.
		{"stream plus credit", 300, 200, 100, 100, 2, 50}, // eff=50 over 2s
		// Nonsensical counters must not yield negative speed.
		{"negative guard", 50, 100, 100, 0, 1, 0},
		// Zero dt is normalized to 1s.
		{"zero dt", 100, 0, 0, 0, 0, 100},
	}
	for _, c := range cases {
		if got := rateSince(c.now, c.resumed, c.prevNow, c.prevRes, c.dt); got != c.want {
			t.Errorf("%s: rateSince(%d,%d,%d,%d,%d) = %d, want %d",
				c.name, c.now, c.resumed, c.prevNow, c.prevRes, c.dt, got, c.want)
		}
	}
}

// BUG-4: doneFile marks a file complete; it must not add the file size to the byte
// counter again, because those bytes were already credited as they arrived (addBytes)
// or before this run (credit / creditFile).
func TestDoneFileCountsFilesNotBytes(t *testing.T) {
	p := newProgress(2, 3000)
	p.credit(500)    // bytes a previous run had already written
	p.addBytes(2000) // this run's bytes, as they arrive
	p.doneFile(2500) // the file is complete; every one of those bytes is counted
	if got := p.doneBytes.Load(); got != 2500 {
		t.Errorf("doneBytes = %d, want 2500 (doneFile must not add the file size again)", got)
	}
	if got := p.doneFiles.Load(); got != 1 {
		t.Errorf("doneFiles = %d, want 1", got)
	}
	// The BUG-4 symptom: a completed file rendering more bytes than the whole pull.
	p2 := newProgress(1, 1000)
	p2.addBytes(1000)
	p2.doneFile(1000)
	if got := p2.doneBytes.Load(); got > p2.totalSize.Load() {
		t.Errorf("doneBytes = %d exceeds totalSize %d", got, p2.totalSize.Load())
	}
	// creditFile is a different thing: a file finished before this run, bytes and all.
	p3 := newProgress(1, 1000)
	p3.creditFile(1000)
	if got := p3.doneBytes.Load(); got != 1000 {
		t.Errorf("creditFile doneBytes = %d, want 1000", got)
	}
	if got := p3.doneFiles.Load(); got != 1 {
		t.Errorf("creditFile doneFiles = %d, want 1", got)
	}
	if got := p3.resumedBytes.Load(); got != 1000 {
		t.Errorf("creditFile resumedBytes = %d, want 1000", got)
	}
}

// WP3d: the live line says why nothing is moving while the workers are parked.
func TestPauseSuffix(t *testing.T) {
	cases := []struct {
		in   time.Duration
		want string
	}{
		{0, ""},
		{-time.Second, ""},
		{500 * time.Millisecond, " | paused 1s"}, // a pending pause is never "0s"
		{45 * time.Second, " | paused 45s"},
		{90 * time.Second, " | paused 90s"},
		{time.Minute + 300*time.Millisecond, " | paused 61s"}, // rounds up
	}
	for _, c := range cases {
		if got := pauseSuffix(c.in); got != c.want {
			t.Errorf("pauseSuffix(%v) = %q, want %q", c.in, got, c.want)
		}
	}
	// The downloader hands this to the renderer, so a paused run shows up in the line.
	p := newProgress(1, 1000)
	p.pausedFor = func() time.Duration { return 30 * time.Second }
	if got := pauseSuffix(p.pausedFor()); !strings.Contains(got, "paused 30s") {
		t.Errorf("pauseSuffix = %q, want it to mention paused 30s", got)
	}
}

// The rendered line itself: while pauseUntil is in the future it must say so, and when
// it is not, it must not.
func TestRenderShowsThePause(t *testing.T) {
	render := func(paused time.Duration) string {
		old := os.Stdout
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		p := newProgress(1, 1000)
		p.addBytes(500)
		p.pausedFor = func() time.Duration { return paused }
		os.Stdout = w
		p.render()
		w.Close()
		os.Stdout = old
		out, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	if got := render(42 * time.Second); !strings.Contains(got, "paused 42s") {
		t.Errorf("rendered line = %q, want it to show the 42 s pause", got)
	}
	if got := render(0); strings.Contains(got, "paused") {
		t.Errorf("rendered line = %q, must not mention a pause while running", got)
	}
}

// Finding 12: a size discovered at resolve time has to heal the run's totals, or the
// percentage, the ETA and the final summary keep quoting the listing's stale figure. The
// total is atomic because the worker that found the new size and the goroutine rendering
// the line are never the same one.
func TestAdjustTotalHealsTheRunTotals(t *testing.T) {
	p := newProgress(1, 3000)
	p.adjustTotal(2000) // the file is 2000 bytes bigger than the tree said
	if got := p.totalSize.Load(); got != 5000 {
		t.Errorf("totalSize = %d, want 5000", got)
	}
	p.adjustTotal(-1000)
	if got := p.totalSize.Load(); got != 4000 {
		t.Errorf("totalSize = %d, want 4000", got)
	}
	p.adjustTotal(-99999) // never below zero: a negative total renders as a negative bar
	if got := p.totalSize.Load(); got != 0 {
		t.Errorf("totalSize = %d, want 0", got)
	}
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.adjustTotal(10)
		}()
	}
	wg.Wait()
	if got := p.totalSize.Load(); got != 500 {
		t.Errorf("totalSize after 50 concurrent +10 = %d, want 500", got)
	}
	// render() reads the same value, so the healed total is what the user sees.
	p2 := newProgress(1, 1000)
	p2.adjustTotal(500)
	out := captureStdout(t, p2.render)
	if !strings.Contains(out, "1.50KB") {
		t.Errorf("rendered line = %q, want the healed 1.50KB total", out)
	}
	if strings.Contains(out, "paused 0s") {
		t.Errorf("rendered line = %q, must not show a zero pause", out)
	}
}
