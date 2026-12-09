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

// The time now
var clock = time.Now

// A reply as its chat sees it while the agent writes it: what was written so far, and the message or draft that shows it
type stream struct {
	// The reply so far: its settled start with every secret in it masked as the chat is shown it, then what the agent wrote after that,
	// kept as written while it may yet be or complete a secret
	text strings.Builder
	// The settled start of the reply, masked, which the next scrub goes on from rather than scrubbing the reply again from its start
	scrubbed string
	// Characters the agent wrote of the reply, how many it had written when the chat was last shown the reply, and when the chat was last
	// shown it or found nothing of it settled to show
	written, shown int
	updated        time.Time
	// When the first of the reply arrived
	started time.Time
	// Messages of the chat that show the reply, in order, a long reply going on in the next as it outgrows one, with what each shows
	// now. None before the first update and for a draft
	ids, texts []string
	// The reply shows as a draft of the app
	drafted bool
	// Nothing more is shown until the reply is whole: the app took no update
	held bool
	// How the profile has replies shown, read once as the reply starts
	draft, edit bool
	gap         time.Duration
	grown       int
	cursor      string
	fresh       time.Duration
}

// How the reply about to be written shows in the chat of the connection, nil when it shows only once it is whole: the profile shows
// no replies live, leaves the app out, or the app can show none as the profile wants them shown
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

// Takes what the reply grew by, and shows the chat the reply as it stands once it grew enough and the last update is long enough ago. A
// reply the agent writes again starts from nothing, and the next update replaces what the chat was shown of it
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

// Scrubs the reply for the chat as far as it settled, all of it once done, in place, and returns the reply with the end of its settled
// start. The settled start, every secret in it masked, stands in place of what the agent wrote, and the text after it may yet be or
// complete a secret, so it stays as written until it settles. A start that settled stays settled, and a scrub goes over only what settled
// since, with a bounded look back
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

// Shows the chat the reply as far as it settled, with the mark of a reply still being written after it: in the app's draft, or in the
// messages that show it, the first posted as an answer to the user's message. A reply the app took no update of waits to be whole
func (g *Gateway) show(ctx context.Context, f *follow, s *stream, now time.Time) {
	link, r := f.link, f.route
	conn, err := link.connection()
	if err != nil {
		return
	}
	// Only the settled start of the reply shows, with every secret in it masked: past it the text may yet be or complete a secret, whose
	// head the chat would see before the mask that hides it could. What may yet be the word for staying silent is held back too, so a
	// chat is never shown a reply that is then left out
	reply, end := s.scrub(link.Config, false)
	text := g.draft(link.Config, reply[:min(end, len(unsaid(reply)))])
	if strings.TrimSpace(text) == "" {
		// Nothing shows yet, and the next look waits the gap an update waits, so a start held back is not scrubbed again for each piece the
		// agent writes
		s.updated = now
		return
	}
	parts := link.split(text + s.cursor)
	if len(parts) == 0 {
		return
	}
	// The lines of tool progress shown so far stay apart from the reply, above a message of it about to be posted, and the lines after
	// go below it, so neither runs into the other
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
		// A draft is one message, so a long reply shows its newest part, unless the app shows the Markdown of the whole itself
		if rich, ok := conn.(RichDrafter); ok && rich.DraftRich(ctx, chat, text) {
			s.drafted = true
		} else if err = drafter.Draft(ctx, chat, parts[len(parts)-1]); err == nil {
			s.drafted = true
		} else if _, edits := conn.(Editor); edits && !s.drafted {
			// An account the app gives no drafts shows its replies in messages that grow, from this reply on
			link.Log().Debug().Err(err).Msg("The app rejected the draft, so replies stream by editing messages")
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
			Msg("A reply in progress could not be shown, so the chat gets it when complete")
		s.held = true
		return
	}
	s.shown, s.updated = s.written, now
}

// Why a reply can't grow in a message of an app
var errFixed = errors.New("the app does not return a message id or support edits")

// Brings the messages that show the reply in line with its parts, cut from the settled text of the reply with every secret in it masked:
// a message whose part changed is changed, a part with no message yet is posted, the first as an answer to the message asked, and a
// message past the last part goes where the app takes messages back. Each carries the mentions of the people its words call, and what the
// reply is of the session's doing as far as it is known: Answer while it grows, Interim or Answer once it took its last form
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

// Takes the messages that show the reply back, where the app takes messages back: whether it did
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

// Takes what shows of a reply that ended without the chat being told it was kept. A reply that was stopped leaves its messages without
// the mark of a reply still being written, and one that held nothing goes. When what follows the session let go of it, the reply may yet
// be kept and posted as the chat is next brought up to its session, so the messages that showed it go where the app lets them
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
	// The reply ended, so all of it is settled, and it shows with every secret in it masked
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

// Brings what the chat was shown of a reply in line with the reply as the session kept it, true when that delivered the message: the
// messages that showed it take their last form, what they do not hold of it is posted after them, and its files after that. A reply that
// took longer to write than the profile lets one end quietly is posted again instead, in the place of the messages that showed it, as is
// one whose messages the app would not change. A draft goes by itself as the reply is posted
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
	// The files the reply names are had from the sandbox the session's commands run in, where they run in one, and an answer the chat was
	// not sent yet sends those it names bare in its text too, which leave the text it shows at its end
	markdown = g.fetched(ctx, link.Config, session, markdown)
	if !interim && id > sent {
		markdown = g.bare(ctx, link, r, session, markdown)
	}
	// What the chat is shown and hears of the reply has every secret in it masked, as all text a chat is sent has. The reply is whole, so
	// all of it is settled, and a start the chat watched grow keeps the masks it was shown with
	markdown, _ = terminal.ChatSettled(link.Config, markdown, s.scrubbed, true)
	text, files := g.media(link.Config, markdown)
	parts := link.split(text)
	calls := g.calls(ctx, link, chat, text)
	if id <= sent || len(parts) == 0 {
		// The chat was sent the message already, or it holds no text to show: what showed it goes where the app lets it
		s.clear(ctx, conn, chat)
		return id <= sent
	}
	if s.fresh > 0 && clock().Sub(s.started) > s.fresh && s.clear(ctx, conn, chat) {
		return false
	}
	// A chat that has the reply read aloud gets it as a voice message after the text it watched grow
	rest := func() bool {
		spoken := g.aloud(ctx, link, r, chat, markdown, interim)
		defer discard(spoken)
		// The voice messages among them are of the kind the app plays as one, as those of a reply posted whole are
		spoken, drop := g.voiceNotes(ctx, link, spoken, true)
		defer drop()
		// What the chat is told it has of the files is the files as they were before any of their bytes were read to be sent, and each
		// file of this computer goes as the copy of its bytes that was checked, never the file itself, the copies let go once they went
		before := sentFilesOf(link.Config, files)
		sealed := g.sealFiles(link.Config, files, nil)
		defer g.unseal(link.Config, sealed, false)
		named, drop := g.voiceNotes(ctx, link, sealed.files, false)
		defer drop()
		// What the reply named for each file posted, nothing for the voice messages it was read aloud into
		return g.rest(ctx, f, id, append(spoken, named...), append(make([]File, len(spoken)), files...), sealed.withheld, before, role)
	}
	// An app that shows Markdown itself puts a reply its own markup would lose some of in place of the first message that showed it,
	// whole, and the others that showed it go
	if richer, ok := conn.(Richer); ok {
		_, done, err := richer.Rich(ctx, chat, s.ids[0], text, Outgoing{Mentions: calls, Role: role})
		switch {
		case done && err != nil:
			// What the app made of the reply is not known, so what showed it goes and the reply is posted whole the next time the chat is
			// brought up to its session, never twice
			link.Log().Warn().Str("chat", chat.ID).Err(err).
				Msg("A reply shown as Markdown may not have reached its chat, so it is posted again later")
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
			// Nothing of it was shown, so the messages that showed it take it the usual way
			link.Log().Debug().Str("chat", chat.ID).Err(err).
				Msg("A reply could not be shown as Markdown, so it goes in the app's own markup")
		}
	}
	if err := s.lay(ctx, conn, chat, parts, "", calls, role); err != nil {
		link.Log().Debug().Str("chat", chat.ID).Err(err).
			Msg("The messages that showed a reply could not take their last form, so the reply is posted again")
		s.clear(ctx, conn, chat)
		return false
	}
	settle(ctx, conn, chat, s.ids)
	g.posted(ctx, link, r, chat, s.ids, text)
	return rest()
}

// Posts what of a reply the messages that showed it do not hold, its files, each saying what the reply is of the session's doing, and
// keeps that the chat was sent the message and which files it has. Named holds what the reply named for each of the files, none for a
// voice message the reply was read aloud into. Withheld says why a file held back as its copy was made does not go, by the path named, and
// before is the files named as they were before any of their bytes were read to be sent. Called while the chat's posting is held
func (g *Gateway) rest(ctx context.Context, f *follow, id int64, files, named []File, withheld map[string]string, before sentFiles,
	role string) bool {
	link, r := f.link, f.route
	conn, err := link.connection()
	if err != nil {
		return false
	}
	chat := r.chat()
	// The files go together as posts sends them, and a file the app would not take is said in the chat with why, as posts says it, the
	// rest still going. What the app said of the failure may quote a secret, such as an address with a token in it, which is masked
	refused := func(file File, err error) {
		said := fmt.Sprintf("%s could not be sent here: %s", whence(file, files, named), strs.Full(link.sayErr(err).Error()))
		notice := Outgoing{Text: link.Platform.render(terminal.RedactChat(link.Config, said))}
		if _, err := conn.Send(ctx, chat, notice); err != nil {
			link.Log().Warn().Str("chat", chat.ID).Err(link.sayErr(err)).Msg("A chat was not notified about a reply file that failed to send")
		}
	}
	var delivered []File
	// The voice messages the reply was read aloud into come first and go at once. Every file of the reply after them waits the one pause
	// drawn for the reply, as a reply posted whole has it, and the end of the context ends the files, as no send goes after it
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
		// A file held back as its copy was made goes alone in its message, which tells why in its place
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
			// The pause before the group stands for the pause before the first of its files sent alone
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
	// The chat has the files now, which an answer there that names one bare does not send again while it is as it was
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
		link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("How far a chat was sent could not be kept")
	}
	return true
}
