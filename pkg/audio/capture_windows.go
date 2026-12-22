package audio

import (
	"context"
	"errors"
)

// permission tells how to let icebath use the microphone on Windows.
func permission() string {
	return "Turn on microphone access for desktop apps in Settings › Privacy & security › Microphone."
}

// TermuxMicrophone returns a capture that records through Termux:API, which only Termux on Android has, so on Windows it never starts.
func TermuxMicrophone() Capture { return termuxless{} }

// termuxless is the Termux:API capture of a system without Termux.
type termuxless struct{}

func (termuxless) Start(context.Context) (<-chan []int16, error) {
	return nil, errors.New("Recording through Termux:API works only in Termux on Android.")
}

func (termuxless) Stop() error { return nil }

func (termuxless) Live() bool { return false }

func (termuxless) Err() error { return nil }
