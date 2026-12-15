package service

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	configapi "github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/packages"
	openaiprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/openai/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/speech/compatible"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

func testOpenAISpeechJob(t *testing.T) *speech.Job {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(configapi.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(configapi.ManagedSystemEnv, "")
	t.Setenv(config.KeyEnv, "")
	t.Setenv(config.AudioKeyEnv, "")
	t.Setenv(config.BaseURLEnv, "")
	cfg := configapi.New(dir)
	pk := packages.New(cfg)
	tm := terminal.New(cfg, nil)
	providers := provider.New(cfg)
	catalog := models.New(cfg, &providers.Registry)
	ax := auxiliary.New(cfg, &providers.Registry, catalog, nil)
	sp := speech.New(cfg, pk, tm, &providers.Registry, new(credentials.Registry), new(transport.Registry), ax, nil, new(tools.Registry))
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
	t.Cleanup(func() {
		tm.Close()
		cfg.Close()
	})
	return &speech.Job{Config: cfg, Speech: sp}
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

func TestListenRouteRules(t *testing.T) {
	const customBase = "https://stt.example.test/v1"

	t.Run("custom base in settings with main key goes keyless", func(t *testing.T) {
		job := testOpenAISpeechJob(t)
		if err := os.WriteFile(job.Config.EnvPath(), []byte(config.KeyEnv+"=sk-main-key\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := job.Config.Set(config.STTBaseURL, customBase); err != nil {
			t.Fatal(err)
		}
		key, base, err := listenRoute(job)
		if err != nil || key != compatible.Keyless || base != customBase {
			t.Fatalf("listenRoute() = (%q, %q, %v), want (%q, %q, nil)", key, base, err, compatible.Keyless, customBase)
		}
	})

	t.Run("custom base from env with main key goes keyless", func(t *testing.T) {
		job := testOpenAISpeechJob(t)
		env := config.KeyEnv + "=sk-main-key\n" + config.BaseURLEnv + "=" + customBase + "\n"
		if err := os.WriteFile(job.Config.EnvPath(), []byte(env), 0o600); err != nil {
			t.Fatal(err)
		}
		key, base, err := listenRoute(job)
		if err != nil || key != compatible.Keyless || base != customBase {
			t.Fatalf("listenRoute() = (%q, %q, %v), want (%q, %q, nil)", key, base, err, compatible.Keyless, customBase)
		}
	})

	t.Run("custom base without key goes keyless", func(t *testing.T) {
		job := testOpenAISpeechJob(t)
		if err := job.Config.Set(config.STTBaseURL, customBase); err != nil {
			t.Fatal(err)
		}
		key, base, err := listenRoute(job)
		if err != nil || key != compatible.Keyless || base != customBase {
			t.Fatalf("listenRoute() = (%q, %q, %v), want (%q, %q, nil)", key, base, err, compatible.Keyless, customBase)
		}
	})

	t.Run("default base without key is misconfigured", func(t *testing.T) {
		job := testOpenAISpeechJob(t)
		_, _, err := listenRoute(job)
		if _, ok := errors.AsType[*speech.ConfigError](err); !ok {
			t.Fatalf("listenRoute() error = %v, want *speech.ConfigError", err)
		}
	})

	t.Run("default base with main key uses main key", func(t *testing.T) {
		job := testOpenAISpeechJob(t)
		if err := os.WriteFile(job.Config.EnvPath(), []byte(config.KeyEnv+"=sk-main-key\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		key, base, err := listenRoute(job)
		if err != nil || key != "sk-main-key" || base != openaiprovider.BaseURL {
			t.Fatalf("listenRoute() = (%q, %q, %v), want (%q, %q, nil)", key, base, err, "sk-main-key", openaiprovider.BaseURL)
		}
	})

	t.Run("dedicated key with custom base uses dedicated key", func(t *testing.T) {
		job := testOpenAISpeechJob(t)
		if err := os.WriteFile(job.Config.EnvPath(), []byte(config.AudioKeyEnv+"=dedicated-key\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := job.Config.Set(config.STTBaseURL, customBase); err != nil {
			t.Fatal(err)
		}
		key, base, err := listenRoute(job)
		if err != nil || key != "dedicated-key" || base != customBase {
			t.Fatalf("listenRoute() = (%q, %q, %v), want (%q, %q, nil)", key, base, err, "dedicated-key", customBase)
		}
	})
}

func TestKeyAdvice(t *testing.T) {
	advice := keyAdvice(compatible.Keyless, "https://audio.example.test/v1")
	if !strings.Contains(advice, config.AudioKeyEnv) || !strings.Contains(advice, "audio.example.test") {
		t.Fatalf("keyAdvice(keyless, custom) = %q, want %s and host", advice, config.AudioKeyEnv)
	}
	if got := keyAdvice("dedicated-key", "https://audio.example.test/v1"); got != "" {
		t.Fatalf("keyAdvice(real key, custom) = %q, want empty", got)
	}
	if got := keyAdvice(compatible.Keyless, openaiprovider.BaseURL); got != "" {
		t.Fatalf("keyAdvice(keyless, openai) = %q, want empty", got)
	}
}

func TestKeylessUnauthorizedIncludesAdvice(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		audioKey   string
		wantAdvice bool
	}{
		{name: "keyless 401 adds advice", status: http.StatusUnauthorized, wantAdvice: true},
		{name: "keyless 500 omits advice", status: http.StatusInternalServerError, wantAdvice: false},
		{name: "keyed 401 omits advice", status: http.StatusUnauthorized, audioKey: "dedicated-key", wantAdvice: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Place a failing ffmpeg stub on PATH so HTTP 500 fallback transcoding never attempts to download ffmpeg.
			fakeBin := t.TempDir()
			if runtime.GOOS == "windows" {
				if err := os.WriteFile(filepath.Join(fakeBin, "ffmpeg.cmd"), []byte("@exit /b 1\r\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.WriteFile(filepath.Join(fakeBin, "ffmpeg"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", fakeBin)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Should-Retry", "false")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"error":{"message":"rejected"}}`))
			}))
			defer srv.Close()

			job := testOpenAISpeechJob(t)
			if tc.audioKey != "" {
				if err := os.WriteFile(job.Config.EnvPath(), []byte(config.AudioKeyEnv+"="+tc.audioKey+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for key, value := range map[string]any{
				config.STTBaseURL: srv.URL,
				config.STTModel:   "whisper-1",
				config.MaxRetries: 0,
				config.TTSBaseURL: srv.URL,
				config.TTSModel:   "tts-1",
				config.TTSVoice:   "alloy",
			} {
				if err := job.Config.Set(key, value); err != nil {
					t.Fatal(err)
				}
			}
			advice := keyAdvice(compatible.Keyless, srv.URL)
			if advice == "" {
				t.Fatal("expected non-empty advice for httptest server")
			}

			audioPath := filepath.Join(t.TempDir(), "clip.wav")
			if err := os.WriteFile(audioPath, []byte("RIFF0000WAVE"), 0o600); err != nil {
				t.Fatal(err)
			}
			transcript := transcribe(t.Context(), job, audioPath, speech.Hints{Model: "whisper-1"})
			if transcript.Success {
				t.Fatalf("transcribe() succeeded on HTTP %d", tc.status)
			}
			if got := strings.HasSuffix(transcript.Error, advice); got != tc.wantAdvice {
				t.Fatalf("transcribe error %q ends with advice = %v, want %v", transcript.Error, got, tc.wantAdvice)
			}

			outPath := filepath.Join(t.TempDir(), "out.mp3")
			_, err := synthesize(t.Context(), job, speech.Request{Text: "hello", Path: outPath})
			if err == nil {
				t.Fatalf("synthesize() succeeded on HTTP %d", tc.status)
			}
			if got := strings.HasSuffix(err.Error(), advice); got != tc.wantAdvice {
				t.Fatalf("synthesize error %q ends with advice = %v, want %v", err.Error(), got, tc.wantAdvice)
			}
		})
	}
}
