package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// clock returns the current time; overridden in tests.
var clock = time.Now

// Abandoner is implemented by connections whose draft stream stays live in the chat until it is sealed, so a reply that ends
// without a final message (stopped, failed, or cut off) does not leave a stream that looks like it is still being written.
type Abandoner interface {
	// Abandon seals the open draft stream in chat with text, the last text it showed. A chat with no open stream is left alone.
	Abandon(ctx context.Context, chat Chat, text string) error
}

// Streaming limits.
const (
	// minShown is the fewest visible characters that open a streamed message: a cursor left on fewer by a refused update would stay.
	minShown = 4
	// floodStrikes is how many rate limit refusals in a row stop updates until the reply completes.
	floodStrikes = 3
	// slowest bounds how far rate limits double the update interval, and longestWait how long a wait the chat app asks is honored.
	slowest     = 10 * time.Second
	longestWait = 30 * time.Second
)

// stream tracks an in-progress reply being rendered incrementally to a chat.
type stream struct {
	// mu guards the fields below: the follow goroutine and the idle flush timer both update the stream.
	mu sync.Mutex
	// Accumulated reply text: redacted prefix followed by unredacted trailing text.
	text strings.Builder
	// Settled redacted prefix used as the anchor for incremental scrubs.
	scrubbed string
	// Rune counts written and last displayed, plus timestamp of the last display update.
	written, shown int
	updated        time.Time
	// When the reply's first message was posted: a fresh final is measured from the moment the chat showed the reply.
	opened time.Time
	// Message IDs and rendered texts for message-edit streaming (empty before first post or when drafting).
	ids, texts []string
	// Display text, without the cursor, that the chat shows (or may show, when frozen).
	seen string
	// True once at least one draft update succeeded.
	drafted bool
	// True if streaming was halted mid-reply after a platform error.
	held bool
	// frozen marks a message that was posted but can never be edited or replaced: the chat app gave it no ID, or its send timed out
	// after the request left. The rest of the reply follows it as new messages, so nothing shown is posted twice.
	frozen bool
	// over marks a reply needing more messages than the chat app takes for one reply: no more messages open, and the completed reply
	// goes out as a file.
	over bool
	// Interval between updates in force: the configured gap, or longer after rate limits.
	every time.Duration
	// Rate limit refusals in a row, and the earliest time the next update may go out after one.
	strikes int
	until   time.Time
	// parted marks a stream that already started a new progress trail below its first message.
	parted bool
	// timer shows text held back by the size threshold once no more arrives for the interval.
	timer *time.Timer
	// done marks a stream finished or abandoned, so a pending timer does nothing.
	done bool
	// Streaming configuration snapshot captured when the reply begins.
	draft, edit bool
	gap         time.Duration
	grown       int
	cursor      string
	fresh       time.Duration
}

// posted reports whether any message of the stream is in the chat. A nil stream has posted nothing.
func (s *stream) posted() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.ids) > 0 || s.frozen
}

// close marks the stream finished and stops its timer. A nil stream has nothing to close.
func (s *stream) close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.done = true
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
}

// streaming initializes a stream for chat if live streaming is enabled and supported by link.
func (g *Gateway) streaming(link *Link, chat Chat) *stream {
	cfg := link.Config
	if !cfg.GetBool(gatewayconfig.Streaming) || !link.shows(gatewayconfig.LeafStreaming, true) {
		return nil
	}
	conn, err := link.connection()
	if err != nil {
		return nil
	}
	_, edits := conn.(Editor)
	_, drafts := conn.(Drafter)
	gap := cfg.GetDuration(gatewayconfig.EditInterval)
	s := &stream{gap: gap, every: gap, grown: max(cfg.GetInt(gatewayconfig.BufferThreshold), 1),
		cursor: cfg.GetString(gatewayconfig.Cursor), fresh: cfg.GetDuration(gatewayconfig.FreshFinal)}
	switch cfg.GetString(gatewayconfig.StreamingTransport) {
	case gatewayconfig.TransportOff:
		return nil
	case gatewayconfig.TransportDraft:
		s.draft = drafts
	case gatewayconfig.TransportEdit:
		s.edit = edits
	default:
		link.mu.Lock()
		refused := link.undrafted
		link.mu.Unlock()
		s.draft = drafts && !refused && (chat.Kind == Direct || chat.Kind == "")
		s.edit = edits && !s.draft
	}
	if !s.draft && !s.edit {
		return nil
	}
	return s
}

// due decides when the text written so far is shown: now, after the returned wait, or not at all (a zero wait without now). An update
// waits for the interval and for the size threshold; idle (the timer firing after no new text came) waives the threshold, so a short
// tail is not held back while the agent pauses, such as while it writes a long tool call.
func (s *stream) due(now time.Time, idle bool) (time.Duration, bool) {
	if s.held || s.frozen || s.done || s.written == s.shown {
		return 0, false
	}
	next := s.updated.Add(s.every)
	if s.updated.IsZero() {
		next = now
	}
	if s.until.After(next) {
		next = s.until
	}
	if idle || s.written-s.shown >= s.grown {
		if !next.After(now) {
			return 0, true
		}
		return next.Sub(now), false
	}
	return max(next.Sub(now), s.every), false
}

// arm schedules flush after wait, replacing any earlier schedule.
func (g *Gateway) arm(f *follow, s *stream, wait time.Duration) {
	if s.timer != nil {
		s.timer.Reset(wait)
		return
	}
	s.timer = time.AfterFunc(wait, func() {
		defer g.sparedOn(f.link, f.route, "showing the text a reply held back")
		g.flush(f, s)
	})
}

// flush shows text the stream held back once its timer fires.
func (g *Gateway) flush(f *follow, s *stream) {
	s.mu.Lock()
	wait, now := s.due(clock(), true)
	if !now && wait > 0 {
		g.arm(f, s, wait)
	}
	s.mu.Unlock()
	if now {
		g.show(f.link.ctx, f, s)
	}
}

// grow appends an event delta to the stream (resetting on Restart) and shows it now or schedules the update.
func (g *Gateway) grow(ctx context.Context, f *follow, event Event) {
	if f.stream == nil {
		if f.stream = g.streaming(f.link, f.route.chat()); f.stream == nil {
			return
		}
	}
	s := f.stream
	s.mu.Lock()
	if event.Restart {
		s.text.Reset()
		s.scrubbed, s.written, s.shown, s.held, s.over = "", 0, 0, false, false
	}
	s.text.WriteString(event.Delta)
	s.written += utf8.RuneCountInString(event.Delta)
	wait, now := s.due(clock(), false)
	// Reply text is coming: the progress trail continues below the reply's first message, not above it.
	opening := !s.draft && !s.parted && (now || wait > 0)
	s.parted = s.parted || opening
	if !now && wait > 0 {
		g.arm(f, s, wait)
	}
	s.mu.Unlock()
	if opening {
		g.parted(ctx, f)
	}
	if now {
		g.show(ctx, f, s)
	}
}

// scrub redacts finished secret spans in-place and returns the full buffer and redacted byte index.
func (s *stream) scrub(cfg *config.Config, done bool) (string, int) {
	written := s.text.String()
	text, end := terminal.ChatSettled(cfg, written, s.scrubbed, done)
	if text != written {
		s.text.Reset()
		s.text.WriteString(text)
	}
	s.scrubbed = text[:end]
	return text, end
}

// show renders and posts or updates the redacted, non-silent prefix of the streaming reply.
func (g *Gateway) show(ctx context.Context, f *follow, s *stream) {
	link, r := f.link, f.route
	conn, err := link.connection()
	if err != nil {
		return
	}
	r.posting.Lock()
	defer r.posting.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done || s.held || s.frozen || s.written == s.shown {
		return
	}
	now := clock()
	// Only display the redacted prefix so partial secrets and silence tokens are never exposed prematurely, and stop before a
	// directive or image tag still being typed, which a later frame would take back.
	reply, end := s.scrub(link.Config, false)
	shown := reply[:min(end, len(unsaid(reply)))]
	text := g.draft(link.Config, shown[:heldBack(shown)])
	written := s.written
	if strings.TrimSpace(text) == "" {
		// Advance updated timestamp to throttle scrubbing while waiting for content to settle.
		s.updated = now
		return
	}
	// A message never opens for a few characters: if the update clearing its cursor were refused, they would stay with the cursor.
	if len(s.ids) == 0 && !s.drafted && utf8.RuneCountInString(strings.TrimSpace(text)) < minShown {
		return
	}
	r.mu.Lock()
	chat, asked := r.Chat, r.Asked
	r.mu.Unlock()
	parts := link.split(chat, text+s.cursor)
	if len(parts) == 0 {
		return
	}
	// A reply needing more messages than the chat app takes for one reply opens no more: what is shown stays until the completed
	// reply goes out as a file.
	if !s.draft && (s.over || link.capped(len(parts))) {
		if !s.over {
			link.Log().Warn().Str("chat", chat.ID).Int("most", link.Platform.MostParts).
				Msg("Reply needs more messages than the chat app takes for one reply; it will be sent as a file")
		}
		s.over, s.shown, s.updated = true, written, now
		return
	}
	calls := g.calls(ctx, link, chat, text)
	if drafter, ok := conn.(Drafter); s.draft && ok {
		// Drafts use a single message, showing the latest chunk unless the platform supports RichDrafter.
		if rich, ok := conn.(RichDrafter); ok && rich.DraftRich(ctx, chat, text) {
			s.drafted = true
		} else if err = drafter.Draft(ctx, chat, parts[len(parts)-1]); err == nil {
			s.drafted = true
		} else if _, refused := errors.AsType[*Refusal](err); refused {
			// The chat refused the draft outright: no preview is posted in its place, and the final reply goes out as usual.
			link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("Draft refused by platform; deferring reply until completion")
			s.held = true
			return
		} else if _, waits := errors.AsType[*Later](err); waits {
			// The chat app asked drafts to slow down: the next draft goes out once the wait is over.
			g.slowed(f, s, err, now, false)
			return
		} else if _, edits := conn.(Editor); edits && !s.drafted {
			// Fall back to message-edit streaming for accounts that reject drafts.
			link.Log().Debug().Err(err).Msg("Draft rejected by platform; switching to edit-based streaming")
			link.mu.Lock()
			link.undrafted = true
			link.mu.Unlock()
			s.draft, s.edit = false, true
			err = s.lay(ctx, conn, chat, parts, asked, calls, Answer)
		}
	} else if s.draft {
		s.held = true
		return
	} else {
		err = s.lay(ctx, conn, chat, parts, asked, calls, Answer)
	}
	switch _, waits := errors.AsType[*Later](err); {
	case err == nil:
		s.shown, s.updated, s.strikes, s.seen = written, now, 0, text
	case s.frozen:
		// A part may be on screen without an ID to edit: count it as shown, and send only the rest once the reply completes. Only a
		// frozen last part shows all of text; otherwise the last confirmed text stands, so nothing unseen is skipped.
		link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("Streamed reply part may have been posted without confirmation; holding updates")
		if len(s.ids) == len(parts)-1 {
			s.seen = text
		}
	case waits:
		g.slowed(f, s, err, now, true)
	default:
		link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("Streaming update failed; deferring reply until completion")
		s.held = true
	}
	// Updates stopped for the rest of the reply: the cursor goes now where an edit still works, so the shown text does not look like it
	// is still being written while the reply goes on.
	if s.held && len(s.ids) > 0 {
		s.unstick(ctx, link, conn, chat)
	}
}

// slowed backs the stream off after the chat app answered an update with a rate limit: the interval doubles, or grows to the wait the
// chat app asked (up to longestWait), and held text goes out once the wait is over. With strikes counted (edits), floodStrikes
// refusals in a row stop updates until the reply completes; a draft keeps drafting.
func (g *Gateway) slowed(f *follow, s *stream, err error, now time.Time, strikes bool) {
	later, _ := errors.AsType[*Later](err)
	s.every = min(max(s.every*2, s.gap), slowest)
	if wait := later.Until.Sub(now); wait > 0 {
		wait = min(wait, longestWait)
		s.every, s.until = max(s.every, wait), now.Add(wait)
	}
	if strikes {
		if s.strikes++; s.strikes >= floodStrikes {
			f.link.Log().Debug().Str("chat", f.route.chat().ID).Err(err).Msg("Streaming updates rate limited repeatedly; deferring reply until completion")
			s.held = true
			return
		}
	}
	f.link.Log().Debug().Str("chat", f.route.chat().ID).Dur("interval", s.every).Err(err).Msg("Streaming update rate limited; slowing down")
	g.arm(f, s, max(s.until.Sub(now), s.every))
}

// errFixed is returned when the platform cannot edit messages or does not return message IDs.
var errFixed = errors.New("platform does not return message IDs or support edits")

// unanswered reports whether a failed send may still have posted: its request left and the answer timed out.
func unanswered(err error) bool {
	if err == nil || neverLeft(err) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	timeout, ok := errors.AsType[interface {
		error
		Timeout() bool
	}](err)
	return ok && timeout.Timeout()
}

// lay updates existing stream messages, posts new parts, and deletes extra messages to match parts. A new part posted without an ID,
// or whose send timed out after leaving, freezes the stream.
func (s *stream) lay(ctx context.Context, conn Connection, chat Chat, parts []string, asked string, calls []Mention, role string) error {
	editor, edits := conn.(Editor)
	if !edits {
		return errFixed
	}
	for i, part := range parts {
		if i < len(s.ids) {
			if s.texts[i] == part {
				continue
			}
			if err := editor.Edit(ctx, chat, s.ids[i], Outgoing{Text: part, Role: role, Mentions: within(calls, part)}); err != nil {
				return err
			}
			s.texts[i] = part
			continue
		}
		out := Outgoing{Text: part, Growing: true, Role: role, Mentions: within(calls, part)}
		if i == 0 {
			out.Reply = asked
		}
		sent, err := conn.Send(ctx, chat, out)
		if err != nil {
			s.frozen = s.frozen || unanswered(err)
			return err
		}
		if sent.ID() == "" {
			s.frozen = true
			return errFixed
		}
		if len(s.ids) == 0 {
			s.opened = clock()
		}
		s.ids, s.texts = append(s.ids, sent.ID()), append(s.texts, part)
	}
	if deleter, ok := conn.(Deleter); ok {
		for len(s.ids) > len(parts) {
			last := len(s.ids) - 1
			deleter.Delete(ctx, chat, s.ids[last])
			s.ids, s.texts = s.ids[:last], s.texts[:last]
		}
	}
	return nil
}

// Deletes the listed streamed message IDs on platforms supporting Deleter, retrying a failed delete once.
func clearIDs(ctx context.Context, conn Connection, chat Chat, ids []string) bool {
	deleter, ok := conn.(Deleter)
	if !ok {
		return false
	}
	for _, id := range ids {
		if id == "" {
			continue
		}
		// The rate limit that broke an update can refuse the delete too, so a refused delete is tried once more after a moment.
		if err := deleter.Delete(ctx, chat, id); err != nil && paced(ctx, deleteAgain) == nil {
			deleter.Delete(ctx, chat, id)
		}
	}
	return true
}

// clear deletes all streamed messages for this reply if supported by the platform.
func (s *stream) clear(ctx context.Context, conn Connection, chat Chat) bool {
	if !clearIDs(ctx, conn, chat, s.ids) {
		return false
	}
	s.ids, s.texts = nil, nil
	return true
}

// gone deletes every streamed message, retrying a refused delete once, and reports whether all of them are confirmed gone.
func (s *stream) gone(ctx context.Context, conn Connection, chat Chat) bool {
	deleter, ok := conn.(Deleter)
	if !ok || len(s.ids) == 0 {
		return false
	}
	all := true
	for _, id := range s.ids {
		err := deleter.Delete(ctx, chat, id)
		if err != nil && paced(ctx, deleteAgain) == nil {
			err = deleter.Delete(ctx, chat, id)
		}
		all = all && err == nil
	}
	if all {
		s.ids, s.texts = nil, nil
	}
	return all
}

// deleteAgain is how long a refused delete of a streamed message waits before its one retry, and laterRetry the longest rate limit wait
// a follow-on part is retried after.
const (
	deleteAgain = time.Second
	laterRetry  = 5 * time.Second
)

// unstick removes the cursor from the last streamed message where an edit still works, so a reply finished in new messages does not
// look like it is still being written.
func (s *stream) unstick(ctx context.Context, link *Link, conn Connection, chat Chat) {
	editor, ok := conn.(Editor)
	if !ok || len(s.ids) == 0 || len(s.texts) != len(s.ids) || s.cursor == "" || strings.TrimSpace(s.seen) == "" {
		return
	}
	parts := link.split(chat, s.seen)
	last := len(s.ids) - 1
	if len(parts) != len(s.ids) || s.texts[last] == parts[last] {
		return
	}
	if editor.Edit(ctx, chat, s.ids[last], Outgoing{Text: parts[last], Role: Answer}) == nil {
		s.texts[last] = parts[last]
	}
}

// unshow finalizes or clears a streamed reply when the session stops without saving a final message.
func (g *Gateway) unshow(ctx context.Context, f *follow, lost bool) {
	s := f.stream
	f.stream = nil
	if s == nil {
		return
	}
	s.close()
	link, r := f.link, f.route
	conn, err := link.connection()
	if err != nil {
		return
	}
	r.posting.Lock()
	defer r.posting.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	chat := r.chat()
	if len(s.ids) == 0 {
		// A draft stream with no final message is sealed with what it shows, so it does not stay live.
		if abandoner, ok := conn.(Abandoner); ok && s.drafted {
			if err := abandoner.Abandon(ctx, chat, s.seen); err != nil {
				link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("Could not seal an abandoned draft stream")
			}
		}
		return
	}
	if s.frozen {
		s.unstick(ctx, link, conn, chat)
		return
	}
	if lost && s.clear(ctx, conn, chat) {
		return
	}
	// Reply ended, so scrub and redact the full remaining text.
	reply, _ := s.scrub(link.Config, true)
	text := g.draft(link.Config, unsaid(reply))
	parts := link.split(chat, text)
	if len(parts) == 0 {
		s.clear(ctx, conn, chat)
		return
	}
	// Text needing more messages than the chat app takes for one reply goes out whole as a file in place of what was streamed; a
	// failed upload lays it out as messages.
	if link.capped(len(parts)) {
		if _, err := g.filed(ctx, link, conn, chat, text, Outgoing{Role: Answer}); err == nil {
			s.clear(ctx, conn, chat)
			return
		}
	}
	s.lay(ctx, conn, chat, parts, "", g.calls(ctx, link, chat, text), Answer)
	settle(ctx, conn, chat, s.ids)
}

// finish reconciles streamed messages with the persisted final reply, returning true if delivery completed. When it returns false
// the caller posts the reply itself; streamed messages that reply replaces are then kept in f.replaced and deleted by replace once
// the reply landed, so the chat never shows neither.
func (g *Gateway) finish(ctx context.Context, f *follow, id int64, markdown string, interim bool) bool {
	s := f.stream
	f.stream = nil
	if s == nil {
		return false
	}
	s.close()
	if !s.posted() {
		return false
	}
	link, r := f.link, f.route
	markdown = r.voiced(markdown, interim)
	conn, err := link.connection()
	if err != nil {
		return false
	}
	role := Answer
	if interim {
		role = Interim
	}
	r.posting.Lock()
	defer r.posting.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	r.mu.Lock()
	chat, sent, session, asked := r.Chat, r.Sent, r.Session, r.Asked
	r.mu.Unlock()
	// Resolve sandbox paths and bare file mentions before redacting and splitting.
	markdown = g.fetched(ctx, link.Config, session, markdown)
	if !interim && id > sent {
		markdown = g.bare(ctx, link, r, session, markdown)
	}
	// Redact the completed reply while preserving masks already shown during streaming.
	markdown, _ = terminal.ChatSettled(link.Config, markdown, s.scrubbed, true)
	text, files := g.media(link.Config, markdown)
	parts := link.split(chat, text)
	calls := g.calls(ctx, link, chat, text)
	if id <= sent || len(parts) == 0 {
		// Delete streamed messages if already delivered or empty.
		if !s.clear(ctx, conn, chat) || s.frozen {
			s.unstick(ctx, link, conn, chat)
		}
		return id <= sent
	}
	// Send spoken audio and attachments after streamed text.
	rest := func() bool {
		spoken := g.aloud(ctx, link, r, chat, markdown, interim)
		defer discard(spoken)
		// Convert spoken audio clips to the platform's voice note format.
		spoken, drop := g.voiceNotes(ctx, link, spoken, true)
		defer drop()
		// Snapshot file metadata and seal local files for upload, then clean up copies afterward.
		before := sentFilesOf(link.Config, files)
		sealed := g.sealFiles(link.Config, files, nil)
		defer g.unseal(link.Config, sealed, false)
		named, drop := g.voiceNotes(ctx, link, sealed.files, false)
		defer drop()
		// Spoken replies have no corresponding named source files.
		return g.rest(ctx, f, id, append(spoken, named...), append(make([]File, len(spoken)), files...), sealed.withheld, before, role)
	}
	// A message that can never be edited or replaced stays, and only the rest of the reply follows it.
	if s.frozen {
		return g.followOn(ctx, f, s, conn, chat, id, text, role, rest)
	}
	// A reply needing more messages than the chat app takes for one reply goes out whole as a file, which replaces what was streamed.
	// A failed upload finishes the reply as messages, so no text is lost either way.
	if link.capped(len(parts)) {
		if ids, err := g.filed(ctx, link, conn, chat, text, Outgoing{Reply: asked, Role: role}); err == nil {
			s.clear(ctx, conn, chat)
			g.posted(ctx, link, r, chat, ids, text)
			r.replied(ids, id)
			return rest()
		}
	}
	// A reply that took long enough is posted fresh, so its time and notification reflect completion. The caller posts it, and the
	// streamed messages go only once it landed.
	if _, deletes := conn.(Deleter); deletes && s.fresh > 0 && !s.opened.IsZero() && clock().Sub(s.opened) >= s.fresh {
		r.setReplaced(id, s.ids)
		f.replaced = s
		return false
	}
	// Replace the first streamed message with Richer output if supported, and delete extra parts.
	if richer, ok := conn.(Richer); ok {
		posted, done, err := richer.Rich(ctx, chat, s.ids[0], text, Outgoing{Mentions: calls, Role: role})
		switch {
		case done && err != nil:
			// Delivery status is unknown; clear streamed messages and retry later to avoid duplicates.
			link.Log().Warn().Str("chat", chat.ID).Err(err).
				Msg("Rich markdown update status unknown; deferring retry")
			s.clear(ctx, conn, chat)
			link.late(r)
			return true
		case done:
			if deleter, ok := conn.(Deleter); ok {
				for _, extra := range s.ids[1:] {
					if !slices.Contains(posted.IDs, extra) {
						deleter.Delete(ctx, chat, extra)
					}
				}
			}
			// The rich final may continue in more messages, attach a reply file, or replace the streamed message with a fresh one,
			// so the IDs it reports become the reply's messages.
			s.ids = s.ids[:1]
			if fresh := slices.DeleteFunc(slices.Clone(posted.IDs), func(id string) bool { return id == "" }); len(fresh) > 0 {
				s.ids = fresh
			}
			s.texts = make([]string, len(s.ids))
			s.texts[0] = text
			settle(ctx, conn, chat, s.ids)
			g.posted(ctx, link, r, chat, s.ids, text)
			r.replied(s.ids, id)
			return rest()
		case err != nil:
			// Fall back to standard message edits.
			link.Log().Debug().Str("chat", chat.ID).Err(err).
				Msg("Rich markdown update failed; falling back to platform markup")
		}
	}
	if err := s.lay(ctx, conn, chat, parts, "", calls, role); err != nil {
		// The streamed messages stay as the head of the reply, so only the part they do not show follows them.
		link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("Failed to finalize streamed reply; posting the rest as new messages")
		return g.followOn(ctx, f, s, conn, chat, id, text, role, rest)
	}
	settle(ctx, conn, chat, s.ids)
	g.posted(ctx, link, r, chat, s.ids, text)
	r.replied(s.ids, id)
	return rest()
}

// Records streamed message IDs to delete once row id is posted.
func (r *route) setReplaced(id int64, ids []string) {
	kept := slices.DeleteFunc(slices.Clone(ids), func(each string) bool { return each == "" })
	r.mu.Lock()
	if len(kept) > 0 {
		r.Replaced = &replacedStream{Message: id, IDs: kept}
	} else {
		r.Replaced = nil
	}
	r.mu.Unlock()
}

// Deletes any streamed messages replaced by row id once the replacement post succeeds. Caller must hold r.posting.
func (g *Gateway) clearReplaced(ctx context.Context, link *Link, r *route, id int64) {
	r.mu.Lock()
	var ids []string
	chat := r.Chat
	if r.Replaced != nil && r.Replaced.Message == id {
		ids = r.Replaced.IDs
		r.Replaced = nil
	}
	r.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	conn, err := link.connection()
	if err != nil {
		return
	}
	clearIDs(ctx, conn, chat, ids)
}

// Settles streamed messages awaiting replacement after deliver runs. Permanent refusals keep the unstuck streamed text in place,
// and transient failures unstick the cursor while keeping the replacement state for retry cleanup.
func (g *Gateway) replace(ctx context.Context, f *follow, id int64) {
	s := f.replaced
	if s == nil {
		return
	}
	r := f.route
	r.mu.Lock()
	pending := r.Replaced != nil && r.Replaced.Message == id
	refused := pending && r.Replaced.refused
	if refused {
		r.Replaced = nil
	}
	r.mu.Unlock()
	if !pending {
		s.mu.Lock()
		s.ids, s.texts = nil, nil
		s.mu.Unlock()
		f.replaced = nil
		return
	}
	if refused {
		f.replaced = nil
		if err := g.save(ctx, f.link.Config, r); err != nil {
			f.link.Log().Debug().Str("chat", r.chat().ID).Err(err).Msg("Could not clear refused replacement state")
		}
	}
	conn, err := f.link.connection()
	if err != nil {
		return
	}
	r.posting.Lock()
	defer r.posting.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unstick(ctx, f.link, conn, r.chat())
}

// followOn finishes a reply whose streamed messages can no longer be edited or replaced: what the chat shows stays (losing its cursor
// where an edit still works), and only the unseen rest follows as new messages, or the whole reply as a file when the messages would
// pass the chat app's cap. It returns false when the rest could not be posted, so the caller posts the whole reply, and the messages
// that reply repeats are kept in f.replaced for replace to delete.
func (g *Gateway) followOn(ctx context.Context, f *follow, s *stream, conn Connection, chat Chat, id int64, text, role string,
	rest func() bool) bool {
	link, r := f.link, f.route
	s.unstick(ctx, link, conn, chat)
	tail, fragment := continuation(text, s.seen)
	// Streamed messages showing only part of the reply's first word go before the whole reply replaces them; one that cannot be
	// deleted stays, and only the rest follows it.
	kept := s.ids
	if fragment && !s.frozen && s.gone(ctx, conn, chat) {
		tail, kept = text, nil
	}
	if strings.TrimSpace(tail) == "" {
		settle(ctx, conn, chat, s.ids)
		g.posted(ctx, link, r, chat, s.ids, text)
		r.replied(s.ids, id)
		return rest()
	}
	parts := link.split(chat, tail)
	if link.capped(len(kept) + len(parts)) {
		r.mu.Lock()
		asked := r.Asked
		r.mu.Unlock()
		if ids, err := g.filed(ctx, link, conn, chat, text, Outgoing{Reply: asked, Role: role}); err == nil {
			s.clear(ctx, conn, chat)
			g.posted(ctx, link, r, chat, ids, text)
			r.replied(ids, id)
			return rest()
		}
	}
	calls := g.calls(ctx, link, chat, tail)
	ids := slices.Clone(kept)
	for _, part := range parts {
		out := Outgoing{Text: part, Role: role, Mentions: within(calls, part)}
		posted, err := conn.Send(ctx, chat, out)
		// A short rate limit is waited out once; a longer one leaves the reply to the caller's own post and its retries.
		if later, waits := errors.AsType[*Later](err); waits && time.Until(later.Until) <= laterRetry && paced(ctx, time.Until(later.Until)) == nil {
			posted, err = conn.Send(ctx, chat, out)
		}
		if err != nil {
			link.Log().Warn().Str("chat", chat.ID).Err(link.sayErr(err)).Msg("Failed to post the rest of a streamed reply; posting it whole")
			// The caller posts the whole reply, so the streamed messages and the parts of the rest that did arrive would show its
			// text twice: where messages can be deleted they go once that reply landed (replace).
			if _, deletes := conn.(Deleter); deletes {
				if ids = slices.DeleteFunc(ids, func(id string) bool { return id == "" }); len(ids) > 0 {
					s.ids, s.texts = ids, nil
					r.setReplaced(id, ids)
					f.replaced = s
				}
			}
			return false
		}
		ids = append(ids, posted.IDs...)
	}
	settle(ctx, conn, chat, ids)
	g.posted(ctx, link, r, chat, ids, text)
	r.replied(ids, id)
	return rest()
}

// continuation returns the part of final the chat does not show yet, given seen, the text the streamed messages show. The rest resumes
// at a word boundary, so a word an update cut reads whole; a rest that starts inside a code block reopens it with the block's own
// opening line and resends a code line that was cut whole. Final text that does not continue seen is returned whole. fragment reports
// that seen is only part of final's first word, so the rest would start mid-word: the whole reply replaces it where the shown messages
// can be deleted.
func continuation(final, seen string) (tail string, fragment bool) {
	seen = strings.TrimLeftFunc(seen, unicode.IsSpace)
	lead := len(final) - len(strings.TrimLeftFunc(final, unicode.IsSpace))
	if seen == "" || !strings.HasPrefix(final[lead:], seen) {
		return final, false
	}
	cut := lead + len(seen)
	if start, end, ok := openFence(final, cut); ok {
		opener := final[start:end]
		marker := fenceOf(opener)
		// A cut inside a code line resends that line whole; a cut inside the opening line itself resumes after it.
		if cut > end && cut < len(final) && final[cut-1] != '\n' && final[cut] != '\n' {
			cut = strings.LastIndexByte(final[:cut], '\n') + 1
		}
		rest := strings.TrimLeft(final[max(cut, end):], "\n")
		// A rest that opens with the block's closing line continues after the block, which the shown messages closed already.
		if line, after, _ := strings.Cut(rest, "\n"); strings.HasPrefix(line, marker) && strings.TrimSpace(strings.TrimLeft(line, marker[:1])) == "" {
			return strings.TrimLeftFunc(after, unicode.IsSpace), false
		}
		if strings.TrimSpace(strings.ReplaceAll(rest, marker, "")) == "" {
			return "", false
		}
		return opener + "\n" + rest, false
	}
	if cut < len(final) {
		after, _ := utf8.DecodeRuneInString(final[cut:])
		before, _ := utf8.DecodeLastRuneInString(final[:cut])
		if !unicode.IsSpace(after) && !unicode.IsSpace(before) {
			if at := strings.LastIndexAny(final[:cut], " \n"); at >= lead {
				cut = at + 1
			} else {
				fragment = strings.ContainsFunc(final[cut:], unicode.IsSpace)
			}
		}
	}
	return strings.TrimLeftFunc(final[cut:], unicode.IsSpace), fragment
}

// openFence returns where the line opening the code block that text[:cut] leaves open starts and ends in text, read from the whole of
// text so a cut inside the opening line still yields all of it. ok is false when text[:cut] leaves no code block open.
func openFence(text string, cut int) (start, end int, ok bool) {
	start = -1
	marker := ""
	for _, at := range fence().FindAllStringSubmatchIndex(text[:cut], -1) {
		switch {
		case start < 0:
			start, marker = at[0], text[at[2]:at[3]]
		case strings.TrimSpace(text[at[4]:at[5]]) == "" && strings.HasPrefix(text[at[2]:at[3]], marker):
			start = -1
		}
	}
	if start < 0 {
		return 0, 0, false
	}
	if end = strings.IndexByte(text[start:], '\n'); end < 0 {
		return start, len(text), true
	}
	return start, start + end, true
}

// rest delivers remaining voice clips and file attachments for a streamed reply, updates route state, and saves.
func (g *Gateway) rest(ctx context.Context, f *follow, id int64, files, named []File, withheld map[string]string, before sentFiles,
	role string) bool {
	link, r := f.link, f.route
	conn, err := link.connection()
	if err != nil {
		return false
	}
	chat := r.chat()
	// Report refused files individually and continue delivering remaining files.
	refused := func(file File, err error) {
		said := fmt.Sprintf("%s could not be sent here: %s", whence(file, files, named), strs.Full(link.sayErr(err).Error()))
		notice := Outgoing{Text: link.Platform.render(terminal.RedactChat(link.Config, said))}
		if _, err := conn.Send(ctx, chat, notice); err != nil {
			link.Log().Warn().Str("chat", chat.ID).Err(link.sayErr(err)).Msg("Failed to notify chat about undelivered reply file")
		}
	}
	var delivered []File
	// Send spoken voice clips immediately, then apply pacing delay before remaining attachments.
	voiced := 0
	for voiced < len(named) && named[voiced] == (File{}) {
		voiced++
	}
	var wait time.Duration
	if len(files) > voiced {
		wait = link.pace()
	}
out:
	for i, bundle := range link.Platform.bundles(files) {
		// Report withheld files as notices without uploading.
		if why, ok := withheld[bundle[0].Path]; ok && len(bundle) == 1 {
			refused(bundle[0], errors.New(why))
			continue
		}
		if i >= voiced && paced(ctx, wait) != nil {
			break
		}
		_, err := conn.Send(ctx, chat, Outgoing{Files: bundle, Role: role})
		if err == nil {
			delivered = append(delivered, reachedOf(bundle, files, named)...)
			continue
		}
		if len(bundle) == 1 {
			refused(bundle[0], err)
			continue
		}
		for j, file := range bundle {
			// Reuse the bundle pacing delay for the first individual fallback file.
			if j > 0 && paced(ctx, wait) != nil {
				break out
			}
			if _, err := conn.Send(ctx, chat, Outgoing{Files: []File{file}, Role: role}); err != nil {
				refused(file, err)
				continue
			}
			delivered = append(delivered, reachedOf([]File{file}, files, named)...)
		}
	}
	// Record delivered files so unchanged bare mentions are not re-sent later.
	g.remember(ctx, link, chat, before.reached(delivered))
	if chat.Thread != "" && chat.Kind != Direct {
		g.access.Engage(ctx, link.Config, link.Platform.Name, chat.ID, chat.Thread)
	}
	r.mu.Lock()
	if id > r.Sent {
		r.Sent = id
	}
	r.Asked, r.behind, r.waited, r.Partly = "", time.Time{}, 0, nil
	r.mu.Unlock()
	if err := g.save(ctx, link.Config, r); err != nil {
		link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("Failed to save chat delivery cursor")
	}
	return true
}
