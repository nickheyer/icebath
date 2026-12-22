package sessions

// Tone classifies the severity of a task progress line for display.
type Tone int

const (
	// ToneSaid indicates an informational progress line.
	ToneSaid Tone = iota
	// ToneGood indicates a successful progress line.
	ToneGood
	// ToneWarn indicates a warning progress line.
	ToneWarn
	// ToneBad indicates an error progress line.
	ToneBad
)

// Progress receives task output lines with their display tone as a task executes.
type Progress func(line string, tone Tone)
