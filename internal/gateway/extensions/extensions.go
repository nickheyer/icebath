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
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Word of the setting of the chats the person allows an extension: an app for every chat of it, or app:chat for one chat
const word = "chats"

// Characters of a message an extension posts or puts into a chat, and files it posts at once
const (
	mostText  = 40_000
	mostFiles = 10
)

type answers struct {
	gateway *gateway.Gateway
}

// What the chat apps answer the code of extensions: what an extension does in a chat beside the messages it sends to sessions, and a
// message it puts into a chat's session as if its person had sent it, each in the chats the person allows it alone
func Register(host *extensions.Extensions, gw *gateway.Gateway) {
	a := answers{gateway: gw}
	allow := []config.Setting{{Key: word, Title: "Chats", About: "Chats of your chat apps it may act in, or an app for every chat of it.",
		Help:    "Such as telegram for every chat of Telegram, or slack:C0123ABC for one channel of Slack by its id or name.",
		Default: []string{}, Split: config.SplitCommas, Entry: &config.Entry{Noun: "chat"}}}
	host.Register(extensions.Parts{Serve: []extensions.Answer{
		{Request: &protocolv1.PlatformAct{}, Name: "platform_act", Grant: "chats", Noun: "actions in your chats",
			Trust: "Acts in the chats of your chat apps you allow it as the bot: posts, edits, deletes, marks and pins messages, starts threads " +
				"and reads what was written there.",
			Starts: true, Limit: 30 * time.Second, Most: 5 * time.Minute, Often: 120, Together: 4, Allow: allow, Lacks: a.lacks, Serve: a.act},
		{Request: &protocolv1.InjectMessage{}, Name: "inject_message", Grant: "inject", Noun: "messages put into your chats",
			Trust: "Puts messages into the sessions of the chats you allow it as if the person who last wrote there had sent them, which the " +
				"agent answers in that chat.",
			Strong: true, Starts: true, Limit: 30 * time.Second, Often: 20, Together: 2, Allow: allow, Lacks: a.lacks, Serve: a.inject},
	}})
}

// Whether the person's list allows the chat: its app whole, or the chat by its id or as a request names it, a thread of it among it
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

// The chat a request names, refused unless the person allows the extension in it
func (a answers) chat(ctx context.Context, asker extensions.Asker, aim string) (gateway.Place, []string, error) {
	place, can, err := a.gateway.Can(ctx, asker.Config.Profile(), aim)
	if err != nil {
		return place, nil, err
	}
	if !allowed(asker.Allowed(word), place) {
		return place, nil, wire.Denied("%s may not act in %s of %s. Allow it under Allowed in the extension's settings in /extensions.",
			asker.Title(), placeName(place), place.AppTitle)
	}
	return place, can, nil
}

// What a person calls the chat of a place
func placeName(place gateway.Place) string {
	switch {
	case place.Home:
		return "the home chat"
	case place.Chat.Title != "":
		return "the chat " + place.Chat.Title
	}
	return "the chat " + place.Chat.ID
}

// One thing the extension does in a chat it is allowed: what the app can, the chats it may act in, or an errand of the gateway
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
		return nil, fmt.Errorf("A text an extension posts holds %d characters at most.", mostText)
	case len(asked.GetFiles()) > mostFiles:
		return nil, fmt.Errorf("An extension posts %d files at once at most.", mostFiles)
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

// Puts a message into the session of a chat the extension is allowed, as if its person had sent it
func (a answers) inject(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.InjectMessage)
	if utf8.RuneCountInString(asked.GetText()) > mostText {
		return nil, fmt.Errorf("A message an extension puts into a chat holds %d characters at most.", mostText)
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

// A place in the protocol's words
func placeOf(place gateway.Place) *protocolv1.PlatformPlace {
	return &protocolv1.PlatformPlace{App: place.App, AppTitle: place.AppTitle, Place: place.Target, Chat: place.Chat.ID, Thread: place.Chat.Thread,
		Title: place.Chat.Title, Kind: place.Chat.Kind, Home: place.Home}
}

// Apps the person allows the extension that the profile has not turned on with all they need to connect, in a sentence; empty when it
// has them all
func (a answers) lacks(cfg *config.Config, e *extensions.Extension) string {
	var missing []string
	for _, item := range cfg.GetStringSlice(extensionsconfig.Allow(e.Name, word)) {
		app, _, _ := strings.Cut(strings.TrimSpace(item), ":")
		if app == "" || slices.Contains(missing, app) {
			continue
		}
		platform, ok := a.gateway.Platform(cfg, app)
		if !ok || !cfg.GetBool(gatewayconfig.Enabled(platform.Name)) || platform.Ready != nil && !platform.Ready(cfg) {
			missing = append(missing, app)
		}
	}
	if len(missing) == 0 {
		return ""
	}
	return fmt.Sprintf("%s may act in chats of %s, which this profile has not set up or has turned off.", e.Title(),
		strings.Join(missing, ", "))
}
