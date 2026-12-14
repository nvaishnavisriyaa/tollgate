// Package ratelimit implements a token bucket per client.
package ratelimit

import (
	"sync"
	"time"
)

// Bucket holds up to burst tokens and refills at rate tokens/second.
// Each request costs one token. Every client gets its own bucket with its
// own mutex, so clients never contend with each other.
type Bucket struct {
	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
}

// NewBucket returns a full bucket. rate <= 0 means unlimited.
func NewBucket(rate float64, burst int, now time.Time) *Bucket {
	if burst < 1 {
		burst = 1
	}
	return &Bucket{rate: rate, burst: float64(burst), tokens: float64(burst), last: now}
}

// Allow takes one token if available. When denied it returns how long until
// the next token arrives, which the gateway sends back as Retry-After.
func (b *Bucket) Allow(now time.Time) (bool, time.Duration) {
	if b.rate <= 0 {
		return true, 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	// Refill lazily based on elapsed time: no background goroutine needed.
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens = min(b.burst, b.tokens+elapsed*b.rate)
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	wait := time.Duration((1 - b.tokens) / b.rate * float64(time.Second))
	return false, wait
}
