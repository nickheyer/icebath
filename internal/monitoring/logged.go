package monitoring

import (
	"github.com/rs/zerolog"

	"github.com/nickheyer/icebath/v2/internal/logs"
)

// Kinds of event of the warnings and errors the log of the process writes
const (
	LogWarning = "icebath.log.warning"
	LogError   = "icebath.log.error"
)

// Whether an event is a warning or an error of the log rather than an event of a feature
func diagnostic(name string) bool {
	return name == LogWarning || name == LogError
}

// Labels of the warnings and errors of the log: the part of icebath that wrote it, a word of the code, and the profile it is of
var logLabels = []Label{{Name: "subsystem"}, {Name: "profile", Opaque: true}}

// Tells a warning or an error the log of the process wrote as a diagnostic event: the part of icebath its caller names, the profile it is
// of, and the cause its message and error say. Nothing of the text of the record is kept: its message, its error and every other field stay
// in the log files. Handed to the logs host in main.go, which gives each record as it writes it, masked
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

// Kinds of event of the log
func logHappenings() []Happening {
	return []Happening{
		{Name: LogWarning, About: "The log wrote a warning", Severity: Warning, Labels: logLabels},
		{Name: LogError, About: "The log wrote an error", Severity: Error, Labels: logLabels},
	}
}

// Measures of the log, counted from its warnings and errors
func logMetrics() []Metric {
	labels := []Label{{Name: "subsystem"}, {Name: CauseLabel, Values: Causes}}
	return []Metric{
		{Name: "icebath.log.warnings", About: "Warnings the log wrote, by the part of icebath that wrote them", Unit: "{record}",
			Kind: Counter, Labels: labels, From: LogWarning},
		{Name: "icebath.log.errors", About: "Errors the log wrote, by the part of icebath that wrote them", Unit: "{record}", Kind: Counter,
			Labels: labels, From: LogError},
	}
}
