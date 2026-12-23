package gateway

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/slack-go/slack"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	slackconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/slack/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// streamPiece is Slack's 12,000-character limit per streamed message; longer replies continue in a new stream.
// streamIdle closes inactive streams after 15 minutes without updates.
const (
	streamPiece = 12000
	streamIdle  = 15 * time.Minute
)

// unstreamable lists Slack error codes indicating native reply streaming is unavailable for this app.
var unstreamable = []string{"not_allowed", "missing_scope", "feature_not_enabled", "invalid_method", "unknown_method", "method_deprecated",
	"not_authed", "streaming_not_allowed"}

// flow tracks an active streamed or update-based draft reply in a thread or channel.
type flow struct {
	// Current message timestamp and prior streamed timestamps if the stream split across messages.
	ts     string
	before []string
	// True when using Slack native streaming instead of chat.update.
	native bool
	// Content sent so far; base is the byte offset of the active native stream message.
	sent string
	base int
	// Last update time for idle cleanup.
	touched time.Time
}

// spot returns the composite key identifying a chat and thread.
func spot(place gateway.Chat) string {
	return place.ID + "\x00" + place.Thread
}

// flowOf returns the active draft flow for place, or nil.
func (a *app) flowOf(place gateway.Chat) *flow {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.flows[spot(place)]
}

// keep stores or removes the active draft flow for place.
func (a *app) keep(place gateway.Chat, f *flow) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if f == nil {
		delete(a.flows, spot(place))
		return
	}
	if a.flows == nil {
		a.flows = map[string]*flow{}
	}
	a.flows[spot(place)] = f
}

// streams reports whether native Slack streaming can be used for place under current unfurl settings.
func (a *app) streams(place gateway.Chat) bool {
	cfg := a.link.Config
	return place.Thread != "" && !a.unstreamed.Load() && !cfg.GetBool(slackconfig.LinkPreviews) && cfg.GetBool(slackconfig.MediaPreviews)
}

// DraftRich streams markdown into a Slack thread via native streaming, returning false if native streaming is unavailable.
func (a *app) DraftRich(ctx context.Context, place gateway.Chat, markdown string) bool {
	if !a.streams(place) || strings.TrimSpace(markdown) == "" {
		return false
	}
	a.idle(ctx)
	f := a.flowOf(place)
	if f != nil && !f.native {
		return false
	}
	w := a.at(place)
	var err error
	switch {
	case f == nil:
		f, err = a.begin(ctx, w, place, markdown)
	case markdown == f.sent:
		return true
	case strings.HasPrefix(markdown, f.sent):
		err = a.grow(ctx, w, place, f, markdown)
	default:
		a.gone(ctx, w, place, f)
		f, err = a.begin(ctx, w, place, markdown)
	}
	a.keep(place, f)
	if err == nil {
		return true
	}
	if !a.streamless(err) {
		a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("Failed to stream reply into Slack message")
	}
	return false
}

// streamless checks if err indicates Slack streaming is disabled for the app and caches that state.
func (a *app) streamless(err error) bool {
	for _, word := range unstreamable {
		if strings.Contains(err.Error(), word) {
			if !a.unstreamed.Swap(true) {
				a.link.Log().Warn().Err(err).Msg("Slack streaming is unavailable for this app; falling back to message edits without task cards. " +
					"Enable Agents & AI Apps with assistant:write at api.slack.com/apps to enable streaming")
			}
			return true
		}
	}
	return false
}

// streaming builds Slack options for starting a stream chunk in place.
func (a *app) streaming(w workspace, place gateway.Chat, piece string) []slack.MsgOption {
	return append([]slack.MsgOption{slack.MsgOptionTS(place.Thread), slack.MsgOptionMarkdownText(piece)}, a.recipients(w, place)...)
}

// recipients returns recipient user and team options for channel streams when a recent sender is known.
func (a *app) recipients(w workspace, place gateway.Chat) []slack.MsgOption {
	a.mu.Lock()
	asker, _ := a.askers.get(spot(place))
	a.mu.Unlock()
	if asker == "" {
		return nil
	}
	return []slack.MsgOption{slack.MsgOptionRecipientUserID(asker), slack.MsgOptionRecipientTeamID(w.team)}
}

// begin starts a new streamed message in the thread and appends any remaining chunks.
func (a *app) begin(ctx context.Context, w workspace, place gateway.Chat, markdown string) (*flow, error) {
	piece := strs.Head(markdown, streamPiece)
	_, ts, err := w.api.StartStreamContext(ctx, place.ID, a.streaming(w, place, piece)...)
	if err != nil {
		return nil, err
	}
	f := &flow{ts: ts, native: true, sent: piece, touched: time.Now()}
	return f, a.grow(ctx, w, place, f, markdown)
}

// grow appends new markdown chunks to the active stream, opening a fresh stream message when Slack's limit is reached.
func (a *app) grow(ctx context.Context, w workspace, place gateway.Chat, f *flow, markdown string) error {
	for f.sent != markdown {
		rest := markdown[len(f.sent):]
		room := streamPiece - utf8.RuneCountInString(f.sent[f.base:])
		var err error
		piece := strs.Head(rest, room)
		if room > 0 {
			_, _, err = w.api.AppendStreamContext(ctx, place.ID, f.ts, slack.MsgOptionMarkdownText(piece))
		}
		if refused, ok := errors.AsType[slack.SlackErrorResponse](err); room <= 0 || ok && refused.Err == "message_not_in_streaming_state" {
			if room <= 0 {
				if ended := a.end(ctx, w, place, f); ended != nil {
					a.link.Log().Debug().Str("chat", place.ID).Err(ended).Msg("Failed to stop full Slack stream")
				}
			}
			piece = strs.Head(rest, streamPiece)
			_, ts, again := w.api.StartStreamContext(ctx, place.ID, a.streaming(w, place, piece)...)
			if again != nil {
				return again
			}
			f.before, f.ts, f.base = append(f.before, f.ts), ts, len(f.sent)
		} else if err != nil {
			return err
		}
		f.sent += piece
		f.touched = time.Now()
	}
	return nil
}

// end stops a native Slack stream if still active.
func (a *app) end(ctx context.Context, w workspace, place gateway.Chat, f *flow) error {
	if !f.native {
		return nil
	}
	_, _, err := w.api.StopStreamContext(ctx, place.ID, f.ts)
	if refused, ok := errors.AsType[slack.SlackErrorResponse](err); ok && refused.Err == "message_not_in_streaming_state" {
		return nil
	}
	return err
}

// gone stops an active stream and deletes its temporary messages.
func (a *app) gone(ctx context.Context, w workspace, place gateway.Chat, f *flow) {
	if err := a.end(ctx, w, place, f); err != nil {
		a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("Failed to stop Slack stream")
	}
	for _, ts := range append(f.before, f.ts) {
		if _, _, err := w.api.DeleteMessageContext(ctx, place.ID, ts); err != nil {
			a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("Failed to delete draft Slack message")
		}
	}
}

// drop clears any active draft flow for place and deletes its draft messages.
func (a *app) drop(ctx context.Context, place gateway.Chat) {
	if f := a.flowOf(place); f != nil {
		a.keep(place, nil)
		a.gone(ctx, a.at(place), place, f)
	}
}

// idle closes native streams that have been inactive longer than streamIdle.
func (a *app) idle(ctx context.Context) {
	a.mu.Lock()
	idle := map[string]*flow{}
	for at, f := range a.flows {
		if time.Since(f.touched) > streamIdle {
			idle[at] = f
			delete(a.flows, at)
		}
	}
	a.mu.Unlock()
	for at, f := range idle {
		channel, thread, _ := strings.Cut(at, "\x00")
		place := gateway.Chat{ID: channel, Thread: thread}
		if err := a.end(ctx, a.at(place), place, f); err != nil {
			a.link.Log().Debug().Str("chat", channel).Err(err).Msg("Failed to stop Slack stream")
		}
	}
}

// seal stops all active streams and task cards before closing the connection.
func (a *app) seal(ctx context.Context) {
	a.mu.Lock()
	flows, cards := a.flows, slices.Clone(a.cards.order)
	a.flows = nil
	a.mu.Unlock()
	for at, f := range flows {
		channel, thread, _ := strings.Cut(at, "\x00")
		place := gateway.Chat{ID: channel, Thread: thread}
		if err := a.end(ctx, a.at(place), place, f); err != nil {
			a.link.Log().Debug().Str("chat", channel).Err(err).Msg("Failed to stop Slack stream")
		}
	}
	for _, at := range cards {
		channel, thread, _ := strings.Cut(at, "\x00")
		a.TasksDone(ctx, gateway.Chat{ID: channel, Thread: thread})
	}
}

// Abandon seals the draft open in place when its reply ended without a final message: a native stream is stopped with the text it
// shows, so it does not stay in the streaming state until the idle sweep, and an update-based draft message already shows that text and
// stays, with the earlier messages holding earlier pieces of it. A chat with no open draft is left alone.
func (a *app) Abandon(ctx context.Context, place gateway.Chat, _ string) error {
	f := a.flowOf(place)
	if f == nil {
		return nil
	}
	a.keep(place, nil)
	return a.end(ctx, a.at(place), place, f)
}

// Draft posts or updates a plain-text draft message when native streaming is not active.
func (a *app) Draft(ctx context.Context, place gateway.Chat, text string) error {
	f := a.flowOf(place)
	if f != nil && f.native {
		return errors.New("Slack already streams this reply natively.")
	}
	if strings.TrimSpace(text) == "" || f != nil && f.sent == text {
		return nil
	}
	if f != nil {
		if _, _, _, err := a.at(place).api.UpdateMessageContext(ctx, place.ID, f.ts, slack.MsgOptionText(text, false)); err != nil {
			return settled(err)
		}
		f.sent, f.touched = text, time.Now()
		return nil
	}
	var ts string
	err := a.through(place, func(w workspace) error {
		var err error
		_, ts, err = w.api.PostMessageContext(ctx, place.ID, append(a.posting(place, false), slack.MsgOptionText(text, false))...)
		return err
	})
	if err != nil {
		return settled(err)
	}
	a.keep(place, &flow{ts: ts, sent: text, touched: time.Now()})
	return nil
}
