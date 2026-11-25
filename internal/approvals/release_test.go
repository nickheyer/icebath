package approvals

import (
	"context"
	"slices"
	"testing"
)

// A prompt waiting in the session, as one put to the person waits
func waitingIn(a *Approvals, id, command string) *prompt {
	p := &prompt{Prompt: Prompt{ID: command, Command: command}, done: make(chan struct{})}
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.session(id)
	s.queue = append(s.queue, p)
	return p
}

// Whether the prompt was withdrawn with the cause
func withdrawn(t *testing.T, p *prompt, cause string) {
	t.Helper()
	select {
	case <-p.done:
	default:
		t.Fatalf("the prompt %s still waits", p.Command)
	}
	if p.cancelled != cause || p.choice != "" {
		t.Fatalf("the prompt %s ended as %q with %q, want withdrawn as %q", p.Command, p.cancelled, p.choice, cause)
	}
}

// What the approvals keep of a session goes on with its conversation into the session a compression continued it in, and goes once that
// session is released: what was allowed for the rest of it, whether it skips asking, its smart denials in a row and its prompts waiting
func TestWhatASessionWasAllowedGoesOnWithItAndGoesWithIt(t *testing.T) {
	a := &Approvals{sessions: map[string]*session{}, denials: map[string]int{}}
	a.mu.Lock()
	a.session("first").approved["rm"] = true
	a.mu.Unlock()
	a.SetYolo("first", true)
	a.deny("first")
	a.deny("other")
	left := waitingIn(a, "first", "rm -rf build")

	a.Continue("first", "first", "stays")
	if _, kept := a.sessions["first"]; !kept || len(a.Pending("first")) != 1 {
		t.Fatal("a session continued in itself lost what it keeps")
	}

	a.Continue("first", "second", "went on")
	withdrawn(t, left, "went on")
	if _, kept := a.sessions["first"]; kept {
		t.Fatal("the session left is still kept")
	}
	if a.denials["first"] != 0 || slices.Contains(a.order, "first") {
		t.Fatalf("the denials of the session left are still kept: %v %v", a.denials, a.order)
	}
	next := a.sessions["second"]
	if next == nil || !next.approved["rm"] || !a.Yolo("second") || a.denials["second"] != 1 || !slices.Contains(a.order, "second") {
		t.Fatalf("the session went on in lacks what was allowed: %v, denials %v", a.sessions, a.denials)
	}

	waiting := waitingIn(a, "second", "git push --force")
	a.Release(context.Background(), "second")
	withdrawn(t, waiting, "the session ended before the prompt was answered")
	if _, kept := a.sessions["second"]; kept || a.Yolo("second") || a.denials["second"] != 0 || slices.Contains(a.order, "second") {
		t.Fatalf("the released session is still kept: %v %v %v", a.sessions, a.denials, a.order)
	}
	if a.denials["other"] != 1 || !slices.Equal(a.order, []string{"other"}) {
		t.Fatalf("another session's denials were touched: %v %v", a.denials, a.order)
	}
}
