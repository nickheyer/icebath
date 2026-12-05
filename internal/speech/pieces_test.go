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

// A voice of the test's own as an extension's voice reaches the speech host: it lists its voices and streams a sentence as numbered
// pieces of PCM
type ownVoices struct {
	pieces *Pieces
}

func (o ownVoices) Voices(*config.Config) []Voice {
	return []Voice{
		{Name: "narrator", Title: "Narrator", Label: "Narrator of the extension test",
			Catalog: &Catalog{Setting: "extensions.test.voices.narrator.voice", Picks: true, Title: "Narrator of the extension test",
				Find: func(_ context.Context, _ *Job, search Search) (Page, error) {
					if search.Cursor == "" {
						return Page{Voices: []Persona{{ID: "voice-a", Name: "Voice A", Languages: []string{"en-GB"}, Gender: "Female", Rate: 24000},
							{ID: "voice-b", Name: "Voice B", Styles: []string{"narration"}}}, Next: "2", Total: 3}, nil
					}
					return Page{Voices: []Persona{{ID: "voice-a", Name: "Voice A again"}, {ID: "voice-c"}}}, nil
				}},
			Stream: &Stream{Rank: 100, Open: func(context.Context, *Job, string) (*PCM, error) { return o.pieces.PCM(), nil }}},
		// A voice of a name a built in voice has, which the host leaves out
		{Name: "edge", Title: "Edge of the extension test", Label: "Edge of the extension test"},
	}
}

func (ownVoices) Recognizers(*config.Config) []Recognizer { return nil }
func (ownVoices) Engines(*config.Config) []Engine         { return nil }

// What the PCM of the pieces gives its reader, the failure it ended with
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
			t.Error("a piece played twice stopped the stream")
		}
		p.End(3, nil)
	}()
	pcm := p.PCM()
	if pcm.Rate != 24000 {
		t.Fatalf("rate %d, want 24000", pcm.Rate)
	}
	got, err := read(t, pcm, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(bytes.Join(got, nil), []byte{0, 1, 2}) {
		t.Fatalf("played %v, want the pieces 0, 1, 2 in their order", got)
	}
	if stopped, stalled := p.Stopped(); stopped || stalled {
		t.Fatalf("stopped %t stalled %t after every piece played", stopped, stalled)
	}
	select {
	case <-p.Done():
	default:
		t.Fatal("the pieces are not over once every one was played")
	}
}

func TestPieceAfterCancelDropped(t *testing.T) {
	p := NewPieces(16000, 1<<20, time.Second, time.Second)
	ctx := context.Background()
	p.Put(ctx, 0, []byte{1})
	p.Put(ctx, 2, []byte{3})
	got, err := read(t, p.PCM(), 1)
	if err != nil || len(got) != 1 || !bytes.Equal(got[0], []byte{1}) {
		t.Fatalf("read %v, %v before the user cut the speech", got, err)
	}
	if p.Put(ctx, 1, []byte{2}) {
		t.Fatal("a piece that came after the reader stopped was taken")
	}
	if stopped, stalled := p.Stopped(); !stopped || stalled {
		t.Fatalf("stopped %t stalled %t once the reader stopped", stopped, stalled)
	}
	if again, err := read(t, p.PCM(), 0); err != nil || len(again) != 0 {
		t.Fatalf("pieces stopped still play %v, %v", again, err)
	}
}

func TestPiecesHoldBackAFastVoice(t *testing.T) {
	p := NewPieces(16000, 4, time.Second, time.Second)
	if !p.Put(context.Background(), 1, []byte{1, 1, 1, 1}) {
		t.Fatal("the first piece held was refused")
	}
	waited, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if p.Put(waited, 2, []byte{2, 2}) {
		t.Fatal("a piece past the limit was taken without waiting for the reader")
	}
	if !p.Put(context.Background(), 0, []byte{0, 0}) {
		t.Fatal("the piece played next was refused while the limit was reached")
	}
	p.End(2, nil)
	got, err := read(t, p.PCM(), 0)
	if err != nil || !bytes.Equal(bytes.Join(got, nil), []byte{0, 0, 1, 1, 1, 1}) {
		t.Fatalf("played %v, %v", got, err)
	}
}

func TestPiecesStallAndFail(t *testing.T) {
	stalls := NewPieces(16000, 0, time.Second, 50*time.Millisecond)
	stalls.Put(context.Background(), 0, []byte{7})
	got, err := read(t, stalls.PCM(), 0)
	if err != nil || len(got) != 1 {
		t.Fatalf("a stall ended with %v, %v rather than what was said", got, err)
	}
	if _, stalled := stalls.Stopped(); !stalled {
		t.Fatal("a voice that went silent mid-sentence is not told as stalled")
	}
	silent := NewPieces(16000, 0, 50*time.Millisecond, time.Second)
	if _, err := read(t, silent.PCM(), 0); err == nil {
		t.Fatal("a voice that never spoke ended with no failure")
	}
	broke := errors.New("the extension stopped")
	fails := NewPieces(16000, 0, time.Second, time.Second)
	fails.Put(context.Background(), 0, []byte{5})
	fails.End(1, broke)
	got, err = read(t, fails.PCM(), 0)
	if !errors.Is(err, broke) || len(got) != 1 {
		t.Fatalf("a failed voice played %v and ended with %v", got, err)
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
	registry.Register(Services{Speakers: []Voice{{Name: "edge", Title: "Microsoft Edge TTS"}}})
	pieces := NewPieces(24000, 0, time.Second, time.Second)
	registry.Register(ownVoices{pieces: pieces})
	voices := registry.Voices(cfg)
	if len(voices) != 2 || voices[0].Name != "edge" || voices[0].Title != "Microsoft Edge TTS" || voices[1].Name != "narrator" {
		t.Fatalf("voices %v, want the built in edge, then narrator, the voice of the same name left out", voices)
	}
	narrator, ok := registry.Voice(cfg, "Narrator")
	if !ok || len(narrator.Choices) != 1 || narrator.Choices[0].Setting != "extensions.test.voices.narrator.voice" {
		t.Fatalf("the catalog of the voice is not offered as the list of its setting: %+v", narrator.Choices)
	}
	picks, err := narrator.Choices[0].List(context.Background(), &Job{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if len(picks) != 3 || picks[0].Value != "voice-a" || picks[0].About != "en-GB · female · 24 kHz" || picks[1].About != "narration" ||
		picks[2].Value != "voice-c" || picks[2].Title != "voice-c" {
		t.Fatalf("picks %+v", picks)
	}
	if narrator.Picker == nil || narrator.Picker.Valid("voice-a") != nil || narrator.Picker.Valid("") == nil {
		t.Fatal("the model can't pick a voice of the catalog")
	}
	page, err := narrator.Picker.Find(context.Background(), &Job{Config: cfg}, map[string]any{"query": "voice-a", "page_size": 500})
	if err != nil {
		t.Fatal(err)
	}
	if page["count"] != 2 || page["next_page"] != "2" || page["total"] != 3 {
		t.Fatalf("find_voices answered %v", page)
	}
	pieces.Put(context.Background(), 0, []byte{1, 2})
	pieces.End(1, nil)
	pcm, err := narrator.Stream.Open(context.Background(), &Job{Config: cfg}, "Hello.")
	if err != nil {
		t.Fatal(err)
	}
	got, err := read(t, pcm, 0)
	if err != nil || !bytes.Equal(bytes.Join(got, nil), []byte{1, 2}) {
		t.Fatalf("the stream through the host gave %v, %v", got, err)
	}
}
