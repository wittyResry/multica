package scheduler

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunScopesConcurrentlyRespectsBoundAndProcessesAll(t *testing.T) {
	const totalScopes = 250
	const maxWorkers = 12

	scopes := make([]Scope, totalScopes)
	for i := 0; i < totalScopes; i++ {
		scopes[i] = Scope{Kind: "autopilot", ID: fmt.Sprintf("trigger-%03d", i)}
	}

	var active atomic.Int32
	var peak atomic.Int32
	var processed atomic.Int32

	runScopesConcurrently(context.Background(), scopes, maxWorkers, 2*time.Millisecond, func(sc Scope) {
		cur := active.Add(1)
		for {
			prev := peak.Load()
			if cur <= prev || peak.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(1 * time.Millisecond)
		active.Add(-1)
		processed.Add(1)
	})

	if got := processed.Load(); got != totalScopes {
		t.Fatalf("processed = %d, want %d", got, totalScopes)
	}
	if p := peak.Load(); p > maxWorkers {
		t.Fatalf("peak concurrency = %d exceeded bound %d", p, maxWorkers)
	}
	if p := peak.Load(); p < 2 {
		t.Fatalf("expected parallel execution, peak was only %d", p)
	}
}

func TestRunScopesConcurrentlyHonorsCancel(t *testing.T) {
	scopes := make([]Scope, 100)
	for i := range scopes {
		scopes[i] = Scope{Kind: "autopilot", ID: fmt.Sprintf("t-%d", i)}
	}

	ctx, cancel := context.WithCancel(context.Background())
	var started atomic.Int32
	runScopesConcurrently(ctx, scopes, 4, 0, func(sc Scope) {
		if started.Add(1) >= 4 {
			cancel()
		}
		time.Sleep(10 * time.Millisecond)
	})

	if got := started.Load(); got >= 50 {
		t.Fatalf("expected cancellation to stop remaining scopes, but %d ran", got)
	}
}

func TestDeterministicScopeJitter(t *testing.T) {
	s := Scope{Kind: "autopilot", ID: "trigger-42"}
	d1 := deterministicScopeJitter(s, 5*time.Second)
	d2 := deterministicScopeJitter(s, 5*time.Second)
	if d1 != d2 {
		t.Fatalf("jitter not deterministic: %v != %v", d1, d2)
	}
	if d1 < 0 || d1 >= 5*time.Second {
		t.Fatalf("jitter out of range: %v", d1)
	}
	if z := deterministicScopeJitter(s, 0); z != 0 {
		t.Fatalf("expected 0 jitter when max=0, got %v", z)
	}
}
