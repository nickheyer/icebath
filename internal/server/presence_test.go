package server

import (
	"context"
	"slices"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"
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

func TestWindowsCapabilityQueries(t *testing.T) {
	var nilWindows *Windows
	if nilWindows.Answers("win") || nilWindows.AnswersKind("win", RequestApproval) || nilWindows.DeclaredRequests("win") ||
		nilWindows.HandledRequests("win") != nil || nilWindows.ClientFeatures("win") != nil || nilWindows.HasFeature("win", "diff") {
		t.Fatal("nil Windows reported active capabilities")
	}

	core := CoreRequestKinds()
	wantCore := []string{
		RequestApproval,
		RequestBrowserCode,
		RequestClarify,
		RequestDoctor,
		RequestSecret,
		RequestStatus,
		RequestSudo,
	}
	if !slices.Equal(core, wantCore) {
		t.Fatalf("CoreRequestKinds() = %v, want %v", core, wantCore)
	}
	core[0] = "mutated"
	if !slices.Equal(CoreRequestKinds(), wantCore) {
		t.Fatal("mutating CoreRequestKinds() affected later calls")
	}

	w := newWindows()
	const win = "1111111111111111"
	if w.Answers(win) || w.AnswersKind(win, RequestApproval) || w.DeclaredRequests(win) ||
		w.HandledRequests(win) != nil || w.ClientFeatures(win) != nil || w.HasFeature(win, "diff") {
		t.Fatal("fresh window reported capabilities before Declare")
	}

	// All-core mode answers all 7 core kinds and excludes non-core kinds.
	w.with(win, func(c *client) {
		c.declaredRequests = true
		c.answersAll = true
		c.handled = nil
	})
	if !w.DeclaredRequests(win) || !w.Answers(win) {
		t.Fatal("all-core window should report DeclaredRequests=true and Answers=true")
	}
	for _, kind := range wantCore {
		if !w.AnswersKind(win, kind) {
			t.Errorf("AnswersKind(all-core, %q) = false, want true", kind)
		}
	}
	if w.AnswersKind(win, "plugin.custom") || w.AnswersKind(win, "") {
		t.Error("AnswersKind(all-core) returned true for non-core or empty kind")
	}
	if got := w.HandledRequests(win); !slices.Equal(got, wantCore) {
		t.Errorf("HandledRequests(all-core) = %v, want %v", got, wantCore)
	}
	offered := []string{RequestApproval, RequestDoctor, "plugin.custom"}
	if got := w.negotiated(win, offered); !slices.Equal(got, []string{RequestApproval, RequestDoctor}) {
		t.Errorf("negotiated(all-core) = %v, want [approval doctor]", got)
	}

	// Explicit handled map answers only the listed kinds, including custom plugin kinds.
	w.with(win, func(c *client) {
		c.answersAll = false
		c.handled = map[string]bool{RequestClarify: true, "plugin.custom": true}
		c.features = map[string]bool{"streaming.md": true, "diff": true}
	})
	if !w.Answers(win) || !w.AnswersKind(win, RequestClarify) || !w.AnswersKind(win, "plugin.custom") || w.AnswersKind(win, RequestApproval) {
		t.Error("AnswersKind(explicit) did not match explicit handled map")
	}
	if got := w.HandledRequests(win); !slices.Equal(got, []string{RequestClarify, "plugin.custom"}) {
		t.Errorf("HandledRequests(explicit) = %v, want [clarify plugin.custom]", got)
	}
	if got := w.negotiated(win, offered); !slices.Equal(got, []string{"plugin.custom"}) {
		t.Errorf("negotiated(explicit) = %v, want [plugin.custom]", got)
	}
	if got := w.ClientFeatures(win); !slices.Equal(got, []string{"diff", "streaming.md"}) {
		t.Errorf("ClientFeatures() = %v, want [diff streaming.md]", got)
	}
	if !w.HasFeature(win, "diff") || !w.HasFeature(win, "streaming.md") || w.HasFeature(win, "missing") || w.HasFeature(win, "") {
		t.Error("HasFeature() returned unexpected result")
	}
}

// TestAnyStreamOfARemoteWindowKeepsItLive verifies that a remote window stays live, its declaration with it, while any stream of it is
// open, whatever the stream, and that its disconnect grace starts once the last one closed. A unary call holds nothing open.
func TestAnyStreamOfARemoteWindowKeepsItLive(t *testing.T) {
	srv, _ := serving(t)
	const win = "abcdef0123456789"
	remote := context.WithValue(context.WithValue(t.Context(), windowIDKey{}, win), ownKey{}, false)
	if _, err := srv.Declare(remote, Declaration{HandledRequests: []string{RequestApproval}}); err != nil {
		t.Fatal(err)
	}
	streaming := func(kind connect.StreamType, during func()) {
		t.Helper()
		call := srv.presenced(nil, nil)(func(context.Context, connect.Spec, connect.ServerStream) error {
			during()
			return nil
		})
		if err := call(remote, connect.Spec{Procedure: "/icebath.plugins.agent.v1.AgentService/Watch", StreamType: kind}, nil); err != nil {
			t.Fatal(err)
		}
	}
	held := func() (open int, leaving bool) {
		srv.Windows.mu.Lock()
		defer srv.Windows.mu.Unlock()
		return srv.Windows.open[win], srv.Windows.leaving[win] != nil
	}

	streaming(connect.StreamTypeServer, func() {
		if open, leaving := held(); open != 1 || leaving {
			t.Errorf("while a stream of the window is open: %d open streams, grace running %v, want 1 and false", open, leaving)
		}
	})
	if open, leaving := held(); open != 0 || !leaving {
		t.Errorf("after the last stream closed: %d open streams, grace running %v, want 0 and true", open, leaving)
	}
	if !srv.Windows.Live(win) || !srv.Windows.AnswersKind(win, RequestApproval) {
		t.Error("the window lost its liveness or its declaration within its grace")
	}
	streaming(connect.StreamTypeUnary, func() {
		if open, _ := held(); open != 0 {
			t.Errorf("a unary call counts as %d open streams, want 0", open)
		}
	})
}
