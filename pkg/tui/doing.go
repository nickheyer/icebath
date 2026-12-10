package tui

import (
	"image"
	"time"
)

// Doing is implemented by session cards to expose live activity state to companions such as pets.
type Doing interface {
	// Doing returns the current session activity snapshot. Called on the UI loop.
	Doing() Activity
}

// Activity describes the live state and recent events of a session.
type Activity struct {
	// Busy, Waiting, Tool, and Thinking indicate active generation, pending user input, tool execution, and reasoning.
	Busy, Waiting, Tool, Thinking bool
	// Ended, Failed, Said, and Last record timestamps for the last completed reply, failure, sent prompt, and general activity.
	// Finished indicates all tasks completed on Ended; Message holds the prompt text for Said.
	Ended    time.Time
	Finished bool
	Failed   time.Time
	Said     time.Time
	Message  string
	Last     time.Time
	// Spot is the screen cell representing the active focus (prompt, composer, or latest output line); Spotted is false when unavailable.
	Spot    image.Point
	Spotted bool
}
