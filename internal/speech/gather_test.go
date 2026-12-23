package speech

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

// TestGatherTranscribesTheWholeRecordingAtTheEnd checks that a gathered live transcription keeps the audio it is fed as a WAV file of
// whole samples, transcribes it once at the end, and leaves no file behind however it ends.
func TestGatherTranscribesTheWholeRecordingAtTheEnd(t *testing.T) {
	sp, cfg := testSpeechHost(t)
	var recordings []*Wave
	sp.Register(Services{Recognizing: []Recognizer{{Name: "scribe", Title: "Scribe", Local: true, Rank: 1,
		Transcribe: func(_ context.Context, _ *Job, path string, _ Hints) Transcript {
			w, err := ReadWave(path)
			if err != nil {
				return Failure(err.Error())
			}
			recordings = append(recordings, w)
			return Recognizer{Name: "scribe"}.Heard("all of it")
		}}}})
	if err := cfg.Set(speechconfig.STTProvider, "scribe"); err != nil {
		t.Fatal(err)
	}
	job := sp.Job(cfg)
	ctx := t.Context()
	kept := func() []string {
		found, err := filepath.Glob(filepath.Join(job.Scratch(), "icebath-dictation-*"))
		if err != nil {
			t.Fatal(err)
		}
		return found
	}

	live, name, err := job.Gather(ctx)
	if err != nil || name != "scribe" {
		t.Fatalf("Gather() = (%v, %q, %v), want a session the scribe transcribes", live, name, err)
	}
	// A piece may end in the middle of a sample, and the next one finishes it.
	live.Push([]byte{1, 0, 2})
	live.Push([]byte{0, 3, 0, 4})
	heard := live.Finish(0)
	if !heard.Success || heard.Text != "all of it" || len(recordings) != 1 {
		t.Fatalf("Finish() = %+v after %d transcriptions, want the scribe's one transcript", heard, len(recordings))
	}
	if w := recordings[0]; w.Rate != LiveRate || w.Channels != 1 || w.Width != 2 || string(w.Frames) != string([]byte{1, 0, 2, 0, 3, 0}) {
		t.Fatalf("the recording is %+v, want the three whole samples fed at %d Hz", w, LiveRate)
	}
	live.Cancel()
	if found := kept(); len(found) != 0 {
		t.Fatalf("recordings left behind: %v", found)
	}

	// Nothing fed is no speech, and a cancelled session transcribes nothing.
	live, _, err = job.Gather(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if quiet := live.Finish(0); !quiet.Success || !quiet.NoSpeech {
		t.Fatalf("Finish() of nothing = %+v, want no speech", quiet)
	}
	live, _, err = job.Gather(ctx)
	if err != nil {
		t.Fatal(err)
	}
	live.Push([]byte{1, 0})
	live.Cancel()
	if dropped := live.Finish(0); dropped.Success || dropped.Error != "cancelled" || len(recordings) != 1 {
		t.Fatalf("Finish() after Cancel() = %+v, want it cancelled without a transcription", dropped)
	}
	if found := kept(); len(found) != 0 {
		t.Fatalf("recordings left behind: %v", found)
	}

	// A profile that cannot transcribe is refused at once.
	if err := cfg.Set(speechconfig.STTEnabled, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := job.Gather(ctx); err == nil || !strings.Contains(err.Error(), "Transcribe is off") {
		t.Fatalf("Gather() with transcription off = %v, want a refusal saying so", err)
	}
}
