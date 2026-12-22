// Package vad detects speech in 16 kHz mono 16-bit audio for voice mode: where an utterance starts and ends, when the user talks over a
// spoken reply, and when a transcript is only the speaker's own echo. It reads no device: callers feed it the audio they captured.
package vad

import "time"

// Audio every detector reads.
const (
	// Rate is the number of samples per second
	Rate = 16000
	// FrameMS is the number of milliseconds in one detector frame
	FrameMS = 30
	// Frame is the number of samples in one detector frame
	Frame = Rate * FrameMS / 1000
)

// frame is the length of one detector frame.
const frame = FrameMS * time.Millisecond

// Frames returns the number of 30 ms frames in d: at least 1 when d is positive, and 0 when it is not.
func Frames(d time.Duration) int {
	if d <= 0 {
		return 0
	}
	return max(1, int(d/frame))
}
