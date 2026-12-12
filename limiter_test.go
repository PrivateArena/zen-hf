package main

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// chunkReader is an io.Reader that hands out fixed-size chunks until exhausted.
type chunkReader struct {
	left  int64
	chunk int
}

func (r *chunkReader) Read(p []byte) (int, error) {
	if r.left <= 0 {
		return 0, io.EOF
	}
	if len(p) > r.chunk {
		p = p[:r.chunk]
	}
	n := min(int64(len(p)), r.left)
	for i := range p[:n] {
		p[i] = 'x'
	}
	r.left -= n
	return int(n), nil
}

func TestLimiterThrottles(t *testing.T) {
	// 1MB/s cap over 1.5MB: the 256KB burst is free, so expect >= (1.5M-256K)/1M ≈ 1.24s.
	lim := newLimiter(1_000_000)
	r := &limitedReader{r: &chunkReader{left: 1_500_000, chunk: readChunk}, lim: lim, ctx: context.Background()}
	start := time.Now()
	n, err := io.Copy(io.Discard, r)
	elapsed := time.Since(start)
	if err != nil || n != 1_500_000 {
		t.Fatalf("copied %d bytes, err %v", n, err)
	}
	if elapsed < 1_000*time.Millisecond {
		t.Fatalf("throttle too fast: %v for 1.5MB at 1MB/s", elapsed)
	}
	if elapsed > 4*time.Second {
		t.Fatalf("throttle too slow: %v for 1.5MB at 1MB/s", elapsed)
	}
}

func TestLimiterConcurrentSharesOneBudget(t *testing.T) {
	// Four readers over 2MB total on a 2MB/s cap must still take >= ~0.9s (minus burst).
	lim := newLimiter(2_000_000)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := &limitedReader{r: &chunkReader{left: 512_000, chunk: readChunk}, lim: lim, ctx: context.Background()}
			if _, err := io.Copy(io.Discard, r); err != nil {
				t.Errorf("read: %v", err)
			}
		}()
	}
	start := time.Now()
	wg.Wait()
	elapsed := time.Since(start)
	if elapsed < 600*time.Millisecond {
		t.Fatalf("concurrent throttle too fast: %v for 2MB at 2MB/s", elapsed)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("concurrent throttle too slow: %v", elapsed)
	}
}

func TestLimiterUnlimited(t *testing.T) {
	lim := newLimiter(0)
	done := make(chan struct{})
	go func() {
		_ = lim.Wait(context.Background(), 1<<30) // would block forever if rate applied
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("unlimited limiter blocked")
	}
}

func TestLimiterWaitRespectsContext(t *testing.T) {
	lim := newLimiter(100) // very slow: any real consumption blocks
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := lim.Wait(ctx, 1<<20); err == nil {
		t.Fatal("expected context error")
	}
}

// blockingReader never returns data: the network equivalent of a connection that went quiet.
type blockingReader struct{ release <-chan struct{} }

func (r blockingReader) Read(p []byte) (int, error) {
	<-r.release
	return 0, io.EOF
}

// Finding 10: the stall watchdog must measure the *socket*, not the clock. A rate-limiter
// wait is our own deliberate pacing, and counting it meant that below roughly 1.1 KB/s
// every 32 KiB read cost more than the 30 s timeout, so each read tripped errStall and the
// engine re-opened a request in a loop instead of downloading.
func TestLimiterWaitIsNotAStalledConnection(t *testing.T) {
	var fired atomic.Bool
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// A 20 ms idle window, so the limiter wait below is ~10x longer than the watchdog allows.
	watch := newStallWatchdog(20*time.Millisecond, func() { fired.Store(true); cancel() })
	defer watch.stop()
	// A limiter that owes the reader ~205 ms for one read: an empty 4 KiB bucket at 10 KB/s.
	lim := &limiter{rate: 10_000, burst: 4096, tokens: 0, last: time.Now()}
	r := &limitedReader{r: &chunkReader{left: 2048, chunk: 2048}, lim: lim, ctx: ctx, watch: watch}
	buf := make([]byte, 2048)
	start := time.Now()
	n, err := r.Read(buf)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Read: %v (after %v)", err, elapsed)
	}
	if n != 2048 {
		t.Fatalf("Read = %d bytes, want 2048", n)
	}
	if elapsed < 100*time.Millisecond {
		t.Fatalf("the limiter never throttled this read (%v): the test would prove nothing", elapsed)
	}
	if fired.Load() {
		t.Error("the stall watchdog fired while the limiter was pacing the read, not while the network was idle")
	}
	// ... and it is re-armed for the next read: a quiet socket still trips.
	time.Sleep(80 * time.Millisecond)
	if !fired.Load() {
		t.Error("the watchdog stayed disarmed after the limiter wait: real stalls would never be caught")
	}
}

// The watchdog itself: an idle read is cancelled, and a stopped watchdog stays stopped.
func TestStallWatchdogCatchesAnIdleRead(t *testing.T) {
	var calls atomic.Int64
	release := make(chan struct{})
	fired := make(chan struct{})
	watch := newStallWatchdog(20*time.Millisecond, func() {
		if calls.Add(1) == 1 {
			close(fired)
		}
	})
	defer watch.stop()
	r := &limitedReader{r: blockingReader{release: release}, lim: newLimiter(0), ctx: context.Background(), watch: watch}
	done := make(chan struct{})
	go func() {
		_, _ = r.Read(make([]byte, 10))
		close(done)
	}()
	select {
	case <-fired:
	case <-time.After(2 * time.Second):
		t.Fatal("an idle read never tripped the watchdog")
	}
	close(release)
	<-done
	// Once the stream is over the timer must not come back, or a finished request would
	// cancel whatever reuses the context next.
	watch.stop()
	watch.reset()
	watch.unmeasured(func() {})
	time.Sleep(80 * time.Millisecond)
	if got := calls.Load(); got != 1 {
		t.Errorf("a stopped watchdog fired %d times, want 1", got)
	}
}

// WP4/D1: the bucket holds 256 KiB, so a caller asking for a gigabyte used to be a
// guarantee that the refill would never reach it — Wait looped forever (unreachable today,
// because reads are capped at readChunk, but a future caller must not be able to hang the
// throttle). Any n now has to come back, charged in burst-sized slices.
func TestLimiterWaitServesMoreThanTheBucket(t *testing.T) {
	// 4 GiB/s against a 1 GiB request: about a quarter of a second of honest waiting.
	lim := newLimiter(4 << 30)
	done := make(chan error, 1)
	go func() { done <- lim.Wait(context.Background(), 1<<30) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Wait: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Wait(1 GiB) did not return: a request larger than the bucket still hangs")
	}
	// The bytes were charged, not waved through: a second huge request must still cost.
	start := time.Now()
	if err := lim.Wait(context.Background(), 4<<30); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 500*time.Millisecond {
		t.Errorf("4 GiB at 4 GiB/s returned in %v: the charge was skipped", elapsed)
	}
}

// The same shape through the cancellation path: a wait that can never finish in time still
// honours the context instead of spinning.
func TestLimiterWaitLargeRequestHonoursContext(t *testing.T) {
	lim := newLimiter(1) // 1 byte/s: 1 GiB would take ~34 years
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := lim.Wait(ctx, 1<<30)
	if err == nil {
		t.Fatal("expected the deadline to win")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("Wait noticed the cancellation only after %v", elapsed)
	}
}
