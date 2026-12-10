package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// clock returns the current time; overridden in tests.
var clock = time.Now

// stream tracks an in-progress reply being rendered incrementally to a chat.
type stream struct {
	// Accumulated reply text: redacted prefix followed by unredacted trailing text.
	text strings.Builder
	// Settled redacted prefix used as the anchor for incremental scrubs.
	scrubbed string
	// Rune counts written and last displayed, plus timestamp of the last display update.
	written, shown int
	updated        time.Time
	// Timestamp when the first chunk of the reply arrived.
	started time.Time
	// Message IDs and rendered texts for message-edit streaming (empty before first post or when drafting).
	ids, texts []string
	// True once at least one draft update succeeded.
	drafted bool
	// True if streaming was halted mid-reply after a platform error.
	held bool
	// Streaming configuration snapshot captured when the reply begins.
	draft, edit bool
	gap         time.Duration
	grown       int
	cursor      string
	fresh       time.Duration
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
	s := &stream{started: clock(), gap: cfg.GetDuration(gatewayconfig.EditInterval), grown: max(cfg.GetInt(gatewayconfig.BufferThreshold), 1),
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

// grow appends an event delta to the stream (resetting on Restart) and flushes a display update if thresholds are met.
func (g *Gateway) grow(ctx context.Context, f *follow, event Event) {
	if f.stream == nil {
		if f.stream = g.streaming(f.link, f.route.chat()); f.stream == nil {
			return
		}
	}
	s := f.stream
	if event.Restart {
		s.text.Reset()
		s.scrubbed, s.written, s.shown, s.held = "", 0, 0, false
	}
	s.text.WriteString(event.Delta)
	s.written += utf8.RuneCountInString(event.Delta)
	now := clock()
	if s.held || s.written-s.shown < s.grown || !s.updated.IsZero() && now.Sub(s.updated) < s.gap {
		return
	}
	g.show(ctx, f, s, now)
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
func (g *Gateway) show(ctx context.Context, f *follow, s *stream, now time.Time) {
	link, r := f.link, f.route
	conn, err := link.connection()
	if err != nil {
		return
	}
	// Only display the redacted prefix so partial secrets and silence tokens are never exposed prematurely.
	reply, end := s.scrub(link.Config, false)
	text := g.draft(link.Config, reply[:min(end, len(unsaid(reply)))])
	if strings.TrimSpace(text) == "" {
		// Advance updated timestamp to throttle scrubbing while waiting for content to settle.
		s.updated = now
		return
	}
	parts := link.split(text + s.cursor)
	if len(parts) == 0 {
		return
	}
	// Flush and split tool progress lines before adding a new reply message.
	if !s.draft && len(parts) > len(s.ids) {
		g.parted(ctx, f)
	}
	r.posting.Lock()
	defer r.posting.Unlock()
	r.mu.Lock()
	chat, asked := r.Chat, r.Asked
	r.mu.Unlock()
	calls := g.calls(ctx, link, chat, text)
	if drafter, ok := conn.(Drafter); s.draft && ok {
		// Drafts use a single message, showing the latest chunk unless the platform supports RichDrafter.
		if rich, ok := conn.(RichDrafter); ok && rich.DraftRich(ctx, chat, text) {
			s.drafted = true
		} else if err = drafter.Draft(ctx, chat, parts[len(parts)-1]); err == nil {
			s.drafted = true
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
	if err != nil {
		link.Log().Debug().Str("chat", chat.ID).Err(err).
			Msg("Streaming update failed; deferring reply until completion")
		s.held = true
		return
	}
	s.shown, s.updated = s.written, now
}

// errFixed is returned when the platform cannot edit messages or does not return message IDs.
var errFixed = errors.New("platform does not return message IDs or support edits")

// lay updates existing stream messages, posts new parts, and deletes extra messages to match parts.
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
			return err
		}
		if sent.ID() == "" {
			return errFixed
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

// clear deletes all streamed messages for this reply if supported by the platform.
func (s *stream) clear(ctx context.Context, conn Connection, chat Chat) bool {
	deleter, ok := conn.(Deleter)
	if !ok {
		return false
	}
	for _, id := range s.ids {
		deleter.Delete(ctx, chat, id)
	}
	s.ids, s.texts = nil, nil
	return true
}

// unshow finalizes or clears a streamed reply when the session stops without saving a final message.
func (g *Gateway) unshow(ctx context.Context, f *follow, lost bool) {
	s := f.stream
	f.stream = nil
	if s == nil || len(s.ids) == 0 {
		return
	}
	link, r := f.link, f.route
	conn, err := link.connection()
	if err != nil {
		return
	}
	r.posting.Lock()
	defer r.posting.Unlock()
	chat := r.chat()
	if lost && s.clear(ctx, conn, chat) {
		return
	}
	// Reply ended, so scrub and redact the full remaining text.
	reply, _ := s.scrub(link.Config, true)
	text := g.draft(link.Config, unsaid(reply))
	parts := link.split(text)
	if len(parts) == 0 {
		s.clear(ctx, conn, chat)
		return
	}
	s.lay(ctx, conn, chat, parts, "", g.calls(ctx, link, chat, text), Answer)
	settle(ctx, conn, chat, s.ids)
}

// finish reconciles streamed messages with the persisted final reply, returning true if delivery completed.
func (g *Gateway) finish(ctx context.Context, f *follow, id int64, markdown string, interim bool) bool {
	s := f.stream
	f.stream = nil
	if s == nil || len(s.ids) == 0 {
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
	r.mu.Lock()
	chat, sent, session := r.Chat, r.Sent, r.Session
	r.mu.Unlock()
	// Resolve sandbox paths and bare file mentions before redacting and splitting.
	markdown = g.fetched(ctx, link.Config, session, markdown)
	if !interim && id > sent {
		markdown = g.bare(ctx, link, r, session, markdown)
	}
	// Redact the completed reply while preserving masks already shown during streaming.
	markdown, _ = terminal.ChatSettled(link.Config, markdown, s.scrubbed, true)
	text, files := g.media(link.Config, markdown)
	parts := link.split(text)
	calls := g.calls(ctx, link, chat, text)
	if id <= sent || len(parts) == 0 {
		// Delete streamed messages if already delivered or empty.
		s.clear(ctx, conn, chat)
		return id <= sent
	}
	if s.fresh > 0 && clock().Sub(s.started) > s.fresh && s.clear(ctx, conn, chat) {
		return false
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
	// Replace the first streamed message with Richer output if supported, and delete extra parts.
	if richer, ok := conn.(Richer); ok {
		_, done, err := richer.Rich(ctx, chat, s.ids[0], text, Outgoing{Mentions: calls, Role: role})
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
					deleter.Delete(ctx, chat, extra)
				}
			}
			s.ids, s.texts = s.ids[:1], s.texts[:1]
			settle(ctx, conn, chat, s.ids)
			g.posted(ctx, link, r, chat, s.ids, text)
			return rest()
		case err != nil:
			// Fall back to standard message edits.
			link.Log().Debug().Str("chat", chat.ID).Err(err).
				Msg("Rich markdown update failed; falling back to platform markup")
		}
	}
	if err := s.lay(ctx, conn, chat, parts, "", calls, role); err != nil {
		link.Log().Debug().Str("chat", chat.ID).Err(err).
			Msg("Failed to finalize streamed reply; falling back to full post")
		s.clear(ctx, conn, chat)
		return false
	}
	settle(ctx, conn, chat, s.ids)
	g.posted(ctx, link, r, chat, s.ids, text)
	return rest()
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
