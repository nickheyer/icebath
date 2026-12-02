package extensionsdk

import (
	"context"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// What the extension does in a chat of a chat app
type PlatformAct struct {
	// The chat: an app alone for its home chat, or app:chat by its id or name, with :thread after it; none for places
	Place string
	// abilities, places, post, edit, delete, react, unreact, typing, pin, unpin, thread, rename, topic, describe or history
	Action string
	// Message acted on: the one changed, taken back, marked or pinned, the one a thread starts under, the one history reads before; for
	// react and unreact the last one a person wrote in the chat when empty
	Message string
	// Text posted or put in place of a message, the emoji of a mark, the name of a thread or a topic
	Text string
	// Files posted, paths the grants of the manifest let the extension read; Voice posts one audio file as a voice message
	Files []string
	Voice bool
	// Messages history reads at most, 50 when zero and 200 at most
	Limit int
	// Longest it may take, 30 seconds when zero and 5 minutes at most
	Timeout time.Duration
}

// What came of it
type PlatformActed struct {
	// The chat acted in, a thread or topic one started or found among them
	Place PlatformPlace
	// Ids of the messages posted, or of the message acted on
	Messages []string
	// What the app of the chat can do, as the actions name it, for abilities
	Abilities []string
	// Chats the extension may act in, for places
	Places []PlatformPlace
	// Messages written in the chat before, newest last, for history
	History []PlatformMessage
}

// A chat of a chat app
type PlatformPlace struct {
	// The app and what a person calls it, what names the chat in a request, its id and thread
	App, AppTitle, Place, Chat, Thread string
	// What the app calls it, and direct, group or channel where it tells
	Title, Kind string
	// It is the chat results go to when a delivery names the app alone
	Home bool
}

// A message written in a chat
type PlatformMessage struct {
	ID string
	// Who wrote it, by name and by their id on the app, and whether a bot did
	From, FromID string
	Bot          bool
	Text         string
	Time         time.Time
}

// A chat as the protocol tells it
func platformPlace(p *protocolv1.PlatformPlace) PlatformPlace {
	return PlatformPlace{App: p.GetApp(), AppTitle: p.GetAppTitle(), Place: p.GetPlace(), Chat: p.GetChat(), Thread: p.GetThread(),
		Title: p.GetTitle(), Kind: p.GetKind(), Home: p.GetHome()}
}

func (h *host) PlatformAct(ctx context.Context, act PlatformAct) (PlatformActed, error) {
	request := &protocolv1.PlatformAct{Place: act.Place, Action: act.Action, Message: act.Message, Text: act.Text, Files: act.Files,
		Voice: act.Voice, Limit: count(act.Limit)}
	if act.Timeout > 0 {
		request.Timeout = durationpb.New(act.Timeout)
	}
	var out protocolv1.PlatformActed
	if err := h.request(ctx, request, &out); err != nil {
		return PlatformActed{}, err
	}
	acted := PlatformActed{Messages: out.GetMessages(), Abilities: out.GetAbilities()}
	if out.GetPlace() != nil {
		acted.Place = platformPlace(out.GetPlace())
	}
	for _, place := range out.GetPlaces() {
		acted.Places = append(acted.Places, platformPlace(place))
	}
	for _, message := range out.GetHistory() {
		acted.History = append(acted.History, PlatformMessage{ID: message.GetId(), From: message.GetFrom(), FromID: message.GetFromId(),
			Bot: message.GetBot(), Text: message.GetText(), Time: time.Unix(message.GetTime(), 0)})
	}
	return acted, nil
}

func (h *host) InjectMessage(ctx context.Context, place, text string) (PlatformPlace, error) {
	var out protocolv1.PlatformPlace
	if err := h.request(ctx, &protocolv1.InjectMessage{Place: place, Text: text}, &out); err != nil {
		return PlatformPlace{}, err
	}
	return platformPlace(&out), nil
}
