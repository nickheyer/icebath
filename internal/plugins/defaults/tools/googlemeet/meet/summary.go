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

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	meetconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Helper task that writes the summary of a call
const Task = "meeting_summary"

// Most characters of a transcript the summary reads: its start and its end kept, the middle said to be left out
const (
	summaryHead = 60_000
	summaryTail = 140_000
)

// What the helper model is told of the summary it writes
const summaryPrompt = "You summarize a Google Meet call from its transcript, which was written down from the call's live captions, so " +
	"names may be missing and words misheard. Each line reads [HH:MM:SS] Speaker: text, and the notetaker's own lines are marked (this bot).\n\n" +
	"Write, in the language most of the call was in:\n" +
	"1. A two or three sentence overview: what the call was about and its outcome.\n" +
	"2. Decisions: each decision made, and who made it when the transcript says.\n" +
	"3. Action items: each task, who owns it and any date named, one per line as \"- owner: task (when)\".\n" +
	"4. Open questions: what was raised and left unanswered.\n\n" +
	"Say only what the transcript supports, quote figures and names exactly as they were said, and leave a section out when the call " +
	"gave nothing for it. Use plain Markdown headings and lists."

// The helper tasks the calls run on
func Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: Task, Title: "Meeting summaries", About: "Summaries of the Google Meet calls the bot sat in", Timeout: 120,
		Least: time.Minute}}
}

// The transcript as the summary reads it: whole while it is short, otherwise its start and end with what was left out between them said
func excerpt(lines []string) string {
	text := strings.Join(lines, "\n")
	if utf8.RuneCountInString(text) <= summaryHead+summaryTail {
		return text
	}
	runes := []rune(text)
	return string(runes[:summaryHead]) + "\n\n[... the middle of the call is left out ...]\n\n" + string(runes[len(runes)-summaryTail:])
}

// Summarizes the call of the id with the profile's helper model and delivers the summary: to the places the call or the settings name,
// otherwise to the chat that asked for it, posted there when a chat app talks to it and noted in its session either way. What became of it
// is kept with the call. A failure leaves it owed for a later look
func (m *Meet) summarize(ctx context.Context, cfg *config.Config, id string) {
	st, ok := status(cfg, id)
	if !ok || !st.SummaryOwed {
		return
	}
	lines, err := readLines(TranscriptPath(cfg, id))
	if err != nil || len(lines) == 0 {
		m.summarized(cfg, id, "The call had nothing to summarize.")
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
			log.Warn().Err(err).Str("call", id).Msg("A Google Meet call's summary could not be written, and is retried later")
		}
		return
	}
	body := strings.TrimSpace(text) + "\n\nTranscript: " + TranscriptPath(cfg, id)
	writeSummary(cfg, id, body)
	if st.Kept {
		m.summarized(cfg, id, "Kept for the icebath that asked for the call, which delivers it.")
		return
	}
	// No longer owed once it goes out: the runner tries a place that failed again by itself
	m.summarized(cfg, id, "Being delivered.")
	m.handOut(ctx, cfg, st.Deliver, st.Session, titleOf(st.URL), body, id, func(said string) { m.summarized(cfg, id, said) })
}

// What a summary of the call of the address is headed with
func titleOf(address string) string {
	return "Google Meet call " + codeOf(address)
}

// Delivers a summary: to the places named, otherwise those of the settings, otherwise to the chat of the session that asked for the call,
// posted there when a chat app talks to it and noted in the session either way, otherwise as a notice of the profile's terminals. then is
// told what became of it
func (m *Meet) handOut(ctx context.Context, cfg *config.Config, places, session, title, body, origin string, then func(said string)) {
	places = cmp.Or(strings.TrimSpace(places), strings.TrimSpace(cfg.GetString(meetconfig.Deliver)))
	posted := false
	if places == "" && session != "" {
		// The chat app the session talks through gets it in its chat, and the session a note its next reply reads
		if m.chats != nil && m.chats.Host() != nil {
			if app, chat, found := m.chats.Host().Where(cfg.Profile(), session); found {
				_, err := m.chats.Host().SayFrom(ctx, cfg.Profile(), app, chat, session, "**"+title+"**\n\n"+body)
				posted = err == nil
			}
		}
		places = "session:" + session
	}
	if places == "" {
		// Asked in a terminal with nothing named: a line in the session in front in a terminal on the profile, or a toast
		places = "notice"
	}
	m.host.Deliver(nil, cfg, places, runner.Delivery{Title: title, Text: body, Source: Source, Origin: origin, Session: session},
		func(problems string) {
			said := "Delivered to " + places + "."
			if posted {
				said = "Posted to the chat that asked for the call, and delivered to " + places + "."
			}
			if problems != "" {
				said = "Not delivered to every place: " + strs.Full(problems)
			}
			then(said)
		})
}

// Keeps the summary beside the transcript of the call
func writeSummary(cfg *config.Config, id, body string) {
	if err := writeFile(callDir(cfg, id), "summary.md", body); err != nil {
		log.Warn().Err(err).Str("call", id).Msg("The summary of a Google Meet call could not be kept")
	}
}

// Notes what became of the summary of the call, no longer owed
func (m *Meet) summarized(cfg *config.Config, id, said string) {
	st, ok := status(cfg, id)
	if !ok {
		return
	}
	st.SummaryOwed, st.SummarySaid = false, said
	writeJSON(statusPath(cfg, id), st)
}

// Chat apps of the profiles, which a summary posts to the chat that asked for its call through
func (m *Meet) Hears(chats *gateway.Registry) {
	m.chats = chats
}

// Summary of the call kept beside its transcript, empty while it has none
func Summary(cfg *config.Config, id string) string {
	data, err := os.ReadFile(filepath.Join(callDir(cfg, id), "summary.md"))
	if err != nil {
		return ""
	}
	return string(data)
}
