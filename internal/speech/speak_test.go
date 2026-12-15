package speech

import (
	"context"
	"sync/atomic"
	"testing"

	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

func TestUnsetStreamingProviderFollowsTheSpeaker(t *testing.T) {
	sp, cfg := testSpeechHost(t)
	sp.Register(Services{Speakers: []Voice{
		{
			Name:  "bench",
			Title: "Bench",
			Local: true,
			Ready: func(*Job) bool { return true },
		},
		{
			Name:  "cloud",
			Title: "Cloud",
			Ready: func(*Job) bool { return true },
			Stream: &Stream{
				Rank:  1,
				Ready: func(*Job) bool { return true },
				Open: func(context.Context, *Job, string) (*PCM, error) {
					return &PCM{Rate: 16000, Chunks: func(func([]byte, error) bool) {}}, nil
				},
			},
		},
	}})

	job := &Job{Speech: sp, Config: cfg}

	// tts.provider is auto (resolves to local "bench" which has no Stream) and streaming provider is unset.
	if job.Streams() {
		t.Fatal("Streams() = true when auto speaker has no Stream and streaming provider is unset")
	}

	// Explicit streaming auto selects "cloud".
	if err := cfg.Set(speechconfig.StreamingProvider, speechconfig.AutoStreaming); err != nil {
		t.Fatal(err)
	}
	if !job.Streams() {
		t.Fatal("Streams() = false when streaming provider is auto and cloud supports streaming")
	}

	// Clearing streaming provider and selecting "cloud" as speaker streams through "cloud".
	if err := cfg.Set(speechconfig.StreamingProvider, ""); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(speechconfig.TTSProvider, "cloud"); err != nil {
		t.Fatal(err)
	}
	if !job.Streams() {
		t.Fatal("Streams() = false when speaker is cloud and streaming provider is unset")
	}
}

func TestStreamSplitsAtTheStreamingVoiceLimit(t *testing.T) {
	sp, cfg := testSpeechHost(t)
	var opens atomic.Int32
	sp.Register(Services{Speakers: []Voice{
		{
			Name:  "bench",
			Title: "Bench",
			Local: true,
			Ready: func(*Job) bool { return true },
			Limit: func(*Job) int { return 4000 },
		},
		{
			Name:  "cloud",
			Title: "Cloud",
			Ready: func(*Job) bool { return true },
			Limit: func(*Job) int { return 10 },
			Stream: &Stream{
				Rank:  1,
				Ready: func(*Job) bool { return true },
				Open: func(context.Context, *Job, string) (*PCM, error) {
					opens.Add(1)
					return &PCM{
						Rate: 16000,
						Chunks: func(yield func([]byte, error) bool) {
							yield([]byte{1, 2}, nil)
						},
					}, nil
				},
			},
		},
	}})
	if err := cfg.Set(speechconfig.TTSProvider, "bench"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(speechconfig.StreamingProvider, "cloud"); err != nil {
		t.Fatal(err)
	}

	job := &Job{Speech: sp, Config: cfg}
	sink := Sink{
		Clip: func(string, int) error { return nil },
		Data: func([]byte) error { return nil },
	}
	if err := job.Speak(context.Background(), "123456789 123456789 12345", true, sink); err != nil {
		t.Fatalf("Speak = %v", err)
	}
	if got := opens.Load(); got != 3 {
		t.Fatalf("Stream.Open calls = %d, want 3", got)
	}
}
