package gateway

import (
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/gif"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	simplexconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/simplex/config"
)

// A simplex-chat program of the test's own: it answers each command the way the program does, keeps the commands, and tells of what the
// test queues
type fake struct {
	mu       sync.Mutex
	commands []string
	// The program takes a changed text on its own, as its older versions do
	old    bool
	events chan map[string]any
}

func (f *fake) said(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, command := range f.commands {
		if strings.HasPrefix(command, prefix) {
			out = append(out, command)
		}
	}
	return out
}

func (f *fake) await(t *testing.T, prefix string) string {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if said := f.said(prefix); len(said) > 0 {
			return said[len(said)-1]
		}
	}
	t.Fatalf("the program was never told %q", prefix)
	return ""
}

func sent(id int64, direction string) map[string]any {
	return map[string]any{"chatInfo": map[string]any{"type": "direct", "contact": map[string]any{"contactId": 7}},
		"chatItem": map[string]any{"chatDir": map[string]string{"type": direction}, "meta": map[string]any{"itemId": id}}}
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	var writing sync.Mutex
	closed := make(chan struct{})
	defer close(closed)
	go func() {
		for {
			select {
			case <-closed:
				return
			case event := <-f.events:
				writing.Lock()
				conn.WriteJSON(map[string]any{"resp": event})
				writing.Unlock()
			}
		}
	}()
	posted := int64(100)
	for {
		var asked struct {
			ID      string `json:"corrId"`
			Command string `json:"cmd"`
		}
		if conn.ReadJSON(&asked) != nil {
			return
		}
		f.mu.Lock()
		f.commands = append(f.commands, asked.Command)
		old := f.old
		f.mu.Unlock()
		var answer any = map[string]any{"type": "cmdOk"}
		switch command := asked.Command; {
		case command == "/user":
			answer = map[string]any{"type": "activeUser", "user": map[string]any{"userId": 1, "profile": map[string]string{"displayName": "ice"}}}
		case strings.HasPrefix(command, "/_send @404"):
			answer = map[string]any{"type": "chatCmdError", "chatError": map[string]any{"type": "errorStore", "storeError": map[string]string{"type": "contactNotFound"}}}
		case strings.HasPrefix(command, "/_send "):
			posted++
			// Newer versions name what was posted in a list, and older ones name the one message
			answer = map[string]any{"type": "newChatItems", "chatItems": []any{sent(posted, "directSnd")}}
			if old {
				answer = map[string]any{"type": "newChatItem", "chatItem": sent(posted, "directSnd")}
			}
		case strings.HasPrefix(command, "/_update item "):
			_, body, _ := strings.Cut(command, " json ")
			var form map[string]any
			json.Unmarshal([]byte(body), &form)
			if _, wraps := form["msgContent"]; wraps == old {
				answer = map[string]any{"Left": map[string]any{"type": "error", "errorType": map[string]string{"type": "commandError", "message": "Failed reading: empty"}}}
			} else {
				answer = map[string]any{"Right": map[string]any{"type": "chatItemUpdated", "chatItem": sent(posted, "directSnd")}}
			}
		case command == "/contacts":
			answer = map[string]any{"type": "contactsList", "contacts": []any{map[string]any{"contactId": 7, "localDisplayName": "ada",
				"profile": map[string]string{"displayName": "Ada"}}}}
		case command == "/groups":
			answer = map[string]any{"type": "groupsList", "groups": []any{[]any{map[string]any{"groupId": 3, "localDisplayName": "loft",
				"groupProfile": map[string]string{"displayName": "The loft"}}, map[string]any{"groupMemberId": 1}}}}
		}
		writing.Lock()
		conn.WriteJSON(map[string]any{"corrId": asked.ID, "resp": answer})
		writing.Unlock()
	}
}

func TestSimpleX(t *testing.T) {
	program := &fake{events: make(chan map[string]any, 8)}
	server := httptest.NewServer(program)
	t.Cleanup(server.Close)
	cfg := gatewaytest.Config(t, simplexconfig.Register, map[string]any{simplexconfig.SocketURL: "ws" + strings.TrimPrefix(server.URL, "http"),
		simplexconfig.AutoAccept: true})
	platform := gatewaytest.Platform(t, Register)
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	c := conn.(*client)
	folder := filepath.Join(link.Folder(), "files")
	if told := program.await(t, "/_files_folder "); told != "/_files_folder "+folder {
		t.Errorf("the program was told to keep files in %q", told)
	}
	for deadline := time.Now().Add(5 * time.Second); c.Identity().Name != "ice" && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
	}
	if who := c.Identity(); who.Name != "ice" {
		t.Errorf("the profile says it is %+v", who)
	}

	// A message in a group, from a member the profile also talks to alone, that names the profile and answers a message of its own
	program.events <- map[string]any{"type": "newChatItems", "chatItems": []any{map[string]any{
		"chatInfo": map[string]any{"type": "group", "groupInfo": map[string]any{"groupId": 3, "localDisplayName": "loft", "groupProfile": map[string]string{"displayName": "The loft"}}},
		"chatItem": map[string]any{"chatDir": map[string]any{"type": "groupRcv", "groupMember": map[string]any{"memberId": "bWVtYmVy", "groupMemberId": 12,
			"memberContactId": 7, "memberRole": "admin", "localDisplayName": "ada", "memberProfile": map[string]string{"displayName": "Ada"}}},
			"meta":       map[string]any{"itemId": 41, "itemTs": "2023-11-14T22:13:20.5Z", "userMention": true},
			"content":    map[string]any{"type": "rcvMsgContent", "msgContent": map[string]string{"type": "text", "text": "@ice what is up"}},
			"quotedItem": map[string]any{"itemId": 40, "content": map[string]string{"type": "text", "text": "earlier"}, "chatDir": map[string]string{"type": "groupSnd"}}}}}}
	got := heard.Next(t)
	if got.ID != "41" || got.Chat.ID != "group:3" || got.Chat.Kind != gateway.Group || got.Chat.Title != "The loft" || got.From.ID != "7" ||
		got.From.Name != "Ada" || len(got.From.Aliases) != 1 || got.From.Aliases[0] != "bWVtYmVy" || len(got.From.Roles) != 1 || got.From.Roles[0] != "admin" ||
		got.Text != "@ice what is up" || !got.Mentioned || got.Time.Unix() != 1700000000 || got.Reply == nil || got.Reply.ID != "40" || !got.Reply.Own {
		t.Errorf("the group's message came as %+v, from %+v, answering %+v", got, got.From, got.Reply)
	}

	// A picture is held back until its file arrived, which the program is asked to fetch, and comes with where the file is
	program.events <- map[string]any{"type": "newChatItem", "chatItem": map[string]any{"chatInfo": map[string]any{"type": "direct",
		"contact": map[string]any{"contactId": 7, "localDisplayName": "ada", "profile": map[string]string{"displayName": "Ada"}}},
		"chatItem": map[string]any{"chatDir": map[string]string{"type": "directRcv"}, "meta": map[string]any{"itemId": 42},
			"content": map[string]any{"type": "rcvMsgContent", "msgContent": map[string]string{"type": "image", "text": "look", "image": "data:image/jpg;base64,c21hbGw="}},
			"file":    map[string]any{"fileId": 5, "fileName": "cat.jpg", "fileSize": 9}}}}
	program.await(t, "/freceive 5")
	select {
	case early := <-heard.Messages:
		t.Fatalf("a message came before its file did: %+v", early)
	case <-time.After(50 * time.Millisecond):
	}
	program.events <- map[string]any{"type": "rcvFileDescrReady", "rcvFileTransfer": map[string]any{"fileId": 5}}
	program.events <- map[string]any{"type": "rcvFileComplete", "chatItem": map[string]any{"chatInfo": map[string]any{"type": "direct"},
		"chatItem": map[string]any{"meta": map[string]any{"itemId": 42}, "file": map[string]any{"fileId": 5, "fileSource": map[string]string{"filePath": "cat.jpg"}}}}}
	picture := heard.Next(t)
	if picture.ID != "42" || picture.Chat.ID != "7" || picture.Chat.Kind != gateway.Direct || picture.Text != "look" || !picture.Mentioned ||
		len(picture.Files) != 1 || picture.Files[0].Kind != gateway.Image || picture.Files[0].Path != filepath.Join(folder, "cat.jpg") {
		t.Errorf("the picture came as %+v", picture)
	}
	// A file that will never arrive leaves the small picture the message came with
	program.events <- map[string]any{"type": "newChatItems", "chatItems": []any{map[string]any{"chatInfo": map[string]any{"type": "direct",
		"contact": map[string]any{"contactId": 7}}, "chatItem": map[string]any{"chatDir": map[string]string{"type": "directRcv"}, "meta": map[string]any{"itemId": 43},
		"content": map[string]any{"type": "rcvMsgContent", "msgContent": map[string]string{"type": "image", "text": "", "image": "data:image/jpg;base64,c21hbGw="}},
		"file":    map[string]any{"fileId": 6, "fileName": "dog.jpg"}}}}}
	program.await(t, "/freceive 6")
	program.events <- map[string]any{"type": "rcvFileSndCancelled", "rcvFileTransfer": map[string]any{"fileId": 6}}
	small := heard.Next(t)
	if len(small.Files) != 1 || !strings.Contains(small.Text, "never arrived") {
		t.Fatalf("the picture whose file never arrived came as %+v", small)
	}
	if data, _ := os.ReadFile(small.Files[0].Path); string(data) != "small" {
		t.Errorf("the small picture holds %q", data)
	}
	// Someone who asks to connect is taken as a contact, and what the profile itself wrote is no message to it
	program.events <- map[string]any{"type": "receivedContactRequest", "contactRequest": map[string]any{"contactRequestId": 9}}
	program.await(t, "/_accept 9")
	program.events <- map[string]any{"type": "newChatItems", "chatItems": []any{sent(50, "directSnd")}}
	// A message its writer changed comes as it stands now, the profile's own never, and one its writer took out of the chat as one
	// that is gone, in either way the program tells of it, unless the profile's own person cleared it here
	changed := func(id int, direction, text string, edited bool) map[string]any {
		return map[string]any{"chatInfo": map[string]any{"type": "direct", "contact": map[string]any{"contactId": 7, "localDisplayName": "ada"}},
			"chatItem": map[string]any{"chatDir": map[string]string{"type": direction}, "meta": map[string]any{"itemId": id, "itemEdited": edited},
				"content": map[string]any{"type": "rcvMsgContent", "msgContent": map[string]string{"type": "text", "text": text}}}}
	}
	program.events <- map[string]any{"type": "chatItemUpdated", "chatItem": changed(101, "directSnd", "the profile's own, growing", true)}
	program.events <- map[string]any{"type": "chatItemUpdated", "chatItem": changed(42, "directRcv", "look", false)}
	program.events <- map[string]any{"type": "chatItemUpdated", "chatItem": changed(42, "directRcv", "look again", true)}
	if edit := heard.Next(t); edit.ID != "42" || !edit.Edited || edit.Text != "look again" || edit.Chat.ID != "7" {
		t.Errorf("the changed message came as %+v", edit)
	}
	program.events <- map[string]any{"type": "chatItemsDeleted", "byUser": true, "chatItemDeletions": []any{map[string]any{"deletedChatItem": changed(42, "directRcv", "look again", true)}}}
	program.events <- map[string]any{"type": "chatItemsDeleted", "byUser": false, "chatItemDeletions": []any{
		map[string]any{"deletedChatItem": changed(42, "directRcv", "look again", true)}, map[string]any{"deletedChatItem": changed(101, "directSnd", "own", false)}}}
	if gone := heard.Next(t); gone.ID != "42" || !gone.Withdrawn || gone.Chat.ID != "7" || gone.Chat.Kind != gateway.Direct || gone.Text != "" {
		t.Errorf("the message taken back came as %+v", gone)
	}
	program.events <- map[string]any{"type": "chatItemDeleted", "byUser": false, "deletedChatItem": map[string]any{
		"chatInfo": map[string]any{"type": "group", "groupInfo": map[string]any{"groupId": 3}},
		"chatItem": map[string]any{"chatDir": map[string]string{"type": "groupRcv"}, "meta": map[string]any{"itemId": 41}}}}
	if gone := heard.Next(t); gone.ID != "41" || !gone.Withdrawn || gone.Chat.ID != "group:3" || gone.Chat.Kind != gateway.Group {
		t.Errorf("the group's message taken back came as %+v", gone)
	}

	ctx := context.Background()
	direct := gateway.Chat{ID: "7", Kind: gateway.Direct}
	// A reply that is still being written is a live message, which is changed as the reply grows and ended once it took its last form
	growing, err := c.Send(ctx, direct, gateway.Outgoing{Text: "thinking", Reply: "42", Growing: true})
	if err != nil || growing.ID() != "101" {
		t.Fatalf("Send = %+v, %v", growing, err)
	}
	if err := c.Edit(ctx, direct, "101", gateway.Outgoing{Text: "thinking hard"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Settle(ctx, direct, "101"); err != nil {
		t.Fatal(err)
	}
	if err := c.Settle(ctx, direct, "101"); err != nil {
		t.Fatal(err)
	}
	if send := program.said("/_send @7 live=on json "); len(send) != 1 || !strings.Contains(send[0], `"quotedItemId":42`) || !strings.Contains(send[0], `"text":"thinking"`) {
		t.Errorf("the live message went as %q", send)
	}
	updates := program.said("/_update item @7 101 ")
	if len(updates) != 2 || updates[0] != `/_update item @7 101 live=on json {"mentions":{},"msgContent":{"text":"thinking hard","type":"text"}}` ||
		updates[1] != `/_update item @7 101 live=off json {"mentions":{},"msgContent":{"text":"thinking hard","type":"text"}}` {
		t.Errorf("the live message was changed as %q", updates)
	}
	// An older program takes a changed text on its own, which is found out once and kept to
	program.mu.Lock()
	program.old = true
	program.mu.Unlock()
	c.mu.Lock()
	c.form = 0
	c.mu.Unlock()
	plain, err := c.Send(ctx, gateway.Chat{ID: "group:3", Kind: gateway.Group}, gateway.Outgoing{Text: "hello loft"})
	if err != nil || plain.ID() != "102" {
		t.Fatalf("Send = %+v, %v", plain, err)
	}
	for range 2 {
		if err := c.Edit(ctx, gateway.Chat{ID: "group:3"}, "102", gateway.Outgoing{Text: "hello, loft"}); err != nil {
			t.Fatal(err)
		}
	}
	if updates := program.said("/_update item #3 102 "); len(updates) != 3 || updates[1] != `/_update item #3 102 live=off json {"text":"hello, loft","type":"text"}` ||
		updates[2] != updates[1] {
		t.Errorf("the older program was told %q", updates)
	}

	// Files go by their paths: a picture with a small one of itself, converted when SimpleX shows none of its kind, a voice message with
	// how long it is, and the rest as documents
	dir := t.TempDir()
	animation := filepath.Join(dir, "wave.gif")
	file, _ := os.Create(animation)
	frame := image.NewPaletted(image.Rect(0, 0, 300, 150), color.Palette{color.White, color.Black})
	gif.Encode(file, frame, nil)
	file.Close()
	voice := filepath.Join(dir, "note.ogg")
	os.WriteFile(voice, []byte("ogg"), 0o600)
	if _, err := c.Send(ctx, direct, gateway.Outgoing{Files: []gateway.File{{Kind: gateway.Animation, Path: animation, Caption: "waving"},
		{Kind: gateway.Voice, Path: voice, Seconds: 4.2}, {Kind: gateway.Document, URL: "https://example.com/a.pdf"}}}); err != nil {
		t.Fatal(err)
	}
	sends := program.said("/_send @7 json ")
	var composed []struct {
		Path   string `json:"filePath"`
		Source struct {
			Path string `json:"filePath"`
		} `json:"fileSource"`
		Content struct {
			Type, Text, Image string
			Duration          int
		} `json:"msgContent"`
	}
	for _, send := range sends[len(sends)-3:] {
		var one []json.RawMessage
		json.Unmarshal([]byte(strings.TrimPrefix(send, "/_send @7 json ")), &one)
		composed = append(composed, struct {
			Path   string `json:"filePath"`
			Source struct {
				Path string `json:"filePath"`
			} `json:"fileSource"`
			Content struct {
				Type, Text, Image string
				Duration          int
			} `json:"msgContent"`
		}{})
		json.Unmarshal(one[0], &composed[len(composed)-1])
	}
	if shown := composed[0]; shown.Content.Type != "image" || shown.Content.Text != "waving" || !strings.HasPrefix(shown.Content.Image, "data:image/jpg;base64,") ||
		!strings.HasSuffix(shown.Path, "-wave.png") || shown.Source.Path != shown.Path || filepath.Dir(shown.Path) != filepath.Join(link.Folder(), "outbox") {
		t.Errorf("the picture went as %+v", shown)
	}
	// The program reads a file after the message went, so it is handed the file under a name of its own in the outbox, its name and bytes
	if spoken := composed[1]; spoken.Content.Type != "voice" || spoken.Content.Duration != 4 || spoken.Source.Path != spoken.Path ||
		filepath.Base(spoken.Path) != "note.ogg" || filepath.Dir(filepath.Dir(spoken.Path)) != filepath.Join(link.Folder(), "outbox") {
		t.Errorf("the voice message went as %+v", spoken)
	} else if data, err := os.ReadFile(spoken.Path); err != nil || string(data) != "ogg" {
		t.Errorf("the voice message handed over holds %q, %v", data, err)
	}
	if linked := composed[2]; linked.Content.Type != "text" || linked.Content.Text != "https://example.com/a.pdf" {
		t.Errorf("the file with an address went as %+v", linked)
	}

	if err := c.React(ctx, direct, "42", "👍"); err != nil {
		t.Fatal(err)
	}
	if err := c.Unreact(ctx, direct, "42", "👍"); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, direct, "101"); err != nil {
		t.Fatal(err)
	}
	if marks := program.said("/_reaction @7 42 "); len(marks) != 2 || marks[0] != `/_reaction @7 42 on {"emoji":"👍","type":"emoji"}` ||
		!strings.HasPrefix(marks[1], "/_reaction @7 42 off ") {
		t.Errorf("the marks went as %q", marks)
	}
	if deleted := program.said("/_delete item "); len(deleted) != 1 || deleted[0] != "/_delete item @7 101 broadcast" {
		t.Errorf("the message was taken back as %q", deleted)
	}
	// What the program refuses is given up rather than tried again, as is a chat that is none of SimpleX
	if _, err := c.Send(ctx, gateway.Chat{ID: "404"}, gateway.Outgoing{Text: "anyone?"}); err == nil {
		t.Error("a message to a contact the program does not know was sent")
	} else if _, refused := err.(*gateway.Refusal); !refused || !strings.Contains(err.Error(), "contactNotFound") {
		t.Errorf("a contact the program does not know gave %v", err)
	}
	if _, err := c.Send(ctx, gateway.Chat{ID: "ada"}, gateway.Outgoing{Text: "hello"}); err == nil {
		t.Error("a message to a chat named by no number was sent")
	}
	chats, err := c.Chats(ctx)
	if err != nil || len(chats) != 2 || chats[0].ID != "7" || chats[0].Title != "Ada" || chats[1].ID != "group:3" || chats[1].Kind != gateway.Group ||
		chats[1].Title != "The loft" {
		t.Errorf("Chats = %+v, %v", chats, err)
	}
	if address := platform.Address("group:3"); address.ID != "group:3" || address.Thread != "" {
		t.Errorf("the address of a group is read as %+v", address)
	}
	select {
	case stray := <-heard.Messages:
		t.Errorf("a message nobody wrote came: %+v", stray)
	default:
	}
}

func TestSimpleXNotRunning(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	cfg := gatewaytest.Config(t, simplexconfig.Register, map[string]any{simplexconfig.SocketURL: "ws" + strings.TrimPrefix(server.URL, "http")})
	platform := gatewaytest.Platform(t, Register)
	link, _ := gatewaytest.Link(t, cfg, platform)
	if _, err := platform.Connect(context.Background(), link); err == nil || !strings.Contains(err.Error(), "simplex-chat program could not be reached") {
		t.Errorf("a program that does not run gave %v", err)
	}
}
