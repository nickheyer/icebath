package transport

import (
	"strings"
	"unicode/utf8"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// seedChars is the model's context budget, in characters, for what was said before a fresh thread: past it the oldest messages are left
// out with the "[earlier messages left out]" marker. seedResults is the budget for each tool result, which is cut with a marker past it.
const (
	seedChars   = 32_000
	seedResults = 400
)

// What opens what a fresh thread is told of the session so far
const seedHeader = "The earlier conversation in this icebath session, which the thread you are in now did not see (take it as having happened):"

// What the session said before the request's new input, as a fresh thread is told it with its instructions: each message of the user,
// of the agent and each tool result in short, the newest last, the oldest left out past the limit. Empty when nothing was said
func seed(messages []*sessionsv1.Message) string {
	var rendered []string
	for _, message := range before(messages) {
		if row := seedRow(message); row != "" {
			rendered = append(rendered, row)
		}
	}
	if len(rendered) == 0 {
		return ""
	}
	body := strings.Join(rendered, "\n\n")
	if utf8.RuneCountInString(body) > seedChars {
		runes := []rune(body)
		body = "[earlier messages left out]\n\n" + string(runes[len(runes)-seedChars:])
	}
	return seedHeader + "\n\n" + body
}

// One message of the session as a fresh thread is told it, empty for one it is not told
func seedRow(message *sessionsv1.Message) string {
	text := strings.TrimSpace(message.GetText())
	switch message.GetRole() {
	case sessionsv1.Role_ROLE_USER:
		if text != "" {
			return "[USER]\n" + text
		}
	case sessionsv1.Role_ROLE_ASSISTANT:
		var lines []string
		if text != "" {
			lines = append(lines, "[ASSISTANT]\n"+text)
		}
		var names []string
		for _, call := range message.GetToolCalls() {
			names = append(names, call.GetName())
		}
		if len(names) > 0 {
			lines = append(lines, "[ASSISTANT called tools: "+strings.Join(names, ", ")+"]")
		}
		return strings.Join(lines, "\n")
	case sessionsv1.Role_ROLE_TOOL:
		if text != "" {
			return "[TOOL RESULT]\n" + strs.Fit(text, seedResults, " ... [cut]")
		}
	}
	return ""
}

// The messages of a request before its new input, its instructions left out: everything up to the last message of the agent or a tool
func before(messages []*sessionsv1.Message) []*sessionsv1.Message {
	last := -1
	for i, message := range messages {
		if role := message.GetRole(); role == sessionsv1.Role_ROLE_ASSISTANT || role == sessionsv1.Role_ROLE_TOOL {
			last = i
		}
	}
	var out []*sessionsv1.Message
	for _, message := range messages[:last+1] {
		if message.GetRole() != sessionsv1.Role_ROLE_SYSTEM {
			out = append(out, message)
		}
	}
	return out
}

// The new input of a request: what the user and the agent's own notes said after the last message of the agent or a tool, each as the
// model is sent it, with the pictures they carry
func input(messages []*sessionsv1.Message) ([]string, []*sessionsv1.Media) {
	last := -1
	for i, message := range messages {
		if role := message.GetRole(); role == sessionsv1.Role_ROLE_ASSISTANT || role == sessionsv1.Role_ROLE_TOOL {
			last = i
		}
	}
	var texts []string
	var media []*sessionsv1.Media
	for _, message := range messages[last+1:] {
		if message.GetRole() != sessionsv1.Role_ROLE_USER {
			continue
		}
		if text := strings.TrimSpace(message.GetText()); text != "" {
			texts = append(texts, text)
		}
		media = append(media, message.GetMedia()...)
	}
	return texts, media
}

// Results of calls the request's last messages hold, by call id: those after the last message of the agent
func results(messages []*sessionsv1.Message) map[string]*sessionsv1.Message {
	last := -1
	for i, message := range messages {
		if message.GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
			last = i
		}
	}
	out := map[string]*sessionsv1.Message{}
	for _, message := range messages[last+1:] {
		if message.GetRole() == sessionsv1.Role_ROLE_TOOL && message.GetToolCallId() != "" {
			out[message.GetToolCallId()] = message
		}
	}
	return out
}

// Instructions of a request: what its system messages ahead of the session's messages say
func instructions(messages []*sessionsv1.Message) string {
	var parts []string
	for _, message := range messages {
		if message.GetRole() != sessionsv1.Role_ROLE_SYSTEM {
			break
		}
		if text := strings.TrimSpace(message.GetText()); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n\n")
}
