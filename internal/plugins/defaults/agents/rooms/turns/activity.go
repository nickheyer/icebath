package turns

import (
	"time"
)

// Activity is what a running reply is doing now.
type Activity struct {
	// Tool is the tool the member is running now, empty between tools.
	Tool string
	// Progressed is the time of the reply's latest step, zero until it reports one.
	Progressed time.Time
}

// Activity returns, by task ID, what the replies this icebath runs for room id are doing now.
func (r *Runtime) Activity(id string) map[string]Activity {
	running := r.running(func(a *attempt) bool { return a.found.ID == id })
	out := make(map[string]Activity, len(running))
	for _, a := range running {
		var now Activity
		if a.remote {
			a.mu.Lock()
			now = Activity{Tool: a.far, Progressed: a.farAt}
			a.mu.Unlock()
		} else {
			now.Tool, now.Progressed = a.tally.Now()
		}
		out[a.task.Task] = now
	}
	return out
}

// Moved returns a channel that closes when a reply this icebath runs enters or leaves a tool.
func (r *Runtime) Moved() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.moved == nil {
		r.moved = make(chan struct{})
	}
	return r.moved
}

// budge wakes every Moved waiter.
func (r *Runtime) budge() {
	r.mu.Lock()
	if r.moved != nil {
		close(r.moved)
		r.moved = nil
	}
	r.mu.Unlock()
}
