package speech

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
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
	t.Cleanup(func() { cfg.Close() })
	none := func(*config.Config) []config.Option { return nil }
	speechconfig.Register(cfg, none, none, none, none, func() []config.Option { return nil })
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	sp := &Speech{config: cfg}
	sp.Registry.host = sp
	return sp, cfg
}

// TestOutputPathNeverLandsInTheProcessFolder checks that a relative output path is refused and creates nothing, since it would resolve
// against the folder icebath was started in, and that an absolute path is kept as given without its folder being made yet.
func TestOutputPathNeverLandsInTheProcessFolder(t *testing.T) {
	j := &Job{}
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

	job := &Job{Speech: sp, Config: cfg}
	out := job.TextToSpeech(context.Background(), Call{Text: "hi"})
	if out.Success {
		t.Fatalf("TextToSpeech succeeded for unknown voice: %+v", out)
	}
	want := "Unknown text-to-speech service nobody. Choose a service in /voice."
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

	job := &Job{Speech: sp, Config: cfg}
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
	if out.Success || !strings.Contains(out.Error, "No text-to-speech service is ready. Configure a service in /voice.") {
		t.Fatalf("TextToSpeech with no ready voice = %+v", out)
	}
}

func TestSpeakingReportsChosenAndEffectiveVoice(t *testing.T) {
	sp, cfg := testSpeechHost(t)
	benchReady := true
	sp.Register(Services{Speakers: []Voice{
		{Name: "bench", Title: "Bench", Local: true, Ready: func(*Job) bool { return benchReady }},
	}})

	job := &Job{Speech: sp, Config: cfg}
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

	job := &Job{Speech: sp, Config: cfg}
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
	warmed := sp.warmVoice(context.Background(), &Job{Speech: sp, Config: cfg})
	if warmed.Action != WarmFailed || !strings.Contains(warmed.Error, "ghost") {
		t.Fatalf("warmVoice(ghost) = %+v, want Action=%q naming ghost", warmed, WarmFailed)
	}
}
