package export

import (
	"bytes"
	"cmp"
	"html/template"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	_ "embed"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

//go:embed page.html
var pageSource string

var page = template.Must(template.New("page").Parse(pageSource))

var roleClass = regexp.MustCompile(`[^A-Za-z0-9_-]`)

type htmlCall struct {
	Name, Arguments string
}

type htmlMessage struct {
	Class, Role, Icon, Time, Text, Reasoning string
	Pre                                      bool
	Delay                                    string
	Calls                                    []htmlCall
	// What the @ references of a message the person wrote attached, then the message as the model was sent it
	Attached string
}

type htmlSession struct {
	ID, Anchor, Title, Link, Short, Date, Model, Started, Prompt string
	Messages                                                     []htmlMessage
}

// Page that shows the sessions, one view each with a sidebar to pick and search them when there are several; works offline, its script
// allowed only by the nonce the page carries
func HTML(transcripts []*sessionsv1.Transcript) ([]byte, error) {
	if len(transcripts) == 0 {
		return []byte("<html><body><h1>No sessions to export.</h1></body></html>"), nil
	}
	data := struct {
		Title, Layout, Generated, Nonce string
		Multi                           bool
		Sessions                        []htmlSession
	}{Title: "icebath sessions", Layout: "layout-multi", Generated: time.Now().Format("2006-01-02 15:04:05"),
		Nonce: strs.Token(16), Multi: len(transcripts) > 1}
	if !data.Multi {
		data.Title, data.Layout = cmp.Or(transcripts[0].GetSession().GetTitle(), "Untitled session"), "layout-single"
	}
	for _, t := range transcripts {
		s := t.GetSession()
		link := strs.Fit(cmp.Or(s.GetTitle(), s.GetPreview(), "Untitled session"), 50, "…")
		view := htmlSession{ID: s.GetId(), Anchor: url.PathEscape(s.GetId()), Title: cmp.Or(s.GetTitle(), "Untitled session"), Link: link,
			Short: strs.Head(s.GetId(), 8), Date: "Unknown", Model: cmp.Or(s.GetModel(), "Unknown"), Started: "Unknown", Prompt: t.GetSystemPrompt()}
		if s.GetCreated() != nil {
			view.Date, view.Started = s.GetCreated().AsTime().Local().Format("2006-01-02"), s.GetCreated().AsTime().Local().Format("2006-01-02 15:04:05")
		}
		for i, m := range shown(t.GetMessages()) {
			role := Role(m)
			icon := map[string]string{"user": "user", "assistant": "bot", "system": "shield"}[role]
			entry := htmlMessage{Class: "message-" + roleClass.ReplaceAllString(strings.ToLower(role), "-"), Role: role, Icon: cmp.Or(icon, "terminal"),
				Time: "Unknown", Text: m.GetText(), Reasoning: m.GetReasoning(), Pre: role == "tool"}
			if m.GetTime() != nil {
				entry.Time = m.GetTime().AsTime().Local().Format("2006-01-02 15:04:05")
			}
			for _, notice := range flagged(m) {
				entry.Text += "\n\n" + notice
			}
			if i < 10 {
				entry.Delay = strconv.FormatFloat(float64(i)*0.05, 'f', -1, 64) + "s"
			}
			for _, call := range m.GetToolCalls() {
				entry.Calls = append(entry.Calls, htmlCall{Name: cmp.Or(call.GetName(), "Unknown tool"), Arguments: cmp.Or(call.GetArguments(), "{}")})
			}
			entry.Attached = attached(m)
			view.Messages = append(view.Messages, entry)
		}
		data.Sessions = append(data.Sessions, view)
	}
	var b bytes.Buffer
	if err := page.Execute(&b, data); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// What the @ references of a message attached, a line each with the tokens it took or why it attached nothing, then the message as the
// model was sent it with what they attached; empty for a message with none
func attached(m *sessionsv1.Message) string {
	if len(m.GetAttachments()) == 0 {
		return ""
	}
	var lines []string
	for _, one := range m.GetAttachments() {
		if one.GetFailure() != "" {
			lines = append(lines, one.GetReference()+": not attached. "+one.GetFailure())
			continue
		}
		lines = append(lines, one.GetReference()+": "+strs.Count(int(one.GetTokens()), "token"))
	}
	if sent := m.GetSent(); sent != "" && sent != m.GetText() {
		lines = append(lines, "", sent)
	}
	return strings.Join(lines, "\n")
}
