package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	telegramconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
)

// Waits until the bot called the method so many times
func (f *fake) wait(t *testing.T, method string, times int) []call {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if made := f.of(method); len(made) >= times {
			return made
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s was called %d times, want %d", method, len(f.of(method)), times)
		}
	}
}

func TestTopicsAndTheirNames(t *testing.T) {
	private := map[string]any{"id": 7, "type": "private", "first_name": "Ann"}
	ann := map[string]any{"id": 7, "first_name": "Ann"}
	api := &fake{t: t, results: map[string]string{"createForumTopic": `{"message_thread_id":31,"name":"made"}`}, updates: []map[string]any{
		// Telegram says a topic was made, a message is written in it, and the first topic of a direct chat is the chat itself
		{"update_id": 1, "message": map[string]any{"message_id": 1, "chat": private, "from": ann, "message_thread_id": 5,
			"forum_topic_created": map[string]any{"name": "Trip"}}},
		{"update_id": 2, "message": map[string]any{"message_id": 2, "chat": private, "from": ann, "message_thread_id": 5, "text": "where to"}},
		{"update_id": 3, "message": map[string]any{"message_id": 3, "chat": private, "from": ann, "message_thread_id": 1, "text": "outside"}},
		// A topic the bot never heard named is called what the note every message of it answers says
		{"update_id": 4, "message": map[string]any{"message_id": 4, "chat": private, "from": ann, "message_thread_id": 6, "text": "other",
			"reply_to_message": map[string]any{"message_id": 9, "chat": private, "forum_topic_created": map[string]any{"name": "First"}}}},
		// A user gives a topic another name, which is theirs to keep
		{"update_id": 5, "message": map[string]any{"message_id": 5, "chat": private, "from": ann, "message_thread_id": 5,
			"forum_topic_edited": map[string]any{"name": "Paris"}}},
		{"update_id": 6, "message": map[string]any{"message_id": 6, "chat": private, "from": ann, "message_thread_id": 5, "text": "and now"}},
	}}
	conn, heard, link := connected(t, api)
	for _, want := range []struct{ text, thread, topic string }{{"where to", "5", "Trip"}, {"outside", "", ""}, {"other", "6", "First"},
		{"and now", "5", "Paris"}} {
		if got := heard.Next(t); got.Text != want.text || got.Chat.Thread != want.thread || got.Chat.Topic != want.topic {
			t.Fatalf("heard %q in thread %q called %q, want %+v", got.Text, got.Chat.Thread, got.Chat.Topic, want)
		}
	}
	ctx := context.Background()
	renamer := conn.(gateway.Renamer)
	// The topic a user named keeps its name, and any other takes the title of its session
	if err := renamer.Rename(ctx, gateway.Chat{ID: "7", Kind: gateway.Direct, Thread: "5"}, "", "Plans for the summer"); err != nil {
		t.Fatal(err)
	}
	if err := renamer.Rename(ctx, gateway.Chat{ID: "7", Kind: gateway.Direct, Thread: "6"}, "", "Plans for\nthe summer"); err != nil {
		t.Fatal(err)
	}
	edits := api.of("editForumTopic")
	if len(edits) != 1 || edits[0].params["message_thread_id"] != float64(6) || edits[0].params["name"] != "Plans for the summer" {
		t.Fatalf("renamed %+v", edits)
	}
	// The same title again asks Telegram nothing, nor does a profile that leaves the names of topics alone
	renamer.Rename(ctx, gateway.Chat{ID: "7", Thread: "6"}, "", "Plans for the summer")
	if err := link.Config.Set(telegramconfig.RenameTopics, false); err != nil {
		t.Fatal(err)
	}
	renamer.Rename(ctx, gateway.Chat{ID: "7", Thread: "6"}, "", "Something else")
	if len(api.of("editForumTopic")) != 1 {
		t.Fatalf("renamed %+v", api.of("editForumTopic"))
	}
	// A talk gets a topic of its own, named after how it began
	made, err := conn.(gateway.Threader).Thread(ctx, gateway.Chat{ID: "7", Kind: gateway.Direct}, "12", "How do I bake bread")
	if err != nil || made.Thread != "31" || made.Topic != "How do I bake bread" || made.ID != "7" {
		t.Fatalf("made %+v, %v", made, err)
	}
	if topic := api.of("createForumTopic"); len(topic) != 1 || topic[0].params["name"] != "How do I bake bread" || topic[0].params["chat_id"] != float64(7) {
		t.Fatalf("made %+v", topic)
	}
	// Only a bot BotFather gave topics moves talks into topics, and only where the profile asks for it
	direct := conn.(gateway.DirectThreader)
	if direct.ThreadsDirect(gateway.Chat{ID: "7", Kind: gateway.Direct}) {
		t.Fatal("a bot without topics moves talks into topics")
	}
	api.mu.Lock()
	api.results["getMe"] = `{"id":42,"username":"IceBot","first_name":"Ice","has_topics_enabled":true,"allows_users_to_create_topics":true}`
	api.mu.Unlock()
	if reply, handled := conn.(gateway.Commander).Command(ctx, gateway.Message{Chat: gateway.Chat{ID: "7", Kind: gateway.Direct}, Text: "/topic@IceBot"}); !handled ||
		!strings.Contains(reply, "Topics are on.") || !strings.Contains(reply, "turn on New topics") {
		t.Fatalf("answered %q, %v", reply, handled)
	}
	if direct.ThreadsDirect(gateway.Chat{ID: "7", Kind: gateway.Direct}) {
		t.Fatal("talks move into topics though the profile did not ask for it")
	}
	if err := link.Config.Set(telegramconfig.AutoTopic, true); err != nil {
		t.Fatal(err)
	}
	if !direct.ThreadsDirect(gateway.Chat{ID: "7", Kind: gateway.Direct}) {
		t.Fatal("talks stay outside topics though the profile asked for them")
	}
}

func TestTopicCommandSaysHowToGetTopics(t *testing.T) {
	api := &fake{t: t}
	conn, _, _ := connected(t, api)
	commander := conn.(gateway.Commander)
	direct := gateway.Chat{ID: "7", Kind: gateway.Direct}
	reply, handled := commander.Command(context.Background(), gateway.Message{Chat: direct, Text: "/topic"})
	if !handled || !strings.Contains(reply, "Turn on Threaded Mode") {
		t.Fatalf("answered %q, %v", reply, handled)
	}
	// The picture of where BotFather keeps it is shown once in a while, not with every ask
	commander.Command(context.Background(), gateway.Message{Chat: direct, Text: "/topics"})
	if photos := api.of("sendPhoto"); len(photos) != 1 || photos[0].file != "botfather-threads.jpg" || len(photos[0].body) < 1000 {
		t.Fatalf("sent %d pictures", len(photos))
	}
	// Any other command is the agent's, and in a chat of several people this one says where it works
	if _, handled := commander.Command(context.Background(), gateway.Message{Chat: direct, Text: "/topical"}); handled {
		t.Fatal("another command was taken")
	}
	if reply, handled := commander.Command(context.Background(), gateway.Message{Chat: gateway.Chat{ID: "-100", Kind: gateway.Group}, Text: "/topic"}); !handled || !strings.Contains(reply, "own chat with the bot") {
		t.Fatalf("in a group answered %q, %v", reply, handled)
	}
}

func TestKeptTopics(t *testing.T) {
	kept := []any{
		map[string]any{telegramconfig.TopicName: "News", telegramconfig.TopicChat: "7", telegramconfig.TopicColor: "green"},
		map[string]any{telegramconfig.TopicName: "Old", telegramconfig.TopicChat: "7", telegramconfig.TopicThread: "12"},
		map[string]any{telegramconfig.TopicName: "", telegramconfig.TopicChat: "7"},
	}
	api := &fake{t: t, results: map[string]string{"createForumTopic": `{"message_thread_id":31,"name":"News"}`}}
	conn, _, _ := set(t, api, map[string]any{telegramconfig.Topics: kept})
	// The topic the chat lacks is made as the bot connects, in the color the settings give it, and marked so it shows
	made := api.wait(t, "createForumTopic", 1)
	if made[0].params["name"] != "News" || made[0].params["icon_color"] != float64(9367192) || made[0].params["chat_id"] != float64(7) {
		t.Fatalf("made %+v", made)
	}
	if seed := api.wait(t, "sendMessage", 1); seed[0].params["message_thread_id"] != float64(31) || seed[0].params["text"] != "📌 News" {
		t.Fatalf("marked with %+v", seed)
	}
	ctx := context.Background()
	topical := conn.(gateway.Topical)
	for name, want := range map[string]string{"news": "31", "Old": "12", "44": "44"} {
		if got, err := topical.Topic(ctx, gateway.Chat{ID: "7"}, name); err != nil || got.Thread != want {
			t.Fatalf("%s is topic %+v, %v", name, got, err)
		}
	}
	// A name nothing is known by gets a topic made for it, once
	api.mu.Lock()
	api.results["createForumTopic"] = `{"message_thread_id":32,"name":"Reports"}`
	api.mu.Unlock()
	for range 2 {
		if got, err := topical.Topic(ctx, gateway.Chat{ID: "7"}, "Reports"); err != nil || got.Thread != "32" || got.Topic != "Reports" {
			t.Fatalf("made %+v, %v", got, err)
		}
	}
	if len(api.of("createForumTopic")) != 2 {
		t.Fatalf("made %+v", api.of("createForumTopic"))
	}
	// A topic the settings keep is found by its name, so the bot never renames it
	if err := conn.(gateway.Renamer).Rename(ctx, gateway.Chat{ID: "7", Thread: "31"}, "", "A session's title"); err != nil || len(api.of("editForumTopic")) != 0 {
		t.Fatalf("renamed %+v, %v", api.of("editForumTopic"), err)
	}
	// What was made is kept by the name it was made under, so keeping the settings' topics again makes nothing twice. Between connections
	// the profile's session store keeps it, which a connection without a host has none of (internal/gateway TestConnectionRecords)
	own := conn.(*bot)
	own.keepTopics(ctx)
	if got, err := topical.Topic(ctx, gateway.Chat{ID: "7"}, "News"); err != nil || got.Thread != "31" {
		t.Fatalf("after keeping the topics again News is %+v, %v", got, err)
	}
	if len(api.of("createForumTopic")) != 2 || len(api.of("sendMessage")) != 1 {
		t.Fatalf("made again: %+v", api.of("createForumTopic"))
	}
	if own.topics.madeAs("7", "News") != 31 || own.topics.madeAs("7", "Reports") != 32 || own.topics.madeAs("7", "Old") != 0 {
		t.Fatalf("the book has News at %d and Reports at %d", own.topics.madeAs("7", "News"), own.topics.madeAs("7", "Reports"))
	}
	// A topic that is gone is let go of, so its name makes a topic again
	own.topics.forget("7", "32")
	api.mu.Lock()
	api.results["createForumTopic"] = `{"message_thread_id":33,"name":"Reports"}`
	api.mu.Unlock()
	if got, err := topical.Topic(ctx, gateway.Chat{ID: "7"}, "Reports"); err != nil || got.Thread != "33" || len(api.of("createForumTopic")) != 3 {
		t.Fatalf("after its topic went Reports is %+v, %v", got, err)
	}
	// A chat without topics says what to turn on
	api.mu.Lock()
	delete(api.results, "createForumTopic")
	api.refuse = map[string][]string{"createForumTopic": {`{"ok":false,"error_code":400,"description":"Bad Request: the chat is not a forum"}`}}
	api.mu.Unlock()
	if _, err := topical.Topic(ctx, gateway.Chat{ID: "8"}, "Elsewhere"); err == nil || !strings.Contains(err.Error(), "Threaded Mode") {
		t.Fatalf("a chat without topics: %v", err)
	}
}
