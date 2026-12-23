package monitoring

import (
	"github.com/rs/zerolog"

	"github.com/lotekrelay/icebath/v2/internal/logs"
)

// Diagnostic event names emitted from process log warnings and errors.
const (
	LogWarning = "icebath.log.warning"
	LogError   = "icebath.log.error"
)

// diagnostic reports whether an event name is a log-derived diagnostic event.
func diagnostic(name string) bool {
	return name == LogWarning || name == LogError
}

// logLabels defines the subsystem and opaque profile labels for log diagnostic events.
var logLabels = []Label{{Name: "subsystem"}, {Name: "profile", Opaque: true}}

// Logged records a warning or error log entry as a diagnostic event with subsystem, profile, and classified cause.
// Raw log messages and error strings remain in local log files and are never exported.
func (m *Monitoring) Logged(level zerolog.Level, profile string, fields map[string]string) {
	name := LogWarning
	switch {
	case level < zerolog.WarnLevel || level > zerolog.PanicLevel:
		return
	case level >= zerolog.ErrorLevel:
		name = LogError
	}
	m.Tell(Event{Name: name, Cause: Classify(fields[zerolog.MessageFieldName] + "\n" + fields[zerolog.ErrorFieldName]),
		Labels: map[string]string{"subsystem": logs.Component(fields[zerolog.CallerFieldName]), "profile": profile}})
}

// logHappenings declares diagnostic log event types.
func logHappenings() []Happening {
	return []Happening{
		{Name: LogWarning, About: "Process logged a warning", Severity: Warning, Labels: logLabels},
		{Name: LogError, About: "Process logged an error", Severity: Error, Labels: logLabels},
	}
}

// logMetrics declares counter metrics derived from diagnostic log events.
func logMetrics() []Metric {
	labels := []Label{{Name: "subsystem"}, {Name: CauseLabel, Values: Causes}}
	return []Metric{
		{Name: "icebath.log.warnings", About: "Logged warnings by subsystem and cause", Unit: "{record}",
			Kind: Counter, Labels: labels, From: LogWarning},
		{Name: "icebath.log.errors", About: "Logged errors by subsystem and cause", Unit: "{record}", Kind: Counter,
			Labels: labels, From: LogError},
	}
}
