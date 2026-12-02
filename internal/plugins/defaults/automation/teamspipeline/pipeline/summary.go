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
	var listing []string
	for _, a := range found {
		listing = append(listing, "- "+a.Kind+":"+a.ID+":"+a.Name)
	}
	if len(listing) == 0 {
		listing = []string{"- none"}
	}
	title := m.Subject
	if title == "" {
		title = "Unknown"
	}
	runes := []rune(transcript)
	return "Meeting ID: " + m.ID + "\nTitle: " + title + "\nArtifacts:\n" + strings.Join(listing, "\n") + "\n\nTranscript:\n" +
		string(runes[:min(len(runes), promptChars)])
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

// The summary the model's reply holds, prose or fences around its JSON ignored; false when it holds none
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

// Summarizes the transcript with the helper model, else as alpha did without one
func summarize(ctx context.Context, client *auxiliary.Client, m Meeting, transcript string, found []Artifact) (Summary, error) {
	temperature := 0.2
	reply, err := client.Complete(ctx, auxiliary.Request{Task: Task, Temperature: &temperature, MaxTokens: 900, Messages: []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_SYSTEM, Text: summaryPrompt},
		{Role: sessionsv1.Role_ROLE_USER, Text: prompt(m, transcript, found)},
	}})
	if ctx.Err() != nil {
		return Summary{}, ctx.Err()
	}
	why := "its reply held no summary."
	if err == nil {
		if parsed, ok := parseSummary(reply); ok {
			return parsed, nil
		}
	} else {
		why = strs.Full(err.Error())
	}
	// Why the model wrote none goes with the summary, so whoever reads it knows what to put right
	made := heuristic(transcript)
	made.Notes += " The helper model of meeting summaries gave none: " + why
	return made, nil
}

// Title of a summary, else the meeting's id
func (s *Summary) title(meeting string) string {
	if strings.TrimSpace(s.Title) != "" {
		return s.Title
	}
	return "Meeting " + meeting
}

// A list of the summary in Markdown, None for an empty one
func bulleted(list []string) string {
	if len(list) == 0 {
		return "- None"
	}
	return "- " + strings.Join(list, "\n- ")
}

// The summary in Markdown, as alpha wrote it: the title, the summary, decisions, action items, risks and the confidence
func (s *Summary) Markdown(meeting string) string {
	text := strings.TrimSpace(s.Text)
	if text == "" {
		text = "No summary available."
	}
	parts := []string{"# " + s.title(meeting), "## Summary\n" + text, "## Key Decisions\n" + bulleted(s.Decisions),
		"## Action Items\n" + bulleted(s.Actions), "## Risks\n" + bulleted(s.Risks)}
	if len(s.Participants) > 0 {
		parts = append(parts, "## Participants\n"+strings.Join(s.Participants, ", "))
	}
	confidence := "Confidence: " + strings.TrimSpace(s.Confidence)
	if s.Confidence == "" {
		confidence = "Confidence: unknown"
	}
	if s.Notes != "" {
		confidence += "\n" + s.Notes
	}
	return strings.Join(append(parts, confidence), "\n\n")
}

// The summary in HTML, as the Teams writer of alpha posted it through Graph
func (s *Summary) HTML(meeting string) string {
	var out strings.Builder
	out.WriteString("<h2>" + html.EscapeString(s.title(meeting)) + "</h2><h3>Summary</h3><p>")
	text := strings.TrimSpace(s.Text)
	if text == "" {
		text = "No summary available."
	}
	out.WriteString(html.EscapeString(text) + "</p>")
	for _, section := range []struct {
		heading string
		list    []string
	}{{"Key decisions", s.Decisions}, {"Action items", s.Actions}, {"Risks", s.Risks}} {
		out.WriteString("<h3>" + section.heading + "</h3>")
		if len(section.list) == 0 {
			out.WriteString("<p>None</p>")
			continue
		}
		out.WriteString("<ul>")
		for _, item := range section.list {
			out.WriteString("<li>" + html.EscapeString(item) + "</li>")
		}
		out.WriteString("</ul>")
	}
	return out.String()
}
