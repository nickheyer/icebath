package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	yuanbaoconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/yuanbao/config"
	yuanbao "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/yuanbao/gateway"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// A bot of the test's own: the group it knows, and what it was asked to send
type bot struct {
	members []yuanbao.Member
	sent    []posted
	refuse  error
}

type posted struct {
	chat gateway.Chat
	out  gateway.Outgoing
}

func (b *bot) Send(_ context.Context, chat gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	if b.refuse != nil {
		return gateway.Sent{}, b.refuse
	}
	b.sent = append(b.sent, posted{chat, out})
	return gateway.Sent{IDs: []string{"sent1"}}, nil
}

func (b *bot) Close() error { return nil }

func (b *bot) Group(_ context.Context, code string) (yuanbao.Group, error) {
	if code != "328306697" {
		return yuanbao.Group{}, errors.New("Yuanbao did not return the group.")
	}
	return yuanbao.Group{Name: "Tea house", Owner: "u1", OwnedBy: "Ann", Members: int64(len(b.members))}, nil
}

func (b *bot) Members(context.Context, string) ([]yuanbao.Member, error) { return b.members, nil }

// A host of the test's own, with the bot connected unless it is said to be gone
type hosting struct {
	bot     *bot
	gone    bool
	here    gateway.Chat
	denied  map[string]bool
	said    []posted
	profile string
	// The sessions the messages were sent for
	sessions []string
}

func (h *hosting) Connection(profile, name string) (gateway.Connection, error) {
	h.profile = profile
	if h.gone || name != yuanbaoconfig.Name {
		return nil, errors.New("Yuanbao is not connected right now.")
	}
	return h.bot, nil
}

func (h *hosting) Where(string, string) (string, gateway.Chat, bool) {
	return yuanbaoconfig.Name, h.here, h.here.ID != ""
}

func (h *hosting) Lets(_, _ string, _ gateway.Chat, person gateway.Person) bool {
	return !h.denied[person.ID]
}

func (h *hosting) SayFrom(_ context.Context, _, _ string, chat gateway.Chat, session, markdown string) (gateway.Sent, error) {
	h.sessions = append(h.sessions, session)
	h.said = append(h.said, posted{chat, gateway.Outgoing{Text: markdown}})
	return gateway.Sent{IDs: []string{"dm1"}}, nil
}

func TestYuanbaoTools(t *testing.T) {
	cfg := gatewaytest.Config(t, yuanbaoconfig.Register, nil)
	b := &bot{members: []yuanbao.Member{{ID: "u1", Name: "Ann Lee", Kind: "user"}, {ID: "u2", Name: "Annika", Kind: "user"},
		{ID: "u3", Name: "Bo", Kind: "user"}, {ID: "ai", Name: "元宝", Kind: "yuanbao_ai"}, {ID: "b1", Name: "Helper", Kind: "bot"}}}
	h := &hosting{bot: b, here: gateway.Chat{ID: "group:328306697", Kind: gateway.Group}, denied: map[string]bool{}}
	r := registrant{host: func() host { return h }}
	defs := map[string]tools.Def{}
	for _, def := range r.Tools() {
		defs[def.Name] = def
		if def.Toolset != "yuanbao" || def.Schema == nil || def.About == "" || len(def.About) > 70 || strings.HasSuffix(def.About, ".") {
			t.Errorf("%s is declared as %+v", def.Name, def)
		}
	}
	if len(defs) != 5 {
		t.Fatalf("%d tools are declared", len(defs))
	}
	env := &tools.Env{Config: cfg, Platform: "tui"}
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(args)
		result := defs[name].Handler(context.Background(), &tools.Call{Name: name, Args: args, RawArgs: string(raw), SessionID: "s1", Env: env})
		var out map[string]any
		if err := json.Unmarshal([]byte(result), &out); err != nil {
			t.Fatalf("%s answered %q", name, result)
		}
		return out
	}

	// The tools are offered wherever the bot is connected, and in a session of Yuanbao even while it is not
	if !defs["yb_send_dm"].Check(env) {
		t.Error("the tools are not offered while the bot is connected")
	}
	h.gone = true
	if defs["yb_send_dm"].Check(env) || !defs["yb_send_dm"].Check(&tools.Env{Config: cfg, Platform: "yuanbao"}) {
		t.Error("the tools follow neither the connection nor the session")
	}
	if got := call("yb_query_group_info", map[string]any{"group_code": "328306697"}); got["success"] != false || got["error"] != "Yuanbao is not connected" {
		t.Errorf("without a connection a tool answered %v", got)
	}
	h.gone = false

	if got := call("yb_query_group_info", map[string]any{"group_code": "328306697"}); got["success"] != true || got["group_name"] != "Tea house" ||
		got["member_count"] != float64(5) || got["owner"].(map[string]any)["nickname"] != "Ann" {
		t.Errorf("the group is told of as %v", got)
	}
	if got := call("yb_query_group_info", map[string]any{}); got["error"] != "group_code is required" {
		t.Errorf("a group without a code is told of as %v", got)
	}
	if got := call("yb_query_group_members", map[string]any{"group_code": "328306697", "action": "list_bots"}); got["success"] != true ||
		len(got["members"].([]any)) != 2 || got["msg"] != "Found 2 bot(s)." {
		t.Errorf("the bots are listed as %v", got)
	}
	found := call("yb_query_group_members", map[string]any{"group_code": "328306697", "action": "find", "name": "ann", "mention": true})
	if found["success"] != true || len(found["members"].([]any)) != 2 || !strings.Contains(found["mention_hint"].(string), "@ + nickname") {
		t.Errorf("the members called so are listed as %v", found)
	}
	if none := call("yb_query_group_members", map[string]any{"group_code": "328306697", "action": "find", "name": "zed"}); none["success"] != false ||
		len(none["members"].([]any)) != 5 || !strings.Contains(none["msg"].(string), "No match") {
		t.Errorf("a name nobody has is answered %v", none)
	}

	// Stickers are found by what they show, and sent to the chat of the session unless another is named
	search := call("yb_search_sticker", map[string]any{"query": "比心", "limit": 3})
	if search["success"] != true || search["count"].(float64) < 1 || search["count"].(float64) > 3 {
		t.Fatalf("the stickers found are %v", search)
	}
	first := search["results"].([]any)[0].(map[string]any)
	if first["name"] != "比心" || first["sticker_id"] == "" || first["package_id"] != yuanbao.StickerPack {
		t.Errorf("the best sticker is %v", first)
	}
	if all := call("yb_search_sticker", map[string]any{}); all["count"] != float64(10) {
		t.Errorf("a search for nothing gives %v stickers", all["count"])
	}
	sent := call("yb_send_sticker", map[string]any{"sticker": "比心", "reply_to": "m9"})
	if sent["success"] != true || sent["chat_id"] != "group:328306697" || sent["message_id"] != "sent1" || len(b.sent) != 1 {
		t.Fatalf("sending a sticker answered %v", sent)
	}
	if got := b.sent[0]; got.chat.Kind != gateway.Group || got.out.Reply != "m9" || len(got.out.Files) != 1 || got.out.Files[0].Kind != gateway.Sticker ||
		got.out.Files[0].Name != "比心" {
		t.Errorf("the sticker went as %+v", got)
	}
	if other := call("yb_send_sticker", map[string]any{"sticker": first["sticker_id"], "chat_id": "direct:u3"}); other["chat_id"] != "u3" ||
		b.sent[1].chat.Kind != gateway.Direct {
		t.Errorf("a sticker for one person went as %v, %+v", other, b.sent[1].chat)
	}
	if any := call("yb_send_sticker", map[string]any{}); any["success"] != true || len(b.sent) != 3 {
		t.Errorf("any sticker went as %v", any)
	}
	if none := call("yb_send_sticker", map[string]any{"sticker": "qqqqzzzzxxxx"}); none["success"] != false || !strings.Contains(none["error"].(string), "Sticker not found") {
		t.Errorf("a sticker nobody knows answered %v", none)
	}

	// A message to a member alone goes to the one member called so, names the group it knows them from, and carries the files
	dm := call("yb_send_dm", map[string]any{"name": "bo", "message": "see you at five", "media_files": []any{map[string]any{"path": "/tmp/map one.png"}}})
	if dm["success"] != true || dm["user_id"] != "u3" || dm["nickname"] != "Bo" || dm["message_id"] != "dm1" || len(h.said) != 1 {
		t.Fatalf("the message answered %v", dm)
	}
	if got := h.said[0]; got.chat.ID != "u3" || got.chat.Kind != gateway.Direct || got.chat.Scope != "328306697" ||
		got.out.Text != "see you at five\nMEDIA:\"/tmp/map one.png\"" {
		t.Errorf("the message went as %+v", got)
	}
	several := call("yb_send_dm", map[string]any{"name": "ann", "message": "hi"})
	if several["success"] != false || len(several["candidates"].([]any)) != 2 || !strings.Contains(several["error"].(string), "Multiple members") {
		t.Errorf("a name two members have answered %v", several)
	}
	if nobody := call("yb_send_dm", map[string]any{"name": "zed", "message": "hi"}); !strings.Contains(nobody["error"].(string), "No member matching") {
		t.Errorf("a name nobody has answered %v", nobody)
	}
	if empty := call("yb_send_dm", map[string]any{"name": "bo"}); empty["error"] != "message or media_files is required" {
		t.Errorf("a message of nothing answered %v", empty)
	}
	// Someone the profile does not let write to it is not written to, and an id given spares the lookup
	h.denied["u9"] = true
	if refused := call("yb_send_dm", map[string]any{"user_id": "u9", "message": "hi"}); refused["error"] != "DM access denied for this user" || len(h.said) != 1 {
		t.Errorf("a message to someone not let in answered %v", refused)
	}
	if known := call("yb_send_dm", map[string]any{"user_id": "u2", "message": "hi"}); known["success"] != true || h.said[1].chat.ID != "u2" {
		t.Errorf("a message by id answered %v", known)
	}
	// Outside a group nobody can be found by name
	h.here = gateway.Chat{ID: "u1", Kind: gateway.Direct}
	if lost := call("yb_send_dm", map[string]any{"name": "bo", "message": "hi"}); lost["error"] != "group_code is required when user_id is not provided" {
		t.Errorf("a name without a group answered %v", lost)
	}
	if len(h.sessions) != 2 || h.sessions[0] != "s1" {
		t.Errorf("the messages were sent for the sessions %q", h.sessions)
	}
	if h.profile != "default" {
		t.Errorf("the tools used the connection for profile %q, want default", h.profile)
	}
}

func TestYuanbaoStickers(t *testing.T) {
	if one, ok := yuanbao.StickerOf("比心"); !ok || one.Name != "比心" {
		t.Errorf("a sticker by its name is %+v, %v", one, ok)
	}
	byName, _ := yuanbao.StickerOf("比心")
	if one, ok := yuanbao.StickerOf(byName.ID); !ok || one.Name != "比心" {
		t.Errorf("a sticker by its number is %+v, %v", one, ok)
	}
	if _, ok := yuanbao.StickerOf(""); ok {
		t.Error("no name stands for a sticker")
	}
	if got := yuanbao.Stickers("", 3); len(got) != 3 {
		t.Errorf("the first stickers are %d", len(got))
	}
	if got := yuanbao.Stickers("比心", 50); len(got) == 0 || got[0].Name != "比心" || len(got) > 50 {
		t.Errorf("the stickers for a name are %+v", got)
	}
}
