package meet

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	meetconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Task is the auxiliary task name for generating meeting summaries.
const Task = "meeting_summary"

// Character limits for the head and tail excerpts included in summary prompts.
const (
	summaryHead = 60_000
	summaryTail = 140_000
)

// System prompt for meeting summary generation.
const summaryPrompt = "Summarize a Google Meet call from its live-caption transcript. Names may be missing and words may be misheard. " +
	"Each line has the format [HH:MM:SS] Speaker: text, and the bot's own lines are marked (this bot).\n\n" +
	"Write in the primary language of the call:\n" +
	"1. Overview: two or three sentences covering the topic and outcome.\n" +
	"2. Decisions: each decision made and who made it, if stated.\n" +
	"3. Action items: each task, owner, and due date if mentioned, formatted as \"- owner: task (when)\".\n" +
	"4. Open questions: what was raised and left unanswered.\n\n" +
	"Include only facts supported by the transcript, quote figures and names verbatim, and omit empty sections. Use plain Markdown headings and lists."

// Tasks returns the auxiliary tasks registered by Google Meet.
func Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: Task, Title: "Meeting summaries", About: "Generates summaries of Google Meet call transcripts", Timeout: 120,
		Least: time.Minute}}
}

// Formats the transcript for summarization, truncating the middle if it exceeds the character limit.
func excerpt(lines []string) string {
	text := strings.Join(lines, "\n")
	if utf8.RuneCountInString(text) <= summaryHead+summaryTail {
		return text
	}
	runes := []rune(text)
	return string(runes[:summaryHead]) + "\n\n[... middle of transcript omitted ...]\n\n" + string(runes[len(runes)-summaryTail:])
}

// Generates and delivers a call summary, clearing SummaryOwed on success or leaving it set for retry on failure.
func (m *Meet) summarize(ctx context.Context, cfg *config.Config, id string) {
	st, ok := status(cfg, id)
	if !ok || !st.SummaryOwed {
		return
	}
	lines, err := readLines(TranscriptPath(cfg, id))
	if err != nil || len(lines) == 0 {
		m.summarized(cfg, id, "No transcript content to summarize.")
		return
	}
	client := &auxiliary.Client{Tasks: m.helpers.Tasks, Config: cfg, Providers: m.helpers.Providers, Transports: m.helpers.Transports,
		Credentials: m.helpers.Credentials}
	text, err := client.Complete(ctx, auxiliary.Request{Task: Task, Messages: []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_SYSTEM, Text: summaryPrompt},
		{Role: sessionsv1.Role_ROLE_USER, Text: "Transcript of the call " + st.URL + ":\n\n" + excerpt(lines)},
	}})
	if err != nil || strings.TrimSpace(text) == "" {
		if ctx.Err() == nil {
			log.Warn().Err(err).Str("call", id).Msg("Failed to generate Google Meet call summary; will retry")
		}
		return
	}
	body := strings.TrimSpace(text) + "\n\nTranscript: " + TranscriptPath(cfg, id)
	writeSummary(cfg, id, body)
	if st.Kept {
		m.summarized(cfg, id, "Saved for the requesting peer to deliver.")
		return
	}
	// Clear SummaryOwed once delivery starts; the runner retries individual failed destinations.
	m.summarized(cfg, id, "Delivering summary.")
	m.handOut(ctx, cfg, st.Deliver, st.Session, titleOf(st.URL), body, id, func(said string) { m.summarized(cfg, id, said) })
}

// Formats the summary title for a Meet URL.
func titleOf(address string) string {
	return "Google Meet call " + codeOf(address)
}

// Delivers a summary to configured destinations, the originating chat/session, or a notice, then invokes then with the outcome.
func (m *Meet) handOut(ctx context.Context, cfg *config.Config, places, session, title, body, origin string, then func(said string)) {
	places = cmp.Or(strings.TrimSpace(places), strings.TrimSpace(cfg.GetString(meetconfig.Deliver)))
	posted := false
	if places == "" && session != "" {
		// Post directly to the originating chat app if available, and also deliver to the session.
		if m.chats != nil && m.chats.Host() != nil {
			if app, chat, found := m.chats.Host().Where(cfg.Profile(), session); found {
				_, err := m.chats.Host().SayFrom(ctx, cfg.Profile(), app, chat, session, "**"+title+"**\n\n"+body)
				posted = err == nil
			}
		}
		places = "session:" + session
	}
	if places == "" {
		// Fall back to a profile notice when no destination or session is set.
		places = "notice"
	}
	m.host.Deliver(nil, cfg, places, runner.Delivery{Title: title, Text: body, Source: Source, Origin: origin, Session: session},
		func(problems string) {
			said := "Delivered to " + places + "."
			if posted {
				said = "Posted to the originating chat and delivered to " + places + "."
			}
			if problems != "" {
				said = "Partial delivery failure: " + strs.Full(problems)
			}
			then(said)
		})
}

// Writes summary.md into the call directory.
func writeSummary(cfg *config.Config, id, body string) {
	if err := writeFile(callDir(cfg, id), "summary.md", body); err != nil {
		log.Warn().Err(err).Str("call", id).Msg("Failed to save Google Meet call summary")
	}
}

// Clears SummaryOwed and records the summary outcome on the call status.
func (m *Meet) summarized(cfg *config.Config, id, said string) {
	st, ok := status(cfg, id)
	if !ok {
		return
	}
	st.SummaryOwed, st.SummarySaid = false, said
	writeJSON(statusPath(cfg, id), st)
}

// Hears sets the gateway registry used to post summaries back to originating chats.
func (m *Meet) Hears(chats *gateway.Registry) {
	m.chats = chats
}

// Summary returns the saved summary text for call id, or an empty string if none exists.
func Summary(cfg *config.Config, id string) string {
	data, err := os.ReadFile(filepath.Join(callDir(cfg, id), "summary.md"))
	if err != nil {
		return ""
	}
	return string(data)
}
