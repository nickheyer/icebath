package pipeline

import (
	"context"
	"encoding/json"
	"html"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Helper task that writes the summaries of the meetings
const Task = "teams_meeting_summary"

// What the helper model is told, as alpha told it
const summaryPrompt = "You summarize meeting transcripts. Return only valid JSON with keys: " +
	"summary, key_decisions, action_items, risks, confidence, confidence_notes."

// Most characters of a transcript the model reads, as alpha sent it
const promptChars = 18000

// The helper task of the summaries
func Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: Task, Title: "Teams meeting summaries", About: "Summaries of Microsoft Teams meetings from their transcripts",
		Timeout: 120, MinTimeout: 60}}
}

// What the model is handed: the meeting's id and title, its artifacts and the start of its transcript
func prompt(m Meeting, transcript string, found []Artifact) string {
	head := "Meeting ID: " + m.ID
	// The title and the artifacts are left out when the meeting has none, so no word stands in for them
	if title := strings.TrimSpace(m.Subject); title != "" {
		head += "\nTitle: " + title
	}
	if len(found) > 0 {
		var listing []string
		for _, a := range found {
			listing = append(listing, "- "+a.Kind+":"+a.ID+":"+a.Name)
		}
		head += "\nArtifacts:\n" + strings.Join(listing, "\n")
	}
	runes := []rune(transcript)
	return head + "\n\nTranscript:\n" + string(runes[:min(len(runes), promptChars)])
}

// Text items of a list the model gave, the empty ones left out
func items(value any) []string {
	list, _ := value.([]any)
	var out []string
	for _, item := range list {
		var text string
		switch v := item.(type) {
		case string:
			text = v
		default:
			data, _ := json.Marshal(v)
			text = string(data)
		}
		if text = strings.TrimSpace(text); text != "" {
			out = append(out, text)
		}
	}
	return out
}

// The summary the model's reply holds, prose or fences around its JSON ignored. false when it holds none
func parseSummary(reply string) (Summary, bool) {
	text := strings.TrimSpace(reply)
	if start, end := strings.Index(text, "{"), strings.LastIndex(text, "}"); start >= 0 && end > start {
		text = text[start : end+1]
	}
	var fields map[string]any
	if json.Unmarshal([]byte(text), &fields) != nil {
		return Summary{}, false
	}
	summary, _ := fields["summary"].(string)
	confidence, _ := fields["confidence"].(string)
	notes, _ := fields["confidence_notes"].(string)
	if strings.TrimSpace(confidence) == "" {
		confidence = "medium"
	}
	return Summary{Text: strings.TrimSpace(summary), Decisions: items(fields["key_decisions"]), Actions: items(fields["action_items"]),
		Risks: items(fields["risks"]), Confidence: strings.TrimSpace(confidence), Notes: strings.TrimSpace(notes), Model: true}, true
}

// The summary made of the transcript's lines when no model answered, as alpha made it: its first lines, and the lines that decide, act
// and warn
func heuristic(transcript string) Summary {
	var lines, lowered []string
	for line := range strings.SplitSeq(transcript, "\n") {
		if stripped := strings.Trim(strings.TrimSpace(line), " -*\t"); stripped != "" {
			lines, lowered = append(lines, stripped), append(lowered, strings.ToLower(stripped))
		}
	}
	pick := func(limit int, match func(low string) bool) []string {
		var out []string
		for i, low := range lowered {
			if len(out) < limit && match(low) {
				out = append(out, lines[i])
			}
		}
		return out
	}
	text := []rune(strings.Join(lines[:min(3, len(lines))], " "))
	summary := string(text[:min(len(text), 1200)])
	if summary == "" {
		summary = "Transcript unavailable or too sparse for a confident summary."
	}
	confidence := "medium"
	if utf8.RuneCountInString(strings.TrimSpace(transcript)) < 300 {
		confidence = "low"
	}
	return Summary{Text: summary, Confidence: confidence,
		Decisions: pick(6, func(low string) bool { return strings.Contains(low, "decide") || strings.Contains(low, "decision") }),
		Actions: pick(8, func(low string) bool {
			for _, prefix := range []string{"action:", "todo:", "next step:", "follow up:"} {
				if strings.HasPrefix(low, prefix) || strings.Contains(low, ": "+prefix) {
					return true
				}
			}
			return false
		}),
		Risks: pick(6, func(low string) bool { return strings.Contains(low, "risk") || strings.Contains(low, "blocker") }),
		Notes: "Generated with heuristic fallback because no LLM summary response was available."}
}

// Summarizes the transcript with the helper model, otherwise as alpha did without one
func summarize(ctx context.Context, client *auxiliary.Client, m Meeting, transcript string, found []Artifact) (Summary, error) {
	temperature := 0.2
	reply, err := client.Complete(ctx, auxiliary.Request{Task: Task, Temperature: &temperature, MaxTokens: 900, Messages: []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_SYSTEM, Text: summaryPrompt},
		{Role: sessionsv1.Role_ROLE_USER, Text: prompt(m, transcript, found)},
	}})
	if ctx.Err() != nil {
		return Summary{}, ctx.Err()
	}
	why := "its reply did not include a summary."
	if err == nil {
		if parsed, ok := parseSummary(reply); ok {
			return parsed, nil
		}
	} else {
		why = strs.Full(err.Error())
	}
	// Why the model wrote none goes with the summary, so whoever reads it knows what to put right
	made := heuristic(transcript)
	made.Notes += " The meeting summaries helper model did not return a summary: " + why
	return made, nil
}

// Title of a summary, otherwise the meeting's id
func (s *Summary) title(meeting string) string {
	if strings.TrimSpace(s.Title) != "" {
		return s.Title
	}
	return "Meeting " + meeting
}

// bulleted returns a summary list in Markdown. An empty list gives an empty text.
func bulleted(list []string) string {
	if len(list) == 0 {
		return ""
	}
	return "- " + strings.Join(list, "\n- ")
}

// The summary in Markdown, as alpha wrote it: the title, the summary, decisions, action items, risks and the confidence. A part with
// nothing in it is left out
func (s *Summary) Markdown(meeting string) string {
	parts := []string{"# " + s.title(meeting)}
	for _, part := range []struct{ heading, body string }{{"Summary", strings.TrimSpace(s.Text)}, {"Key Decisions", bulleted(s.Decisions)},
		{"Action Items", bulleted(s.Actions)}, {"Risks", bulleted(s.Risks)}, {"Participants", strings.Join(s.Participants, ", ")}} {
		if part.body != "" {
			parts = append(parts, "## "+part.heading+"\n"+part.body)
		}
	}
	confidence := strings.TrimSpace(s.Confidence)
	if confidence != "" {
		confidence = "Confidence: " + confidence
	}
	if s.Notes != "" {
		confidence = strings.TrimSpace(confidence + "\n" + s.Notes)
	}
	if confidence != "" {
		parts = append(parts, confidence)
	}
	return strings.Join(parts, "\n\n")
}

// The summary in HTML, as the Teams writer of alpha posted it through Graph. A part with nothing in it is left out
func (s *Summary) HTML(meeting string) string {
	var out strings.Builder
	out.WriteString("<h2>" + html.EscapeString(s.title(meeting)) + "</h2>")
	if text := strings.TrimSpace(s.Text); text != "" {
		out.WriteString("<h3>Summary</h3><p>" + html.EscapeString(text) + "</p>")
	}
	for _, section := range []struct {
		heading string
		list    []string
	}{{"Key decisions", s.Decisions}, {"Action items", s.Actions}, {"Risks", s.Risks}} {
		if len(section.list) == 0 {
			continue
		}
		out.WriteString("<h3>" + section.heading + "</h3>")
		out.WriteString("<ul>")
		for _, item := range section.list {
			out.WriteString("<li>" + html.EscapeString(item) + "</li>")
		}
		out.WriteString("</ul>")
	}
	return out.String()
}
