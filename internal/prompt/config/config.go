// Package config names the parts of the system prompt for the prompt builder and for the settings that choose among them.
package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Parts of the system prompt in the order they are assembled, from least to most volatile.
const (
	// Identity is who the agent is: the profile's SOUL.md, or icebath's own persona without one.
	Identity = "identity"
	// Stable is icebath's own advice, the same on every turn.
	Stable = "stable"
	// Project is the project's instruction files and the working folder.
	Project = "project"
	// Kept is saved memory and the list of skills.
	Kept = "kept"
	// Turn is the active profile, the time, and the computer's setup.
	Turn = "turn"
)

// None is a sentinel entry in a choice of parts that sends none of them, where an empty choice leaves the parts to the provider.
const None = "@none"

// Parts lists every part in assembly order.
func Parts() []string {
	return []string{Identity, Stable, Project, Kept, Turn}
}

// Holds returns a brief description of what part contains.
func Holds(part string) string {
	switch part {
	case Identity:
		return "identity"
	case Stable:
		return "advice"
	case Project:
		return "project files and folder"
	case Kept:
		return "memory and skills"
	}
	return "profile, time and setup"
}

// about returns one line on where the text of part comes from.
func about(part string) string {
	switch part {
	case Identity:
		return "Who the agent is, from the profile's SOUL.md"
	case Stable:
		return "Icebath's own guidance"
	case Project:
		return "Instruction files from the project and its folder"
	case Kept:
		return "Saved memory and the list of skills"
	}
	return "The active profile, the time and this computer's setup"
}

// Options returns every part as a setting choice, followed by the choice of none.
func Options() []config.Option {
	var options []config.Option
	for _, part := range Parts() {
		options = append(options, config.Option{Value: part, Title: strs.Capital(Holds(part)), About: about(part)})
	}
	return append(options, config.Option{Value: None, Title: "None", About: "Send no part of icebath's system prompt"})
}
