// Package audio records from and plays to the sound devices of the computer it runs on, tells whether that computer can do so and how
// to fix it when it cannot, and holds the audio helpers voice mode shares: cue tones and PCM codecs. Voice mode on the server's own
// computer uses it, and so does a Go client that offers its own microphone and speakers.
package audio

import (
	"errors"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/speech/portaudio"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Rate is the sample rate of the 16-bit mono blocks a capture delivers.
const Rate = 16000

// Problem is a reason this computer cannot record or play sound, and how to fix it.
type Problem struct {
	// Cause is a short clause saying what is wrong, such as "icebath is running over SSH without access to a sound server"
	Cause string
	// Fix is the sentence that tells the fix, or empty when no user action applies
	Fix string
	// Detail holds the commands that carry out the fix, one per line, or is empty
	Detail string
}

// Sentence joins Cause and Fix into sentences.
func (p Problem) Sentence() string {
	return strings.TrimSpace(strs.Capital(p.Cause) + ". " + p.Fix)
}

// Unloadable reports whether err says this build cannot load PortAudio at all.
func Unloadable(err error) bool {
	return errors.Is(err, portaudio.ErrUnsupported)
}

// MissingLibrary reports whether err says the PortAudio shared library is not installed.
func MissingLibrary(err error) bool {
	_, ok := errors.AsType[*portaudio.LibraryError](err)
	return ok
}
