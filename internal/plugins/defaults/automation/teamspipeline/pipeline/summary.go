package pipeline

import (
	"context"
	"encoding/json"
	"html"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Task is the auxiliary task name for Teams meeting summarization.
const Task = "teams_meeting_summary"

// summaryPrompt instructs the helper model to return structured meeting summary JSON.
const summaryPrompt = "You summarize meeting transcripts. Return only valid JSON with keys: " +
	"summary, key_decisions, action_items, risks, confidence, confidence_notes."

// Tasks returns the auxiliary task definitions for the Teams pipeline.
func Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: Task, Title: "Teams meeting summaries", About: "Summaries of Microsoft Teams meetings from their transcripts",
		Timeout: 120, Least: time.Minute}}
}

// prompt formats the user message passed to the summarization model.
func prompt(m Meeting, transcript string, found []Artifact) string {
	head := "Meeting ID: " + m.ID
	// Omit empty titles and artifacts rather than substituting placeholder text.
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
	return head + "\n\nTranscript:\n" + transcript
}

// items extracts trimmed non-empty strings from a JSON array.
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

// parseSummary extracts a Summary from JSON in reply, ignoring surrounding prose or code fences.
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

// heuristic builds a fallback summary from transcript lines when the helper model fails.
func heuristic(transcript string) Summary {
	var lines, lowered []string
	for line := range strings.SplitSeq(transcript, "\n") {
		if stripped := strings.Trim(strings.TrimSpace(line), " -*\t"); stripped != "" {
			lines, lowered = append(lines, stripped), append(lowered, strings.ToLower(stripped))
		}
	}
	pick := func(match func(low string) bool) []string {
		var out []string
		for i, low := range lowered {
			if match(low) {
				out = append(out, lines[i])
			}
		}
		return out
	}
	summary := strings.Join(lines[:min(3, len(lines))], " ")
	if summary == "" {
		summary = "Transcript unavailable or too sparse for a confident summary."
	}
	confidence := "medium"
	if utf8.RuneCountInString(strings.TrimSpace(transcript)) < 300 {
		confidence = "low"
	}
	return Summary{Text: summary, Confidence: confidence,
		Decisions: pick(func(low string) bool { return strings.Contains(low, "decide") || strings.Contains(low, "decision") }),
		Actions: pick(func(low string) bool {
			for _, prefix := range []string{"action:", "todo:", "next step:", "follow up:"} {
				if strings.HasPrefix(low, prefix) || strings.Contains(low, ": "+prefix) {
					return true
				}
			}
			return false
		}),
		Risks: pick(func(low string) bool { return strings.Contains(low, "risk") || strings.Contains(low, "blocker") }),
		Notes: "Generated with heuristic fallback because no LLM summary response was available."}
}

// summarize calls the helper model to summarize transcript, falling back to heuristic on failure.
func summarize(ctx context.Context, client *auxiliary.Client, m Meeting, transcript string, found []Artifact) (Summary, error) {
	temperature := 0.2
	reply, err := client.Complete(ctx, auxiliary.Request{Task: Task, Temperature: &temperature, MaxTokens: 900, Messages: []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_SYSTEM, Text: summaryPrompt},
		{Role: sessionsv1.Role_ROLE_USER, Text: prompt(m, transcript, found)},
	}})
	if ctx.Err() != nil {
		return Summary{}, ctx.Err()
	}
	why := "model output did not contain valid summary JSON."
	if err == nil {
		if parsed, ok := parseSummary(reply); ok {
			return parsed, nil
		}
	} else {
		why = strs.Full(err.Error())
	}
	// Append the failure reason so readers understand why heuristic fallback was used.
	made := heuristic(transcript)
	made.Notes += " Helper model did not return a summary: " + why
	return made, nil
}

// title returns the summary title, falling back to the meeting ID.
func (s *Summary) title(meeting string) string {
	if strings.TrimSpace(s.Title) != "" {
		return s.Title
	}
	return "Meeting " + meeting
}

// bulleted formats list as Markdown bullet points, or "" if empty.
func bulleted(list []string) string {
	if len(list) == 0 {
		return ""
	}
	return "- " + strings.Join(list, "\n- ")
}

// Markdown renders the summary as Markdown, omitting empty sections.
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

// Teams summary copy: the text shown when the model wrote no summary, and the entry shown under a section with no items.
const (
	teamsEmpty = "No summary available."
	teamsNone  = "None"
)

// teamsSections pairs each Teams summary heading with its items, leaving out blank items.
func (s *Summary) teamsSections() []struct {
	heading string
	list    []string
} {
	filled := func(items []string) []string {
		var out []string
		for _, item := range items {
			if item = strings.TrimSpace(item); item != "" {
				out = append(out, item)
			}
		}
		return out
	}
	return []struct {
		heading string
		list    []string
	}{{"Key decisions", filled(s.Decisions)}, {"Action items", filled(s.Actions)}, {"Risks", filled(s.Risks)}}
}

// TeamsText renders the summary as the Markdown text a Teams incoming webhook posts, with every section shown and "None" under a section
// that has no items.
func (s *Summary) TeamsText(meeting string) string {
	var out strings.Builder
	out.WriteString("**" + s.title(meeting) + "**\n\nSummary: " + strs.Filled(strings.TrimSpace(s.Text), teamsEmpty))
	for _, section := range s.teamsSections() {
		out.WriteString("\n\n" + section.heading + ":")
		if len(section.list) == 0 {
			out.WriteString("\n- " + teamsNone)
		}
		for _, item := range section.list {
			out.WriteString("\n- " + item)
		}
	}
	return out.String()
}

// HTML renders the summary as HTML for Microsoft Teams posting, with every section shown and "None" under a section that has no items.
func (s *Summary) HTML(meeting string) string {
	var out strings.Builder
	out.WriteString("<h2>" + html.EscapeString(s.title(meeting)) + "</h2>")
	out.WriteString("<h3>Summary</h3><p>" + html.EscapeString(strs.Filled(strings.TrimSpace(s.Text), teamsEmpty)) + "</p>")
	for _, section := range s.teamsSections() {
		out.WriteString("<h3>" + section.heading + "</h3>")
		if len(section.list) == 0 {
			out.WriteString("<p>" + teamsNone + "</p>")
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
