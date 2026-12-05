package gateway

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/slack-go/slack"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	slackconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/slack/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// streamPiece is Slack's documented 12,000 character limit for one stream's Markdown, counted over everything streamed into its message.
// A reply that grows past it continues in a new stream, so nothing is cut. streamIdle is how long a reply can go without growing before
// its stream is ended.
const (
	streamPiece = 12000
	streamIdle  = 15 * time.Minute
)

// unstreamable lists the error words in Slack refusals that mean Slack does not stream the app's replies at all, such as for an app that
// is not a Slack agent.
var unstreamable = []string{"not_allowed", "missing_scope", "feature_not_enabled", "invalid_method", "unknown_method", "method_deprecated",
	"not_authed", "streaming_not_allowed"}

// A reply being written that shows in its chat: in a message Slack streams its Markdown into, or in a message the app posts and changes
// as the reply grows where Slack streams nothing
type flow struct {
	// The message that shows the reply now, and those that showed the start of it where Slack ended a stream before the reply was whole
	ts     string
	before []string
	// Slack streams the reply into the message
	native bool
	// What of the reply the message shows: the Markdown streamed so far, of which the message holds what follows the first so many bytes,
	// or the text a message the app changes shows
	sent string
	base int
	// When the reply last grew
	touched time.Time
}

// Where in its chat a message is written, the chat and the thread, as what is kept of each thread is found by
func spot(place gateway.Chat) string {
	return place.ID + "\x00" + place.Thread
}

// What shows the reply being written in the chat, nil for nothing
func (a *app) flowOf(place gateway.Chat) *flow {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.flows[spot(place)]
}

// Keeps what shows the reply being written in the chat, or lets go of it for nil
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

// Whether Slack may stream a reply of the app into the chat: it streams only into threads, takes no word on the previews of links in
// what it streams, so the profile has those as Slack shows them, and the app was not refused streams before
func (a *app) streams(place gateway.Chat) bool {
	cfg := a.link.Config
	return place.Thread != "" && !a.unstreamed.Load() && !cfg.GetBool(slackconfig.LinkPreviews) && cfg.GetBool(slackconfig.MediaPreviews)
}

// Shows a reply being written as Slack streams it into a message of the thread, where Slack streams replies of the app: begun with the
// start of the reply, the rest added as it grows. A reply written again replaces what showed it. False where the reply can't be
// streamed, so it shows another way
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
		a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("A reply could not be streamed into its Slack message")
	}
	return false
}

// Whether Slack refused a stream as it streams nothing of the app, which is then asked for none again
func (a *app) streamless(err error) bool {
	for _, word := range unstreamable {
		if strings.Contains(err.Error(), word) {
			if !a.unstreamed.Swap(true) {
				a.link.Log().Warn().Err(err).Msg("Slack streaming is unavailable for the app, so replies update in messages and task cards are " +
					"not shown. Turn on Agents and AI Apps for your app at api.slack.com/apps, with the assistant write scope, to enable " +
					"streaming")
			}
			return true
		}
	}
	return false
}

// What a piece of a stream is sent with: the thread, the Markdown, and whom it is for
func (a *app) streaming(w workspace, place gateway.Chat, piece string) []slack.MsgOption {
	return append([]slack.MsgOption{slack.MsgOptionTS(place.Thread), slack.MsgOptionMarkdownText(piece)}, a.recipients(w, place)...)
}

// Whom a stream in the thread is for, who wrote there last, which Slack needs of a stream in a channel. None where nobody is known
func (a *app) recipients(w workspace, place gateway.Chat) []slack.MsgOption {
	a.mu.Lock()
	asker, _ := a.askers.get(spot(place))
	a.mu.Unlock()
	if asker == "" {
		return nil
	}
	return []slack.MsgOption{slack.MsgOptionRecipientUserID(asker), slack.MsgOptionRecipientTeamID(w.team)}
}

// begin starts streaming a reply into a new message in the thread, with as much text as one stream accepts, and grow adds the rest.
func (a *app) begin(ctx context.Context, w workspace, place gateway.Chat, markdown string) (*flow, error) {
	piece := strs.Head(markdown, streamPiece)
	_, ts, err := w.api.StartStreamContext(ctx, place.ID, a.streaming(w, place, piece)...)
	if err != nil {
		return nil, err
	}
	f := &flow{ts: ts, native: true, sent: piece, touched: time.Now()}
	return f, a.grow(ctx, w, place, f, markdown)
}

// grow adds what the reply grew by to the message Slack streams it into, a piece at a time. When the stream is full at Slack's limit, or
// Slack ended it, the reply continues in a new stream in a new message, so every character is shown.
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
					a.link.Log().Debug().Str("chat", place.ID).Err(ended).Msg("A full Slack stream could not be ended")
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

// Ends the stream of what showed a reply, which then stays as it is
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

// Takes what showed a reply back: its stream ends and its messages go
func (a *app) gone(ctx context.Context, w workspace, place gateway.Chat, f *flow) {
	if err := a.end(ctx, w, place, f); err != nil {
		a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("A Slack stream could not be ended")
	}
	for _, ts := range append(f.before, f.ts) {
		if _, _, err := w.api.DeleteMessageContext(ctx, place.ID, ts); err != nil {
			a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("A message that showed a reply being written could not be taken back")
		}
	}
}

// Takes back what showed the reply being written in the chat, which a message of the reply posted another way replaces
func (a *app) drop(ctx context.Context, place gateway.Chat) {
	if f := a.flowOf(place); f != nil {
		a.keep(place, nil)
		a.gone(ctx, a.at(place), place, f)
	}
}

// Ends the streams of replies nothing came of for a while, which then stay as they are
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
			a.link.Log().Debug().Str("chat", channel).Err(err).Msg("A Slack stream could not be ended")
		}
	}
}

// Ends the stream of every reply that shows being written and every card of tasks, which then stay as they are, as the connection closes
func (a *app) seal(ctx context.Context) {
	a.mu.Lock()
	flows, cards := a.flows, slices.Clone(a.cards.order)
	a.flows = nil
	a.mu.Unlock()
	for at, f := range flows {
		channel, thread, _ := strings.Cut(at, "\x00")
		place := gateway.Chat{ID: channel, Thread: thread}
		if err := a.end(ctx, a.at(place), place, f); err != nil {
			a.link.Log().Debug().Str("chat", channel).Err(err).Msg("A Slack stream could not be ended")
		}
	}
	for _, at := range cards {
		channel, thread, _ := strings.Cut(at, "\x00")
		a.TasksDone(ctx, gateway.Chat{ID: channel, Thread: thread})
	}
}

// Shows a reply being written that Slack streams nothing of here in a message of the chat that the app posts and changes as the reply
// grows, which becomes the reply once it is whole. A reply Slack streams already takes nothing more this way
func (a *app) Draft(ctx context.Context, place gateway.Chat, text string) error {
	f := a.flowOf(place)
	if f != nil && f.native {
		return errors.New("Slack already streams the reply, so it shows when it is complete.")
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
