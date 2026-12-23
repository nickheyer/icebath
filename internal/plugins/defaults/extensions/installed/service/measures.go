package service

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/monitoring"
)

// Stream outcome labels for extension voices.
const (
	streamSpoken  = "spoken"
	streamStopped = "stopped"
	streamStalled = "stalled"
	streamFailed  = "failed"
)

// Live transcription outcome labels for extension recognizers: recognized speech, canceled, failed, or timed out.
const (
	listenHeard     = "heard"
	listenCancelled = "cancelled"
	listenFailed    = "failed"
	listenTimeout   = "timeout"
)

// Monitoring event names for extension voice streams and recognizer sessions.
const (
	streamEnded = "icebath.extensions.voice"
	listenEnded = "icebath.extensions.listen"
)

// measures records extension voice and recognizer outcomes.
type measures struct {
	host *monitoring.Registry
}

func (m measures) Happenings() []monitoring.Happening {
	return []monitoring.Happening{
		{Name: streamEnded, About: "An extension voice finished streaming a sentence",
			Labels: []monitoring.Label{{Name: "outcome", Values: []string{streamSpoken, streamStopped, streamStalled, streamFailed}}},
			Values: []string{"duration", "first"}},
		{Name: listenEnded, About: "An extension recognizer finished live transcription",
			Labels: []monitoring.Label{{Name: "outcome", Values: []string{listenHeard, listenCancelled, listenFailed, listenTimeout}}},
			Values: []string{"duration"}},
	}
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.extensions.voice.streams", About: "Sentences streamed by extension voices, by outcome", Unit: "{stream}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "outcome"}}, From: streamEnded},
		{Name: "icebath.extensions.voice.first", About: "Time to first audio chunk for extension voice streams",
			Unit: "s", Kind: monitoring.Histogram, From: streamEnded, Value: "first"},
		{Name: "icebath.extensions.listens", About: "Live transcriptions by extension recognizers, by outcome",
			Unit: "{transcription}", Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "outcome"}}, From: listenEnded},
		{Name: "icebath.extensions.listen.duration", About: "Duration of live transcriptions by extension recognizers",
			Unit: "s", Kind: monitoring.Histogram, From: listenEnded, Value: "duration"},
	}
}

// spoke records a voice stream outcome, total duration, and time to first audio chunk (0 if none received).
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

// heard records a live transcription outcome and duration.
func (m measures) heard(outcome string, took time.Duration) {
	host := m.host.Host()
	if host == nil {
		return
	}
	host.Tell(monitoring.Event{Name: listenEnded, Labels: map[string]string{"outcome": outcome}, Values: map[string]float64{"duration": took.Seconds()}})
}
