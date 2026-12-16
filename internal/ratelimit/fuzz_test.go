package ratelimit

import (
	"testing"
	"time"
)

// Over any sequence of requests, a bucket never allows more than
// burst + rate × elapsed, and time going backwards never adds tokens.
func FuzzBucket(f *testing.F) {
	f.Add(2.0, uint8(3), []byte{0, 10, 200, 5, 0, 0, 255})
	f.Fuzz(func(t *testing.T, rate float64, burst uint8, steps []byte) {
		if rate <= 0 || rate > 1e6 || rate != rate {
			return
		}
		start := time.Unix(1_000_000, 0)
		b := NewBucket(rate, int(burst), start)
		now, latest, allowed := start, start, 0
		for i, s := range steps {
			d := time.Duration(s) * time.Millisecond
			if i%5 == 4 {
				now = now.Add(-d) // clocks can step backwards
			} else {
				now = now.Add(d)
			}
			if now.After(latest) {
				latest = now
			}
			if ok, wait := b.Allow(now); ok {
				allowed++
			} else if wait <= 0 {
				t.Fatalf("denied with a non-positive wait %v", wait)
			}
		}
		maxBurst := float64(max(int(burst), 1))
		limit := maxBurst + rate*latest.Sub(start).Seconds() + 1e-9
		if float64(allowed) > limit {
			t.Fatalf("allowed %d, limit %.3f (rate %v burst %d)", allowed, limit, rate, burst)
		}
	})
}
