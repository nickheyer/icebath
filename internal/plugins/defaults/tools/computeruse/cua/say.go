package cua

// Tone classifies the severity or role of a status output line.
type Tone int

const (
	Plain Tone = iota
	// Section heading, such as an overall health verdict.
	Step
	Good
	Warn
	Bad
	// Secondary detail, such as a hint or binary path.
	Dim
)

// Say emits a single formatted status line with its tone.
type Say func(text string, tone Tone)
