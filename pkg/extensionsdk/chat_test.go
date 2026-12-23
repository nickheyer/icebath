package extensionsdk

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

type heardTalk struct {
	did []string
	err error
}

func (t *heardTalk) Clip(format string, rate int) error {
	t.did = append(t.did, "clip "+format)
	return t.err
}

func (t *heardTalk) Write(data []byte) error {
	t.did = append(t.did, "write "+string(data))
	return nil
}

func (t *heardTalk) Close(cut bool) error {
	if cut {
		t.did = append(t.did, "cut")
	} else {
		t.did = append(t.did, "close")
	}
	return nil
}

func TestChatAppsThatSpeak(t *testing.T) {
	ctx := context.Background()
	connect := func(context.Context) (*ChatPerson, error) { return &ChatPerson{Id: "bot"}, nil }
	poll := func(context.Context) (ChatEvents, error) {
		return ChatEvents{Hung: []*ChatPlace{{Id: "loft"}}}, nil
	}
	send := func(context.Context, *ChatPlace, *ChatOutgoing) (*ChatSent, error) { return nil, nil }
	// Room support requires Join, Leave, and Room callbacks together.
	if _, err := (ChatApp{Name: "pigeon", Connect: connect, Poll: poll, Send: send,
		Join: func(context.Context, *ChatPlace, *ChatPerson) (*ChatRoom, error) { return nil, nil }}).bind(); err == nil {
		t.Fatal("expected error when Join is set without Leave and Room")
	}
	var talks []*heardTalk
	var worked []ChatWork
	in := false
	app := ChatApp{Name: "pigeon", Connect: connect, Poll: poll, Send: send, Soundless: true, VoiceFormat: "ogg", VoiceLongest: time.Minute,
		Talk: func(_ context.Context, chat *ChatPlace) (ChatTalk, bool) {
			if chat.GetId() != "loft" {
				return nil, false
			}
			talks = append(talks, &heardTalk{})
			return talks[len(talks)-1], true
		},
		Join: func(_ context.Context, chat *ChatPlace, person *ChatPerson) (*ChatRoom, error) {
			if person.GetId() != "ada" {
				return nil, errors.New("Not in a room.")
			}
			in = true
			return &ChatRoom{In: true, Name: "Roost", Chat: chat}, nil
		},
		Leave: func(context.Context, *ChatPlace) (bool, error) {
			was := in
			in = false
			return was, nil
		},
		Room: func(_ context.Context, chat *ChatPlace) (*ChatRoom, error) {
			if !in {
				return nil, nil
			}
			return &ChatRoom{In: true, Name: "Roost", Chat: chat, People: []*protocolv1.ChatRoomPerson{{Name: "Ada", Speaking: true}}}, nil
		},
		Working: func(_ context.Context, _ *ChatPlace, stage ChatWork) error {
			worked = append(worked, stage)
			return nil
		}}
	bound, err := app.bind()
	if err != nil {
		t.Fatal(err)
	}
	if spec := bound.spec.(*protocolv1.ChatApp); !spec.GetTalks() || !spec.GetRooms() || !spec.GetSoundless() || spec.GetVoiceFormat() != "ogg" ||
		spec.GetVoiceLongest().AsDuration() != time.Minute {
		t.Fatalf("unexpected spec: %v", spec)
	}
	ask := func(request proto.Message) proto.Message {
		t.Helper()
		answer, err := bound.serve(ctx, request)
		if err != nil {
			t.Fatalf("%T: %v", request, err)
		}
		return answer
	}
	loft := &ChatPlace{Id: "loft"}
	if events := ask(&protocolv1.ChatPoll{}).(*protocolv1.ChatEvents); len(events.GetHung()) != 1 || events.GetHung()[0].GetId() != "loft" {
		t.Fatalf("unexpected hung rooms: %v", events)
	}
	// Each reply talk stream has a unique handle and is released on Close.
	if talking := ask(&protocolv1.ChatTalk{Chat: &ChatPlace{Id: "elsewhere"}}).(*protocolv1.ChatTalking); talking.GetTalk() != "" {
		t.Fatalf("expected empty talk handle for unsupported chat, got %q", talking.GetTalk())
	}
	one := ask(&protocolv1.ChatTalk{Chat: loft}).(*protocolv1.ChatTalking).GetTalk()
	two := ask(&protocolv1.ChatTalk{Chat: loft}).(*protocolv1.ChatTalking).GetTalk()
	if one == "" || two == "" || one == two {
		t.Fatalf("expected distinct non-empty talk handles, got %q and %q", one, two)
	}
	ask(&protocolv1.ChatSpeech{Talk: one, Clip: "pcm", Rate: 24000})
	ask(&protocolv1.ChatSpeech{Talk: one, Data: []byte("coo")})
	ask(&protocolv1.ChatSpeech{Talk: two, Clip: "mp3", Data: []byte("file"), End: true, Cut: true})
	ask(&protocolv1.ChatSpeech{Talk: one, End: true})
	ask(&protocolv1.ChatSpeech{Talk: one, Data: []byte("late")})
	if !slices.Equal(talks[0].did, []string{"clip pcm", "write coo", "close"}) || !slices.Equal(talks[1].did, []string{"clip mp3", "write file", "cut"}) {
		t.Fatalf("unexpected talk actions: %q and %q", talks[0].did, talks[1].did)
	}
	// Errors during speech still close the stream.
	failing := ask(&protocolv1.ChatTalk{Chat: loft}).(*protocolv1.ChatTalking).GetTalk()
	talks[2].err = errors.New("the horn broke")
	if _, err := bound.serve(ctx, &protocolv1.ChatSpeech{Talk: failing, Clip: "pcm", Data: []byte("x"), End: true}); err == nil ||
		!slices.Equal(talks[2].did, []string{"clip pcm", "close"}) {
		t.Fatalf("unexpected failing talk actions: %q, err=%v", talks[2].did, err)
	}
	// Verify Join, Room, and Leave lifecycle.
	if room := ask(&protocolv1.ChatRoomAsk{Chat: loft}).(*ChatRoom); room.GetIn() {
		t.Fatalf("expected not in room, got %v", room)
	}
	if _, err := bound.serve(ctx, &protocolv1.ChatJoin{Chat: loft, Person: &ChatPerson{Id: "bo"}}); err == nil || !strings.Contains(err.Error(), "Not in a room") {
		t.Fatalf("expected room error for unknown user, got %v", err)
	}
	if room := ask(&protocolv1.ChatJoin{Chat: loft, Person: &ChatPerson{Id: "ada"}}).(*ChatRoom); !room.GetIn() || room.GetName() != "Roost" {
		t.Fatalf("unexpected joined room: %v", room)
	}
	if room := ask(&protocolv1.ChatRoomAsk{Chat: loft}).(*ChatRoom); !room.GetIn() || len(room.GetPeople()) != 1 || !room.GetPeople()[0].GetSpeaking() {
		t.Fatalf("unexpected room status: %v", room)
	}
	if left := ask(&protocolv1.ChatLeave{Chat: loft}).(*protocolv1.ChatLeft); !left.GetLeft() {
		t.Fatal("expected Leave to return true while in room")
	}
	if left := ask(&protocolv1.ChatLeave{Chat: loft}).(*protocolv1.ChatLeft); left.GetLeft() {
		t.Fatal("expected Leave to return false when outside room")
	}
	ask(&protocolv1.ChatWorking{Chat: loft})
	ask(&protocolv1.ChatWorking{Chat: loft, Stage: ChatWorkLong})
	ask(&protocolv1.ChatWorking{Chat: loft, Stage: ChatWorkEnded})
	if !slices.Equal(worked, []ChatWork{ChatWorkBegan, ChatWorkLong, ChatWorkEnded}) {
		t.Fatalf("unexpected working stages: %v", worked)
	}
	// Apps without voice callbacks return empty talk handles, reject joins, and ignore working updates.
	plain, err := (ChatApp{Name: "plain", Connect: connect, Poll: poll, Send: send}).bind()
	if err != nil {
		t.Fatal(err)
	}
	if talking, err := plain.serve(ctx, &protocolv1.ChatTalk{Chat: loft}); err != nil || talking.(*protocolv1.ChatTalking).GetTalk() != "" {
		t.Fatalf("expected empty talk handle for plain app, got %v, %v", talking, err)
	}
	if _, err := plain.serve(ctx, &protocolv1.ChatJoin{Chat: loft}); err == nil {
		t.Fatal("expected Join error on plain app")
	}
	if _, err := plain.serve(ctx, &protocolv1.ChatWorking{Chat: loft}); err != nil {
		t.Fatalf("expected nil error on ChatWorking for plain app, got %v", err)
	}
}
