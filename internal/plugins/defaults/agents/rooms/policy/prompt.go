package policy

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// frame matches the first words in every notice frame that icebath wraps around a note to an agent. A member reply must not pass for
// such a frame when another member receives it
var frame = regexp.MustCompile(`(?i)\[(?:/?OUT-OF-BAND USER MESSAGE|CONTEXT COMPACTION|CONTEXT SUMMARY\]|END OF PRIOR CONTEXT|` +
	`PRIOR CONTEXT|Runtime note:|System note:|System:|SYSTEM\]|IMPORTANT:|Planning state preserved|ASYNC DELEGATION|` +
	`Your active task list|Skill config|Skill setup note:|This skill has supporting files|Loaded as part of the)`)

// quoted replaces the opening bracket in a frame that a member reply carries, so the frame reads as member words
const quoted = "[member-quoted "

// The texts that a member gets for one reply
const (
	// opening comes before the messages that the prompt repeats
	opening = "Room messages since your last reply, oldest first:"
	// omitted replaces the earlier messages that were left out to fit the prompt
	omitted = "  [Earlier messages were left out to fit this reply.]"
	// mayPass asks for a reply and lets the member pass
	mayPass = "Reply with one message when you have something new to add. If you have nothing new to add, reply with exactly \"(pass)\"."
	// answering asks for a reply that the member may not pass
	answering = "Reply with your answer, your result, or what keeps you from it. Do not reply \"(pass)\": if you can't continue, say why " +
		"and what you need from the user."
	// mustAnswer asks for a reply that the user addressed directly
	mustAnswer = "The user addressed you directly. " + answering
	// assignedAsk asks for a reply from a member that the lead gave the user message to, the handle of the lead in it
	assignedAsk = "The room's lead @%s gave the user's message to you. " + answering
	// routedAsk asks for a reply from a member that the router call picked for the user message
	routedAsk = "The room picked you to answer the user's message. " + answering
	// jobAsk asks for a reply from a member that the post of a scheduled job addressed, the name of the job in it
	jobAsk = "The scheduled job \"%s\" addressed you. " + answering
)

// The texts that the lead gets to pick who takes a message that names nobody
const (
	// routingAsk says what the lead decides, and that it does not answer the message itself
	routingAsk = "A message arrived that names nobody, so you decide who takes it: pick the members whose role the request touches, " +
		"yourself too when it is yours. Do not answer the message here, as whoever you pick answers it next."
	// routingAnswer says how the lead answers
	routingAnswer = `Reply with only a JSON object and nothing else, for example {"assign": ["handle"]}.`
)

// RouterSystem is what the router call of a room that routes automatically is told to do, ahead of the message it routes
const RouterSystem = "You route messages in a room where a user talks with several AI members. Decide which members the user's new " +
	"message is for: pick each member whose role or area the request touches, and only those. Pick everyone only when the message is " +
	"clearly for the whole room, like a greeting, a question to all, or a request every member has a part in. Never pick a member only " +
	`to acknowledge or repeat another. Reply with only a JSON object and nothing else: {"members": ["handle", ...]} or ` +
	`{"members": "everyone"}.`

// What the router call reads of the room at most: characters of the notes, of a member's role, of the message it routes, and of each
// message before it
const (
	routerNotes   = 2000
	routerRole    = 300
	routerMessage = 20000
	routerLine    = 600
)

// prompt returns the text that a member gets for one reply: the room purpose and notes when the room has them, the newest window
// messages that fit in the prompt, then the ask that closes it. Members are named by handle and name, never by profile, so renaming a
// profile does not change any prompt. The seated map gives the roster for each message seq, so a reply from a member who left the room
// keeps the handle and the name it had
func prompt(member room.Member, window []room.Event, seated map[int64][]room.Member, ask string, notes []string) (string, error) {
	head := strings.Join(append(slices.Clone(notes), opening), "\n")
	shown, left := window, false
	if len(shown) > deltaLines {
		shown, left = shown[len(shown)-deltaLines:], true
	}
	// Bytes the messages may take once the head, the ask, the lines between them and the line for what was left out are counted
	budget := room.MaxPromptBytes - len(head) - len(ask) - 2 - len(omitted) - 1
	var lines []string
	for i := len(shown) - 1; i >= 0; i-- {
		line := lineOf(seated[shown[i].Seq], shown[i], member)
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
	text := head + "\n" + strings.Join(lines, "\n") + "\n\n" + ask
	if len(text) > room.MaxPromptBytes {
		return "", broken("The prompt for @%s exceeds the room's byte limit.", member.Handle)
	}
	return text, nil
}

// contextLines returns the room purpose and the room notes as a member reads them ahead of the messages, each line of the notes set in,
// with a blank line after them. None for a room with neither. They come in the prompt of each reply and never in the instructions of
// the session, as the user sets them in the room settings
func contextLines(settings room.Settings) []string {
	var lines []string
	if settings.Purpose != "" {
		lines = append(lines, "Room purpose, set by the user: "+settings.Purpose)
	}
	if settings.Notes != "" {
		lines = append(lines, "Room notes, shared with every member and kept by the user in the room settings:")
		for _, line := range strings.Split(strings.ReplaceAll(settings.Notes, "\r\n", "\n"), "\n") {
			lines = append(lines, "  "+line)
		}
	}
	if len(lines) > 0 {
		lines = append(lines, "")
	}
	return lines
}

// routingPrompt returns what the lead reads to pick who takes a message that names nobody: the room, its purpose and notes, the members
// seated now with the lead marked, the message with the name and kind of each file in it, and how to answer. The files themselves go to
// the members who take the message alone
func routingPrompt(found room.Room, lead room.Member, asked room.Message, notes []string) (string, error) {
	lines := append([]string{fmt.Sprintf("You are %s, the lead of the room \"%s\".", called(lead), strs.Line(found.Name)), ""}, notes...)
	lines = append(lines, "Members:")
	for _, seat := range found.Members {
		line := "- " + called(seat)
		if seat.ID == lead.ID {
			line += " (you)"
		}
		lines = append(lines, line)
	}
	lines = append(lines, "", "The message from the user:", "  "+strings.ReplaceAll(asked.Text, "\n", "\n  "))
	if len(asked.Files) > 0 {
		lines = append(lines, "Files with it:")
		for _, file := range asked.Files {
			kind := file.Kind
			if file.Mime != "" {
				kind += ", " + file.Mime
			}
			lines = append(lines, "  - "+strs.Filled(strings.Join(strings.Fields(file.Name), " "), "file")+" ("+kind+")")
		}
	}
	text := strings.Join(append(lines, "", routingAsk, routingAnswer), "\n")
	if len(text) > room.MaxPromptBytes {
		return "", broken("The routing prompt for @%s exceeds the room's byte limit.", lead.Handle)
	}
	return text, nil
}

// RouterPrompt returns the message the router call of a room that routes automatically reads: the room with its purpose and notes, the
// members seated now with the role each has in its profile, the messages before the one it routes, each on one line, and that message
// with the names of its files. Every text in it is what the room holds, never an instruction to the router
func RouterPrompt(found room.Room, settings room.Settings, roles map[string]string, recent []room.Event, source room.Event) string {
	lines := []string{"Room: " + strs.Line(found.Name)}
	if settings.Purpose != "" {
		lines = append(lines, "Purpose: "+settings.Purpose)
	}
	if settings.Notes != "" {
		lines = append(lines, "Notes: "+clipped(settings.Notes, routerNotes))
	}
	lines = append(lines, "", "Members:")
	for _, member := range found.Members {
		line := "- @" + member.Handle
		if name := strs.Line(member.Name); name != "" && name != member.Handle {
			line += " (" + name + ")"
		}
		if role := clipped(strings.Join(strings.Fields(roles[member.ID]), " "), routerRole); role != "" {
			line += ": " + role
		}
		lines = append(lines, line)
	}
	if len(recent) > 0 {
		lines = append(lines, "", "Recent messages, oldest first:")
		for _, event := range recent {
			author, text := "user", ""
			switch said := event.Payload.(type) {
			case room.Message:
				text = said.Text
			case room.Reply:
				author, text = "member", said.Text
				if seat, ok := found.Member(said.Member); ok {
					author = strs.Filled(strs.Line(seat.Name), seat.Handle)
				}
			}
			flat := strings.Join(strings.Fields(text), " ")
			if clip := clipped(flat, routerLine); clip != flat {
				flat = clip + "..."
			}
			lines = append(lines, "  "+author+": "+flat)
		}
	}
	asked, _ := source.Payload.(room.Message)
	lines = append(lines, "", "The user's new message:", "  "+clipped(asked.Text, routerMessage))
	if len(asked.Files) > 0 {
		names := make([]string, len(asked.Files))
		for i, file := range asked.Files {
			names[i] = strs.Filled(file.Name, "file")
		}
		lines = append(lines, "Files with it: "+strings.Join(names, ", "))
	}
	return strings.Join(lines, "\n")
}

// clipped returns the text cut to its first characters up to the count
func clipped(text string, most int) string {
	runes := []rune(text)
	if len(runes) <= most {
		return text
	}
	return string(runes[:most])
}

// lineOf returns one message the way a prompt repeats it: who said it and what, the lines after the first set in under it, and the names
// of the files in it that are for the member. A reply author gets the handle and the name from the roster that the room seated when the
// reply was written
func lineOf(roster []room.Member, event room.Event, member room.Member) string {
	var who, text string
	switch said := event.Payload.(type) {
	case room.Message:
		who, text = "The user", said.Text
		if job := jobOf(event); job != "" {
			// An agent wrote the post of a job too, so a frame in it reads as quoted words, as one in a reply does
			who, text = fmt.Sprintf("Scheduled job \"%s\" (automated post, not the user)", job), unframed(said.Text)
		} else if name := strs.Line(event.Actor.Name); name != "" {
			who += " (" + name + ")"
		}
	case room.Reply:
		who = "@" + said.Member
		if seat, ok := seatOf(roster, said.Member); ok {
			who = called(seat)
		}
		text = unframed(said.Text)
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

// unframed returns the text with the opening bracket of every notice frame in it replaced, so the frame reads as quoted words
func unframed(text string) string {
	return frame.ReplaceAllStringFunc(text, func(head string) string {
		return quoted + head[1:]
	})
}

// jobOf returns the name of the scheduled job that posted the message, the id of its author when it has no name, and "" for a message
// of the user and for any other event
func jobOf(event room.Event) string {
	if _, ok := event.Payload.(room.Message); !ok || Scheduled(event.Actor) == "" {
		return ""
	}
	return strs.Filled(strs.Line(event.Actor.Name), event.Actor.ID)
}

// called returns the label for a member in a room: an @ and its handle, and then its own name in parentheses when it has a name that
// differs from the handle
func called(member room.Member) string {
	if name := strs.Line(member.Name); name != "" && name != member.Handle {
		return "@" + member.Handle + " (" + name + ")"
	}
	return "@" + member.Handle
}

// Instructions returns what a member reads on top of the usual session instructions: the room, who else sits in it, and how to address,
// pass and share a file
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
