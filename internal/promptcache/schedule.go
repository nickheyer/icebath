package promptcache

import (
	"container/heap"
	"context"
	"time"
)

// ticket is one action the host's scheduler runs when it is due
type ticket struct {
	when time.Time
	fn   func(ctx context.Context, t *ticket)
	// index is the ticket's place in the queue, -1 once it fired or was taken out
	index int
}

// queue is the host's due actions, the earliest first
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

// at queues fn to run at when, on a goroutine of the host under its context. It is nil once the host closed
func (h *Host) at(when time.Time, fn func(ctx context.Context, t *ticket)) *ticket {
	h.timers.Lock()
	defer h.timers.Unlock()
	if h.ctx.Err() != nil {
		return nil
	}
	t := &ticket{when: when, fn: fn}
	heap.Push(&h.queue, t)
	if t.index == 0 {
		select {
		case h.wake <- struct{}{}:
		default:
		}
	}
	return t
}

// drop takes the ticket out of the queue. It reports false for a ticket that already fired, whose action then finds itself replaced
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

// loop is the host's one scheduler goroutine: it starts every due action on a goroutine the host waits for, then sleeps on one timer set
// for the earliest action left, until the host closes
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
