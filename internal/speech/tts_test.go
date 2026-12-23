package speech

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// testSpeechHost creates an isolated Speech host and Config with speech settings registered.
func testSpeechHost(t *testing.T) (*Speech, *config.Config) {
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
	sp := New(cfg, packages.New(cfg), tm, &providers.Registry, &credentials.New().Registry, &transport.New(cfg).Registry,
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

// TestOutputPathNeverLandsInTheProcessFolder checks that a relative output path is refused and creates nothing, since it would resolve
// against the folder icebath was started in, and that an absolute path is kept as given without its folder being made yet.
func TestOutputPathNeverLandsInTheProcessFolder(t *testing.T) {
	sp, cfg := testSpeechHost(t)
	j := sp.Job(cfg)
	path, refusal := j.outputPath(filepath.Join("clips", "a.mp3"), Voice{}, false)
	if path != "" || !strings.Contains(refusal, "is relative") {
		t.Fatalf("outputPath(relative) = %q, %q; want a refusal naming the relative path", path, refusal)
	}
	if _, err := os.Lstat("clips"); err == nil {
		t.Fatal("outputPath made a folder in the process's working folder for a relative path")
	}
	absolute := filepath.Join(t.TempDir(), "out", "a.mp3")
	if path, refusal = j.outputPath(absolute, Voice{}, false); refusal != "" || path != absolute {
		t.Fatalf("outputPath(absolute) = %q, %q; want %q", path, refusal, absolute)
	}
	if _, err := os.Lstat(filepath.Dir(absolute)); err == nil {
		t.Fatal("outputPath made the folder of a path before the request started")
	}
}

func TestUnknownVoiceFailsWithoutASubstitute(t *testing.T) {
	sp, cfg := testSpeechHost(t)
	var called atomic.Int32
	sp.Register(Services{Speakers: []Voice{
		{
			Name:  "herald",
			Title: "Herald",
			Ready: func(*Job) bool { return true },
			Synthesize: func(_ context.Context, _ *Job, req Request) (string, error) {
				called.Add(1)
				return req.Path, os.WriteFile(req.Path, []byte("audio"), 0o600)
			},
		},
		{
			Name:  "lark",
			Title: "Lark",
			Ready: func(*Job) bool { return true },
			Synthesize: func(_ context.Context, _ *Job, req Request) (string, error) {
				called.Add(1)
				return req.Path, os.WriteFile(req.Path, []byte("audio"), 0o600)
			},
		},
	}})
	if err := cfg.Set(speechconfig.TTSProvider, "nobody"); err != nil {
		t.Fatal(err)
	}

	job := sp.Job(cfg)
	out := job.TextToSpeech(context.Background(), Call{Text: "hi"})
	if out.Success {
		t.Fatalf("TextToSpeech succeeded for unknown voice: %+v", out)
	}
	want := "Unknown text-to-speech service nobody. Choose a service with /speech <service>."
	if !strings.Contains(out.Error, want) {
		t.Fatalf("TextToSpeech error = %q, want substring %q", out.Error, want)
	}
	if called.Load() != 0 {
		t.Fatalf("registered voice Synthesize ran %d times, want 0", called.Load())
	}
}

func TestAutomaticVoicePrefersAReadyLocalVoice(t *testing.T) {
	sp, cfg := testSpeechHost(t)
	benchReady, mineReady, cloudReady := true, true, true
	sp.Register(Services{Speakers: []Voice{
		{Name: "cloud", Title: "Cloud", Ready: func(*Job) bool { return cloudReady }},
		{Name: "desk", Title: "Desk", Local: true, Ready: func(*Job) bool { return false }},
		{Name: "bench", Title: "Bench", Local: true, Ready: func(*Job) bool { return benchReady }},
		{Name: "mine", Title: "Mine", Program: true, Ready: func(*Job) bool { return mineReady }},
	}})

	job := sp.Job(cfg)
	if v, _, ok := job.AutomaticVoice(); !ok || v.Name != "bench" {
		t.Fatalf("AutomaticVoice() = (%q, %v), want (bench, true)", v.Name, ok)
	}

	benchReady = false
	if v, _, ok := job.AutomaticVoice(); !ok || v.Name != "mine" {
		t.Fatalf("AutomaticVoice() with bench unready = (%q, %v), want (mine, true)", v.Name, ok)
	}

	mineReady = false
	if v, _, ok := job.AutomaticVoice(); !ok || v.Name != "cloud" {
		t.Fatalf("AutomaticVoice() with local/program unready = (%q, %v), want (cloud, true)", v.Name, ok)
	}

	cloudReady = false
	if _, _, ok := job.AutomaticVoice(); ok {
		t.Fatal("AutomaticVoice() returned ok=true when no voice is ready")
	}
	out := job.TextToSpeech(context.Background(), Call{Text: "hi"})
	if out.Success || !strings.Contains(out.Error, "No text-to-speech service is ready. Configure a service in /settings tts.") {
		t.Fatalf("TextToSpeech with no ready voice = %+v", out)
	}
}

func TestSpeakingReportsChosenAndEffectiveVoice(t *testing.T) {
	sp, cfg := testSpeechHost(t)
	benchReady := true
	sp.Register(Services{Speakers: []Voice{
		{Name: "bench", Title: "Bench", Local: true, Ready: func(*Job) bool { return benchReady }},
	}})

	job := sp.Job(cfg)
	s := job.Speaking()
	if s.Name != "bench" || s.Chosen != "" || s.Hindrance != nil {
		t.Fatalf("Speaking(auto, ready) = %+v, want Name=bench Chosen='' Hindrance=nil", s)
	}

	benchReady = false
	s = job.Speaking()
	if s.Name != None || s.Hindrance == nil || s.Hindrance.Lack != LacksService {
		t.Fatalf("Speaking(auto, none ready) = %+v, want Name=%q LacksService", s, None)
	}

	if err := cfg.Set(speechconfig.TTSProvider, "nobody"); err != nil {
		t.Fatal(err)
	}
	s = job.Speaking()
	if s.Chosen != "nobody" || s.Name != "nobody" || s.Hindrance == nil || s.Hindrance.Lack != LacksService {
		t.Fatalf("Speaking(unknown) = %+v, want Chosen=Name=nobody LacksService", s)
	}
}

func TestReleaseRunsTheHooksOfVoicesThatSpoke(t *testing.T) {
	sp, cfg := testSpeechHost(t)
	var releases atomic.Int32
	switchDuring := false
	sp.Register(Services{Speakers: []Voice{
		{
			Name:  "bench",
			Title: "Bench",
			Local: true,
			Ready: func(*Job) bool { return true },
			Synthesize: func(_ context.Context, _ *Job, req Request) (string, error) {
				if switchDuring {
					_ = cfg.Set(speechconfig.TTSProvider, "other")
				}
				return req.Path, os.WriteFile(req.Path, []byte("clip"), 0o600)
			},
			Release: func(context.Context, *Job) error {
				releases.Add(1)
				return nil
			},
		},
		{
			Name:  "other",
			Title: "Other",
			Ready: func(*Job) bool { return true },
			Synthesize: func(_ context.Context, _ *Job, req Request) (string, error) {
				return req.Path, os.WriteFile(req.Path, []byte("clip"), 0o600)
			},
		},
	}})
	if err := cfg.Set(speechconfig.KeepWarm, 0); err != nil {
		t.Fatal(err)
	}

	job := sp.Job(cfg)
	out := job.TextToSpeech(context.Background(), Call{Text: "hello", OutputPath: filepath.Join(t.TempDir(), "one.mp3")})
	if !out.Success {
		t.Fatalf("first TextToSpeech failed: %+v", out)
	}
	if got := releases.Load(); got != 1 {
		t.Fatalf("Release calls after automatic speak = %d, want 1", got)
	}

	// Switch tts.provider to "other" mid-call: bench still releases once more because it spoke on this call.
	switchDuring = true
	out = job.TextToSpeech(context.Background(), Call{Text: "second", OutputPath: filepath.Join(t.TempDir(), "two.mp3")})
	if !out.Success {
		t.Fatalf("second TextToSpeech failed: %+v", out)
	}
	if got := releases.Load(); got != 2 {
		t.Fatalf("Release calls after provider change mid-call = %d, want 2", got)
	}

	// Speaking with "other" does not invoke bench's Release again.
	out = job.TextToSpeech(context.Background(), Call{Text: "third", OutputPath: filepath.Join(t.TempDir(), "three.mp3")})
	if !out.Success {
		t.Fatalf("third TextToSpeech failed: %+v", out)
	}
	if got := releases.Load(); got != 2 {
		t.Fatalf("Release calls after other spoke = %d, want 2", got)
	}
}

func TestWarmVoiceUnknownProviderFails(t *testing.T) {
	sp, cfg := testSpeechHost(t)
	if err := cfg.Set(speechconfig.TTSProvider, "ghost"); err != nil {
		t.Fatal(err)
	}
	warmed := sp.warmVoice(context.Background(), sp.Job(cfg))
	if warmed.Action != WarmFailed || !strings.Contains(warmed.Error, "ghost") {
		t.Fatalf("warmVoice(ghost) = %+v, want Action=%q naming ghost", warmed, WarmFailed)
	}
}

// Spoken drops reasoning blocks, markdown marks, and dense machine tokens such as hex hashes, keeping the words around them.
func TestSpokenTextDropsReasoningMarksAndDenseTokens(t *testing.T) {
	for text, want := range map[string]string{
		"Hello **world**":           "Hello world",
		"<think>plan</think>Answer": "Answer",
		"Commit deadbeef1 landed":   "Commit landed",
	} {
		if got := Spoken(text); got != want {
			t.Errorf("Spoken(%q) = %q, want %q", text, got, want)
		}
	}
}

// The chunker speaks each finished sentence once and keeps the unfinished rest until it is flushed.
func TestTheChunkerSpeaksWholeSentences(t *testing.T) {
	c := NewChunker(1)
	if got := c.Feed("Hello there. How are you? Fine"); !slices.Equal(got, []string{"Hello there."}) {
		t.Errorf("Feed = %q, want [Hello there.]", got)
	}
	if got := c.Flush(); !slices.Equal(got, []string{"How are you? Fine"}) {
		t.Errorf("Flush = %q, want [How are you? Fine]", got)
	}
}

// A tagged reply wrapped in a code fence is read without the fence, and plain text is kept as it is.
func TestFencedRepliesAreUnwrapped(t *testing.T) {
	if got, want := unfenced("```json\n{\"a\": 1}\n```"), `{"a": 1}`; got != want {
		t.Errorf("unfenced(fenced) = %q, want %q", got, want)
	}
	if got := unfenced("  plain  "); got != "plain" {
		t.Errorf("unfenced(plain) = %q, want plain", got)
	}
}

// Voice-message formats name their MIME type whatever their case or leading dot, and other formats name none.
func TestVoiceNotesNameTheirType(t *testing.T) {
	for format, want := range map[string]string{"ogg": "audio/ogg", ".M4A": "audio/mp4", "amr": "audio/amr", "flac": ""} {
		if got := VoiceNoteType(format); got != want {
			t.Errorf("VoiceNoteType(%q) = %q, want %q", format, got, want)
		}
	}
}

// A chat app's upload limit and voice-message format come from its built-in entry, an unknown app takes the default limit, and the
// chat app options list the apps with limits, then the voice-bubble apps.
func TestDeliveryFollowsTheChatApp(t *testing.T) {
	sp, cfg := testSpeechHost(t)
	j := sp.Job(cfg)
	fill := speechconfig.DefaultFill
	j.Platform = " Telegram "
	want := Delivery{Platform: "telegram", MaxFileBytes: 50 << 20, SafetyRatio: fill, TargetBytes: int(float64(50<<20) * fill)}
	if got := j.delivery(); got != want {
		t.Errorf("delivery(telegram) = %+v, want %+v", got, want)
	}
	if got := j.noteFormat(); got != "ogg" {
		t.Errorf("noteFormat(telegram) = %q, want ogg", got)
	}
	j.Platform = "acme"
	want = Delivery{Platform: "acme", MaxFileBytes: 10 << 20, SafetyRatio: fill, TargetBytes: int(float64(10<<20) * fill)}
	if got := j.delivery(); got != want {
		t.Errorf("delivery(acme) = %+v, want %+v", got, want)
	}
	if got := j.noteFormat(); got != "" {
		t.Errorf("noteFormat(acme) = %q, want none", got)
	}
	var apps []string
	for _, option := range sp.chatApps() {
		apps = append(apps, option.Value+"="+option.Title)
	}
	if want := []string{"default=Other apps", "discord=Discord", "telegram=Telegram", "feishu=Feishu", "matrix=Matrix", "signal=Signal",
		"whatsapp=WhatsApp"}; !slices.Equal(apps, want) {
		t.Errorf("chatApps = %q, want %q", apps, want)
	}
}

// A program missing from the profile PATH is reported with its install command.
func TestAbsentProgramsAreReported(t *testing.T) {
	sp, cfg := testSpeechHost(t)
	const name = "icebath-absent-program"
	got := sp.Job(cfg).AbsentPrograms([]string{name})
	if want := []Program{{Name: name, Install: systemInstall(name)}}; !slices.Equal(got, want) {
		t.Errorf("AbsentPrograms = %+v, want %+v", got, want)
	}
}
