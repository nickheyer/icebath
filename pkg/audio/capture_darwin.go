package audio

import (
	"context"
	"errors"
)

// permission tells how to let icebath use the microphone on a Mac.
func permission() string {
	return "Let the program that runs icebath use the microphone in System Settings › Privacy & Security › Microphone."
}

// TermuxMicrophone returns a capture that records through Termux:API, which only Termux on Android has, so on a Mac it never starts.
func TermuxMicrophone() Capture { return termuxless{} }

// termuxless is the Termux:API capture of a system without Termux.
type termuxless struct{}

func (termuxless) Start(context.Context) (<-chan []int16, error) {
	return nil, errors.New("Recording through Termux:API works only in Termux on Android.")
}

func (termuxless) Stop() error { return nil }

func (termuxless) Live() bool { return false }

func (termuxless) Err() error { return nil }
