package tools

import (
	"container/list"
	"context"
	"sync"
	"time"
)

// Retention limits for late diagnostic notes per session.
const (
	maxOwners   = 64
	maxPerOwner = 32
)

// ownerNotes stores queued diagnostic notes for a single session in FIFO order.
type ownerNotes struct {
	owner string
	order *list.List
	index map[string]*list.Element
}

type pathNote struct {
	path string
	note carried
}

func (n *ownerNotes) pop(path string) (carried, bool) {
	e, ok := n.index[path]
	if !ok {
		return carried{}, false
	}
	delete(n.index, path)
	n.order.Remove(e)
	return e.Value.(*pathNote).note, true
}

func (n *ownerNotes) set(path string, c carried) {
	if e, ok := n.index[path]; ok {
		e.Value.(*pathNote).note = c
		return
	}
	n.index[path] = n.order.PushBack(&pathNote{path, c})
}

// notes queues late diagnostic results by session and tracks in-flight checks.
type notes struct {
	mu      sync.Mutex
	owners  *list.List
	byOwner map[string]*list.Element
	running map[string]int
	// Broadcast channel closed and replaced whenever an in-flight check finishes.
	settled chan struct{}
}

func newNotes() *notes {
	return &notes{owners: list.New(), byOwner: map[string]*list.Element{}, running: map[string]int{}, settled: make(chan struct{})}
}

// popOwner removes and returns the queue for owner. Caller must hold n.mu.
func (n *notes) popOwner(owner string) *ownerNotes {
	e, ok := n.byOwner[owner]
	if !ok {
		return nil
	}
	delete(n.byOwner, owner)
	n.owners.Remove(e)
	return e.Value.(*ownerNotes)
}

// post queues a diagnostic note for owner and path, concatenating onto any existing note.
func (n *notes) post(owner, path, text string, before *string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	o := n.popOwner(owner)
	if o == nil {
		o = &ownerNotes{owner: owner, order: list.New(), index: map[string]*list.Element{}}
	}
	if older, ok := o.pop(path); ok && older.text != text {
		text, before = older.text+"\n\n"+text, older.before
	}
	o.set(path, carried{text: text, before: before})
	for o.order.Len() > maxPerOwner {
		front := o.order.Front()
		delete(o.index, front.Value.(*pathNote).path)
		o.order.Remove(front)
	}
	n.byOwner[owner] = n.owners.PushBack(o)
	for n.owners.Len() > maxOwners {
		front := n.owners.Front()
		delete(n.byOwner, front.Value.(*ownerNotes).owner)
		n.owners.Remove(front)
	}
}

// take pops and returns a queued note for owner and path so a newer check can carry its baseline.
func (n *notes) take(owner, path string) *carried {
	if owner == "" {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	e, ok := n.byOwner[owner]
	if !ok {
		return nil
	}
	c, ok := e.Value.(*ownerNotes).pop(path)
	if !ok {
		return nil
	}
	return &c
}

// restore re-queues carried notes in their original order.
func (n *notes) restore(owner, path string, carry []carried) {
	if owner == "" {
		return
	}
	for _, c := range carry {
		n.post(owner, path, c.text, c.before)
	}
}

// popLocked removes and returns all queued note texts for owner. Caller must hold n.mu.
func (n *notes) popLocked(owner string) []string {
	o := n.popOwner(owner)
	if o == nil {
		return nil
	}
	var out []string
	for e := o.order.Front(); e != nil; e = e.Next() {
		out = append(out, e.Value.(*pathNote).note.text)
	}
	return out
}

// track increments the running check count for owner and returns a settle callback.
func (n *notes) track(owner string) (settle func()) {
	n.mu.Lock()
	n.running[owner]++
	n.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			n.mu.Lock()
			defer n.mu.Unlock()
			if n.running[owner]--; n.running[owner] <= 0 {
				delete(n.running, owner)
			}
			close(n.settled)
			n.settled = make(chan struct{})
		})
	}
}

// drop discards all queued notes for a closed session.
func (n *notes) drop(owner string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.popOwner(owner)
}

// settle waits for owner's running checks until deadline or ctx cancellation, then returns queued notes.
func (n *notes) settle(ctx context.Context, owner string, deadline time.Time) []string {
	n.mu.Lock()
	for n.running[owner] > 0 {
		remaining := time.Until(deadline)
		if remaining <= 0 || ctx.Err() != nil {
			break
		}
		wake := n.settled
		n.mu.Unlock()
		t := time.NewTimer(remaining)
		select {
		case <-wake:
		case <-t.C:
		case <-ctx.Done():
		}
		t.Stop()
		n.mu.Lock()
	}
	out := n.popLocked(owner)
	n.mu.Unlock()
	return out
}
