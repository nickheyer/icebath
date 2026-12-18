package voice

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/transport"
	speechv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1"
)

// wakeFrames is a hotword engine that hears the wake word in every frame whose first sample is 1, and records what was done to it.
type wakeFrames struct {
	mu     sync.Mutex
	closed int
	// late is set when a frame reached the engine after it was closed.
	late bool
}

func (w *wakeFrames) FrameLength() int { return 4 }

func (w *wakeFrames) Process(frame []int16) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed > 0 {
		w.late = true
	}
	return frame[0] == 1, nil
}

func (w *wakeFrames) Reset() error { return nil }

func (w *wakeFrames) Close() {
	w.mu.Lock()
	w.closed++
	w.mu.Unlock()
}

func (w *wakeFrames) state() (closed int, late bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed, w.late
}

// TestClosedDetectorStaysStopped verifies that a detector fed by a client wakes on its frames, keeps its engine across a halt and a
// second start, closes the engine exactly once, and after that neither starts again nor hands the engine another frame.
func TestClosedDetectorStaysStopped(t *testing.T) {
	engine := &wakeFrames{}
	d := newDetector(engine, nil, nil, true)
	woke := make(chan struct{}, 4)
	d.onWake = func() { woke <- struct{}{} }
	// One engine frame of 16-bit little-endian samples whose first sample is 1.
	phrase := []byte{1, 0, 0, 0, 0, 0, 0, 0}
	if err := d.start(); err != nil {
		t.Fatalf("start() = %v", err)
	}
	d.feed(phrase)
	select {
	case <-woke:
	case <-time.After(5 * time.Second):
		t.Fatal("the fed wake phrase never woke the listener")
	}
	d.halt()
	if d.running() {
		t.Fatal("the detector still runs after halt()")
	}
	if closed, _ := engine.state(); closed != 0 {
		t.Fatalf("halt() closed the engine %d times, want it kept for the next start", closed)
	}
	if err := d.start(); err != nil || !d.running() {
		t.Fatalf("start() after halt() = %v (running %t), want a running detector", err, d.running())
	}
	d.closeAnd(nil)
	d.closeAnd(nil)
	if d.running() {
		t.Fatal("the detector still runs after closeAnd()")
	}
	if err := d.start(); !errors.Is(err, errStopped) {
		t.Fatalf("start() after closeAnd() = %v, want errStopped", err)
	}
	d.feed(phrase)
	if closed, late := engine.state(); closed != 1 || late {
		t.Fatalf("after closeAnd(): engine closed %d times, frame after close %t, want one close and no late frame", closed, late)
	}
}

// blockingHotword blocks inside Process until unblock closes, allowing tests to hold the detector loop past haltJoin.
type blockingHotword struct {
	entered     chan struct{}
	enteredOnce sync.Once
	unblock     chan struct{}
	closed      chan struct{}
	closedOnce  sync.Once
}

func newBlockingHotword() *blockingHotword {
	return &blockingHotword{
		entered: make(chan struct{}),
		unblock: make(chan struct{}),
		closed:  make(chan struct{}),
	}
}

func (b *blockingHotword) FrameLength() int { return 4 }

func (b *blockingHotword) Process([]int16) (bool, error) {
	b.enteredOnce.Do(func() { close(b.entered) })
	<-b.unblock
	return false, nil
}

func (b *blockingHotword) Reset() error { return nil }

func (b *blockingHotword) Close() {
	b.closedOnce.Do(func() { close(b.closed) })
}

func testVoiceSpeech(t *testing.T) (*speech.Speech, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	providers := provider.New(cfg)
	catalog := models.New(cfg, &providers.Registry)
	helpers := auxiliary.New(cfg, &providers.Registry, catalog, nil)
	hk := hooks.New(cfg)
	tm := terminal.New(cfg, hk)
	sp := speech.New(cfg, packages.New(cfg), tm, &providers.Registry, &credentials.New().Registry, &transport.New(cfg).Registry,
		helpers, hk, &tools.New(cfg, nil).Registry)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tm.Close()
		cfg.Close()
	})
	return sp, cfg
}

// TestStartWakeWaitsForSlowListenerLockRelease verifies that re-arming after a settings change waits for the previous
// detector to finish tearing down and releasing its file lock instead of falsely reporting WakeOwned, and returns
// WakeUnavailable if the previous listener does not finish within startTimeout.
func TestStartWakeWaitsForSlowListenerLockRelease(t *testing.T) {
	prevJoin, prevStart := haltJoin, startTimeout
	haltJoin = 20 * time.Millisecond
	startTimeout = 500 * time.Millisecond
	t.Cleanup(func() {
		haltJoin = prevJoin
		startTimeout = prevStart
	})

	sp, _ := testVoiceSpeech(t)
	var mu sync.Mutex
	var created []*blockingHotword
	sp.Register(speech.Services{Waking: []speech.Engine{{
		Name:      "fake",
		Title:     "Fake",
		Open:      true,
		Supported: func(*speech.Speech) bool { return true },
		Installed: func(*speech.Speech, map[string]string) bool { return true },
		New: func(context.Context, *speech.Wake) (speech.Hotword, error) {
			h := newBlockingHotword()
			mu.Lock()
			created = append(created, h)
			mu.Unlock()
			return h, nil
		},
	}}})

	settingsFor := func(phrase string) *speechv1.VoiceReply {
		return &speechv1.VoiceReply{
			Profile: "default",
			Wake: &speechv1.Wake{
				Enabled:  true,
				Provider: "fake",
				Phrase:   phrase,
				Surface:  "tui",
			},
		}
	}

	m := &Mode{speech: sp, settings: settingsFor("hey first")}
	t.Cleanup(func() {
		mu.Lock()
		all := append([]*blockingHotword(nil), created...)
		mu.Unlock()
		for _, h := range all {
			select {
			case <-h.unblock:
			default:
				close(h.unblock)
			}
		}
		_, _, _, done := m.stopWake()
		<-done
	})

	first := m.startWake(context.Background(), "tui", true, speechconfig.CaptureClient)
	if !first.Started {
		t.Fatalf("first startWake = %+v, want Started=true", first)
	}
	mu.Lock()
	h1 := created[0]
	mu.Unlock()

	// The first detector loop blocks inside Process past 2*haltJoin so closeAnd releases the lock asynchronously.
	m.mu.Lock()
	m.wake.detector.feed(make([]byte, 8))
	m.mu.Unlock()
	<-h1.entered

	m.mu.Lock()
	m.settings = settingsFor("hey second")
	m.mu.Unlock()

	go func() {
		time.Sleep(2*haltJoin + 40*time.Millisecond)
		close(h1.unblock)
	}()

	second := m.startWake(context.Background(), "tui", true, speechconfig.CaptureClient)
	if !second.Started || second.Phrase != "hey second" {
		t.Fatalf("re-arm after slow teardown = %+v, want Started=true for 'hey second'", second)
	}

	// Now hold the second detector loop past startTimeout and verify WakeUnavailable with the shutdown hint.
	mu.Lock()
	h2 := created[1]
	mu.Unlock()
	m.mu.Lock()
	m.wake.detector.feed(make([]byte, 8))
	m.mu.Unlock()
	<-h2.entered

	startTimeout = 60 * time.Millisecond
	m.mu.Lock()
	m.settings = settingsFor("hey third")
	m.mu.Unlock()

	third := m.startWake(context.Background(), "tui", true, speechconfig.CaptureClient)
	const wantHint = "The previous wake word listener is still shutting down. Try again in a moment."
	if third.Started || third.Reason != WakeUnavailable || third.Hint != wantHint {
		t.Fatalf("re-arm past startTimeout = %+v, want WakeUnavailable with hint %q", third, wantHint)
	}
	close(h2.unblock)
	select {
	case <-h2.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("second hotword did not close after unblocking")
	}
}

func TestWakeSpecFingerprintsAccessKey(t *testing.T) {
	_, cfg := testVoiceSpeech(t)
	t.Setenv("SAMPLE_WAKE_SPEC_KEY", "")
	engine := speech.Engine{Name: "keyed", KeyEnv: "SAMPLE_WAKE_SPEC_KEY"}
	settings := &speechv1.VoiceReply{
		Profile: "default",
		Wake:    &speechv1.Wake{Phrase: "hey icebath", Provider: "keyed"},
	}
	specEmpty := makeWakeSpec(settings, engine, cfg, "tui", speechconfig.CaptureLocal)
	if err := os.WriteFile(cfg.EnvPath(), []byte("SAMPLE_WAKE_SPEC_KEY=key-one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	specOne := makeWakeSpec(settings, engine, cfg, "tui", speechconfig.CaptureLocal)
	if err := os.WriteFile(cfg.EnvPath(), []byte("SAMPLE_WAKE_SPEC_KEY=key-two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	specTwo := makeWakeSpec(settings, engine, cfg, "tui", speechconfig.CaptureLocal)
	if specEmpty == specOne || specOne == specTwo || specOne.key == "" || specTwo.key == "" {
		t.Fatalf("wakeSpec did not change with access key: empty=%q one=%q two=%q", specEmpty.key, specOne.key, specTwo.key)
	}
}
