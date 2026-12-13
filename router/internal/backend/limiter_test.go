package backend

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestLimiterBounds(t *testing.T) {
	l := NewLimiter(2, 1)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := l.Acquire(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// Third request waits in the queue.
	got := make(chan error, 1)
	go func() { got <- l.Acquire(ctx) }()
	eventually(t, "one queued", func() bool { return l.Queued() == 1 })

	// Fourth is refused at once.
	if err := l.Acquire(ctx); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("err = %v, want ErrQueueFull", err)
	}

	l.Release() // hands the slot to the waiter
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	if l.Inflight() != 2 || l.Queued() != 0 {
		t.Fatalf("inflight=%d queued=%d, want 2/0", l.Inflight(), l.Queued())
	}
	l.Release()
	l.Release()
	if l.Inflight() != 0 {
		t.Fatalf("inflight = %d", l.Inflight())
	}
}

func TestLimiterFIFO(t *testing.T) {
	l := NewLimiter(1, 10)
	ctx := context.Background()
	l.Acquire(ctx)

	var mu sync.Mutex
	var order []int
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l.Acquire(ctx)
			mu.Lock()
			order = append(order, i)
			mu.Unlock()
			l.Release()
		}()
		// Make sure goroutine i is queued before i+1.
		eventually(t, "queued", func() bool { return l.Queued() == i+1 })
	}
	l.Release()
	wg.Wait()
	for i, v := range order {
		if v != i {
			t.Fatalf("served in order %v, want FIFO", order)
		}
	}
}

func TestLimiterCancelWhileQueued(t *testing.T) {
	l := NewLimiter(1, 5)
	l.Acquire(context.Background())

	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan error, 1)
	go func() { got <- l.Acquire(ctx) }()
	eventually(t, "queued", func() bool { return l.Queued() == 1 })
	cancel()
	if err := <-got; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if l.Queued() != 0 {
		t.Fatal("cancelled waiter still in queue")
	}
	l.Release()
	if l.Inflight() != 0 {
		t.Fatalf("slot leaked: inflight = %d", l.Inflight())
	}
}

// TestLimiterCancelRace hammers the case where a waiter's context ends at
// the same time as Release hands it the slot. No slot may leak.
func TestLimiterCancelRace(t *testing.T) {
	l := NewLimiter(2, 50)
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(i%5)*100*time.Microsecond)
			defer cancel()
			if l.Acquire(ctx) == nil {
				time.Sleep(50 * time.Microsecond)
				l.Release()
			}
		}()
	}
	wg.Wait()
	if l.Inflight() != 0 || l.Queued() != 0 {
		t.Fatalf("after all done: inflight=%d queued=%d", l.Inflight(), l.Queued())
	}
}
