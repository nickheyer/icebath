// Package coderun decides which tools that run code a model writes a session is offered. Running such code, a Python script or a script
// driving a browser, is running commands by another name: a session offered no tool that runs commands is offered none of them either, and
// a call of one is refused, saying why
package coderun

import (
	"cmp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// One tool as the rule sees it where a session is
type Tool struct {
	Name string
	// What a person calls the group of the tool, such as Terminal, which names the door the rule speaks of; the name when empty
	Group string
	// It runs the commands the model writes, such as the terminal
	Commands bool
	// It runs code the model writes by another name than a command, such as a Python script
	Code bool
	// It is on where the session is, and what it lacks to run there, empty when it can run
	On    bool
	Lacks string
	// It is on and lacks nothing, and what offers the session its tools leaves it out all the same, such as the toolsets of a subagent
	Left bool
}

// Why a session is offered no tool that runs commands
type Why struct {
	// Group of the first tool that runs commands as a sentence names it, lower case, such as terminal; empty when no tool runs commands
	Group string
	// Every tool that runs commands is turned off where the session is: a person's choice
	Off bool
	// One that is on and lacks nothing is left out of what the session is offered
	Left bool
	// What the first one that is on lacks to run, empty when none lacks anything
	Lacks string
}

// Places of the tools of the list a session offered them is held back from, and why: every tool that runs code, is on and lacks nothing,
// while no tool that runs commands is on, lacks nothing and is offered; none while one is
func Held(tools []Tool) ([]int, Why) {
	why, shut := Shut(tools)
	if !shut {
		return nil, Why{}
	}
	var held []int
	for i, tool := range tools {
		if tool.Code && !tool.Commands && tool.On && tool.Lacks == "" && !tool.Left {
			held = append(held, i)
		}
	}
	if len(held) == 0 {
		return nil, Why{}
	}
	return held, why
}

// Why a session offered the tools of the list is offered no tool that runs commands, true while it is offered none: the door to running
// what the model writes is shut
func Shut(tools []Tool) (Why, bool) {
	var why Why
	found, on := false, false
	for _, tool := range tools {
		if !tool.Commands {
			continue
		}
		if !found {
			found, why.Group = true, strings.ToLower(cmp.Or(tool.Group, tool.Name))
		}
		switch {
		case !tool.On:
		case tool.Lacks != "":
			on = true
			why.Lacks = cmp.Or(why.Lacks, tool.Lacks)
		case tool.Left:
			on, why.Left = true, true
		default:
			return Why{}, false
		}
	}
	why.Off = found && !on
	return why, true
}

// Why in a phrase a sentence goes on with, such as "the terminal is off"
func (w Why) Said() string {
	switch {
	case w.Group == "":
		return "nothing runs commands"
	case w.Left:
		return "the " + w.Group + " is not offered"
	case w.Lacks != "":
		return "the " + w.Group + " can't run"
	}
	return "the " + w.Group + " is off"
}

// Why the tool is not offered, as a person reads it beside the tool: whole sentences
func (w Why) Person() string {
	if w.Group == "" {
		return "It runs code the agent writes, which is running commands by another name, and nothing here runs commands, so it is not offered."
	}
	said := "It runs code the agent writes, which is running commands by another name, so it is offered only while the " + w.Group + " is, " +
		"and " + w.Said() + "."
	if w.Lacks != "" && !w.Left {
		said += " " + sentence(w.Lacks)
	}
	return said
}

// Why the tool of the name is not offered, as the model reads it when it calls the tool anyway: what was not done, and what to do instead
func (w Why) Model(name string) string {
	said := "'" + name + "' runs code you write, which is running commands by another name, and " + w.Said() + " in this session, so it is not " +
		"offered either. The tool was NOT invoked. Don't retry it."
	switch {
	case w.Group == "" || w.Left:
		return said + " Continue without it."
	case w.Lacks != "":
		return said + " " + sentence(w.Lacks) + " If the task needs it, ask the user to set the " + w.Group + " up, otherwise continue without it."
	}
	return said + " If the task needs it, ask the user to turn the " + w.Group + " on, otherwise continue without it."
}

// The text as a sentence: trimmed, its first letter in upper case and a period at its end where it has none
func sentence(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	first, size := utf8.DecodeRuneInString(text)
	text = string(unicode.ToUpper(first)) + text[size:]
	if !strings.HasSuffix(text, ".") && !strings.HasSuffix(text, "!") && !strings.HasSuffix(text, "?") {
		text += "."
	}
	return text
}
