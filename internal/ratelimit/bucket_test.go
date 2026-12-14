package ratelimit

import (
	"testing"
	"time"
)

func TestBurstThenDeny(t *testing.T) {
	now := time.Unix(0, 0)
	b := NewBucket(1, 3, now)
	for i := 0; i < 3; i++ {
		if ok, _ := b.Allow(now); !ok {
			t.Fatalf("request %d within burst was denied", i)
		}
	}
	ok, wait := b.Allow(now)
	if ok {
		t.Fatal("4th request should be denied")
	}
	if wait != time.Second {
		t.Fatalf("expected 1s wait at 1 rps, got %v", wait)
	}
}

func TestRefillOverTime(t *testing.T) {
	now := time.Unix(0, 0)
	b := NewBucket(2, 1, now) // 2 tokens/sec, burst 1
	b.Allow(now)
	if ok, _ := b.Allow(now.Add(250 * time.Millisecond)); ok {
		t.Fatal("only half a token should have refilled")
	}
	if ok, _ := b.Allow(now.Add(500 * time.Millisecond)); !ok {
		t.Fatal("a full token should have refilled after 500ms")
	}
}

func TestRefillCapsAtBurst(t *testing.T) {
	now := time.Unix(0, 0)
	b := NewBucket(10, 2, now)
	later := now.Add(time.Hour)
	allowed := 0
	for i := 0; i < 5; i++ {
		if ok, _ := b.Allow(later); ok {
			allowed++
		}
	}
	if allowed != 2 {
		t.Fatalf("idle time must not bank more than burst; allowed %d", allowed)
	}
}

func TestUnlimited(t *testing.T) {
	b := NewBucket(0, 1, time.Now())
	for i := 0; i < 1000; i++ {
		if ok, _ := b.Allow(time.Now()); !ok {
			t.Fatal("rate 0 should mean unlimited")
		}
	}
}
