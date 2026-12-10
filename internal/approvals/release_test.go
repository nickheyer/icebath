package approvals

import (
	"context"
	"slices"
	"testing"
)

// waitingIn appends a pending prompt to session id.
func waitingIn(a *Approvals, id, command string) *prompt {
	p := &prompt{Prompt: Prompt{ID: command, Command: command}, done: make(chan struct{})}
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.session(id)
	s.queue = append(s.queue, p)
	return p
}

// withdrawn asserts that p was cancelled with cause.
func withdrawn(t *testing.T, p *prompt, cause string) {
	t.Helper()
	select {
	case <-p.done:
	default:
		t.Fatalf("prompt %s is still waiting", p.Command)
	}
	if p.cancelled != cause || p.choice != "" {
		t.Fatalf("prompt %s ended with cancelled=%q choice=%q, want cancelled=%q", p.Command, p.cancelled, p.choice, cause)
	}
}

// Verify that Continue transfers session grants, yolo mode, and denial counts to the target session, and Release clears them.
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
		t.Fatal("continuing a session into itself dropped state")
	}

	a.Continue("first", "second", "continued")
	withdrawn(t, left, "continued")
	if _, kept := a.sessions["first"]; kept {
		t.Fatal("previous session is still present")
	}
	if a.denials["first"] != 0 || slices.Contains(a.order, "first") {
		t.Fatalf("previous session denials are still present: %v %v", a.denials, a.order)
	}
	next := a.sessions["second"]
	if next == nil || !next.approved["rm"] || !a.Yolo("second") || a.denials["second"] != 1 || !slices.Contains(a.order, "second") {
		t.Fatalf("target session missing transferred state: %v, denials %v", a.sessions, a.denials)
	}

	waiting := waitingIn(a, "second", "git push --force")
	a.Release(context.Background(), "second")
	withdrawn(t, waiting, "the session ended before the prompt was answered")
	if _, kept := a.sessions["second"]; kept || a.Yolo("second") || a.denials["second"] != 0 || slices.Contains(a.order, "second") {
		t.Fatalf("released session is still present: %v %v %v", a.sessions, a.denials, a.order)
	}
	if a.denials["other"] != 1 || !slices.Equal(a.order, []string{"other"}) {
		t.Fatalf("other session's denials were modified: %v %v", a.denials, a.order)
	}
}
