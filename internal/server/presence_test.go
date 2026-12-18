package server

import (
	"slices"
	"sync"
	"testing"
)

type viewLog struct {
	mu        sync.Mutex
	events    []string
	closing   chan struct{}
	releasing chan struct{}
}

func (*viewLog) Acted(string, string, string) {}

func (v *viewLog) Showing(_, _, session string, on bool) {
	if session == "next" && on {
		close(v.closing)
		<-v.releasing
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if on {
		v.events = append(v.events, "+"+session)
	} else {
		v.events = append(v.events, "-"+session)
	}
}

func TestViewReleaseDuringCompaction(t *testing.T) {
	w := newWindows()
	defer w.Attend("window", true)()
	log := &viewLog{closing: make(chan struct{}), releasing: make(chan struct{})}
	w.attenders = func() []Attender { return []Attender{log} }
	view := &witnessed{ctx: t.Context(), windows: w, window: "window", profile: "p", attenders: w.attenders()}
	view.entry, view.stop = w.viewing("window", "p", "old", true, view.attenders)
	done := make(chan struct{})
	go func() {
		<-log.closing
		close(log.releasing)
		view.release()
		close(done)
	}()
	w.MoveViews("p", "old", "next")
	<-done
	view.retarget("p", "stale")
	if want := []string{"+old", "+next", "-old", "-next"}; !slices.Equal(log.events, want) {
		t.Fatalf("view transitions = %v, want %v", log.events, want)
	}
}

func TestMoveViewsTracksSingleInterceptorEntry(t *testing.T) {
	w := newWindows()
	defer w.Attend("window", true)()
	view := &witnessed{ctx: t.Context(), windows: w, window: "window", profile: "p"}
	view.entry, view.stop = w.viewing("window", "p", "old", false, nil)
	defer view.release()

	if !w.Shows("window", "old") {
		t.Fatal("Shows(window, old) = false before MoveViews, want true")
	}
	w.MoveViews("p", "old", "next")
	if !w.Shows("window", "next") {
		t.Fatal("Shows(window, next) = false after MoveViews, want true")
	}
	if w.Shows("window", "old") {
		t.Fatal("Shows(window, old) = true after MoveViews, want false")
	}
	view.release()
	if w.Shows("window", "next") {
		t.Fatal("Shows(window, next) = true after release, want false")
	}
}
