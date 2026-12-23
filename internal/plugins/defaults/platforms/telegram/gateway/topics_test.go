package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	telegramconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
)

// wait polls until method has been called at least times.
func (f *fake) wait(t *testing.T, method string, times int) []call {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if made := f.of(method); len(made) >= times {
			return made
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s calls = %d, want >= %d", method, len(f.of(method)), times)
		}
	}
}

func TestTopicsAndTheirNames(t *testing.T) {
	private := map[string]any{"id": 7, "type": "private", "first_name": "Ann"}
	ann := map[string]any{"id": 7, "first_name": "Ann"}
	api := &fake{t: t, results: map[string]string{"createForumTopic": `{"message_thread_id":31,"name":"made"}`}, updates: []map[string]any{
		// Topic creation service message, message inside topic, and General topic 1 mapped to main chat.
		{"update_id": 1, "message": map[string]any{"message_id": 1, "chat": private, "from": ann, "message_thread_id": 5,
			"forum_topic_created": map[string]any{"name": "Trip"}}},
		{"update_id": 2, "message": map[string]any{"message_id": 2, "chat": private, "from": ann, "message_thread_id": 5, "text": "where to"}},
		{"update_id": 3, "message": map[string]any{"message_id": 3, "chat": private, "from": ann, "message_thread_id": 1, "text": "outside"}},
		// Unseen topic learns its initial name from reply_to_message.forum_topic_created.
		{"update_id": 4, "message": map[string]any{"message_id": 4, "chat": private, "from": ann, "message_thread_id": 6, "text": "other",
			"reply_to_message": map[string]any{"message_id": 9, "chat": private, "forum_topic_created": map[string]any{"name": "First"}}}},
		// User-edited topic title is marked as user-owned.
		{"update_id": 5, "message": map[string]any{"message_id": 5, "chat": private, "from": ann, "message_thread_id": 5,
			"forum_topic_edited": map[string]any{"name": "Paris"}}},
		{"update_id": 6, "message": map[string]any{"message_id": 6, "chat": private, "from": ann, "message_thread_id": 5, "text": "and now"}},
	}}
	conn, heard, link := connected(t, api)
	for _, want := range []struct{ text, thread, topic string }{{"where to", "5", "Trip"}, {"outside", "", ""}, {"other", "6", "First"},
		{"and now", "5", "Paris"}} {
		if got := heard.Next(t); got.Text != want.text || got.Chat.Thread != want.thread || got.Chat.Topic != want.topic {
			t.Fatalf("message %q: thread=%q topic=%q, want %+v", got.Text, got.Chat.Thread, got.Chat.Topic, want)
		}
	}
	ctx := context.Background()
	renamer := conn.(gateway.Renamer)
	// User-renamed topics keep their titles; other topics adopt their session title.
	if err := renamer.Rename(ctx, gateway.Chat{ID: "7", Kind: gateway.Direct, Thread: "5"}, "", "Plans for the summer"); err != nil {
		t.Fatal(err)
	}
	if err := renamer.Rename(ctx, gateway.Chat{ID: "7", Kind: gateway.Direct, Thread: "6"}, "", "Plans for\nthe summer"); err != nil {
		t.Fatal(err)
	}
	edits := api.of("editForumTopic")
	if len(edits) != 1 || edits[0].params["message_thread_id"] != float64(6) || edits[0].params["name"] != "Plans for the summer" {
		t.Fatalf("editForumTopic calls = %+v", edits)
	}
	// Identical titles and disabled RenameTopics skip editForumTopic calls.
	renamer.Rename(ctx, gateway.Chat{ID: "7", Thread: "6"}, "", "Plans for the summer")
	if err := link.Config.Set(telegramconfig.RenameTopics, false); err != nil {
		t.Fatal(err)
	}
	renamer.Rename(ctx, gateway.Chat{ID: "7", Thread: "6"}, "", "Something else")
	if len(api.of("editForumTopic")) != 1 {
		t.Fatalf("unexpected editForumTopic calls = %+v", api.of("editForumTopic"))
	}
	// Thread creates a dedicated topic named after the prompt.
	made, err := conn.(gateway.Threader).Thread(ctx, gateway.Chat{ID: "7", Kind: gateway.Direct}, "12", "How do I bake bread")
	if err != nil || made.Thread != "31" || made.Topic != "How do I bake bread" || made.ID != "7" {
		t.Fatalf("Thread = %+v, %v", made, err)
	}
	if topic := api.of("createForumTopic"); len(topic) != 1 || topic[0].params["name"] != "How do I bake bread" || topic[0].params["chat_id"] != float64(7) {
		t.Fatalf("createForumTopic calls = %+v", topic)
	}
	// ThreadsDirect is true only when both bot Threaded Mode and AutoTopic are enabled.
	direct := conn.(gateway.DirectThreader)
	if direct.ThreadsDirect(gateway.Chat{ID: "7", Kind: gateway.Direct}) {
		t.Fatal("ThreadsDirect = true before Threaded Mode enabled")
	}
	api.mu.Lock()
	api.results["getMe"] = `{"id":42,"username":"IceBot","first_name":"Ice","has_topics_enabled":true,"allows_users_to_create_topics":true}`
	api.mu.Unlock()
	if reply, handled := conn.(gateway.Commander).Command(ctx, gateway.Message{Chat: gateway.Chat{ID: "7", Kind: gateway.Direct}, Text: "/topic@IceBot"}); !handled ||
		!strings.Contains(reply, "Topics are on.") || !strings.Contains(reply, "turn on New topics") {
		t.Fatalf("/topic response = %q, handled=%v", reply, handled)
	}
	if direct.ThreadsDirect(gateway.Chat{ID: "7", Kind: gateway.Direct}) {
		t.Fatal("ThreadsDirect = true with AutoTopic=false")
	}
	if err := link.Config.Set(telegramconfig.AutoTopic, true); err != nil {
		t.Fatal(err)
	}
	if !direct.ThreadsDirect(gateway.Chat{ID: "7", Kind: gateway.Direct}) {
		t.Fatal("ThreadsDirect = false with AutoTopic=true")
	}
}

func TestTopicCommandSaysHowToGetTopics(t *testing.T) {
	api := &fake{t: t}
	conn, _, _ := connected(t, api)
	commander := conn.(gateway.Commander)
	direct := gateway.Chat{ID: "7", Kind: gateway.Direct}
	reply, handled := commander.Command(context.Background(), gateway.Message{Chat: direct, Text: "/topic"})
	if !handled || !strings.Contains(reply, "Turn on Threaded Mode") {
		t.Fatalf("/topic response = %q, handled=%v", reply, handled)
	}
	// Setup screenshot is throttled per chat across repeated /topic calls.
	commander.Command(context.Background(), gateway.Message{Chat: direct, Text: "/topics"})
	if photos := api.of("sendPhoto"); len(photos) != 1 || photos[0].file != "botfather-threads.jpg" || len(photos[0].body) < 1000 {
		t.Fatalf("sendPhoto calls = %d", len(photos))
	}
	// Unrelated commands pass through; group /topic returns a direct-chat-only notice.
	if _, handled := commander.Command(context.Background(), gateway.Message{Chat: direct, Text: "/topical"}); handled {
		t.Fatal("/topical was unexpectedly intercepted")
	}
	if reply, handled := commander.Command(context.Background(), gateway.Message{Chat: gateway.Chat{ID: "-100", Kind: gateway.Group}, Text: "/topic"}); !handled || !strings.Contains(reply, "only works in direct chats") {
		t.Fatalf("group /topic response = %q, handled=%v", reply, handled)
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
	// Missing managed topics are created on connect with the configured icon color and a pin seed message.
	made := api.wait(t, "createForumTopic", 1)
	if made[0].params["name"] != "News" || made[0].params["icon_color"] != float64(9367192) || made[0].params["chat_id"] != float64(7) {
		t.Fatalf("createForumTopic calls = %+v", made)
	}
	if seed := api.wait(t, "sendMessage", 1); seed[0].params["message_thread_id"] != float64(31) || seed[0].params["text"] != "📌 News" {
		t.Fatalf("seed sendMessage = %+v", seed)
	}
	ctx := context.Background()
	topical := conn.(gateway.Topical)
	for name, want := range map[string]string{"news": "31", "Old": "12", "44": "44"} {
		if got, err := topical.Topic(ctx, gateway.Chat{ID: "7"}, name); err != nil || got.Thread != want {
			t.Fatalf("Topic(%q) = %+v, %v; want thread %q", name, got, err, want)
		}
	}
	// Unknown topic names create a new topic once and reuse it on subsequent lookups.
	api.mu.Lock()
	api.results["createForumTopic"] = `{"message_thread_id":32,"name":"Reports"}`
	api.mu.Unlock()
	for range 2 {
		if got, err := topical.Topic(ctx, gateway.Chat{ID: "7"}, "Reports"); err != nil || got.Thread != "32" || got.Topic != "Reports" {
			t.Fatalf("Topic(\"Reports\") = %+v, %v", got, err)
		}
	}
	if len(api.of("createForumTopic")) != 2 {
		t.Fatalf("createForumTopic calls = %+v", api.of("createForumTopic"))
	}
	// Managed topics are excluded from automatic session-title renames.
	if err := conn.(gateway.Renamer).Rename(ctx, gateway.Chat{ID: "7", Thread: "31"}, "", "A session's title"); err != nil || len(api.of("editForumTopic")) != 0 {
		t.Fatalf("unexpected editForumTopic calls = %+v, err=%v", api.of("editForumTopic"), err)
	}
	// Re-running keepTopics reuses existing records instead of recreating topics.
	own := conn.(*bot)
	own.keepTopics(ctx)
	if got, err := topical.Topic(ctx, gateway.Chat{ID: "7"}, "News"); err != nil || got.Thread != "31" {
		t.Fatalf("Topic(\"News\") after keepTopics = %+v, %v", got, err)
	}
	if len(api.of("createForumTopic")) != 2 || len(api.of("sendMessage")) != 1 {
		t.Fatalf("unexpected duplicate topic creation: %+v", api.of("createForumTopic"))
	}
	if own.topics.madeAs("7", "News") != 31 || own.topics.madeAs("7", "Reports") != 32 || own.topics.madeAs("7", "Old") != 0 {
		t.Fatalf("madeAs News=%d, Reports=%d", own.topics.madeAs("7", "News"), own.topics.madeAs("7", "Reports"))
	}
	// Forgetting a deleted topic causes the next lookup to recreate it.
	own.topics.forget("7", "32")
	api.mu.Lock()
	api.results["createForumTopic"] = `{"message_thread_id":33,"name":"Reports"}`
	api.mu.Unlock()
	if got, err := topical.Topic(ctx, gateway.Chat{ID: "7"}, "Reports"); err != nil || got.Thread != "33" || len(api.of("createForumTopic")) != 3 {
		t.Fatalf("Topic(\"Reports\") after forget = %+v, %v", got, err)
	}
	// Non-forum chats return actionable Threaded Mode setup instructions.
	api.mu.Lock()
	delete(api.results, "createForumTopic")
	api.refuse = map[string][]string{"createForumTopic": {`{"ok":false,"error_code":400,"description":"Bad Request: the chat is not a forum"}`}}
	api.mu.Unlock()
	if _, err := topical.Topic(ctx, gateway.Chat{ID: "8"}, "Elsewhere"); err == nil || !strings.Contains(err.Error(), "Threaded Mode") {
		t.Fatalf("non-forum Topic error = %v", err)
	}
}
