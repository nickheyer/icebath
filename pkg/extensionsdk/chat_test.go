package extensionsdk

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// What plays speech in a test, as what it was given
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
	// An app with rooms has all of them: joining, leaving and telling of the room
	if _, err := (ChatApp{Name: "pigeon", Connect: connect, Poll: poll, Send: send,
		Join: func(context.Context, *ChatPlace, *ChatPerson) (*ChatRoom, error) { return nil, nil }}).bind(); err == nil {
		t.Fatal("an app that joins rooms and never leaves them was taken")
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
				return nil, errors.New("You are in no room.")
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
		t.Fatalf("the app says of itself %v", spec)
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
		t.Fatalf("the rooms that closed came as %v", events)
	}
	// The speech of each reply is asked on by a name of its own, and is let go once it ended
	if talking := ask(&protocolv1.ChatTalk{Chat: &ChatPlace{Id: "elsewhere"}}).(*protocolv1.ChatTalking); talking.GetTalk() != "" {
		t.Fatalf("a chat nothing plays speech for was given %q", talking.GetTalk())
	}
	one := ask(&protocolv1.ChatTalk{Chat: loft}).(*protocolv1.ChatTalking).GetTalk()
	two := ask(&protocolv1.ChatTalk{Chat: loft}).(*protocolv1.ChatTalking).GetTalk()
	if one == "" || two == "" || one == two {
		t.Fatalf("two replies are asked on by %q and %q", one, two)
	}
	ask(&protocolv1.ChatSpeech{Talk: one, Clip: "pcm", Rate: 24000})
	ask(&protocolv1.ChatSpeech{Talk: one, Data: []byte("coo")})
	ask(&protocolv1.ChatSpeech{Talk: two, Clip: "mp3", Data: []byte("file"), End: true, Cut: true})
	ask(&protocolv1.ChatSpeech{Talk: one, End: true})
	ask(&protocolv1.ChatSpeech{Talk: one, Data: []byte("late")})
	if !slices.Equal(talks[0].did, []string{"clip pcm", "write coo", "close"}) || !slices.Equal(talks[1].did, []string{"clip mp3", "write file", "cut"}) {
		t.Fatalf("the speech went as %q and %q", talks[0].did, talks[1].did)
	}
	// Speech that fails says so, and is still ended
	failing := ask(&protocolv1.ChatTalk{Chat: loft}).(*protocolv1.ChatTalking).GetTalk()
	talks[2].err = errors.New("the horn broke")
	if _, err := bound.serve(ctx, &protocolv1.ChatSpeech{Talk: failing, Clip: "pcm", Data: []byte("x"), End: true}); err == nil ||
		!slices.Equal(talks[2].did, []string{"clip pcm", "close"}) {
		t.Fatalf("speech that failed went as %q, %v", talks[2].did, err)
	}
	// Rooms are joined, told of and left
	if room := ask(&protocolv1.ChatRoomAsk{Chat: loft}).(*ChatRoom); room.GetIn() {
		t.Fatalf("a bot that joined nothing is in %v", room)
	}
	if _, err := bound.serve(ctx, &protocolv1.ChatJoin{Chat: loft, Person: &ChatPerson{Id: "bo"}}); err == nil || !strings.Contains(err.Error(), "no room") {
		t.Fatalf("someone in no room had the bot join: %v", err)
	}
	if room := ask(&protocolv1.ChatJoin{Chat: loft, Person: &ChatPerson{Id: "ada"}}).(*ChatRoom); !room.GetIn() || room.GetName() != "Roost" {
		t.Fatalf("joined %v", room)
	}
	if room := ask(&protocolv1.ChatRoomAsk{Chat: loft}).(*ChatRoom); !room.GetIn() || len(room.GetPeople()) != 1 || !room.GetPeople()[0].GetSpeaking() {
		t.Fatalf("the room is told of as %v", room)
	}
	if left := ask(&protocolv1.ChatLeave{Chat: loft}).(*protocolv1.ChatLeft); !left.GetLeft() {
		t.Fatal("a bot in a room did not leave it")
	}
	if left := ask(&protocolv1.ChatLeave{Chat: loft}).(*protocolv1.ChatLeft); left.GetLeft() {
		t.Fatal("a bot in no room left one")
	}
	ask(&protocolv1.ChatWorking{Chat: loft})
	ask(&protocolv1.ChatWorking{Chat: loft, Stage: ChatWorkLong})
	ask(&protocolv1.ChatWorking{Chat: loft, Stage: ChatWorkEnded})
	if !slices.Equal(worked, []ChatWork{ChatWorkBegan, ChatWorkLong, ChatWorkEnded}) {
		t.Fatalf("the work was told as %v", worked)
	}
	// An app without speech or rooms answers that it plays nothing, and does not answer what it has not
	plain, err := (ChatApp{Name: "plain", Connect: connect, Poll: poll, Send: send}).bind()
	if err != nil {
		t.Fatal(err)
	}
	if talking, err := plain.serve(ctx, &protocolv1.ChatTalk{Chat: loft}); err != nil || talking.(*protocolv1.ChatTalking).GetTalk() != "" {
		t.Fatalf("an app that plays no speech answered %v, %v", talking, err)
	}
	if _, err := plain.serve(ctx, &protocolv1.ChatJoin{Chat: loft}); err == nil {
		t.Fatal("an app without rooms joined one")
	}
	if _, err := plain.serve(ctx, &protocolv1.ChatWorking{Chat: loft}); err != nil {
		t.Fatalf("an app that lets nobody know of the work gave %v", err)
	}
}
