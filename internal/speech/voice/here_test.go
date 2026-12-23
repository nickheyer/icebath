package voice

import (
	"testing"
	"time"

	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
)

// playedReports collects what a sounding tells the conversation.
type playedReports struct {
	got []*speechv1.Played
}

func (r *playedReports) take(p *speechv1.Played) { r.got = append(r.got, p) }

// next returns the reports told since the last call.
func (r *playedReports) next() []*speechv1.Played {
	got := r.got
	r.got = nil
	return got
}

// same reports whether reports are the sentence, milliseconds and done marks of want, in order.
func same(reports []*speechv1.Played, want ...*speechv1.Played) bool {
	if len(reports) != len(want) {
		return false
	}
	for i, p := range reports {
		if p.GetSentence() != want[i].GetSentence() || p.GetMs() != want[i].GetMs() || p.GetDone() != want[i].GetDone() {
			return false
		}
	}
	return true
}

func TestSoundingAddsUpTheClipsOfASentenceAndTellsThemDoneInOrder(t *testing.T) {
	reports := &playedReports{}
	s := newSounding(reports.take)

	// The first clip of sentence 0 plays, and progress that goes back tells nothing.
	progress0, finish0 := s.clip(0)
	progress0(100 * time.Millisecond)
	progress0(80 * time.Millisecond)
	if got := reports.next(); !same(got, &speechv1.Played{Sentence: 0, Ms: 100}) {
		t.Fatalf("the first clip's progress told %v, want 100 ms of sentence 0 once", got)
	}

	// A second clip of the sentence starts while the end of the first still sounds: the sentence is both clips added up.
	progress1, finish1 := s.clip(0)
	progress1(0)
	progress0(240 * time.Millisecond)
	finish0(250*time.Millisecond, false)
	progress1(50 * time.Millisecond)
	if got := reports.next(); !same(got, &speechv1.Played{Sentence: 0, Ms: 240}, &speechv1.Played{Sentence: 0, Ms: 300}) {
		t.Fatalf("the two clips told %v, want 240 ms and then 300 ms of sentence 0", got)
	}

	// Sentence 1 has no audio. Neither sentence is done before the last clip of sentence 0 sounded to its end, and then both are, in order.
	s.complete(0)
	s.complete(1)
	if got := reports.next(); len(got) != 0 {
		t.Fatalf("told %v while a clip of sentence 0 still played, want nothing", got)
	}
	finish1(120*time.Millisecond, false)
	if got := reports.next(); !same(got, &speechv1.Played{Sentence: 0, Ms: 370, Done: true}, &speechv1.Played{Sentence: 1, Done: true}) {
		t.Fatalf("the end of sentence 0 told %v, want sentence 0 done after 370 ms and then sentence 1 done", got)
	}

	// A clip that stopped before its end leaves its sentence not done, with what sounded.
	_, finish2 := s.clip(2)
	s.complete(2)
	finish2(90*time.Millisecond, true)
	if got := reports.next(); !same(got, &speechv1.Played{Sentence: 2, Ms: 90}) {
		t.Fatalf("a clip that stopped short told %v, want 90 ms of sentence 2, not done", got)
	}

	// A sentence whose clip could not start is not done either.
	s.failed(3)
	s.complete(3)
	if got := reports.next(); !same(got, &speechv1.Played{Sentence: 3}) {
		t.Fatalf("a sentence that could not play told %v, want it not done", got)
	}

	// After a cut, the clips of the dropped reply tell nothing.
	progress4, finish4 := s.clip(4)
	s.drop()
	progress4(time.Second)
	finish4(time.Second, true)
	s.complete(5)
	if got := reports.next(); !same(got, &speechv1.Played{Sentence: 5, Done: true}) {
		t.Fatalf("after the cut told %v, want only the next reply's sentence 5", got)
	}
}
