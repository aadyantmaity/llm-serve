package backend

import (
	"container/list"
	"context"
	"errors"
	"sync"
)

// ErrQueueFull is returned by Acquire when the backend has no free slot and
// its wait queue is full.
var ErrQueueFull = errors.New("backend queue is full")

// ErrBackendGone is returned by Acquire when the backend leaves the routing
// set (ejected, unhealthy or removed by discovery) while the request waits,
// or before it can wait. The request has sent nothing yet, so the caller
// routes it again.
var ErrBackendGone = errors.New("backend left the routing set")

// Limiter is a counting semaphore with a bounded FIFO wait queue: at most
// maxInflight requests run on the backend at once, at most maxQueue more
// wait, and any further request is refused at once.
//
// Why limit in the router when llama-server has its own queue? llama-server
// runs --parallel slots and queues the rest internally without bound. If the
// router sent everything through, it could not see how much work is
// waiting (the scaler needs that number), could not move waiting work to
// another backend, and could not refuse work early with a 429. Holding the
// excess in the router makes the queue visible and bounded.
//
// FIFO matters: with a plain sync.Cond or a channel semaphore, the order
// in which waiters wake up is not defined, so an unlucky request could
// wait far longer than the others. Here each waiter has its own channel
// in a list, and Release hands the slot to the oldest waiter.
type Limiter struct {
	mu          sync.Mutex
	maxInflight int
	maxQueue    int
	inflight    int
	waiters     list.List // of *waiter, oldest first
	// closed is true while the backend is out of the routing set. Then
	// Acquire refuses new requests at once. Requests that already hold a
	// slot finish normally and call Release.
	closed bool
	// owner is the backend of this limiter (nil in limiter-only tests).
	owner *Backend
}

// waiter is one queued request. Release, handOff or Close sets err and
// slot and then closes ready, all under the Limiter.mu of the queue. The
// waiter reads them only after it sees ready closed, so the close orders
// the writes before the reads (no data race). err nil means "you own a
// slot on slot": the same limiter, or another one after handOff.
// ErrBackendGone means "route again".
type waiter struct {
	ready chan struct{}
	err   error
	slot  *Limiter
}

// NewLimiter returns a Limiter. maxInflight must be at least 1.
func NewLimiter(maxInflight, maxQueue int) *Limiter {
	return &Limiter{maxInflight: maxInflight, maxQueue: maxQueue}
}

// Acquire takes a slot, waiting in the queue if needed. It returns the
// limiter that gave the slot: l, or another limiter if the pool moved the
// queued request (handOff). It returns ErrQueueFull without waiting if the
// queue is full, and ctx.Err() if ctx ends first (the client went away).
// On a nil error the caller must call Release on the returned limiter
// exactly once.
func (l *Limiter) Acquire(ctx context.Context) (*Limiter, error) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil, ErrBackendGone
	}
	// Take a free slot only if nobody is waiting, otherwise a newcomer
	// could overtake the queue.
	if l.inflight < l.maxInflight && l.waiters.Len() == 0 {
		l.inflight++
		l.mu.Unlock()
		return l, nil
	}
	if l.waiters.Len() >= l.maxQueue {
		l.mu.Unlock()
		return nil, ErrQueueFull
	}
	w := &waiter{ready: make(chan struct{})}
	elem := l.waiters.PushBack(w)
	l.mu.Unlock()

	select {
	case <-w.ready:
		return w.slot, w.err
	case <-ctx.Done():
	}

	// The context ended, but Release (or Close) may have woken us at the
	// same moment. Check under the lock which one happened.
	l.mu.Lock()
	select {
	case <-w.ready:
		l.mu.Unlock()
		if w.err == nil {
			// We own a slot that nobody will use: pass it on.
			w.slot.Release()
		}
	default:
		l.waiters.Remove(elem)
		l.mu.Unlock()
	}
	return nil, ctx.Err()
}

// Close takes the backend out of service: every queued request is woken
// with ErrBackendGone, and new Acquire calls get ErrBackendGone at once.
// Requests that hold a slot are not touched. Open undoes Close.
//
// Why: a request bound to a backend that hangs or dies would otherwise wait
// in its queue until the client gives up. Queued requests have sent nothing
// to the backend, so moving them to another backend is always safe.
func (l *Limiter) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	for e := l.waiters.Front(); e != nil; e = l.waiters.Front() {
		w := l.waiters.Remove(e).(*waiter)
		w.err = ErrBackendGone
		close(w.ready)
	}
}

// Open puts the backend back in service after Close.
func (l *Limiter) Open() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = false
}

// Release frees a slot taken by Acquire. If a request is waiting, the slot
// goes straight to the oldest one, so inflight does not change.
func (l *Limiter) Release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if front := l.waiters.Front(); front != nil {
		w := l.waiters.Remove(front).(*waiter)
		w.err = nil // the slot passes to w; inflight does not change
		w.slot = l
		close(w.ready)
		return
	}
	if l.inflight == 0 {
		panic("backend: Release without Acquire")
	}
	l.inflight--
}

// reserve takes a free slot for a request in the queue of another
// backend (Pool.Rebalance). It succeeds only if the limiter is open, a slot
// is free and nobody waits here. The caller gives the slot away with
// handOff, or frees it with Release.
func (l *Limiter) reserve() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed || l.inflight >= l.maxInflight || l.waiters.Len() > 0 {
		return false
	}
	l.inflight++
	return true
}

// handOff gives a slot reserved on to to the oldest request in the queue
// of l. That request wakes up with the slot on to, and sends to that
// backend. It returns false if nobody waits. A queued request has sent
// nothing yet, so it is safe to move it.
func (l *Limiter) handOff(to *Limiter) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	front := l.waiters.Front()
	if front == nil {
		return false
	}
	w := l.waiters.Remove(front).(*waiter)
	w.err = nil
	w.slot = to
	close(w.ready)
	return true
}

// Inflight is the number of requests holding a slot.
func (l *Limiter) Inflight() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.inflight
}

// Queued is the number of requests waiting for a slot.
func (l *Limiter) Queued() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.waiters.Len()
}
