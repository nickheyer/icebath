package speech

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/nickheyer/icebath/v2/internal/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

type trackedModel struct {
	id     string
	closed atomic.Int32
}

func (m *trackedModel) Close() { m.closed.Add(1) }

// Verify Resident coalesces concurrent loads outside its mutex and defers Close on Evict/Clear until active leases release.
func TestResidentRefCountsActiveLeasesAndCoalescesLoads(t *testing.T) {
	var cache Resident[*trackedModel]
	var loads atomic.Int32
	gate := make(chan struct{})

	var wg sync.WaitGroup
	results := make([]*trackedModel, 4)
	releases := make([]func(), 4)
	for i := range 4 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			m, _, rel, err := cache.Acquire("model-a", func() (*trackedModel, error) {
				loads.Add(1)
				<-gate
				return &trackedModel{id: "model-a"}, nil
			})
			if err != nil {
				t.Errorf("Acquire(%d) failed: %v", idx, err)
				return
			}
			results[idx], releases[idx] = m, rel
		}(i)
	}
	time.Sleep(20 * time.Millisecond)
	close(gate)
	wg.Wait()

	if got := loads.Load(); got != 1 {
		t.Fatalf("coalesced Acquire called load %d times, want 1", got)
	}
	shared := results[0]
	for i, m := range results {
		if m != shared {
			t.Fatalf("caller %d received distinct model pointer", i)
		}
	}

	// Evicting while 4 callers hold leases must NOT close the model prematurely.
	cache.Evict("model-a", shared)
	for i := range 3 {
		releases[i]()
	}
	time.Sleep(20 * time.Millisecond)
	if got := shared.closed.Load(); got != 0 {
		t.Fatalf("model closed %d times while one lease remained active", got)
	}
	releases[3]()
	deadline := time.Now().Add(2 * time.Second)
	for shared.closed.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := shared.closed.Load(); got != 1 {
		t.Fatalf("model closed %d times after final release, want 1", got)
	}

	// Clear must also wait for active leases before invoking Close.
	active, _, relActive, err := cache.Acquire("model-b", func() (*trackedModel, error) {
		return &trackedModel{id: "model-b"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if cleared := cache.Clear(); cleared != 1 {
		t.Fatalf("Clear() = %d, want 1", cleared)
	}
	time.Sleep(20 * time.Millisecond)
	if active.closed.Load() != 0 {
		t.Fatal("Clear() closed model while lease was still held")
	}
	relActive()
	deadline = time.Now().Add(2 * time.Second)
	for active.closed.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := active.closed.Load(); got != 1 {
		t.Fatalf("active model closed %d times after release, want 1", got)
	}
}

// Verify renderForOS and renderShellForOS prevent Windows cmd.exe metacharacter injection and path corruption.
func TestRenderAndShellTemplatePreventCommandInjection(t *testing.T) {
	// Windows cmd.exe: metacharacters without spaces must still be double-quoted, '%' escaped, and C:\ paths preserved inside "...".
	winUnquoted := renderForOS(`tool -i {input_path}`, map[string]string{"input_path": `C:\tmp\clip&calc.exe|%USERNAME%.wav`}, "windows")
	if winUnquoted != `tool -i "C:\tmp\clip&calc.exe|%%USERNAME%%.wav"` {
		t.Fatalf("windows unquoted render = %q", winUnquoted)
	}
	winQuoted := renderForOS(`tool -i "{input_path}"`, map[string]string{"input_path": `C:\Users\nick\clip.wav`}, "windows")
	if winQuoted != `tool -i "C:\Users\nick\clip.wav"` {
		t.Fatalf("windows double-quoted render corrupted backslashes: %q", winQuoted)
	}
	winSingleIgnored := renderForOS(`tool -i '{input_path}'`, map[string]string{"input_path": `clip&whoami.wav`}, "windows")
	if !strings.Contains(winSingleIgnored, `"clip&whoami.wav"`) {
		t.Fatalf("windows single-quote context failed to quote metacharacters: %q", winSingleIgnored)
	}

	// Environment-bound shell templates isolate untrusted values in __ICEBATH_ARG_N on both POSIX and Windows.
	posixCmd, posixEnv := renderShellForOS(`say -i {input_path} -v '{voice}' -m "{model}" --key ${API_KEY}`, map[string]string{
		"input_path": "/tmp/$(touch pwned).txt",
		"voice":      "a'b",
		"model":      `model-a"x`,
	}, "linux")
	if !strings.Contains(posixCmd, `"$__ICEBATH_ARG_`) || !strings.Contains(posixCmd, "${API_KEY}") {
		t.Fatalf("unexpected POSIX shell template: %q", posixCmd)
	}
	if len(posixEnv) != 3 {
		t.Fatalf("expected 3 bound env vars, got %v", posixEnv)
	}

	winCmd, winEnv := renderShellForOS(`tool {input_path} "{output_path}"`, map[string]string{
		"input_path":  `C:\tmp\evil"&calc.exe.wav`,
		"output_path": `C:\tmp\out\`,
	}, "windows")
	if winCmd != `tool "%__ICEBATH_ARG_0%" "%__ICEBATH_ARG_1%"` {
		t.Fatalf("unexpected Windows shell template: %q", winCmd)
	}
	if strings.Count(winEnv["__ICEBATH_ARG_0"], `"`)%2 != 0 {
		t.Fatalf("unescaped quote in Windows env value: %q", winEnv["__ICEBATH_ARG_0"])
	}
	if !strings.HasSuffix(winEnv["__ICEBATH_ARG_1"], `\\`) {
		t.Fatalf("trailing backslash before closing quote was not doubled: %q", winEnv["__ICEBATH_ARG_1"])
	}
}

type delayedReadyWire struct {
	ready atomic.Bool
	sent  int
}

func (w *delayedReadyWire) Open(*Socket) error { return nil }
func (w *delayedReadyWire) Ready() bool        { return w.ready.Load() }
func (w *delayedReadyWire) Send(s *Socket, chunk []byte) error {
	w.sent += len(chunk)
	return s.Binary(chunk)
}
func (w *delayedReadyWire) End(s *Socket) (*Transcript, error) {
	return nil, s.JSON(map[string]any{"type": "done"})
}
func (w *delayedReadyWire) Event(session *Session, event map[string]any) (*Transcript, error) {
	switch Field(event, "type") {
	case "ready":
		w.ready.Store(true)
	case "final":
		return session.Heard(Field(event, "text")), nil
	}
	return nil, nil
}

// Verify short live-STT recordings that finish before the server's ready frame still flush their queued audio once ready arrives.
func TestLiveSessionPreservesBacklogWhenAudioEndsBeforeReady(t *testing.T) {
	var receivedBytes atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		// Delay sending "ready" until after the client has already pushed audio and called Finish.
		time.Sleep(60 * time.Millisecond)
		_ = conn.WriteJSON(map[string]any{"type": "ready"})
		for {
			kind, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if kind == websocket.BinaryMessage {
				receivedBytes.Add(int64(len(data)))
				continue
			}
			if strings.Contains(string(data), `"done"`) {
				_ = conn.WriteJSON(map[string]any{"type": "final", "text": "short phrase"})
				return
			}
		}
	}))
	defer srv.Close()

	wire := &delayedReadyWire{}
	wsURL := "ws://" + strings.TrimPrefix(srv.URL, "http://")
	sess := Socketed(context.Background(), nil, "sample", wsURL, nil, LiveRate, wire, nil)
	sess.Push(make([]byte, 640))
	sess.Push(make([]byte, 640))
	got := sess.Finish(5.0)
	if !got.Success || got.Text != "short phrase" {
		t.Fatalf("Finish() = %+v, want success 'short phrase'", got)
	}
	if receivedBytes.Load() != 1280 {
		t.Fatalf("server received %d PCM bytes, want 1280", receivedBytes.Load())
	}
}

// Verify Resampler handles zero/negative rates safely and is race-free under concurrent calls.
func TestResamplerGuardsInvalidRatesAndConcurrentCalls(t *testing.T) {
	pcm := make([]byte, 320)
	if got := NewResampler(0, 16000).Resample(pcm); len(got) != len(pcm) {
		t.Fatalf("zero source rate altered buffer length: %d", len(got))
	}
	if got := NewResampler(24000, -1).Resample(pcm); len(got) != len(pcm) {
		t.Fatalf("negative target rate altered buffer length: %d", len(got))
	}
	r := NewResampler(48000, 16000)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				_ = r.Resample(pcm)
			}
		}()
	}
	wg.Wait()
}

// Verify ParseWave parses valid RIFF WAVE files and rejects oversized 32-bit chunk headers without panicking or looping.
func TestParseWaveRejectsOverflowLengthsCleanly(t *testing.T) {
	valid := WAV([]byte{1, 2, 3, 4}, 16000, 1, 2)
	w, err := ParseWave(valid)
	if err != nil || w.Rate != 16000 || w.Channels != 1 || w.Width != 2 || !bytes.Equal(w.Frames, []byte{1, 2, 3, 4}) {
		t.Fatalf("ParseWave(valid) = (%+v, %v)", w, err)
	}

	for _, badSize := range []uint32{0x80000000, 0xFFFFFFFF} {
		buf := append([]byte(nil), valid...)
		binary.LittleEndian.PutUint32(buf[16:20], badSize)
		if _, err := ParseWave(buf); err == nil {
			t.Fatalf("expected error for oversized fmt chunk 0x%x", badSize)
		}
	}
}

// Verify Form escapes quotes, backslashes, and CRLF in multipart Content-Disposition filenames.
func TestFormEscapesQuotesAndControlCharsInFilenames(t *testing.T) {
	dir := t.TempDir()
	tricky := filepath.Join(dir, "clip\"name\\test.wav")
	if err := os.WriteFile(tricky, []byte("RIFF"), 0o600); err != nil {
		t.Fatal(err)
	}
	body, contentType, err := Form([]Part{{Name: "file\"\r\ninjected", File: tricky}})
	if err != nil {
		t.Fatal(err)
	}
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		t.Fatalf("ParseMediaType(%q): %v", contentType, err)
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	part, err := mr.NextPart()
	if err != nil {
		t.Fatalf("NextPart failed on escaped filename: %v", err)
	}
	data, err := io.ReadAll(part)
	if err != nil || string(data) != "RIFF" {
		t.Fatalf("multipart payload = %q, err = %v", data, err)
	}
}

// Verify WakeEngine normalizes mixed-case "Auto" and EngineStandings checks Installed, Model, and KeyEnv.
func TestWakeEngineNormalizationAndEngineStandings(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("SAMPLE_WAKE_KEY", "")
	cfg := config.New(dir)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	sp := &Speech{config: cfg}
	sp.Registry.host = sp
	sp.Register(Services{Waking: []Engine{
		{Name: "trained", Title: "Trained", Rank: 1, Model: "wake_word.trained.model", Installed: func(*Speech, map[string]string) bool { return true }},
		{Name: "open-kws", Title: "Open KWS", Rank: 2, Open: true, Installed: func(*Speech, map[string]string) bool { return false }},
		{Name: "keyed-kws", Title: "Keyed KWS", Rank: 3, KeyEnv: "SAMPLE_WAKE_KEY", Installed: func(*Speech, map[string]string) bool { return true }},
	}})

	// Mixed-case "Auto" without a configured model file selects the open-vocabulary engine, and EngineStanding reports it uninstalled.
	eng, ok := sp.WakeEngine(cfg, "Auto", false)
	if !ok || eng.Name != "open-kws" {
		t.Fatalf("WakeEngine(Auto, false) = (%+v, %v), want open-kws", eng, ok)
	}
	if st, ok := sp.EngineStanding(cfg, "open-kws"); !ok || st.Ready || st.Installed {
		t.Fatalf("EngineStanding(open-kws) = (%+v, %v), want Ready=false Installed=false", st, ok)
	}
	if st, ok := sp.EngineStanding(cfg, "trained"); !ok || st.Ready || st.Model {
		t.Fatalf("EngineStanding(trained without model) = (%+v, %v), want Ready=false Model=false", st, ok)
	}
	if st, ok := sp.EngineStanding(cfg, "keyed-kws"); !ok || st.Ready || st.Keyed {
		t.Fatalf("EngineStanding(keyed-kws without key) = (%+v, %v), want Ready=false Keyed=false", st, ok)
	}

	// Configuring the trained engine's model makes st.Model true and causes model-aware auto-selection to pick Rank 1 ("trained").
	if err := cfg.Set("wake_word.trained.model", "/tmp/wake.tflite"); err != nil {
		t.Fatal(err)
	}
	standings := sp.EngineStandings(cfg)
	hasModel := false
	for _, s := range standings {
		if s.ModelNeeded && s.Model {
			hasModel = true
		}
	}
	if !hasModel {
		t.Fatal("expected EngineStandings to report configured model")
	}
	if eng, ok = sp.WakeEngine(cfg, speechconfig.AutoWake, hasModel); !ok || eng.Name != "trained" {
		t.Fatalf("WakeEngine(auto, true) = (%+v, %v), want trained", eng, ok)
	}
}
