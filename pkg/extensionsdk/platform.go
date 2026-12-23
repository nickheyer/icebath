package extensionsdk

import (
	"context"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// PlatformAct describes an action performed in a connected chat platform via Host.PlatformAct.
type PlatformAct struct {
	// Place identifies the target chat as <app> (home chat), <app>:<chat>, or <app>:<chat>:<thread>.
	// Omit for the "places" action.
	Place string
	// Action is one of abilities, places, post, edit, delete, react, unreact, typing,
	// pin, unpin, thread, rename, topic, describe, or history.
	Action string
	// Message specifies the target message ID for edit, delete, react, unreact, pin, unpin, thread, or history.
	Message string
	Text    string
	Files   []string
	Voice   bool
	// Limit bounds history results (default 50, max 200).
	Limit int
	// Timeout bounds request duration (default 30s, max 5m).
	Timeout time.Duration
}

// PlatformActed contains the result of Host.PlatformAct.
type PlatformActed struct {
	Place     PlatformPlace
	Messages  []string
	Abilities []string
	Places    []PlatformPlace
	History   []PlatformMessage
}

// PlatformPlace identifies a chat or thread on a connected chat platform.
type PlatformPlace struct {
	App, AppTitle, Place, Chat, Thread string
	Title, Kind                        string
	Home                               bool
}

// PlatformMessage represents a message returned from chat history.
type PlatformMessage struct {
	ID           string
	From, FromID string
	Bot          bool
	Text         string
	Time         time.Time
}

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
