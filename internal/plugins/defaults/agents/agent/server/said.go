package server

import (
	"strings"

	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// noticeText returns the words of a notice event, plain or typed, or "" for any other event.
func noticeText(event *agentv1.WatchResponse) string {
	if noted := event.GetNoted(); noted != nil {
		return noted.GetText()
	}
	return event.GetNotice()
}

// notedEvent returns the watch event of a typed notice.
func notedEvent(notice *agentv1.Notice) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Noted{Noted: notice}}
}

// noted keeps text among the session's notices and publishes it to watchers as a notice of kind, so no client and no follower of
// the session has to recognize what it tells by its words. Requires r.mu.
func (a *Agent) noted(r *run, kind agentv1.NoticeKind, text string) {
	a.noteAs(r, text, notedEvent(&agentv1.Notice{Kind: kind, Text: text}))
}

// warned keeps text among the session's notices as something the person should heed while the session goes on. Requires r.mu.
func (a *Agent) warned(r *run, text string) {
	a.noted(r, agentv1.NoticeKind_NOTICE_KIND_WARNING, text)
}

// warn is warned for a caller that does not hold r.mu.
func (a *Agent) warn(r *run, text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a.warned(r, text)
}

// failedNoted keeps the words of a failed reply among the session's notices and tells watchers the reply failed. Requires r.mu.
func (a *Agent) failedNoted(r *run, words string) {
	a.noted(r, agentv1.NoticeKind_NOTICE_KIND_FAILED, words)
}

// refusedNoted keeps the words of input the session refused among its notices. Requires r.mu.
func (a *Agent) refusedNoted(r *run, words string) {
	a.noted(r, agentv1.NoticeKind_NOTICE_KIND_REFUSED, words)
}

// answeredText returns what the notice of a slash command says: the line the person sent, then what the command said.
func answeredText(line, said string) string {
	return echo(line) + "\n\n" + said
}

// answered keeps what the slash command in line said among the session's notices, as the answer of that command, or as a refusal of
// it when failed. Requires r.mu.
func (a *Agent) answered(r *run, line, said string, failed bool) {
	kind := agentv1.NoticeKind_NOTICE_KIND_ANSWERED
	if failed {
		kind = agentv1.NoticeKind_NOTICE_KIND_REFUSED
	}
	text := answeredText(line, said)
	a.noteAs(r, text, notedEvent(&agentv1.Notice{Kind: kind, Text: text, Command: strings.TrimSpace(line)}))
}

// postAnswer is answered for a caller that does not hold r.mu.
func (a *Agent) postAnswer(r *run, line, said string, failed bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a.answered(r, line, said, failed)
}

// noteTaken tells watchers that the session took a message sent while a reply runs, with steered the message the agent reads at its
// next step for NoticeKind_NOTICE_KIND_STEERED. The words are published in English and handed to each watcher in its own language
// (worded). Requires r.mu.
func (a *Agent) noteTaken(r *run, kind agentv1.NoticeKind, steered string) {
	notice := &agentv1.Notice{Kind: kind, Text: takenWords(lang.English(), kind, steered)}
	if kind == agentv1.NoticeKind_NOTICE_KIND_STEERED {
		notice.Steered = strs.Line(steered)
	}
	a.noteAs(r, notice.Text, notedEvent(notice))
}

// takenWords returns what a notice of kind says in language said, with steered the steering message it names, or "" for a kind that is
// no acknowledgement of input taken while a reply runs.
func takenWords(said *lang.Language, kind agentv1.NoticeKind, steered string) string {
	switch kind {
	case agentv1.NoticeKind_NOTICE_KIND_QUEUED:
		return said.T("Your message is queued. It is sent when the current reply finishes.")
	case agentv1.NoticeKind_NOTICE_KIND_STOPPING:
		return said.T("Stopping the current reply. Your message is sent next.")
	case agentv1.NoticeKind_NOTICE_KIND_STEERED:
		return said.T("The agent reads your message at its next step: “%s”.", strs.Line(steered))
	case agentv1.NoticeKind_NOTICE_KIND_REDIRECTED:
		return said.T("Redirected the reply with your correction.")
	}
	return ""
}

// stoppedWords returns what a reply says that something other than icebath's own stop stopped, in language said.
func stoppedWords(said *lang.Language) string {
	return said.T("The reply was stopped.")
}

// answersUser reports whether notice answers what the person did, an acknowledgement of their input or what a command they sent
// said, so it shows while a muted turn hides the rest.
func answersUser(notice *agentv1.Notice) bool {
	switch notice.GetKind() {
	case agentv1.NoticeKind_NOTICE_KIND_QUEUED, agentv1.NoticeKind_NOTICE_KIND_STOPPING, agentv1.NoticeKind_NOTICE_KIND_STEERED,
		agentv1.NoticeKind_NOTICE_KIND_REDIRECTED, agentv1.NoticeKind_NOTICE_KIND_ANSWERED:
		return true
	case agentv1.NoticeKind_NOTICE_KIND_REFUSED:
		return notice.GetCommand() != ""
	}
	return false
}
