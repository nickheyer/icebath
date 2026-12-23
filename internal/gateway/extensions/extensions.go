package extensions

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// word is the config key for allowed chats in extension permissions.
const word = "chats"

// mostText and mostFiles limit extension message length and attachment count per request.
const (
	mostText  = 40_000
	mostFiles = 10
)

type answers struct {
	gateway *gateway.Gateway
	host    *extensions.Extensions
	// warned limits how often the same key-less injection refusal is logged for one extension.
	warned *warnings
}

// warnWindow is how long a key-less injection refusal of one kind is logged once per extension, so an extension retrying on a timer
// does not flood the log.
const warnWindow = 5 * time.Minute

// warnings remembers when each extension's key-less injection refusal of each kind was last logged.
type warnings struct {
	mu   sync.Mutex
	last map[[2]string]time.Time
}

// due reports whether a refusal of kind for extension should be logged now, and starts its window when it should.
func (w *warnings) due(extension, kind string) bool {
	now := time.Now()
	w.mu.Lock()
	defer w.mu.Unlock()
	for key, at := range w.last {
		if now.Sub(at) >= warnWindow {
			delete(w.last, key)
		}
	}
	key := [2]string{extension, kind}
	if _, seen := w.last[key]; seen {
		return false
	}
	if w.last == nil {
		w.last = map[[2]string]time.Time{}
	}
	w.last[key] = now
	return true
}

// hosted registers the chat answers and carries extension cards aimed at a chat place.
type hosted struct {
	extensions.Parts
	answers
}

// Register registers extension host handlers for chat actions and message injection in allowed chats, and the carrier of extension
// cards aimed at a chat place.
func Register(host *extensions.Extensions, gw *gateway.Gateway) {
	a := answers{gateway: gw, host: host, warned: &warnings{}}
	allow := []config.Setting{{Key: word, Title: "Chats", About: "Chats where it may act, or an app name for all that app's chats.",
		Help:    "For example, telegram for all Telegram chats, or slack:C0123ABC for one Slack channel by ID or name.",
		Default: []string{}, Split: config.SplitCommas, Entry: &config.Entry{Noun: "chat"}}}
	host.Register(hosted{answers: a, Parts: extensions.Parts{Serve: []extensions.Answer{
		{Request: &protocolv1.PlatformAct{}, Name: "platform_act", Grant: "chats", Noun: "actions in your chats",
			Trust: "Acts as the bot in allowed chats: posts, edits, deletes, reacts to, and pins messages, starts threads, " +
				"and reads chat history.",
			Starts: true, Limit: 30 * time.Second, Most: 5 * time.Minute, Often: 120, Together: 4, Allow: allow, Lacks: a.lacks, Serve: a.act},
		{Request: &protocolv1.InjectMessage{}, Name: "inject_message", Grant: "inject", Noun: "messages injected into your chats",
			Trust:  "Injects messages into allowed chat sessions as if the last sender wrote them, triggering an agent reply.",
			Strong: true, Starts: true, Limit: 30 * time.Second, Often: 20, Together: 2, Allow: allow, Lacks: a.lacks, Serve: a.inject},
	}}})
}

// PostCard admits an extension card aimed at a chat place into the session that chat talks to, as a display-only card of that session.
// Only a direct chat of the extension's own profile takes cards; icebath posts nothing to the chat app itself, since the extension
// sends its own native card there (platform_act) and the session records that it did.
func (a answers) PostCard(ctx context.Context, cfg *config.Config, card extensions.Card) (bool, error) {
	if card.Place == "" {
		return false, nil
	}
	place, _, err := a.gateway.Can(ctx, cfg.Profile(), card.Place)
	if err != nil {
		return true, &extensions.Refusal{Code: "no_conversation", Detail: "The place is not a chat of this profile. " + err.Error()}
	}
	session, kind, ok := a.gateway.Conversation(cfg.Profile(), place)
	switch {
	case !ok:
		return true, &extensions.Refusal{Code: "no_conversation", Detail: "The chat has no conversation in this profile to post into yet."}
	case kind == gateway.Group || kind == gateway.Channel:
		return true, &extensions.Refusal{Code: "group_not_allowed", Detail: "Cards go to private chats only."}
	}
	card.Session, card.Place = session, ""
	return a.host.CarryCard(ctx, cfg, card)
}

// allowed reports whether list permits access to place by app, target, chat ID, or chat title.
func allowed(list []string, place gateway.Place) bool {
	return slices.ContainsFunc(list, func(item string) bool {
		item = strings.TrimSpace(item)
		app, chat, _ := strings.Cut(item, ":")
		switch {
		case !strings.EqualFold(app, place.App):
			return false
		case chat == "":
			return true
		}
		return item == place.Target || strings.HasPrefix(place.Target, item+":") || chat == place.Chat.ID ||
			strings.EqualFold(chat, place.Chat.Title)
	})
}

// chat resolves aim and verifies that the extension is permitted to access it.
func (a answers) chat(ctx context.Context, asker extensions.Asker, aim string) (gateway.Place, []string, error) {
	place, can, err := a.gateway.Can(ctx, asker.Config.Profile(), aim)
	if err != nil {
		return place, nil, err
	}
	if !allowed(asker.Allowed(word), place) {
		return place, nil, wire.Denied("%s is not permitted to act in %s on %s. Allow it with /settings %s.", asker.Title(),
			placeName(place), place.AppTitle, extensionsconfig.Allow(asker.Extension.Name, word))
	}
	return place, can, nil
}

// placeName returns a human-readable label for place.
func placeName(place gateway.Place) string {
	switch {
	case place.Home:
		return "the home chat"
	case place.Chat.Title != "":
		return "the chat " + place.Chat.Title
	}
	return "the chat " + place.Chat.ID
}

// act handles platform_act requests in allowed chats.
func (a answers) act(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.PlatformAct)
	profile := asker.Config.Profile()
	action := strings.ToLower(strings.TrimSpace(asked.GetAction()))
	if action == "places" {
		out := &protocolv1.PlatformActed{}
		list := asker.Allowed(word)
		for _, place := range a.gateway.Places(ctx, profile) {
			if allowed(list, place) {
				out.Places = append(out.Places, placeOf(place))
			}
		}
		return out, nil
	}
	place, can, err := a.chat(ctx, asker, asked.GetPlace())
	if err != nil {
		return nil, err
	}
	if action == "abilities" {
		return &protocolv1.PlatformActed{Place: placeOf(place), Abilities: can}, nil
	}
	switch {
	case utf8.RuneCountInString(asked.GetText()) > mostText:
		return nil, fmt.Errorf("Extension posts are limited to %d characters.", mostText)
	case len(asked.GetFiles()) > mostFiles:
		return nil, fmt.Errorf("Extensions can post at most %d files per request.", mostFiles)
	}
	var files []string
	for _, path := range asked.GetFiles() {
		readable, err := asker.Readable(path)
		if err != nil {
			return nil, err
		}
		files = append(files, readable)
	}
	carried, err := a.gateway.Carry(ctx, profile, gateway.Errand{Aim: place.Target, Kind: action, Message: asked.GetMessage(),
		Text: asked.GetText(), Files: files, Voice: asked.GetVoice(), Limit: int(asked.GetLimit())})
	if unable, ok := errors.AsType[gateway.Unable](err); ok {
		return nil, wire.Unknown("%s", unable.Error())
	}
	if err != nil {
		return nil, err
	}
	out := &protocolv1.PlatformActed{Place: placeOf(carried.Place), Messages: carried.Sent}
	if action == gateway.ErrandDescribe {
		out.Place.Title, out.Place.Kind = carried.Chat.Title, carried.Chat.Kind
	}
	for _, message := range carried.Messages {
		out.History = append(out.History, &protocolv1.PlatformMessage{Id: message.ID, From: message.From.Name, FromId: message.From.ID,
			Bot: message.From.Bot, Text: message.Text, Time: message.Time.Unix()})
	}
	return out, nil
}

// sessionPlace opens a place that names a session by its ID instead of a chat.
const sessionPlace = "session:"

// inject inserts a message into an allowed chat session as if the last sender wrote it. A place that names a session
// ("session:<id>") goes to that session: through its chat when a chat is linked to it, and into the session itself otherwise.
func (a answers) inject(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.InjectMessage)
	if utf8.RuneCountInString(asked.GetText()) > mostText {
		return nil, fmt.Errorf("Extension chat messages are limited to %d characters.", mostText)
	}
	aim := strings.TrimSpace(asked.GetPlace())
	if aim == "" {
		return a.keyless(ctx, asker, asked.GetText())
	}
	if id, named := strings.CutPrefix(aim, sessionPlace); named {
		if id = strings.TrimSpace(id); id == "" {
			return nil, errors.New("The place names no session. Write the session's ID after session:, or name a chat.")
		}
		// A session of another profile is refused before anything about it is looked up.
		if err := asker.Owned(ctx, id); err != nil {
			return nil, wire.Denied("Session %s is not a session of this profile.", id)
		}
		place, chat, session, err := a.gateway.Keyless(asker.Config, id)
		if err != nil {
			return nil, err
		}
		return a.landed(ctx, asker, place, chat, session, asked.GetText())
	}
	place, _, err := a.chat(ctx, asker, aim)
	if err != nil {
		return nil, err
	}
	injected, err := a.gateway.Inject(ctx, asker.Config.Profile(), place.Target, asked.GetText(), "extension "+asker.Extension.Name)
	if err != nil {
		return nil, err
	}
	return placeOf(injected), nil
}

// keyless injects a message that names no place: into the session the extension's current call serves, else the one local session a
// client is watching in the extension's profile. A session linked to a chat goes through that chat under the same allow list as a
// named place. Nothing is injected when no single session qualifies, and that refusal is logged once per window for the extension.
func (a answers) keyless(ctx context.Context, asker extensions.Asker, text string) (proto.Message, error) {
	place, chat, session, err := a.gateway.Keyless(asker.Config, asker.Session())
	if refused, ok := errors.AsType[*gateway.KeylessRefusal](err); ok {
		name := asker.Extension.Name
		if a.warned.due(name, refused.Kind) {
			log.Warn().Str("extension", name).Str("why", refused.Kind).Msg("Refused an extension message that named no place: " + refused.Detail)
		} else {
			log.Debug().Str("extension", name).Str("why", refused.Kind).Msg("Refused another extension message that named no place")
		}
		return nil, wire.Denied("%s", refused.Detail)
	}
	if err != nil {
		return nil, err
	}
	return a.landed(ctx, asker, place, chat, session, text)
}

// landed injects text where a session resolved to: the chat linked to it, under the extension's chat allow list like a named
// place, or the session itself when no chat is linked to it and it is a session of the extension's profile.
func (a answers) landed(ctx context.Context, asker extensions.Asker, place gateway.Place, chat bool, session, text string) (proto.Message, error) {
	cfg := asker.Config
	if chat {
		if !allowed(asker.Allowed(word), place) {
			return nil, wire.Denied("%s is not permitted to act in %s on %s. Allow it with /settings %s.", asker.Title(),
				placeName(place), place.AppTitle, extensionsconfig.Allow(asker.Extension.Name, word))
		}
		injected, err := a.gateway.InjectSession(ctx, cfg.Profile(), place.Target, session, text, "extension "+asker.Extension.Name)
		if err != nil {
			return nil, err
		}
		return placeOf(injected), nil
	}
	if err := asker.Owned(ctx, session); err != nil {
		return nil, wire.Denied("Session %s is not a session of this profile.", session)
	}
	if err := a.gateway.InjectLocal(ctx, cfg, session, text, "extension "+asker.Extension.Name); err != nil {
		return nil, err
	}
	return &protocolv1.PlatformPlace{Place: sessionPlace + session}, nil
}

// placeOf converts a gateway.Place to its protobuf representation.
func placeOf(place gateway.Place) *protocolv1.PlatformPlace {
	return &protocolv1.PlatformPlace{App: place.App, AppTitle: place.AppTitle, Place: place.Target, Chat: place.Chat.ID, Thread: place.Chat.Thread,
		Title: place.Chat.Title, Kind: place.Chat.Kind, Home: place.Home}
}

// lacks reports allowed chat apps that are disabled or unconfigured in this profile.
func (a answers) lacks(cfg *config.Config, e *extensions.Extension) string {
	var missing []string
	for _, item := range cfg.GetStringSlice(extensionsconfig.Allow(e.Name, word)) {
		app, _, _ := strings.Cut(strings.TrimSpace(item), ":")
		if app == "" || slices.Contains(missing, app) {
			continue
		}
		platform, ok := a.gateway.Platform(cfg, app)
		if !ok || !gateway.Wanted(cfg, platform) {
			missing = append(missing, app)
		}
	}
	if len(missing) == 0 {
		return ""
	}
	return fmt.Sprintf("%s is permitted in chats on %s, which is disabled or not configured in this profile.", e.Title(),
		strings.Join(missing, ", "))
}
