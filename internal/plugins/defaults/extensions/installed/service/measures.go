package service

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/monitoring"
)

// How a stream of a voice of an extension ended, as monitoring counts it: every piece played, cut by the person or by icebath, stalled
// before its end, or failed
const (
	streamSpoken  = "spoken"
	streamStopped = "stopped"
	streamStalled = "stalled"
	streamFailed  = "failed"
)

// How a live transcription by a recognizer of an extension ended, as monitoring counts it: its final words heard, cancelled, failed, or
// out of time
const (
	listenHeard     = "heard"
	listenCancelled = "cancelled"
	listenFailed    = "failed"
	listenTimeout   = "timeout"
)

// Kinds of event of a stream of a voice of an extension, and of a live transcription by a recognizer of one, as each ended
const (
	streamEnded = "icebath.extensions.voice"
	listenEnded = "icebath.extensions.listen"
)

// What the voices and recognizers of extensions measure: each stream and live transcription as it ends, counted by how it ended
type measures struct {
	host *monitoring.Registry
}

func (m measures) Happenings() []monitoring.Happening {
	return []monitoring.Happening{
		{Name: streamEnded, About: "A sentence a voice of an extension spoke as a stream ended",
			Labels: []monitoring.Label{{Name: "outcome", Values: []string{streamSpoken, streamStopped, streamStalled, streamFailed}}},
			Values: []string{"duration", "first"}},
		{Name: listenEnded, About: "A live transcription by a recognizer of an extension ended",
			Labels: []monitoring.Label{{Name: "outcome", Values: []string{listenHeard, listenCancelled, listenFailed, listenTimeout}}},
			Values: []string{"duration"}},
	}
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.extensions.voice.streams", About: "Sentences the voices of extensions spoke as streams, by how each ended", Unit: "{stream}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "outcome"}}, From: streamEnded},
		{Name: "icebath.extensions.voice.first", About: "How long the voices of extensions took to hand over the first piece of a sentence",
			Unit: "s", Kind: monitoring.Histogram, From: streamEnded, Value: "first"},
		{Name: "icebath.extensions.listens", About: "Live transcriptions by the recognizers of extensions, by how each ended",
			Unit: "{transcription}", Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "outcome"}}, From: listenEnded},
		{Name: "icebath.extensions.listen.duration", About: "How long the live transcriptions by the recognizers of extensions lasted",
			Unit: "s", Kind: monitoring.Histogram, From: listenEnded, Value: "duration"},
	}
}

// Tells monitoring how a stream of a voice ended, how long it lasted and how long its first piece took, none when it gave none
func (m measures) spoke(outcome string, took, first time.Duration) {
	host := m.host.Host()
	if host == nil {
		return
	}
	values := map[string]float64{"duration": took.Seconds()}
	if first > 0 {
		values["first"] = first.Seconds()
	}
	host.Tell(monitoring.Event{Name: streamEnded, Labels: map[string]string{"outcome": outcome}, Values: values})
}

// Tells monitoring how a live transcription ended and how long it lasted
func (m measures) heard(outcome string, took time.Duration) {
	host := m.host.Host()
	if host == nil {
		return
	}
	host.Tell(monitoring.Event{Name: listenEnded, Labels: map[string]string{"outcome": outcome}, Values: map[string]float64{"duration": took.Seconds()}})
}
