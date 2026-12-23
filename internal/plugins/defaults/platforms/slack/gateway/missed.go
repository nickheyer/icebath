package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/slack-go/slack"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// threadMarks is the record kind that keeps, per direct message thread, the timestamp of the newest message the bot took there.
// marksKept caps the threads that keep one, and missedRead caps the thread messages read to catch one up.
const (
	threadMarks = "slack_thread_watermark"
	marksKept   = 4096
	missedRead  = 100
)

// threadMark is one stored thread mark.
type threadMark struct {
	TS string `json:"ts"`
}

// caughtUp returns, as a context block, the thread messages a reply in a direct message thread has missed, and records ts as the
// thread's newest taken message. Socket Mode does not replay events sent while the app was offline, so the first reply in a thread on
// each connection reads what came after the thread's mark; a thread with no mark gets its history before ts, since the bot never took
// part in it. Later replies on the same connection only move the mark. The bot's own messages are already in the session and are left
// out. A top-level message starts its own thread, so its timestamp becomes that thread's mark.
func (a *app) caughtUp(w workspace, place gateway.Chat, ts string) string {
	thread := place.Thread
	if thread == "" {
		thread = ts
	}
	key := w.team + ":" + place.ID + ":" + thread
	ctx, cancel := context.WithTimeout(a.link.Context(), 15*time.Second)
	defer cancel()
	mark, checked := a.marked(ctx, key)
	a.mark(ctx, key, ts)
	if checked || place.Thread == "" {
		return ""
	}
	found, _, _, err := w.api.GetConversationRepliesContext(ctx, &slack.GetConversationRepliesParameters{ChannelID: place.ID,
		Timestamp: thread, Oldest: mark, Latest: ts, Limit: missedRead})
	if err != nil {
		a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("Could not read the Slack thread messages sent while away")
		return ""
	}
	own := a.own()
	var lines []string
	for _, message := range found {
		m := told(message)
		// Slack timestamps share one width, so they order as strings.
		if m.TS == ts || mark != "" && m.TS <= mark || a.ours(m.User, m.BotID) {
			continue
		}
		from := a.writer(w, m)
		if text := strings.TrimSpace(a.written(w, recounted(m, w.user, own), nil)); text != "" {
			lines = append(lines, "["+strings.NewReplacer("[", "", "]", "").Replace(strs.Filled(from.Name, from.ID))+"] "+text)
		}
	}
	if len(lines) == 0 {
		return ""
	}
	header := "[Messages sent in this thread while you were away, not yet in this conversation:]"
	if mark == "" {
		header = "[Earlier messages in this thread, not yet in this conversation:]"
	}
	return header + "\n" + strings.Join(lines, "\n") + "\n[End of earlier thread messages]\n\n"
}

// marked returns the stored mark of the thread named key and whether that thread was already caught up on this connection, and notes
// that it is now. The stored marks are read once per connection.
func (a *app) marked(ctx context.Context, key string) (string, bool) {
	a.mu.Lock()
	loaded := a.marks != nil
	a.mu.Unlock()
	if !loaded {
		stored, err := a.link.Records(ctx, threadMarks)
		if err != nil {
			a.link.Log().Debug().Err(err).Msg("Could not read the Slack thread marks")
		}
		marks := map[string]string{}
		for thread, entry := range stored {
			var held threadMark
			if json.Unmarshal([]byte(entry), &held) == nil && held.TS != "" {
				marks[thread] = held.TS
			}
		}
		a.mu.Lock()
		if a.marks == nil {
			a.marks = marks
		}
		a.mu.Unlock()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	_, checked := a.caught.get(key)
	a.caught.put(key, true, marksKept)
	return a.marks[key], checked
}

// mark stores ts as the newest taken message of the thread named key, dropping the oldest thread's mark past marksKept.
func (a *app) mark(ctx context.Context, key, ts string) {
	a.mu.Lock()
	if a.marks[key] >= ts {
		a.mu.Unlock()
		return
	}
	a.marks[key] = ts
	oldest := ""
	if len(a.marks) > marksKept {
		for thread, at := range a.marks {
			if oldest == "" || at < a.marks[oldest] {
				oldest = thread
			}
		}
		delete(a.marks, oldest)
	}
	a.mu.Unlock()
	written, _ := json.Marshal(threadMark{TS: ts})
	if err := a.link.Record(ctx, threadMarks, key, string(written)); err != nil {
		a.link.Log().Debug().Err(err).Msg("Could not save a Slack thread mark")
	}
	if oldest != "" {
		if err := a.link.Record(ctx, threadMarks, oldest, ""); err != nil {
			a.link.Log().Debug().Err(err).Msg("Could not drop an old Slack thread mark")
		}
	}
}
