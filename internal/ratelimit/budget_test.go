package ratelimit

import (
	"testing"
	"time"
)

func TestBudget(t *testing.T) {
	now := time.Date(2026, 12, 14, 22, 0, 0, 0, time.UTC)
	b := NewBudget(100)
	if over, _ := b.Exceeded(now); over {
		t.Fatal("fresh budget should not be exceeded")
	}
	b.Add(60, now)
	if over, _ := b.Exceeded(now); over {
		t.Fatal("60 of 100 used")
	}
	b.Add(50, now) // the request that crosses the limit is allowed to finish
	over, wait := b.Exceeded(now)
	if !over || wait != 2*time.Hour {
		t.Fatalf("got over=%v wait=%v, want true and 2h until UTC midnight", over, wait)
	}
	next := now.Add(2 * time.Hour)
	if over, _ := b.Exceeded(next); over || b.Used(next) != 0 {
		t.Fatal("budget should reset at UTC midnight")
	}
}

func TestBudgetUnlimited(t *testing.T) {
	b := NewBudget(0)
	b.Add(1e12, time.Now())
	if over, _ := b.Exceeded(time.Now()); over {
		t.Fatal("limit 0 means unlimited")
	}
}
