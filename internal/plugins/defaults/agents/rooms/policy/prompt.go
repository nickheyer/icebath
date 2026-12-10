package policy

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// frame matches notice prefixes wrapped around system notes to an agent so member replies cannot spoof them.
var frame = regexp.MustCompile(`(?i)\[(?:/?OUT-OF-BAND USER MESSAGE|CONTEXT COMPACTION|CONTEXT SUMMARY\]|END OF PRIOR CONTEXT|` +
	`PRIOR CONTEXT|Runtime note:|System note:|System:|SYSTEM\]|IMPORTANT:|Planning state preserved|ASYNC DELEGATION|` +
	`Your active task list|Skill config|Skill setup note:|This skill has supporting files|Loaded as part of the)`)

// quoted replaces the opening bracket in matched notice prefixes within member replies.
const quoted = "[member-quoted "

// Standard prompt fragments for member replies.
const (
	// opening precedes the message window in a reply prompt.
	opening = "Room messages since your last reply, oldest first:"
	// omitted replaces earlier messages dropped to fit within the byte budget.
	omitted = "  [Earlier messages were left out to fit this reply.]"
	// mayPass instructs a member to reply or pass.
	mayPass = "Reply with one message when you have something new to add. If you have nothing new to add, reply with exactly \"(pass)\"."
	// answering instructs an addressed member that it cannot pass.
	answering = "Reply with your answer, your result, or what blocks you. Do not reply \"(pass)\": if you cannot continue, explain why " +
		"and what you need from the user."
	// mustAnswer prompts a member directly addressed by the user.
	mustAnswer = "The user addressed you directly. " + answering
	// assignedAsk prompts a member selected by the room lead.
	assignedAsk = "Room lead @%s assigned the user message to you. " + answering
	// routedAsk prompts a member selected by automatic routing.
	routedAsk = "The room selected you to answer the user message. " + answering
	// jobAsk prompts a member addressed by a scheduled job post.
	jobAsk = "The scheduled job \"%s\" addressed you. " + answering
)

// Prompt fragments for lead routing tasks.
const (
	// routingAsk instructs the lead to assign responders without answering the message.
	routingAsk = "A message arrived without mentioning anyone, so decide who should handle it: select the members relevant to the " +
		"request, including yourself if appropriate. Do not answer the message here, because the selected members will reply next."
	// routingAnswer specifies the JSON response format for lead assignment.
	routingAnswer = `Reply with only a JSON object and nothing else, for example {"assign": ["handle"]}.`
)

// RouterSystem is the system prompt for automatic room routing calls.
const RouterSystem = "You route messages in a room where a user talks with several AI members. Decide which members the new user " +
	"message is for: select each member relevant to the request by role or area, and only those. Select everyone only when the message is " +
	"clearly for the whole room, such as a greeting, a question for all, or a request every member contributes to. Never select a member only " +
	`to acknowledge or repeat another. Reply with only a JSON object and nothing else: {"members": ["handle", ...]} or ` +
	`{"members": "everyone"}.`

// Character limits for automatic router prompt fields.
const (
	routerNotes   = 2000
	routerRole    = 300
	routerMessage = 20000
	routerLine    = 600
)

// prompt builds the reply prompt for member from window, using seated to resolve historical author labels.
func prompt(member room.Member, window []room.Event, seated map[int64][]room.Member, ask string, notes []string) (string, error) {
	head := strings.Join(append(slices.Clone(notes), opening), "\n")
	shown, left := window, false
	if len(shown) > deltaLines {
		shown, left = shown[len(shown)-deltaLines:], true
	}
	// Remaining byte budget after header, prompt footer, newlines, and truncation marker.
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
		return "", broken("Prompt for @%s exceeds the room byte limit.", member.Handle)
	}
	return text, nil
}

// contextLines formats the room purpose and notes for inclusion at the start of reply prompts.
func contextLines(settings room.Settings) []string {
	var lines []string
	if settings.Purpose != "" {
		lines = append(lines, "Room purpose, set by the user: "+settings.Purpose)
	}
	if settings.Notes != "" {
		lines = append(lines, "Room notes, shared with every member and stored by the user in room settings:")
		for _, line := range strings.Split(strings.ReplaceAll(settings.Notes, "\r\n", "\n"), "\n") {
			lines = append(lines, "  "+line)
		}
	}
	if len(lines) > 0 {
		lines = append(lines, "")
	}
	return lines
}

// routingPrompt builds the lead routing prompt listing room members and attachment metadata without file contents.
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
		return "", broken("Routing prompt for @%s exceeds the room byte limit.", lead.Handle)
	}
	return text, nil
}

// RouterPrompt builds the user prompt for automatic routing from room metadata, member roles, recent messages, and the new message.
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
	lines = append(lines, "", "New message from the user:", "  "+clipped(asked.Text, routerMessage))
	if len(asked.Files) > 0 {
		names := make([]string, len(asked.Files))
		for i, file := range asked.Files {
			names[i] = strs.Filled(file.Name, "file")
		}
		lines = append(lines, "Files with it: "+strings.Join(names, ", "))
	}
	return strings.Join(lines, "\n")
}

// clipped truncates text to at most most runes.
func clipped(text string, most int) string {
	runes := []rune(text)
	if len(runes) <= most {
		return text
	}
	return string(runes[:most])
}

// lineOf formats a thread event for a reply prompt, using roster to resolve historical reply author labels.
func lineOf(roster []room.Member, event room.Event, member room.Member) string {
	var who, text string
	switch said := event.Payload.(type) {
	case room.Message:
		who, text = "The user", said.Text
		if job := jobOf(event); job != "" {
			// Scheduled jobs are agent-generated, so neutralize notice prefixes just like member replies.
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

// unframed rewrites notice prefixes in text so they appear as quoted member output.
func unframed(text string) string {
	return frame.ReplaceAllStringFunc(text, func(head string) string {
		return quoted + head[1:]
	})
}

// jobOf returns the scheduled job name for a job message, or "" for normal user messages and other events.
func jobOf(event room.Event) string {
	if _, ok := event.Payload.(room.Message); !ok || Scheduled(event.Actor) == "" {
		return ""
	}
	return strs.Filled(strs.Line(event.Actor.Name), event.Actor.ID)
}

// called formats a member label as @handle or "@handle (Name)" when Name differs from Handle.
func called(member room.Member) string {
	if name := strs.Line(member.Name); name != "" && name != member.Handle {
		return "@" + member.Handle + " (" + name + ")"
	}
	return "@" + member.Handle
}

// Instructions builds the room participation instructions appended to a member session instructions.
func Instructions(found room.Room, member room.Member) string {
	var others []string
	for _, seat := range found.Members {
		if seat.ID != member.ID {
			others = append(others, called(seat))
		}
	}
	others = append(others, "the user, who sends the messages the room discusses")
	return strings.Join([]string{
		fmt.Sprintf("You are %s, a member of the room \"%s\". Other members: %s.", called(member), strs.Line(found.Name), strs.And(others)),
		"",
		"How the room works:",
		"- Each user message starts a discussion. Members answer one at a time in rounds, and each receives everything " +
			"posted since its last reply.",
		"- Mention a member by @handle to bring it into the next round, or mention @all or @everyone to include all members. Do not " +
			"repeat what was already posted.",
		"- Reply with one message only when you have something new to add. Otherwise reply with exactly \"(pass)\". " +
			"When addressed directly by the user, reply with your answer, your result, or what blocks you, and do not pass.",
		fmt.Sprintf("- To share a file, put MEDIA: followed by its absolute path on a separate line (e.g., MEDIA:/path/to/report.pdf, "+
			"quoting paths with spaces). A reply shares up to %d files (%s each, %s total) with all members and the "+
			"user.", room.MaxMessageFiles, strs.Size(room.MaxFileBytes), strs.Size(room.MaxMessageBytes)),
		"- Files shared by others arrive with their messages: images appear directly, and other files appear as \"[Shared attachment] file:\" " +
			"followed by the local path.",
		fmt.Sprintf("- Replies longer than %s are truncated, so share longer results as a file.", strs.Size(MaxTextBytes)),
		"- Your reply is posted to the room as written. Never reveal content from your other conversations.",
	}, "\n")
}
