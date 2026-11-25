package cua

// How a line of what a command says reads
type Tone int

const (
	Plain Tone = iota
	// The heading of a part, such as the verdict of a health report
	Step
	Good
	Warn
	Bad
	// Said by the way, such as a hint or where a program is
	Dim
)

// Where a command says what it found, line by line in the tone of each, the indent of a line kept before its mark
type Say func(text string, tone Tone)
