// Package coderun determines whether code-execution tools may be offered alongside command-execution tools and explains why when withheld.
package coderun

import (
	"cmp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Tool describes a session tool's command/code capabilities and availability.
type Tool struct {
	Name string
	// Display group name (for example, "Terminal"); defaults to Name when empty.
	Group string
	// True for tools that execute shell or remote commands.
	Commands bool
	// True for tools that execute agent-authored code (such as Python or browser scripts).
	Code bool
	// Availability and missing prerequisite description (empty if ready).
	On    bool
	Lacks string
	// True when ready but excluded from the session's toolset (such as for subagents).
	Left bool
}

// Why describes why no command-execution tool is available in a session.
type Why struct {
	// Lowercased group of the first command-execution tool, or empty if none.
	Group string
	// True when all command-execution tools are disabled in the session.
	Off bool
	// True when an available command-execution tool is excluded from the toolset.
	Left bool
	// Missing prerequisite of the first enabled command-execution tool, if any.
	Lacks string
}

// Held returns indices of enabled code-execution tools withheld because no command-execution tool is available, along with the reason.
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

// Shut reports whether command execution is unavailable in tools and explains why.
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

// Said returns a short clause describing why command execution is unavailable (e.g. "the terminal is disabled").
func (w Why) Said() string {
	switch {
	case w.Group == "":
		return "no command-execution tool is available"
	case w.Left:
		return "the " + w.Group + " is excluded"
	case w.Lacks != "":
		return "the " + w.Group + " cannot run"
	}
	return "the " + w.Group + " is disabled"
}

// Person formats a user-facing explanation of why the code-execution tool is withheld.
func (w Why) Person() string {
	if w.Group == "" {
		return "Runs agent-generated code and requires a command-execution tool, but none is available."
	}
	said := "Runs agent-generated code and requires the " + w.Group + ", but " + w.Said() + "."
	if w.Lacks != "" && !w.Left {
		said += " " + sentence(w.Lacks)
	}
	return said
}

// Model formats a model-facing error when a withheld code-execution tool is invoked.
func (w Why) Model(name string) string {
	said := "'" + name + "' executes agent-written code, so it is unavailable because " + w.Said() + " in this session. The tool was NOT invoked. Do not retry it."
	switch {
	case w.Group == "" || w.Left:
		return said + " Continue without it."
	case w.Lacks != "":
		return said + " " + sentence(w.Lacks) + " Ask the user to configure the " + w.Group + " if needed, or continue without it."
	}
	return said + " Ask the user to enable the " + w.Group + " if needed, or continue without it."
}

// sentence trims text, capitalizes its first rune, and ensures terminal punctuation.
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
