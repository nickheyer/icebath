package platforms

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	sdkwire "github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// An extension of the test's own: it hands out what the test queues and keeps what it is asked
type fake struct {
	mu     sync.Mutex
	events []*protocolv1.ChatEvents
	asked  []proto.Message
	fail   error
	// The bot is in the room of the app, and what the app asks the speech of a reply on by
	in   bool
	talk string
}

func (f *fake) Call(_ context.Context, _, key string, request, result proto.Message, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if key != "pigeon" {
		return errors.New("no such chat app")
	}
	switch asked := request.(type) {
	case *protocolv1.ChatConnect:
		proto.Merge(result, &protocolv1.ChatConnected{Identity: &protocolv1.ChatPerson{Id: "bot", Name: "Pigeon bot", Bot: true}})
	case *protocolv1.ChatPoll:
		if f.fail != nil {
			return f.fail
		}
		if len(f.events) == 0 {
			proto.Merge(result, &protocolv1.ChatEvents{Wait: durationpb.New(10 * time.Millisecond)})
			return nil
		}
		proto.Merge(result, f.events[0])
		f.events = f.events[1:]
	case *protocolv1.ChatSend:
		f.asked = append(f.asked, asked)
		proto.Merge(result, &protocolv1.ChatSent{Ids: []string{"out1"}})
	case *protocolv1.ChatFetch:
		proto.Merge(result, &protocolv1.ChatBytes{Data: []byte("bytes of " + asked.GetFile().GetId())})
	case *protocolv1.ChatTyping, *protocolv1.ChatReact:
		return &sdkwire.Error{Message: "chat app pigeon does not answer that", Code: protocolv1.Code_CODE_UNKNOWN}
	case *protocolv1.ChatTalk:
		f.asked = append(f.asked, asked)
		proto.Merge(result, &protocolv1.ChatTalking{Talk: f.talk})
	case *protocolv1.ChatJoin:
		if asked.GetPerson().GetId() != "ada" {
			return errors.New("You are in no room. Join one, then send /voice join again.")
		}
		f.in = true
		proto.Merge(result, &protocolv1.ChatRoom{In: true, Name: "Roost", Chat: asked.GetChat()})
	case *protocolv1.ChatRoomAsk:
		f.asked = append(f.asked, asked)
		proto.Merge(result, &protocolv1.ChatRoom{In: f.in, Name: "Roost", Chat: asked.GetChat(),
			People: []*protocolv1.ChatRoomPerson{{Name: "Ada", Speaking: true}, {Name: "Bo"}}})
	case *protocolv1.ChatLeave:
		proto.Merge(result, &protocolv1.ChatLeft{Left: f.in})
		f.in = false
	default:
		f.asked = append(f.asked, request)
	}
	return nil
}

func (f *fake) Ask(ctx context.Context, kind, key string, request, result proto.Message, limit time.Duration) error {
	return f.Call(ctx, kind, key, request, result, limit)
}

func (f *fake) queue(events *protocolv1.ChatEvents) {
	f.mu.Lock()
	f.events = append(f.events, events)
	f.mu.Unlock()
}

func TestChatAppOfAnExtension(t *testing.T) {
	spec := &protocolv1.ChatApp{Name: "Pigeon Post!", Title: "Pigeon", Limit: 500, Format: protocolv1.ChatFormat_CHAT_FORMAT_PLAIN, Groups: true,
		Mentions: true, Id: "a ring number", Edits: true, Deletes: true, Reacts: true, Fetches: true}
	if got := name("pigeon", spec); got != "pigeonpost" {
		t.Errorf("the app is named %q", got)
	}
	if got := shape("pigeonpost", spec); got.Env != "PIGEONPOST" || !got.Groups || !got.Mentions || got.Bots || got.ID != "a ring number" {
		t.Errorf("the app's access is %+v", got)
	}
	cfg := gatewaytest.Config(t, func(*config.Config) {}, nil)
	guest := &fake{}
	link, heard := gatewaytest.Link(t, cfg, gateway.Platform{Name: "pigeonpost", Title: "Pigeon"})
	conn, err := connect(context.Background(), link, guest, "pigeon", spec)
	if err != nil {
		t.Fatal(err)
	}
	if who := conn.(gateway.Identified).Identity(); who.ID != "bot" || !who.Bot {
		t.Errorf("the account is %+v", who)
	}
	if _, edits := conn.(gateway.Editor); !edits {
		t.Error("an app that changes its messages gave a connection that does not")
	}
	if _, deletes := conn.(gateway.Deleter); !deletes {
		t.Error("an app that takes its messages back gave a connection that does not")
	}
	plain, err := connect(context.Background(), link, &fake{}, "pigeon", &protocolv1.ChatApp{Name: "pigeon"})
	if err != nil {
		t.Fatal(err)
	}
	if _, edits := plain.(gateway.Editor); edits {
		t.Error("an app that changes no messages gave a connection that says it does")
	}
	plain.Close()

	guest.queue(&protocolv1.ChatEvents{Tell: "Tie the code to the pigeon's leg.", Messages: []*protocolv1.ChatMessage{{Id: "m1",
		Chat: &protocolv1.ChatPlace{Id: "loft", Kind: "group", Title: "The loft", Thread: "t1"}, From: &protocolv1.ChatPerson{Id: "ada", Name: "Ada"},
		Text: "coo", Mentioned: true, Time: 1700000000000, Reply: &protocolv1.ChatQuote{Id: "m0", Own: true},
		Files: []*protocolv1.ChatFile{{Name: "feather.png", Id: "f1"}}}, {Id: "p1", Chat: &protocolv1.ChatPlace{Id: "ada"},
		From: &protocolv1.ChatPerson{Id: "ada"}, Press: &protocolv1.ChatPress{Data: "ap:1:once", Message: "out1"}}}})
	got := heard.Next(t)
	if got.ID != "m1" || got.Chat.ID != "loft" || got.Chat.Kind != gateway.Group || got.Chat.Thread != "t1" || got.From.Name != "Ada" || got.Text != "coo" ||
		!got.Mentioned || !got.Time.Equal(time.UnixMilli(1700000000000)) || got.Reply == nil || !got.Reply.Own {
		t.Errorf("the message came as %+v", got)
	}
	if len(got.Files) != 1 || got.Files[0].Kind != gateway.Image || got.Files[0].ID != "f1" {
		t.Fatalf("the message's file came as %+v", got.Files)
	}
	if press := heard.Next(t); press.Press == nil || press.Press.Data != "ap:1:once" || press.Chat.Kind != gateway.Direct {
		t.Errorf("the pressed choice came as %+v", press)
	}
	if told := <-heard.Told; told != "Tie the code to the pigeon's leg." {
		t.Errorf("the person was told %q", told)
	}
	body, err := conn.(gateway.Fetcher).Fetch(context.Background(), got.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(body); string(data) != "bytes of f1" {
		t.Errorf("the file's bytes came as %q", data)
	}

	ctx := context.Background()
	file := filepath.Join(t.TempDir(), "note.txt")
	os.WriteFile(file, []byte("seeds"), 0o600)
	sent, err := conn.Send(ctx, got.Chat, gateway.Outgoing{Text: "coo back", Reply: "m1", Growing: true,
		Buttons: [][]gateway.Button{{{Label: "Yes", Data: "y"}}}, Files: []gateway.File{{Kind: gateway.Document, Name: "note.txt", Path: file}}})
	if err != nil || sent.ID() != "out1" {
		t.Fatalf("Send = %v, %v", sent, err)
	}
	if err := conn.(gateway.Editor).Edit(ctx, got.Chat, "out1", gateway.Outgoing{Text: "coo coo"}); err != nil {
		t.Fatal(err)
	}
	if err := conn.(gateway.Deleter).Delete(ctx, got.Chat, "out1"); err != nil {
		t.Fatal(err)
	}
	// An app that shows no writing and takes no marks is none the worse for being asked
	if err := conn.(gateway.Typer).Typing(ctx, got.Chat); err != nil {
		t.Errorf("an app that shows no writing gave %v", err)
	}
	if err := conn.(gateway.Reactor).React(ctx, got.Chat, "m1", "👀"); err != nil {
		t.Errorf("an app that takes no marks gave %v", err)
	}
	guest.mu.Lock()
	posted := guest.asked[0].(*protocolv1.ChatSend)
	edited, deleted := guest.asked[1].(*protocolv1.ChatEdit), guest.asked[2].(*protocolv1.ChatDelete)
	guest.mu.Unlock()
	message := posted.GetMessage()
	if posted.GetChat().GetId() != "loft" || posted.GetChat().GetThread() != "t1" || message.GetText() != "coo back" || message.GetReply() != "m1" ||
		!message.GetGrowing() || message.GetButtons()[0].GetButtons()[0].GetData() != "y" {
		t.Errorf("the message went as %v", posted)
	}
	if sentFile := message.GetFiles()[0]; sentFile.GetPath() != file || string(sentFile.GetData()) != "seeds" || sentFile.GetSize() != 5 {
		t.Errorf("the file went as %v", sentFile)
	}
	if edited.GetTarget() != "out1" || edited.GetMessage().GetText() != "coo coo" || deleted.GetTarget() != "out1" {
		t.Errorf("the changes went as %v and %v", edited, deleted)
	}

	// A connection the extension says fell ends, as does one whose extension fails
	guest.queue(&protocolv1.ChatEvents{Lost: "the pigeon flew off"})
	select {
	case err := <-heard.Lost:
		if !strings.Contains(err.Error(), "The pigeon flew off") {
			t.Errorf("the fallen connection was told as %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a connection the extension said fell went on")
	}
	if err := conn.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}
	failing := &fake{fail: errors.New("pigeon failed: it crashed")}
	link, heard = gatewaytest.Link(t, cfg, gateway.Platform{Name: "pigeonpost"})
	if _, err := connect(context.Background(), link, failing, "pigeon", spec); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-heard.Lost:
		if !strings.Contains(err.Error(), "it crashed") {
			t.Errorf("the failed extension was told as %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a connection whose extension failed went on")
	}
}

func TestChatAppsOfExtensionsThatSpeak(t *testing.T) {
	cfg := gatewaytest.Config(t, func(*config.Config) {}, nil)
	ctx := context.Background()
	loft := gateway.Chat{ID: "loft", Kind: gateway.Group, Topic: "Seeds"}
	// An app that plays no speech and has no rooms is asked for neither, and says it has no rooms
	guest := &fake{talk: "talk1"}
	link, _ := gatewaytest.Link(t, cfg, gateway.Platform{Name: "pigeonpost"})
	quiet, err := connect(ctx, link, guest, "pigeon", &protocolv1.ChatApp{Name: "pigeon", Soundless: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, talks := quiet.(gateway.Talker).Talk(ctx, loft); talks {
		t.Error("an app that plays no speech took some")
	}
	if _, in := quiet.(gateway.Caller).Room(loft); in || !quiet.(gateway.Roomless).Roomless() {
		t.Error("an app without rooms has one")
	}
	quiet.(gateway.Worker).Working(ctx, loft, gateway.WorkBegan)
	guest.mu.Lock()
	asked := len(guest.asked)
	guest.mu.Unlock()
	if asked != 0 {
		t.Errorf("an app that plays no speech was asked %v", guest.asked)
	}
	quiet.Close()
	if soundless(&protocolv1.ChatApp{Soundless: true, Talks: true}) || !soundless(&protocolv1.ChatApp{Soundless: true}) {
		t.Error("an app that plays speech aloud is taken for one nobody hears, or one nobody hears for one that is heard")
	}
	// An app says which kind of file it plays as a voice message, and one that names a kind icebath makes none of says nothing
	for said, want := range map[string]string{"ogg": "ogg", " .M4A ": "m4a", "amr": "amr", "silk": "", "": ""} {
		if got := gateway.VoiceFormat(said); got != want {
			t.Errorf("voiceFormat(%q) = %q, want %q", said, got, want)
		}
	}

	// An app that does both takes the speech of a reply piece by piece, and has the bot join, tell of and leave its room
	guest = &fake{talk: "talk1"}
	link, heard := gatewaytest.Link(t, cfg, gateway.Platform{Name: "pigeonpost"})
	conn, err := connect(ctx, link, guest, "pigeon", &protocolv1.ChatApp{Name: "pigeon", Talks: true, Rooms: true})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if conn.(gateway.Roomless).Roomless() {
		t.Fatal("an app with rooms says it has none")
	}
	caller := conn.(gateway.Caller)
	if _, err := caller.Join(ctx, loft, gateway.Person{ID: "bo"}); err == nil {
		t.Fatal("someone in no room had the bot join one")
	}
	if _, in := caller.Room(loft); in {
		t.Fatal("a bot that joined nothing is in a room")
	}
	room, err := caller.Join(ctx, loft, gateway.Person{ID: "ada", Name: "Ada"})
	if err != nil || room.Name != "Roost" || room.Chat.ID != "loft" || room.Chat.Topic != "Seeds" {
		t.Fatalf("joined %+v, %v", room, err)
	}
	if room, in := caller.Room(loft); !in || len(room.People) != 2 || !room.People[0].Speaking || room.People[1].Name != "Bo" {
		t.Fatalf("the room is %+v, %v", room, in)
	}
	talk, talks := conn.(gateway.Talker).Talk(ctx, loft)
	if !talks {
		t.Fatal("an app that plays speech took none")
	}
	talk.Clip("pcm", 24000)
	talk.Write(make([]byte, speechPiece+10))
	talk.Close(true)
	worker := conn.(gateway.Worker)
	worker.Working(ctx, loft, gateway.WorkBegan)
	worker.Working(ctx, loft, gateway.WorkLong)
	worker.Working(ctx, loft, gateway.WorkEnded)
	var speech []*protocolv1.ChatSpeech
	var worked []protocolv1.ChatWork
	guest.mu.Lock()
	for _, request := range guest.asked {
		switch one := request.(type) {
		case *protocolv1.ChatSpeech:
			speech = append(speech, one)
		case *protocolv1.ChatWorking:
			worked = append(worked, one.GetStage())
		}
	}
	guest.mu.Unlock()
	if len(speech) != 4 || speech[0].GetTalk() != "talk1" || speech[0].GetClip() != "pcm" || speech[0].GetRate() != 24000 ||
		len(speech[1].GetData()) != speechPiece || len(speech[2].GetData()) != 10 || !speech[3].GetEnd() || !speech[3].GetCut() {
		t.Fatalf("the speech went as %v", speech)
	}
	if len(worked) != 3 || worked[1] != protocolv1.ChatWork_CHAT_WORK_LONG || worked[2] != protocolv1.ChatWork_CHAT_WORK_ENDED {
		t.Fatalf("the work was told as %v", worked)
	}
	if left, err := caller.Leave(ctx, loft); !left || err != nil {
		t.Fatalf("left %v, %v", left, err)
	}
	// Nothing plays speech for the chat once the app says so
	guest.mu.Lock()
	guest.talk = ""
	guest.mu.Unlock()
	if _, talks := conn.(gateway.Talker).Talk(ctx, loft); talks {
		t.Error("speech was taken for a chat nothing plays it for")
	}
	// What people say in the room arrives as theirs, marked as spoken, and a person who talks over the bot or stops it says so
	guest.queue(&protocolv1.ChatEvents{Messages: []*protocolv1.ChatMessage{
		{Chat: &protocolv1.ChatPlace{Id: "loft", Kind: "group", Topic: "Seeds"}, From: &protocolv1.ChatPerson{Id: "ada"}, Spoken: true, Cut: true,
			Mentioned: true, Files: []*protocolv1.ChatFile{{Kind: gateway.Voice, Path: "/tmp/said.wav"}}},
		{Chat: &protocolv1.ChatPlace{Id: "loft", Kind: "group"}, From: &protocolv1.ChatPerson{Id: "ada"}, Stop: true}}})
	if said := heard.Next(t); !said.Spoken || !said.Cut || said.Chat.Topic != "Seeds" || said.Files[0].Kind != gateway.Voice {
		t.Errorf("what was said came as %+v", said)
	}
	if stop := heard.Next(t); !stop.Stop {
		t.Errorf("the stop came as %+v", stop)
	}
}
