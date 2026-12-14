package service

import (
	"os"
	"path/filepath"
	"testing"

	configapi "github.com/nickheyer/icebath/v2/internal/config"
	openaiprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/openai/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/speech/compatible"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

func testOpenAISpeechJob(t *testing.T) *speech.Job {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(configapi.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(configapi.ManagedSystemEnv, "")
	t.Setenv(config.KeyEnv, "")
	t.Setenv(config.AudioKeyEnv, "")
	cfg := configapi.New(dir)
	empty := func(*configapi.Config) []configapi.Option { return nil }
	emptyApps := func() []configapi.Option { return nil }
	speechconfig.Register(cfg, empty, empty, empty, empty, emptyApps)
	speechconfig.RegisterLive(cfg, empty)
	config.Register(cfg)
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
	return &speech.Job{Config: cfg}
}

// Verify speakRoute and talkRoute never leak OPENAI_API_KEY to custom or LAN base_url endpoints.
func TestSpeakAndTalkRoutesKeepOpenAIKeyOnOpenAIHosts(t *testing.T) {
	job := testOpenAISpeechJob(t)
	if err := os.WriteFile(job.Config.EnvPath(), []byte(config.KeyEnv+"=sk-main-openai-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Default OpenAI base URL receives OPENAI_API_KEY.
	if key, base, err := speakRoute(job); err != nil || key != "sk-main-openai-key" || base != openaiprovider.BaseURL {
		t.Fatalf("speakRoute(default) = (%q, %q, %v)", key, base, err)
	}
	if key, base, err := talkRoute(job); err != nil || key != "sk-main-openai-key" || base != openaiprovider.BaseURL {
		t.Fatalf("talkRoute(default) = (%q, %q, %v)", key, base, err)
	}

	// Custom LAN and third-party compatible servers receive compatible.Keyless instead of OPENAI_API_KEY.
	for _, customURL := range []string{"http://192.168.1.50:8880/v1", "https://tts.example.test/v1"} {
		if err := job.Config.Set(config.TTSBaseURL, customURL); err != nil {
			t.Fatal(err)
		}
		if err := job.Config.Set(config.LiveBaseURL, customURL); err != nil {
			t.Fatal(err)
		}
		if key, base, err := speakRoute(job); err != nil || key != compatible.Keyless || base != customURL {
			t.Fatalf("speakRoute(%s) = (%q, %q, %v), want Keyless", customURL, key, base, err)
		}
		if key, base, err := talkRoute(job); err != nil || key != compatible.Keyless || base != customURL {
			t.Fatalf("talkRoute(%s) = (%q, %q, %v), want Keyless", customURL, key, base, err)
		}
	}

	// Explicitly setting dedicated VOICE_TOOLS_OPENAI_KEY sends that dedicated key to the configured custom endpoint.
	envData := config.KeyEnv + "=sk-main-openai-key\n" + config.AudioKeyEnv + "=dedicated-audio-key\n"
	if err := os.WriteFile(job.Config.EnvPath(), []byte(envData), 0o600); err != nil {
		t.Fatal(err)
	}
	if key, _, err := speakRoute(job); err != nil || key != "dedicated-audio-key" {
		t.Fatalf("speakRoute with dedicated audio key = (%q, %v), want dedicated-audio-key", key, err)
	}
	if key, _, err := talkRoute(job); err != nil || key != "dedicated-audio-key" {
		t.Fatalf("talkRoute with dedicated audio key = (%q, %v), want dedicated-audio-key", key, err)
	}
}
