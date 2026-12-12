package main

// Token-bucket rate limiter: one instance shared by every segment reader caps the TOTAL
// download speed across all connections and files (aria2 --max-overall-download-limit
// semantics). Standard library only.

import (
	"context"
	"io"
	"math"
	"sync"
	"time"
)

type limiter struct {
	rate   float64 // bytes per second; <= 0 means unlimited
	burst  float64 // bucket capacity in bytes
	tokens float64
	last   time.Time
	mu     sync.Mutex
}

func newLimiter(bytesPerSec int64) *limiter {
	if bytesPerSec <= 0 {
		return &limiter{rate: -1, burst: 256 << 10, tokens: 256 << 10, last: time.Now()}
	}
	return &limiter{
		rate:   float64(bytesPerSec),
		burst:  256 << 10,
		tokens: 256 << 10,
		last:   time.Now(),
	}
}

// Wait blocks until n bytes may be consumed, or ctx is cancelled. Any n is serviceable:
// the bucket holds at most `burst` bytes, so a request larger than that is charged in
// burst-sized slices rather than waiting for a level the refill is clamped below and can
// never reach.
//
// That clamp is why the previous shape of this function was a hang waiting to happen: a
// caller asking for more than `burst` would loop forever, because `tokens` can never grow
// to `n`. Today every read is capped at readChunk (32 KiB) against a 256 KiB burst, so it
// is unreachable — but the next caller (a bigger copy buffer, a whole-file charge) must
// not be able to wedge the throttle, and the rate math is identical either way.
func (l *limiter) Wait(ctx context.Context, n int64) error {
	if l == nil || l.rate <= 0 {
		return nil
	}
	l.mu.Lock()
	step := l.burst
	l.mu.Unlock()
	if step <= 0 {
		step = float64(readChunk)
	}
	left := float64(n)
	for left > 0 {
		want := min(left, step)
		if err := l.waitTokens(ctx, want); err != nil {
			return err
		}
		left -= want
	}
	return nil
}

// waitTokens is the token bucket itself: sleep until `fn` bytes are in the bucket, then
// take them. `fn` must never exceed the burst, which is Wait's job to guarantee.
func (l *limiter) waitTokens(ctx context.Context, fn float64) error {
	for {
		l.mu.Lock()
		now := time.Now()
		l.tokens = math.Min(l.burst, l.tokens+now.Sub(l.last).Seconds()*l.rate)
		l.last = now
		if l.tokens >= fn {
			l.tokens -= fn
			l.mu.Unlock()
			return nil
		}
		need := time.Duration((fn - l.tokens) / l.rate * float64(time.Second))
		l.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(need):
		}
	}
}

// limitedReader wraps a body reader so reads are charged to the limiter in small chunks,
// keeping the throttle smooth without per-byte overhead.
type limitedReader struct {
	r   io.Reader
	lim *limiter
	ctx context.Context
	// watch is the stream's stall watchdog. Waiting for tokens is our own pacing, not an
	// idle connection, so the limiter wait runs with the watchdog disarmed (WP5/10); a nil
	// watch (tests, unlimited streams) simply means nobody is timing the reads.
	watch *stallWatchdog
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.lim != nil && len(p) > readChunk {
		p = p[:readChunk]
	}
	n, err := l.r.Read(p)
	if n > 0 && l.lim != nil {
		// The bytes are already in hand: disarm the stall watchdog for the duration of the
		// limiter wait and re-arm it afterwards, so the timeout measures the socket's
		// idleness and never our own throttling (WP5/10).
		if werr := l.waitTokens(int64(n)); werr != nil {
			return n, werr
		}
	}
	return n, err
}

// waitTokens blocks until n bytes may be consumed, with the stall watchdog disarmed.
func (l *limitedReader) waitTokens(n int64) error {
	var err error
	l.watch.unmeasured(func() { err = l.lim.Wait(l.ctx, n) })
	return err
}
