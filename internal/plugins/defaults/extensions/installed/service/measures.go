package service

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/monitoring"
)

// Stream outcomes that monitoring counts for an extension voice: every piece played, cut by the user or by icebath, stalled before its end, or
// failed.
const (
	streamSpoken  = "spoken"
	streamStopped = "stopped"
	streamStalled = "stalled"
	streamFailed  = "failed"
)

// Live transcription outcomes that monitoring counts for an extension recognizer: final words heard, cancelled, failed, or timed out.
const (
	listenHeard     = "heard"
	listenCancelled = "cancelled"
	listenFailed    = "failed"
	listenTimeout   = "timeout"
)

// Event names for the end of an extension voice's stream and the end of an extension recognizer's live transcription.
const (
	streamEnded = "icebath.extensions.voice"
	listenEnded = "icebath.extensions.listen"
)

// measures reports extension voice and recognizer metrics: each stream and live transcription when it ends, counted by outcome.
type measures struct {
	host *monitoring.Registry
}

func (m measures) Happenings() []monitoring.Happening {
	return []monitoring.Happening{
		{Name: streamEnded, About: "An extension voice finished streaming a sentence",
			Labels: []monitoring.Label{{Name: "outcome", Values: []string{streamSpoken, streamStopped, streamStalled, streamFailed}}},
			Values: []string{"duration", "first"}},
		{Name: listenEnded, About: "An extension recognizer's live transcription ended",
			Labels: []monitoring.Label{{Name: "outcome", Values: []string{listenHeard, listenCancelled, listenFailed, listenTimeout}}},
			Values: []string{"duration"}},
	}
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.extensions.voice.streams", About: "Sentences streamed by extension voices, by outcome", Unit: "{stream}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "outcome"}}, From: streamEnded},
		{Name: "icebath.extensions.voice.first", About: "Time until the first piece of an extension voice's streamed sentence",
			Unit: "s", Kind: monitoring.Histogram, From: streamEnded, Value: "first"},
		{Name: "icebath.extensions.listens", About: "Live transcriptions by extension recognizers, by outcome",
			Unit: "{transcription}", Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "outcome"}}, From: listenEnded},
		{Name: "icebath.extensions.listen.duration", About: "Duration of live transcriptions by extension recognizers",
			Unit: "s", Kind: monitoring.Histogram, From: listenEnded, Value: "duration"},
	}
}

// spoke reports a voice stream's outcome, its duration and its first piece's delay to monitoring. first is 0 when the stream did not
// give a piece.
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

// heard reports a live transcription's outcome and duration to monitoring.
func (m measures) heard(outcome string, took time.Duration) {
	host := m.host.Host()
	if host == nil {
		return
	}
	host.Tell(monitoring.Event{Name: listenEnded, Labels: map[string]string{"outcome": outcome}, Values: map[string]float64{"duration": took.Seconds()}})
}
