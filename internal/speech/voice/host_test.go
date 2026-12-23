package voice

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
)

// fakeEngine registers a wake engine that hands out the hotwords of next in order, so a test controls each listener it starts.
func fakeEngine(t *testing.T, sp *speech.Speech, next ...speech.Hotword) {
	t.Helper()
	var mu sync.Mutex
	sp.Register(speech.Services{Waking: []speech.Engine{{Name: "fake", Title: "Fake", Open: true,
		Installed: func(*speech.Speech, map[string]string) bool { return true },
		New: func(context.Context, *speech.Wake) (speech.Hotword, error) {
			mu.Lock()
			defer mu.Unlock()
			if len(next) == 0 {
				return &wakeFrames{}, nil
			}
			hotword := next[0]
			next = next[1:]
			return hotword, nil
		}}}})
}

// settingsFor returns ready voice settings whose wake word listens for phrase on the client's stream.
func settingsFor(phrase string) *speechv1.VoiceReply {
	return &speechv1.VoiceReply{Profile: "default", Wake: &speechv1.Wake{Enabled: true, Provider: "fake", Phrase: phrase,
		Capture: speechconfig.CaptureClient, Surface: speechconfig.AutoWake}}
}

// shrink sets the listener timings for one test.
func shrink(t *testing.T, join, start time.Duration) {
	t.Helper()
	oldJoin, oldStart := haltJoin, startTimeout
	haltJoin, startTimeout = join, start
	t.Cleanup(func() { haltJoin, startTimeout = oldJoin, oldStart })
}

func TestHostArmWaitsForSlowListenerLockRelease(t *testing.T) {
	sp, _ := testVoiceSpeech(t)
	first, second := newBlockingHotword(), newBlockingHotword()
	fakeEngine(t, sp, first, second)
	shrink(t, 50*time.Millisecond, 3*time.Second)
	h := NewHost(sp)
	ctx := context.Background()
	armed, err := h.Arm(ctx, Arm{Settings: settingsFor("hey first"), Surface: "desktop", Client: true, Holder: "h1"})
	if err != nil || !armed.Started || armed.Capture != speechconfig.CaptureClient {
		t.Fatalf("Arm(hey first) = %+v, %v, want a listener on the client's stream", armed, err)
	}
	if !h.Feed("h1", make([]byte, 8)) {
		t.Fatal("Feed() was refused for the holder")
	}
	select {
	case <-first.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the first listener never took the fed frame")
	}
	// The old detector stays inside Process past both halt joins, then lets go while the new arm waits for its lock.
	go func() {
		time.Sleep(300 * time.Millisecond)
		close(first.unblock)
	}()
	rearmed, err := h.Arm(ctx, Arm{Settings: settingsFor("hey second"), Surface: "desktop", Client: true, Holder: "h1"})
	if err != nil || !rearmed.Started || rearmed.Phrase != "hey second" {
		t.Fatalf("Arm(hey second) = %+v, %v, want the new phrase started once the old listener let go", rearmed, err)
	}
	select {
	case <-first.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the first hotword was never closed")
	}
	if owned, err := h.Arm(ctx, Arm{Settings: settingsFor("hey second"), Surface: "tui", Holder: "h2"}); err != nil ||
		owned.Started || owned.Reason != WakeOwned || owned.Surface != "desktop" {
		t.Fatalf("Arm by another holder = %+v, %v, want WakeOwned naming the desktop holder", owned, err)
	}

	// A teardown longer than the start timeout is reported, and the blocked hotword closes once it lets go.
	if !h.Feed("h1", make([]byte, 8)) {
		t.Fatal("Feed() was refused for the holder of the second listener")
	}
	select {
	case <-second.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the second listener never took the fed frame")
	}
	shrink(t, 50*time.Millisecond, 200*time.Millisecond)
	thirdArm := make(chan struct{})
	go func() {
		defer close(thirdArm)
		_, err := h.Arm(ctx, Arm{Settings: settingsFor("hey third"), Surface: "desktop", Client: true, Holder: "h1"})
		if err == nil || err.Error() != shuttingDown {
			t.Errorf("Arm during a slow teardown = %v, want %q", err, shuttingDown)
		}
	}()
	select {
	case <-thirdArm:
	case <-time.After(5 * time.Second):
		t.Fatal("Arm during a slow teardown never returned")
	}
	close(second.unblock)
	select {
	case <-second.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the blocked hotword never closed after it let go")
	}
}

func TestHostDisarmPauseResumeAndWatchEnds(t *testing.T) {
	sp, _ := testVoiceSpeech(t)
	fakeEngine(t, sp)
	h := NewHost(sp)
	ctx := context.Background()
	armed, err := h.Arm(ctx, Arm{Settings: settingsFor("hey there"), Surface: "desktop", Client: true, Holder: "h1"})
	if err != nil || !armed.Started {
		t.Fatalf("Arm() = %+v, %v", armed, err)
	}
	if !h.Pause("h1") || h.Pause("h2") {
		t.Fatal("Pause() is not limited to the holder")
	}
	if !h.Resume("h1") {
		t.Fatal("Resume() did not reopen a paused fed listener")
	}
	if h.Feed("h2", make([]byte, 8)) {
		t.Fatal("Feed() took audio from a client that holds nothing")
	}
	again, err := h.Arm(ctx, Arm{Settings: settingsFor("hey there"), Surface: "desktop", Client: true, Holder: "h1"})
	if err != nil || !again.Started {
		t.Fatalf("Arm() with the same settings = %+v, %v", again, err)
	}
	select {
	case <-armed.Watch.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the replaced watch never ended")
	}
	if armed.Watch.Reason() != EndReplaced {
		t.Fatalf("replaced watch ended with %q, want %q", armed.Watch.Reason(), EndReplaced)
	}
	if !h.Disarm("h1") || h.Disarm("h1") {
		t.Fatal("Disarm() did not stop the listener exactly once")
	}
	if again.Watch.Reason() != EndStopped {
		t.Fatalf("disarmed watch ended with %q, want %q", again.Watch.Reason(), EndStopped)
	}
}

func TestSurfaceAllowedMatchesClientKindNames(t *testing.T) {
	w := &speechv1.Wake{Surface: "gui"}
	if !surfaceAllowed(w, true, "desktop") || surfaceAllowed(w, true, "tui") || surfaceAllowed(w, false, "desktop") {
		t.Fatal("surfaceAllowed does not match a desktop client against the gui place")
	}
	here := &speechv1.Wake{Surface: speechconfig.HerePlace}
	if !surfaceAllowed(here, true, speechconfig.HerePlace) || surfaceAllowed(here, true, "desktop") {
		t.Fatal("surfaceAllowed does not keep the listener for voice mode on this computer")
	}
	if !strings.HasSuffix(shuttingDown, ".") {
		t.Fatal("the teardown sentence does not end with a period")
	}
}
