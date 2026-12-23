package speech

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

// heardVoicing records what a reading hands on, in order.
type heardVoicing struct {
	mu     sync.Mutex
	events []string
	audio  map[int]string
	hold   chan struct{}
}

func (v *heardVoicing) Sentence(index int, text string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.events = append(v.events, fmt.Sprintf("sentence %d %s", index, text))
	return nil
}

func (v *heardVoicing) Clip(format string, rate int) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.events = append(v.events, fmt.Sprintf("clip %s %d", format, rate))
	return nil
}

func (v *heardVoicing) Data(data []byte) error {
	if v.hold != nil {
		<-v.hold
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.events = append(v.events, "data "+string(data))
	return nil
}

func (v *heardVoicing) Said(index int) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.events = append(v.events, fmt.Sprintf("said %d", index))
	return nil
}

func (v *heardVoicing) heard() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]string(nil), v.events...)
}

// streamingVoice registers a voice that streams each sentence back as its own text, the later sentences faster, so their synthesis
// finishes out of order.
func streamingVoice(t *testing.T) (*Speech, *Job) {
	t.Helper()
	sp, cfg := testSpeechHost(t)
	sp.Register(Services{Speakers: []Voice{{Name: "parrot", Title: "Parrot", Local: true, Ready: func(*Job) bool { return true },
		Stream: &Stream{Open: func(_ context.Context, _ *Job, text string) (*PCM, error) {
			delay := time.Duration(max(0, 60-len(text))) * time.Millisecond
			return &PCM{Rate: 16000, Chunks: func(yield func([]byte, error) bool) {
				time.Sleep(delay)
				yield([]byte(text), nil)
			}}, nil
		}}}}})
	if err := cfg.Set(speechconfig.TTSProvider, "parrot"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(speechconfig.StreamingMinLen, 1); err != nil {
		t.Fatal(err)
	}
	return sp, sp.Job(cfg)
}

// finished waits for the reading to end.
func finished(t *testing.T, r *Reading) {
	t.Helper()
	select {
	case <-r.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the reading never finished")
	}
}

func TestReadingSpeaksSentencesInOrderUnderPrefetch(t *testing.T) {
	_, job := streamingVoice(t)
	into := &heardVoicing{}
	r := job.Read(context.Background(), into)
	if !r.Streams() {
		t.Fatal("the reading does not stream with a streaming voice")
	}
	r.Feed("First one is long enough. Two. ")
	r.Feed("Three! Four?")
	r.Close(false)
	finished(t, r)
	events := into.heard()
	var spoken []string
	for at, index := 0, 0; at < len(events); at, index = at+4, index+1 {
		var text string
		if _, err := fmt.Sscanf(events[at], "sentence %d", new(int)); err != nil || at+3 >= len(events) {
			t.Fatalf("reading = %q, want sentence, clip, data and said for each sentence", events)
		}
		text = strings.TrimPrefix(events[at], fmt.Sprintf("sentence %d ", index))
		want := []string{fmt.Sprintf("sentence %d %s", index, text), "clip pcm 16000", "data " + text, fmt.Sprintf("said %d", index)}
		for i, event := range want {
			if events[at+i] != event {
				t.Fatalf("reading = %q, want %q at %d: sentences in order, each with its own audio", events, event, at+i)
			}
		}
		spoken = append(spoken, text)
	}
	if got := strings.Join(spoken, " "); got != "First one is long enough. Two. Three! Four?" {
		t.Fatalf("spoken = %q, want the whole reply in order", got)
	}
	if !r.Sounded(context.Background()) {
		t.Fatal("Sounded() = false after audio reached the voicing")
	}
}

func TestReadingSpillsAPausedReply(t *testing.T) {
	_, job := streamingVoice(t)
	into := &heardVoicing{}
	r := job.Read(context.Background(), into)
	long := strings.Repeat("word ", 30)
	r.Feed(long)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(strings.Join(into.heard(), "|"), "said 0") {
		if time.Now().After(deadline) {
			t.Fatal("a reply that paused with more than 100 characters waiting was never spoken")
		}
		time.Sleep(20 * time.Millisecond)
	}
	r.Close(false)
	finished(t, r)
}

func TestReadingRestartDropsUnspokenText(t *testing.T) {
	_, job := streamingVoice(t)
	into := &heardVoicing{}
	r := job.Read(context.Background(), into)
	r.Feed("Kept sentence. Half of a")
	r.Restart()
	r.Feed("new one.")
	r.Close(false)
	finished(t, r)
	got := strings.Join(into.heard(), "|")
	if !strings.Contains(got, "Kept sentence.") || strings.Contains(got, "Half of a") || !strings.Contains(got, "new one.") {
		t.Fatalf("reading = %s, want the half sentence dropped by the restart", got)
	}
}

func TestReadingCutStopsAtOnce(t *testing.T) {
	_, job := streamingVoice(t)
	into := &heardVoicing{hold: make(chan struct{})}
	r := job.Read(context.Background(), into)
	r.Feed("One. Two. Three.")
	r.Flush()
	r.Close(true)
	close(into.hold)
	finished(t, r)
	if got := strings.Join(into.heard(), "|"); strings.Contains(got, "said 2") {
		t.Fatalf("reading = %s, want nothing more said after the cut", got)
	}
}
