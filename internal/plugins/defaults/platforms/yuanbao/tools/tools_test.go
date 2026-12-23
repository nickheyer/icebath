package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	yuanbaoconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/yuanbao/config"
	yuanbao "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/yuanbao/gateway"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// bot is a mock Yuanbao connection for tool unit tests.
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

// hosting is a mock gateway host for Yuanbao tool tests.
type hosting struct {
	bot     *bot
	gone    bool
	here    gateway.Chat
	denied  map[string]bool
	said    []posted
	profile string
	// Sessions recorded for sent direct messages.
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

	// Tools are available whenever the bot is connected, or in any Yuanbao session.
	if !defs["yb_send_dm"].Check(env) {
		t.Error("yb_send_dm should be available while connected")
	}
	h.gone = true
	if defs["yb_send_dm"].Check(env) || !defs["yb_send_dm"].Check(&tools.Env{Config: cfg, Platform: "yuanbao"}) {
		t.Error("yb_send_dm availability did not match connection and session state")
	}
	if got := call("yb_query_group_info", map[string]any{"group_code": "328306697"}); got["success"] != false || got["error"] != "Yuanbao is not connected" {
		t.Errorf("disconnected group query = %v", got)
	}
	h.gone = false

	if got := call("yb_query_group_info", map[string]any{"group_code": "328306697"}); got["success"] != true || got["group_name"] != "Tea house" ||
		got["member_count"] != float64(5) || got["owner"].(map[string]any)["nickname"] != "Ann" {
		t.Errorf("group info = %v", got)
	}
	if got := call("yb_query_group_info", map[string]any{}); got["error"] != "group_code is required" {
		t.Errorf("missing group_code = %v", got)
	}
	if got := call("yb_query_group_members", map[string]any{"group_code": "328306697", "action": "list_bots"}); got["success"] != true ||
		len(got["members"].([]any)) != 2 || got["msg"] != "Found 2 bot(s)." {
		t.Errorf("list_bots = %v", got)
	}
	found := call("yb_query_group_members", map[string]any{"group_code": "328306697", "action": "find", "name": "ann", "mention": true})
	if found["success"] != true || len(found["members"].([]any)) != 2 || !strings.Contains(found["mention_hint"].(string), "@ + nickname") {
		t.Errorf("find members = %v", found)
	}
	if none := call("yb_query_group_members", map[string]any{"group_code": "328306697", "action": "find", "name": "zed"}); none["success"] != false ||
		len(none["members"].([]any)) != 5 || !strings.Contains(none["msg"].(string), "No match") {
		t.Errorf("unmatched member search = %v", none)
	}

	// Sticker search and sending default to the active chat unless chat_id is provided.
	search := call("yb_search_sticker", map[string]any{"query": "比心", "limit": 3})
	if search["success"] != true || search["count"].(float64) < 1 || search["count"].(float64) > 3 {
		t.Fatalf("sticker search = %v", search)
	}
	first := search["results"].([]any)[0].(map[string]any)
	if first["name"] != "比心" || first["sticker_id"] == "" || first["package_id"] != yuanbao.StickerPack {
		t.Errorf("top sticker = %v", first)
	}
	if all := call("yb_search_sticker", map[string]any{}); all["count"] != float64(10) {
		t.Errorf("empty sticker search count = %v, want 10", all["count"])
	}
	sent := call("yb_send_sticker", map[string]any{"sticker": "比心", "reply_to": "m9"})
	if sent["success"] != true || sent["chat_id"] != "group:328306697" || sent["message_id"] != "sent1" || len(b.sent) != 1 {
		t.Fatalf("send sticker = %v", sent)
	}
	if got := b.sent[0]; got.chat.Kind != gateway.Group || got.out.Reply != "m9" || len(got.out.Files) != 1 || got.out.Files[0].Kind != gateway.Sticker ||
		got.out.Files[0].Name != "比心" {
		t.Errorf("sent sticker payload = %+v", got)
	}
	if other := call("yb_send_sticker", map[string]any{"sticker": first["sticker_id"], "chat_id": "direct:u3"}); other["chat_id"] != "u3" ||
		b.sent[1].chat.Kind != gateway.Direct {
		t.Errorf("direct sticker = %v, %+v", other, b.sent[1].chat)
	}
	if any := call("yb_send_sticker", map[string]any{}); any["success"] != true || len(b.sent) != 3 {
		t.Errorf("random sticker = %v", any)
	}
	if none := call("yb_send_sticker", map[string]any{"sticker": "qqqqzzzzxxxx"}); none["success"] != false || !strings.Contains(none["error"].(string), "Sticker not found") {
		t.Errorf("unknown sticker = %v", none)
	}

	// Direct messages resolve a unique group member, attach group scope, and include media paths.
	dm := call("yb_send_dm", map[string]any{"name": "bo", "message": "see you at five", "media_files": []any{map[string]any{"path": "/tmp/map one.png"}}})
	if dm["success"] != true || dm["user_id"] != "u3" || dm["nickname"] != "Bo" || dm["message_id"] != "dm1" || len(h.said) != 1 {
		t.Fatalf("send DM = %v", dm)
	}
	if got := h.said[0]; got.chat.ID != "u3" || got.chat.Kind != gateway.Direct || got.chat.Scope != "328306697" ||
		got.out.Text != "see you at five\nMEDIA:\"/tmp/map one.png\"" {
		t.Errorf("sent DM payload = %+v", got)
	}
	several := call("yb_send_dm", map[string]any{"name": "ann", "message": "hi"})
	if several["success"] != false || len(several["candidates"].([]any)) != 2 || !strings.Contains(several["error"].(string), "Multiple members") {
		t.Errorf("ambiguous member DM = %v", several)
	}
	if nobody := call("yb_send_dm", map[string]any{"name": "zed", "message": "hi"}); !strings.Contains(nobody["error"].(string), "No member matching") {
		t.Errorf("unknown member DM = %v", nobody)
	}
	if empty := call("yb_send_dm", map[string]any{"name": "bo"}); empty["error"] != "message or media_files is required" {
		t.Errorf("empty DM = %v", empty)
	}
	// Enforce DM access rules and allow direct lookup by user_id.
	h.denied["u9"] = true
	if refused := call("yb_send_dm", map[string]any{"user_id": "u9", "message": "hi"}); refused["error"] != "DM access denied for this user" || len(h.said) != 1 {
		t.Errorf("denied DM = %v", refused)
	}
	if known := call("yb_send_dm", map[string]any{"user_id": "u2", "message": "hi"}); known["success"] != true || h.said[1].chat.ID != "u2" {
		t.Errorf("user_id DM = %v", known)
	}
	// Require group_code when looking up by name outside a group session.
	h.here = gateway.Chat{ID: "u1", Kind: gateway.Direct}
	if lost := call("yb_send_dm", map[string]any{"name": "bo", "message": "hi"}); lost["error"] != "group_code is required when user_id is not provided" {
		t.Errorf("missing group_code DM = %v", lost)
	}
	if len(h.sessions) != 2 || h.sessions[0] != "s1" {
		t.Errorf("recorded sessions = %q", h.sessions)
	}
	if h.profile != "default" {
		t.Errorf("profile = %q, want default", h.profile)
	}
}

func TestYuanbaoStickers(t *testing.T) {
	if one, ok := yuanbao.StickerOf("比心"); !ok || one.Name != "比心" {
		t.Errorf("StickerOf(name) = %+v, %v", one, ok)
	}
	byName, _ := yuanbao.StickerOf("比心")
	if one, ok := yuanbao.StickerOf(byName.ID); !ok || one.Name != "比心" {
		t.Errorf("StickerOf(id) = %+v, %v", one, ok)
	}
	if _, ok := yuanbao.StickerOf(""); ok {
		t.Error("StickerOf(\"\") unexpectedly matched")
	}
	if got := yuanbao.Stickers("", 3); len(got) != 3 {
		t.Errorf("Stickers(\"\", 3) count = %d, want 3", len(got))
	}
	if got := yuanbao.Stickers("比心", 50); len(got) == 0 || got[0].Name != "比心" || len(got) > 50 {
		t.Errorf("Stickers(\"比心\", 50) = %+v", got)
	}
}
