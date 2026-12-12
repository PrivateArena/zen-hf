package main

// Progress monitor: one in-place status line rendered once per second from atomic
// counters fed by the download workers (no disk scanning).

import (
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

type progress struct {
	totalFiles int64
	// totalSize is atomic because patchSize can heal it while the renderer is reading it
	// (WP5/12): an upstream size change is discovered by a worker, rendered by the monitor
	// goroutine.
	totalSize    atomic.Int64
	doneFiles    atomic.Int64
	doneBytes    atomic.Int64
	resumedBytes atomic.Int64 // bytes already on disk from earlier runs; excluded from speed
	prevBytes    atomic.Int64
	prevResumed  atomic.Int64
	prevTime     atomic.Int64
	// pausedFor reports how long the workers are still parked on a server-imposed
	// pause (429/5xx Retry-After). Set by the downloader; nil means "never paused".
	pausedFor func() time.Duration
	stop      chan struct{}
	stopOnce  sync.Once
	wg        sync.WaitGroup
}

func newProgress(totalFiles, totalSize int64) *progress {
	p := &progress{
		totalFiles: totalFiles,
		stop:       make(chan struct{}),
	}
	p.totalSize.Store(totalSize)
	return p
}

// adjustTotal moves the run's byte total by delta (which may be negative), never below
// zero. It is how a size discovered at resolve time reaches the percentage, the ETA and
// the final summary (WP5/12) instead of leaving them quoting the listing's stale figure.
func (p *progress) adjustTotal(delta int64) {
	for {
		old := p.totalSize.Load()
		nv := old + delta
		if nv < 0 {
			nv = 0
		}
		if p.totalSize.CompareAndSwap(old, nv) {
			return
		}
	}
}

func (p *progress) start() {
	p.prevTime.Store(time.Now().Unix())
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-p.stop:
				return
			case <-ticker.C:
				p.render()
			}
		}
	}()
}

func (p *progress) stopMonitor() {
	p.stopOnce.Do(func() { close(p.stop) })
	p.wg.Wait()
	fmt.Print(clearLine()) // clear the live line; the final status takes its spot
}

// doneFile credits a fully completed file (written by this run). It counts the FILE
// only: its bytes were already credited as they arrived (addBytes), or before this
// run (credit / creditFile). Adding the size here as well counted every file twice
// in the byte counter — BUG-4, observed live as "8.34MB/5.31MB".
func (p *progress) doneFile(size int64) {
	_ = size // bytes are accounted incrementally; only the file count moves here
	p.doneFiles.Add(1)
}

// creditFile credits a file that was already complete before this run started.
func (p *progress) creditFile(size int64) {
	p.doneFiles.Add(1)
	p.doneBytes.Add(size)
	p.resumedBytes.Add(size)
}

// credit records already-on-disk bytes from a resumed segment; they count toward
// progress but never toward speed.
func (p *progress) credit(n int64) {
	p.doneBytes.Add(n)
	p.resumedBytes.Add(n)
}

// addBytes credits bytes written by this run.
func (p *progress) addBytes(n int64) {
	p.doneBytes.Add(n)
}

// undone takes bytes back out of the counters when the attempt that produced them is
// thrown away (WP6/3). A checksum mismatch discards the .part and its bookkeeping, so
// neither the bytes this run transferred for it nor the resumed prefix it was built on
// were ever progress — leaving them credited could put doneBytes at twice the size of the
// file, which shows in the percentage, the ETA and the final summary line.
func (p *progress) undone(bytes, resumed int64) {
	p.doneBytes.Add(-bytes)
	if resumed > 0 {
		p.resumedBytes.Add(-resumed)
	}
}

// rateSince returns bytes/sec written by this run, excluding resumed bytes credited
// at startup (otherwise a resume would show a fake throughput spike).
func rateSince(now, resumed, prevNow, prevResumed, dt int64) int64 {
	if dt < 1 {
		dt = 1
	}
	eff := (now - resumed) - (prevNow - prevResumed)
	if eff < 0 {
		eff = 0
	}
	return eff / dt
}

func (p *progress) render() {
	now := p.doneBytes.Load()
	resumed := p.resumedBytes.Load()
	nowT := time.Now().Unix()
	dt := nowT - p.prevTime.Swap(nowT)
	sp := rateSince(now, resumed, p.prevBytes.Swap(now), p.prevResumed.Swap(resumed), dt)
	pct := int64(0)
	total := p.totalSize.Load()
	if total > 0 {
		pct = now * 100 / total
		if pct > 100 {
			pct = 100
		}
	}
	// ETA only once speed is meaningful; clamp absurd early estimates to keep it tidy.
	eta := "--:--"
	if remain := total - now; sp > 0 && remain > 0 {
		if e := remain / sp; e < 360000 {
			eta = fmt.Sprintf("%02d:%02d", e/60, e%60)
		}
	}
	// While the workers are parked on a server pause the line would otherwise look
	// exactly like a stalled download, so say what it is (WP3d).
	pause := ""
	if p.pausedFor != nil {
		pause = pauseSuffix(p.pausedFor())
	}
	fmt.Printf("%s%s[%3d%%]%s %*d/%d files | %9s/%9s | %9s/s | ETA %s%s",
		clearLine(), colorGreen, pct, colorNC,
		len(strconv.FormatInt(p.totalFiles, 10)), p.doneFiles.Load(), p.totalFiles,
		human(now), human(total), human(sp), eta, pause)
}

// pauseSuffix renders the progress-line tail for a remaining pause: nothing while
// the workers run, "| paused 45s" while they wait. Sub-second waits still show 1s
// so a pause is never announced as "paused 0s".
func pauseSuffix(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	s := int64(d / time.Second)
	if d%time.Second > 0 {
		s++ // round up: the wait is not over until it really is, and 1s beats "paused 0s"
	}
	return fmt.Sprintf(" | paused %ds", s)
}
