package extensions

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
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
}

// Register registers extension host handlers for chat actions and message injection in allowed chats.
func Register(host *extensions.Extensions, gw *gateway.Gateway) {
	a := answers{gateway: gw}
	allow := []config.Setting{{Key: word, Title: "Chats", About: "Chats where it may act, or an app name for all that app's chats.",
		Help:    "For example, telegram for all Telegram chats, or slack:C0123ABC for one Slack channel by ID or name.",
		Default: []string{}, Split: config.SplitCommas, Entry: &config.Entry{Noun: "chat"}}}
	host.Register(extensions.Parts{Serve: []extensions.Answer{
		{Request: &protocolv1.PlatformAct{}, Name: "platform_act", Grant: "chats", Noun: "actions in your chats",
			Trust: "Acts as the bot in allowed chats: posts, edits, deletes, reacts to, and pins messages, starts threads, " +
				"and reads chat history.",
			Starts: true, Limit: 30 * time.Second, Most: 5 * time.Minute, Often: 120, Together: 4, Allow: allow, Lacks: a.lacks, Serve: a.act},
		{Request: &protocolv1.InjectMessage{}, Name: "inject_message", Grant: "inject", Noun: "messages injected into your chats",
			Trust:  "Injects messages into allowed chat sessions as if the last sender wrote them, triggering an agent reply.",
			Strong: true, Starts: true, Limit: 30 * time.Second, Often: 20, Together: 2, Allow: allow, Lacks: a.lacks, Serve: a.inject},
	}})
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
		return place, nil, wire.Denied("%s is not permitted to act in %s on %s. Allow it under Allowed in extension settings via /extensions.",
			asker.Title(), placeName(place), place.AppTitle)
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

// inject inserts a message into an allowed chat session as if the last sender wrote it.
func (a answers) inject(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.InjectMessage)
	if utf8.RuneCountInString(asked.GetText()) > mostText {
		return nil, fmt.Errorf("Extension chat messages are limited to %d characters.", mostText)
	}
	place, _, err := a.chat(ctx, asker, asked.GetPlace())
	if err != nil {
		return nil, err
	}
	injected, err := a.gateway.Inject(ctx, asker.Config.Profile(), place.Target, asked.GetText(), "extension "+asker.Extension.Name)
	if err != nil {
		return nil, err
	}
	return placeOf(injected), nil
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
