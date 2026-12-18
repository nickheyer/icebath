package promptcache

import (
	"container/heap"
	"context"
	"time"
)

// ticket represents a scheduled callback in Host's timer heap.
type ticket struct {
	when time.Time
	fn   func(ctx context.Context, t *ticket)
	// index is the heap index, or -1 once popped or removed
	index int
}

// queue is a min-heap of tickets ordered by execution time.
type queue []*ticket

func (q queue) Len() int { return len(q) }

func (q queue) Less(i, j int) bool { return q[i].when.Before(q[j].when) }

func (q queue) Swap(i, j int) {
	q[i], q[j] = q[j], q[i]
	q[i].index, q[j].index = i, j
}

func (q *queue) Push(x any) {
	t := x.(*ticket)
	t.index = len(*q)
	*q = append(*q, t)
}

func (q *queue) Pop() any {
	old := *q
	t := old[len(old)-1]
	old[len(old)-1] = nil
	t.index = -1
	*q = old[:len(old)-1]
	return t
}

// at schedules fn to run at when under h.ctx, returning nil if the host is closed. The first scheduled action starts the scheduler.
func (h *Host) at(when time.Time, fn func(ctx context.Context, t *ticket)) *ticket {
	h.timers.Lock()
	defer h.timers.Unlock()
	if h.ctx.Err() != nil {
		return nil
	}
	t := &ticket{when: when, fn: fn}
	heap.Push(&h.queue, t)
	switch {
	case !h.started:
		// The scheduler reads the queue before it first waits, so it needs no wake for this ticket.
		h.started = true
		h.wg.Add(1)
		go h.loop()
	case t.index == 0:
		select {
		case h.wake <- struct{}{}:
		default:
		}
	}
	return t
}

// drop removes t from the queue, returning false if t is nil or already fired.
func (h *Host) drop(t *ticket) bool {
	if t == nil {
		return false
	}
	h.timers.Lock()
	defer h.timers.Unlock()
	if t.index < 0 {
		return false
	}
	heap.Remove(&h.queue, t.index)
	return true
}

// loop runs the host's scheduler goroutine, dispatching due tickets until h.ctx is cancelled.
func (h *Host) loop() {
	defer h.wg.Done()
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	for {
		h.timers.Lock()
		now := time.Now()
		var due []*ticket
		for len(h.queue) > 0 && !h.queue[0].when.After(now) {
			due = append(due, heap.Pop(&h.queue).(*ticket))
		}
		if len(h.queue) > 0 {
			timer.Reset(h.queue[0].when.Sub(now))
		} else {
			timer.Stop()
		}
		h.timers.Unlock()
		for _, t := range due {
			h.wg.Add(1)
			go func() {
				defer h.wg.Done()
				if h.ctx.Err() == nil {
					t.fn(h.ctx, t)
				}
			}()
		}
		select {
		case <-h.ctx.Done():
			return
		case <-h.wake:
		case <-timer.C:
		}
	}
}
