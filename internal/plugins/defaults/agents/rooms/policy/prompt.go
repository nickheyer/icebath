package policy

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Openings of the frames icebath tells an agent things in, which a reply of a member must not pass for when another member is sent it
var frame = regexp.MustCompile(`(?i)\[(?:/?OUT-OF-BAND USER MESSAGE|CONTEXT COMPACTION|CONTEXT SUMMARY\]|END OF PRIOR CONTEXT|` +
	`PRIOR CONTEXT|Runtime note:|System note:|System:|SYSTEM\]|IMPORTANT:|Planning state preserved|ASYNC DELEGATION|` +
	`Your active task list|Skill config|Skill setup note:|This skill has supporting files|Loaded as part of the)`)

// What the opening of a frame in a reply is told with instead, so it reads as the words of a member
const quoted = "[member-quoted "

// What a member is sent for one reply
const (
	// Opening, before the messages it repeats
	opening = "Room messages since your last reply, oldest first:"
	// Line that stands for the earlier messages left out
	omitted = "  [Earlier messages were left out to fit this reply.]"
	// What it is asked of a reply it may pass on
	mayPass = "Reply with one message when you have something new to add. If you have nothing new to add, reply with exactly \"(pass)\"."
	// What it is asked of a reply the user addressed it for directly
	mustAnswer = "The user addressed you directly. Reply with your answer, your result, or what keeps you from it. Do not reply " +
		"\"(pass)\": if you can't continue, say why and what you need from the user."
)

// prompt returns the text sent to a member for one reply: the newest window messages that fit in the prompt, then the reply
// instructions. Members are named by handle and name, never by profile, so renaming a profile does not change any prompt
func prompt(found room.Room, member room.Member, window []room.Event, answer bool) (string, error) {
	ask := mayPass
	if answer {
		ask = mustAnswer
	}
	shown, left := window, false
	if len(shown) > deltaLines {
		shown, left = shown[len(shown)-deltaLines:], true
	}
	// Bytes the messages may take once the opening, the ask, the lines between them and the line for what was left out are counted
	budget := room.MaxPromptBytes - len(opening) - len(ask) - 2 - len(omitted) - 1
	var lines []string
	for i := len(shown) - 1; i >= 0; i-- {
		line := lineOf(found, shown[i], member)
		if len(line)+1 <= budget {
			lines, budget = append(lines, line), budget-len(line)-1
			continue
		}
		if len(lines) == 0 && budget > 32 {
			lines = append(lines, cut(line, budget-1, ""))
		}
		left = true
		break
	}
	if left {
		lines = append(lines, omitted)
	}
	slices.Reverse(lines)
	text := opening + "\n" + strings.Join(lines, "\n") + "\n\n" + ask
	if len(text) > room.MaxPromptBytes {
		return "", broken("The reply of @%s would be sent more than a reply may be sent.", member.Handle)
	}
	return text, nil
}

// One message as a prompt repeats it: who said it and what, the lines after the first set in under it, and the names of the files of it
// the member is handed
func lineOf(found room.Room, event room.Event, member room.Member) string {
	var who, text string
	switch said := event.Payload.(type) {
	case room.Message:
		who, text = "The user", said.Text
		if name := strs.Line(event.Actor.Name); name != "" {
			who += " (" + name + ")"
		}
	case room.Reply:
		who = "@" + said.Member
		if seat, ok := found.Member(said.Member); ok {
			who = called(seat)
		}
		text = frame.ReplaceAllStringFunc(said.Text, func(head string) string {
			return quoted + head[1:]
		})
	}
	line := "  " + who + ": " + strings.ReplaceAll(text, "\n", "\n    ")
	if files := sharedWith(event, member); len(files) > 0 {
		names := make([]string, len(files))
		for i, file := range files {
			names[i] = file.Name
		}
		line += "\n    Files: " + strings.Join(names, ", ")
	}
	return line
}

// A member as its room names it: its handle after an @, and its name after that when it has one of its own
func called(member room.Member) string {
	if name := strs.Line(member.Name); name != "" && name != member.Handle {
		return "@" + member.Handle + " (" + name + ")"
	}
	return "@" + member.Handle
}

// What a member is told on top of what every session is told: the room, who sits in it, how to address, pass and share a file
func Instructions(found room.Room, member room.Member) string {
	var others []string
	for _, seat := range found.Members {
		if seat.ID != member.ID {
			others = append(others, called(seat))
		}
	}
	others = append(others, "the user, who sends the messages the room discusses")
	return strings.Join([]string{
		fmt.Sprintf("You are %s, a member of the room \"%s\". With you sit %s.", called(member), strs.Line(found.Name), strs.And(others)),
		"",
		"How the room works:",
		"- Each user message starts a discussion. The members answer it one at a time, in rounds, and each gets everything " +
			"said since its last reply.",
		"- Address a member by its @handle to bring it into the next round, or every member at once with @all or @everyone. Do not " +
			"repeat what was said already.",
		"- Reply with one message, and only when you have something new to add. With nothing new to add, reply with exactly \"(pass)\". " +
			"When the user addresses you directly, answer: give your answer, your result, or what keeps you from it, and do not pass.",
		fmt.Sprintf("- To share a file, put MEDIA: and its absolute path on a separate line, such as MEDIA:/path/to/report.pdf, with the "+
			"path in quotes if it contains a space. A reply shares up to %d files, %s each and %s in total, with every member and the "+
			"user.", room.MaxMessageFiles, strs.Size(room.MaxFileBytes), strs.Size(room.MaxMessageBytes)),
		"- Files shared by others arrive with their messages: you see images directly, and every other file is a line \"[Shared attachment] file:\" " +
			"followed by its local path.",
		fmt.Sprintf("- A reply longer than %s is cut, so share a longer result as a file.", strs.Size(MaxTextBytes)),
		"- Your reply is posted in the room as you write it. Never reveal what was said in your other conversations.",
	}, "\n")
}
