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
		if err := acq(l, ctx); err != nil {
			t.Fatal(err)
		}
	}
	// Third request waits in the queue.
	got := make(chan error, 1)
	go func() { got <- acq(l, ctx) }()
	eventually(t, "one queued", func() bool { return l.Queued() == 1 })

	// Fourth is refused at once.
	if err := acq(l, ctx); !errors.Is(err, ErrQueueFull) {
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
	acq(l, ctx)

	var mu sync.Mutex
	var order []int
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			acq(l, ctx)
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
	acq(l, context.Background())

	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan error, 1)
	go func() { got <- acq(l, ctx) }()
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
			if acq(l, ctx) == nil {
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

func TestLimiterCloseWakesWaiters(t *testing.T) {
	l := NewLimiter(1, 5)
	ctx := context.Background()
	acq(l, ctx) // the running request

	errs := make(chan error, 3)
	for i := 0; i < 3; i++ {
		go func() { errs <- acq(l, ctx) }()
	}
	eventually(t, "3 queued", func() bool { return l.Queued() == 3 })

	l.Close()
	for i := 0; i < 3; i++ {
		if err := <-errs; !errors.Is(err, ErrBackendGone) {
			t.Fatalf("waiter got %v, want ErrBackendGone", err)
		}
	}
	if l.Inflight() != 1 || l.Queued() != 0 {
		t.Fatalf("inflight=%d queued=%d, want the running request untouched", l.Inflight(), l.Queued())
	}
	if err := acq(l, ctx); !errors.Is(err, ErrBackendGone) {
		t.Fatalf("Acquire on a closed limiter = %v", err)
	}
	l.Release() // the running request finishes normally
	l.Open()
	if err := acq(l, ctx); err != nil {
		t.Fatalf("Acquire after Open = %v", err)
	}
	l.Release()
	if l.Inflight() != 0 {
		t.Fatalf("inflight = %d", l.Inflight())
	}
}

// TestLimiterCloseRace runs Close/Open, Release and cancellations at the
// same time. Every slot must come back: a waiter woken by Release owns a
// slot, a waiter woken by Close owns none, and a waiter whose context ends
// at the same moment must tell the two apart.
func TestLimiterCloseRace(t *testing.T) {
	l := NewLimiter(2, 50)
	stop := make(chan struct{})
	var toggler sync.WaitGroup
	toggler.Add(1)
	go func() {
		defer toggler.Done()
		for {
			select {
			case <-stop:
				l.Open()
				return
			default:
			}
			l.Close()
			time.Sleep(20 * time.Microsecond)
			l.Open()
			time.Sleep(20 * time.Microsecond)
		}
	}()

	var wg sync.WaitGroup
	for i := 0; i < 400; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(i%7)*50*time.Microsecond)
			defer cancel()
			if acq(l, ctx) == nil {
				time.Sleep(30 * time.Microsecond)
				l.Release()
			}
		}()
	}
	wg.Wait()
	close(stop)
	toggler.Wait()
	if l.Inflight() != 0 || l.Queued() != 0 {
		t.Fatalf("after all done: inflight=%d queued=%d", l.Inflight(), l.Queued())
	}
}

// acq is Acquire for tests that use one limiter: the slot is always on l.
func acq(l *Limiter, ctx context.Context) error {
	_, err := l.Acquire(ctx)
	return err
}
