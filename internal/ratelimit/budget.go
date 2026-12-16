package ratelimit

import (
	"sync"
	"time"
)

// Budget caps the LLM tokens a client may use per UTC day. Usage is only
// known after a response, so the check happens before each request and the
// request that crosses the limit is allowed to finish.
type Budget struct {
	mu    sync.Mutex
	limit float64
	used  float64
	day   int64 // UTC day number that used belongs to
}

// NewBudget returns a budget of limit tokens per UTC day; limit <= 0 means unlimited.
func NewBudget(limit float64) *Budget { return &Budget{limit: limit} }

func dayOf(now time.Time) int64 { return now.Unix() / 86400 }

// roll resets the usage when a new UTC day has started. Callers hold mu.
func (b *Budget) roll(now time.Time) {
	if d := dayOf(now); d != b.day {
		b.day, b.used = d, 0
	}
}

// Limited reports whether the budget has a limit.
func (b *Budget) Limited() bool { return b.limit > 0 }

// Exceeded reports whether today's budget is used up and, if so, how long
// until it resets at the next UTC midnight.
func (b *Budget) Exceeded(now time.Time) (bool, time.Duration) {
	if b.limit <= 0 {
		return false, 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.roll(now)
	if b.used < b.limit {
		return false, 0
	}
	reset := time.Unix((dayOf(now)+1)*86400, 0)
	return true, reset.Sub(now)
}

// Add records n tokens used at now.
func (b *Budget) Add(n float64, now time.Time) {
	b.mu.Lock()
	b.roll(now)
	b.used += n
	b.mu.Unlock()
}

// Used returns the tokens used so far today.
func (b *Budget) Used(now time.Time) float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.roll(now)
	return b.used
}
