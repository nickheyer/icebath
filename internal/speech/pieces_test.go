package speech

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// ownVoices simulates an extension registering a catalog-backed streaming voice and a shadowed voice name.
type ownVoices struct {
	pieces *Pieces
}

func (o ownVoices) Voices(*config.Config) []Voice {
	return []Voice{
		{Name: "narrator", Title: "Narrator", Label: "Narrator from test extension",
			Catalog: &Catalog{Setting: "extensions.test.voices.narrator.voice", Picks: true, Title: "Narrator from test extension",
				Find: func(_ context.Context, _ *Job, search Search) (Page, error) {
					if search.Cursor == "" {
						return Page{Voices: []Persona{{ID: "voice-a", Name: "Voice A", Languages: []string{"en-GB"}, Gender: "Female", Rate: 24000},
							{ID: "voice-b", Name: "Voice B", Styles: []string{"narration"}}}, Next: "2", Total: 3}, nil
					}
					return Page{Voices: []Persona{{ID: "voice-a", Name: "Voice A again"}, {ID: "voice-c"}}}, nil
				}},
			Stream: &Stream{Rank: 100, Open: func(context.Context, *Job, string) (*PCM, error) { return o.pieces.PCM(), nil }}},
		// Built-in voices take precedence over extension voices with the same name.
		{Name: "herald", Title: "Herald from test extension", Label: "Herald from test extension"},
	}
}

func (ownVoices) Recognizers(*config.Config) []Recognizer { return nil }
func (ownVoices) Engines(*config.Config) []Engine         { return nil }

// read consumes up to most chunks from pcm (0 means read until completion) and returns the chunks and final error.
func read(t *testing.T, pcm *PCM, most int) ([][]byte, error) {
	t.Helper()
	var got [][]byte
	for chunk, err := range pcm.Chunks {
		if err != nil {
			return got, err
		}
		got = append(got, chunk)
		if len(got) == most {
			break
		}
	}
	return got, nil
}

func TestPiecesPlayInOrder(t *testing.T) {
	p := NewPieces(24000, 1<<20, time.Second, time.Second)
	ctx := context.Background()
	go func() {
		for _, number := range []int{2, 0, 1} {
			if !p.Put(ctx, number, []byte{byte(number)}) {
				t.Errorf("piece %d was refused", number)
			}
		}
		if !p.Put(ctx, 1, []byte{9}) {
			t.Error("duplicate piece stopped the stream")
		}
		p.End(3, nil)
	}()
	pcm := p.PCM()
	if pcm.Rate != 24000 {
		t.Fatalf("rate = %d, want 24000", pcm.Rate)
	}
	got, err := read(t, pcm, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(bytes.Join(got, nil), []byte{0, 1, 2}) {
		t.Fatalf("played %v, want ordered pieces 0, 1, 2", got)
	}
	if stopped, stalled := p.Stopped(); stopped || stalled {
		t.Fatalf("stopped = %t, stalled = %t after full playback", stopped, stalled)
	}
	select {
	case <-p.Done():
	default:
		t.Fatal("Done channel did not close after full playback")
	}
}

func TestPieceAfterCancelDropped(t *testing.T) {
	p := NewPieces(16000, 1<<20, time.Second, time.Second)
	ctx := context.Background()
	p.Put(ctx, 0, []byte{1})
	p.Put(ctx, 2, []byte{3})
	got, err := read(t, p.PCM(), 1)
	if err != nil || len(got) != 1 || !bytes.Equal(got[0], []byte{1}) {
		t.Fatalf("initial read = %v, err = %v", got, err)
	}
	if p.Put(ctx, 1, []byte{2}) {
		t.Fatal("piece inserted after reader stopped was accepted")
	}
	if stopped, stalled := p.Stopped(); !stopped || stalled {
		t.Fatalf("stopped = %t, stalled = %t after reader stopped", stopped, stalled)
	}
	if again, err := read(t, p.PCM(), 0); err != nil || len(again) != 0 {
		t.Fatalf("stopped queue still yielded %v, err = %v", again, err)
	}
}

func TestPiecesHoldBackAFastVoice(t *testing.T) {
	p := NewPieces(16000, 4, time.Second, time.Second)
	if !p.Put(context.Background(), 1, []byte{1, 1, 1, 1}) {
		t.Fatal("initial buffered piece was rejected")
	}
	waited, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if p.Put(waited, 2, []byte{2, 2}) {
		t.Fatal("piece exceeding limit was accepted without waiting for reader")
	}
	if !p.Put(context.Background(), 0, []byte{0, 0}) {
		t.Fatal("next expected piece was rejected when buffer was full")
	}
	p.End(2, nil)
	got, err := read(t, p.PCM(), 0)
	if err != nil || !bytes.Equal(bytes.Join(got, nil), []byte{0, 0, 1, 1, 1, 1}) {
		t.Fatalf("played %v, err = %v", got, err)
	}
}

func TestPiecesStallAndFail(t *testing.T) {
	stalls := NewPieces(16000, 0, time.Second, 50*time.Millisecond)
	stalls.Put(context.Background(), 0, []byte{7})
	got, err := read(t, stalls.PCM(), 0)
	if err != nil || len(got) != 1 {
		t.Fatalf("stalled stream returned %v, err = %v; expected partial audio without error", got, err)
	}
	if _, stalled := stalls.Stopped(); !stalled {
		t.Fatal("mid-stream stall was not marked as stalled")
	}
	silent := NewPieces(16000, 0, 50*time.Millisecond, time.Second)
	if _, err := read(t, silent.PCM(), 0); err == nil {
		t.Fatal("expected error when no initial audio arrived before timeout")
	}
	broke := errors.New("the extension stopped")
	fails := NewPieces(16000, 0, time.Second, time.Second)
	fails.Put(context.Background(), 0, []byte{5})
	fails.End(1, broke)
	got, err = read(t, fails.PCM(), 0)
	if !errors.Is(err, broke) || len(got) != 1 {
		t.Fatalf("failed stream played %v and ended with %v", got, err)
	}
}

func TestCatalogVoicesMergedWithBuiltIn(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	var registry Registry
	registry.Register(Services{Speakers: []Voice{{Name: "herald", Title: "Built-in herald"}}})
	pieces := NewPieces(24000, 0, time.Second, time.Second)
	registry.Register(ownVoices{pieces: pieces})
	voices := registry.Voices(cfg)
	if len(voices) != 2 || voices[0].Name != "herald" || voices[0].Title != "Built-in herald" || voices[1].Name != "narrator" {
		t.Fatalf("voices = %v; expected built-in herald then narrator without duplicate", voices)
	}
	narrator, ok := registry.Voice(cfg, "Narrator")
	if !ok || len(narrator.Choices) != 1 || narrator.Choices[0].Setting != "extensions.test.voices.narrator.voice" {
		t.Fatalf("catalog voice Choices missing expected setting: %+v", narrator.Choices)
	}
	picks, err := narrator.Choices[0].List(context.Background(), &Job{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if len(picks) != 3 || picks[0].Value != "voice-a" || picks[0].About != "en-GB · female · 24 kHz" || picks[1].About != "narration" ||
		picks[2].Value != "voice-c" || picks[2].Title != "voice-c" {
		t.Fatalf("picks = %+v", picks)
	}
	if narrator.Picker == nil || narrator.Picker.Valid("voice-a") != nil || narrator.Picker.Valid("") == nil {
		t.Fatal("catalog Picker validation did not behave as expected")
	}
	page, err := narrator.Picker.Find(context.Background(), &Job{Config: cfg}, map[string]any{"query": "voice-a", "page_size": 500})
	if err != nil {
		t.Fatal(err)
	}
	if page["count"] != 2 || page["next_page"] != "2" || page["total"] != 3 {
		t.Fatalf("find_voices returned %v", page)
	}
	pieces.Put(context.Background(), 0, []byte{1, 2})
	pieces.End(1, nil)
	pcm, err := narrator.Stream.Open(context.Background(), &Job{Config: cfg}, "Hello.")
	if err != nil {
		t.Fatal(err)
	}
	got, err := read(t, pcm, 0)
	if err != nil || !bytes.Equal(bytes.Join(got, nil), []byte{1, 2}) {
		t.Fatalf("streamed audio = %v, err = %v", got, err)
	}
}
