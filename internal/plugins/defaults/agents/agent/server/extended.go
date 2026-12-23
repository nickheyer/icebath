package server

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// cardDisplay is the display kind of a transcript row holding an extension card. Its shown field is the card as a JSON object
// (extensionCard), which clients render. The model reads only the row's text, the card's opaque line.
const cardDisplay = "extension_card"

// extensionCard is what a client renders for an extension card row.
type extensionCard struct {
	Extension string            `json:"extension"`
	Title     string            `json:"title,omitempty"`
	ID        string            `json:"id"`
	Text      string            `json:"text,omitempty"`
	Directive string            `json:"directive,omitempty"`
	Attrs     map[string]string `json:"attrs,omitempty"`
}

// PostCard admits an extension card into a session this process runs as one transcript row: no model call, no tools, and no
// background review. The model reads only the card's line, and clients render the card from the row. A card for a chat place, or for a
// session this process does not run, is not served here. A card for a group or channel chat, or for a session with no finished turn,
// is refused. While a reply runs, the card waits for the reply to end, so it never lands between a tool call and its result.
func (a *Agent) PostCard(ctx context.Context, cfg *config.Config, card extensions.Card) (bool, error) {
	if card.Session == "" {
		return false, nil
	}
	r := a.serving(ctx, card.Session)
	if r == nil || r.profileName() != cfg.Profile() {
		return false, nil
	}
	store, err := a.store()
	if err != nil {
		return false, err
	}
	session, err := store.Get(ctx, r.sessionID())
	if err != nil {
		return false, err
	}
	if kind := session.GetPeer().GetChatType(); kind != "" && kind != gateway.Direct {
		return false, &extensions.Refusal{Code: "group_not_allowed", Detail: "Cards go to private chats only."}
	}
	history, err := store.Messages(ctx, r.sessionID(), sessions.Model)
	if err != nil {
		return false, err
	}
	if !slices.ContainsFunc(history, func(m *sessionsv1.Message) bool { return m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT }) {
		return false, &extensions.Refusal{Code: "no_conversation", Detail: "The conversation has no committed turn to post into yet."}
	}
	shown, err := json.Marshal(extensionCard{Extension: card.Extension, Title: card.Title, ID: card.ID, Text: card.Text,
		Directive: card.Directive, Attrs: card.Attrs})
	if err != nil {
		return false, err
	}
	row := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: card.Line, Display: cardDisplay, Shown: string(shown)}
	// The idle check and the write happen under r.writing, so a reply that starts meanwhile writes after the card, never around it.
	r.writing.Lock()
	defer r.writing.Unlock()
	r.mu.Lock()
	if r.busy {
		r.cards = append(r.cards, row)
		r.mu.Unlock()
		return true, nil
	}
	r.mu.Unlock()
	return true, a.appendWriting(store, r, row)
}

// serving returns the run this process holds for session, following compression: an extension may still name the session a run moved
// away from when compression gave its conversation a continuation, and that name still means the run that carries the conversation on.
func (a *Agent) serving(ctx context.Context, session string) *run {
	if r := a.here(session); r != nil {
		return r
	}
	store, err := a.store()
	if err != nil {
		return nil
	}
	if target, err := store.ResumeTarget(ctx, session); err == nil && target != "" && target != session {
		if r := a.here(target); r != nil {
			return r
		}
	}
	if tip, err := store.Tip(ctx, session); err == nil && tip != "" && tip != session {
		return a.here(tip)
	}
	return nil
}

// postCards writes the cards that waited for the reply to end, in the order they came.
func (a *Agent) postCards(r *run) {
	store, err := a.store()
	if err != nil {
		// They wait for the next idle moment, or for the end of the run (keepCards).
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not post the extension cards that waited for the reply")
		return
	}
	// The idle check and the writes happen under r.writing, so a reply that starts meanwhile writes after the cards, never among them.
	r.writing.Lock()
	defer r.writing.Unlock()
	r.mu.Lock()
	if r.busy {
		// The next reply already started, and its end posts them.
		r.mu.Unlock()
		return
	}
	waiting := r.cards
	r.cards = nil
	r.mu.Unlock()
	for _, row := range waiting {
		if err := a.appendWriting(store, r, row); err != nil {
			log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not post an extension card that waited for the reply")
		}
	}
}

// keepCards writes the cards that still wait when r's run ends, after its reply finished, so a card an extension was told it posted
// is not lost with the run.
func (a *Agent) keepCards(ctx context.Context, store sessions.Store, r *run) {
	r.mu.Lock()
	waiting := r.cards
	r.cards = nil
	r.mu.Unlock()
	if len(waiting) == 0 {
		return
	}
	// Through the transcript backlog, so the cards never land ahead of rows an outage still holds, and a held card is spooled at stop.
	for _, card := range waiting {
		if err := a.appendHeld(ctx, store, r, r.sessionID(), card); err != nil {
			log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not write the extension cards that waited for the reply")
			return
		}
	}
}

// shortEventName strips the leading "<extension>." qualifier from name when present.
func shortEventName(extension, name string) string {
	if extension != "" {
		if short, ok := strings.CutPrefix(name, extension+"."); ok && short != "" {
			return short
		}
	}
	return name
}

// SessionEvent publishes an extension's event on the event stream of a session this process runs. The event is numbered and kept
// like every other event, so a watcher that reconnects receives it again. It reports whether a client was watching.
func (a *Agent) SessionEvent(ctx context.Context, cfg *config.Config, session, extension, name string, payload *structpb.Struct) (bool, error) {
	r := a.serving(ctx, session)
	if r == nil || r.profileName() != cfg.Profile() {
		return false, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	watched := len(r.watchers) > 0
	r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_ExtensionEvent{ExtensionEvent: &agentv1.ExtensionEvent{
		Extension: extension,
		Name:      name,
		Payload:   payload,
		Event:     shortEventName(extension, name),
		At:        timestamppb.Now(),
	}}})
	return watched, nil
}

// NoteOpen queues text as a note for every session of cfg's profile this process runs. Each session's next reply reads it, at its
// next tool result or at its start, but the note never starts a reply. It returns how many sessions took it.
func (a *Agent) NoteOpen(_ context.Context, cfg *config.Config, text string) int {
	if strings.TrimSpace(text) == "" {
		return 0
	}
	key := "extension:" + strs.Random(12)
	took := 0
	for _, r := range a.held() {
		r.mu.Lock()
		if r.profile == cfg.Profile() && r.child == nil {
			r.live = append(r.live, liveNote{key: key, text: text})
			took++
		}
		r.mu.Unlock()
	}
	return took
}

// extensionMessage is the payload of the event that shows an extension's message to the clients of a session with no chat link:
// "id", "text" and "edited". The event itself names the extension that posted the message.
type extensionMessage struct {
	id, text string
	edited   bool
}

// messageSuffix ends the name of the event that shows an extension message in a session's clients ("<extension>.message").
const messageSuffix = ".message"

// PostMessage shows an extension's message to the clients of a session this process runs that no chat app is linked to, as a
// display-only event with a stable id the extension may edit later. extension is the name of the extension that posts it, which the
// event carries as its sender, so an extension can show messages only as itself. A chat app's session is served by the gateway's poster.
func (a *Agent) PostMessage(ctx context.Context, cfg *config.Config, session, extension, text string) (extensions.Post, bool, error) {
	if !a.locallyShown(ctx, cfg, session) {
		return extensions.Post{}, false, nil
	}
	id := "message-" + strs.Random(16)
	if err := a.showMessageEvent(ctx, cfg, session, extension, extensionMessage{id: id, text: text}); err != nil {
		return extensions.Post{}, true, err
	}
	return extensions.Post{Message: id}, true, nil
}

// EditMessage replaces a message PostMessage showed: the clients replace the message with that id in place.
func (a *Agent) EditMessage(ctx context.Context, cfg *config.Config, session, extension, message, text string) (extensions.Post, error) {
	if !a.locallyShown(ctx, cfg, session) {
		return extensions.Post{}, &extensions.Refusal{Code: "no_conversation", Detail: "The session that showed the message is not open here."}
	}
	if err := a.showMessageEvent(ctx, cfg, session, extension, extensionMessage{id: message, text: text, edited: true}); err != nil {
		return extensions.Post{}, err
	}
	return extensions.Post{Message: message, Edited: true}, nil
}

// locallyShown reports whether session runs in this process for cfg's profile and no chat app is linked to it.
func (a *Agent) locallyShown(ctx context.Context, cfg *config.Config, session string) bool {
	r := a.serving(ctx, session)
	if r == nil || r.profileName() != cfg.Profile() {
		return false
	}
	store, err := a.store()
	if err != nil {
		return false
	}
	stored, err := store.Get(ctx, r.sessionID())
	if err != nil {
		return false
	}
	if a.chats != nil {
		if _, chat := a.chats.Platform(a.settings(r), platformOf(stored)); chat {
			return false
		}
	}
	return true
}

// showMessageEvent publishes a message of extension as an event of the session's stream.
func (a *Agent) showMessageEvent(ctx context.Context, cfg *config.Config, session, extension string, shown extensionMessage) error {
	payload, err := structpb.NewStruct(map[string]any{"id": shown.id, "text": shown.text, "edited": shown.edited})
	if err != nil {
		return err
	}
	_, err = a.SessionEvent(ctx, cfg, session, extension, extension+messageSuffix, payload)
	return err
}
