package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	discordconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/discord/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// discord mocks the Discord REST API and records issued requests.
type discord struct {
	mu     sync.Mutex
	asked  []string
	bodies []map[string]any
	flags  int
}

func (d *discord) calls() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.asked...)
}

// count returns how many times asked was recorded.
func (d *discord) count(asked string) int {
	n := 0
	for _, each := range d.calls() {
		if each == asked {
			n++
		}
	}
	return n
}

func (d *discord) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	json.NewDecoder(r.Body).Decode(&body)
	asked := r.Method + " " + r.URL.Path
	if r.URL.RawQuery != "" {
		asked += "?" + r.URL.RawQuery
	}
	d.mu.Lock()
	d.asked, d.bodies = append(d.asked, asked), append(d.bodies, body)
	flags := d.flags
	d.mu.Unlock()
	if r.Header.Get("Authorization") != "Bot TOKEN" {
		http.Error(w, `{"message":"401: Unauthorized","code":0}`, http.StatusUnauthorized)
		return
	}
	answer := func(value any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(value)
	}
	switch path := r.URL.Path; {
	case path == "/applications/@me":
		answer(map[string]any{"id": "1", "flags": flags})
	case path == "/users/@me/guilds":
		answer([]map[string]any{{"id": "100", "name": "The Lab", "icon": nil, "owner": true, "permissions": "8"}, {"id": "101", "name": "Annex"}})
	case path == "/guilds/100":
		answer(map[string]any{"id": "100", "name": "The Lab", "description": "A lab.", "owner_id": "7", "approximate_member_count": 42,
			"approximate_presence_count": 5, "features": []string{"COMMUNITY"}, "premium_tier": 1, "verification_level": 2})
	case path == "/guilds/100/channels":
		answer([]map[string]any{
			{"id": "13", "name": "voice", "type": 2, "position": 1, "parent_id": "11"},
			{"id": "12", "name": "general", "type": 0, "position": 0, "parent_id": "11", "topic": "Anything", "nsfw": false},
			{"id": "11", "name": "Main", "type": 4, "position": 1},
			{"id": "10", "name": "Archive", "type": 4, "position": 0},
			{"id": "14", "name": "rules", "type": 0, "position": 0},
			{"id": "15", "name": "odd", "type": 99, "position": 2, "parent_id": "404"},
		})
	case path == "/channels/12" && r.Method == http.MethodGet:
		answer(map[string]any{"id": "12", "name": "general", "type": 0, "guild_id": "100", "topic": "Anything", "position": 0, "parent_id": "11",
			"last_message_id": "900"})
	case path == "/channels/13":
		http.Error(w, `{"message":"Missing Access","code":50001}`, http.StatusForbidden)
	case path == "/guilds/100/roles":
		answer([]map[string]any{{"id": "100", "name": "@everyone", "position": 0, "color": 0},
			{"id": "201", "name": "Admin", "position": 2, "color": 15158332, "hoist": true, "mentionable": true},
			{"id": "200", "name": "Bots", "position": 1, "color": 255, "managed": true}})
	case path == "/guilds/100/members/7":
		answer(map[string]any{"user": map[string]any{"id": "7", "username": "ada", "global_name": "Ada", "avatar": "a1"}, "nick": "The Countess",
			"roles": []string{"201"}, "joined_at": "2024-01-01T00:00:00Z"})
	case path == "/guilds/100/members/search":
		answer([]map[string]any{{"user": map[string]any{"id": "7", "username": "ada", "global_name": "Ada", "avatar": "a1"}, "nick": nil,
			"roles": []string{}, "joined_at": "2024-01-01T00:00:00Z"}, {"user": map[string]any{"id": "8", "username": "adabot", "bot": true}}})
	case path == "/channels/12/messages" && r.Method == http.MethodGet:
		answer([]map[string]any{{"id": "900", "content": "ship it", "author": map[string]any{"id": "7", "username": "ada", "global_name": "Ada"},
			"timestamp": "2026-01-01T00:00:00Z", "edited_timestamp": nil, "pinned": true,
			"attachments": []map[string]any{{"filename": "plan.pdf", "url": "https://cdn.example/plan.pdf", "size": 1200, "proxy_url": "x"}},
			"reactions":   []map[string]any{{"emoji": map[string]any{"name": "🚀"}, "count": 3}}},
			{"id": "899", "author": map[string]any{"id": "8", "username": "adabot", "bot": true}, "timestamp": "2025-12-31T00:00:00Z"}})
	case path == "/channels/12/pins":
		answer([]map[string]any{{"id": "900", "content": strings.Repeat("é", 250), "author": map[string]any{"username": "ada"},
			"timestamp": "2026-01-01T00:00:00Z"}})
	case strings.HasSuffix(path, "/threads"):
		answer(map[string]any{"id": "950", "name": body["name"]})
	case r.Method == http.MethodPut && path == "/guilds/100/members/7/roles/201":
		http.Error(w, `{"message":"Missing Permissions","code":50013}`, http.StatusForbidden)
	case r.Method == http.MethodPut || r.Method == http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, `{"message":"Unknown Channel","code":10003}`, http.StatusNotFound)
	}
}

func TestDiscordTools(t *testing.T) {
	d := &discord{}
	server := httptest.NewServer(d)
	defer server.Close()
	was := base
	base = server.URL
	defer func() { base = was }()
	cfg := gatewaytest.Config(t, discordconfig.Register, nil)
	apps := &gateway.Registry{}
	apps.Register(gateway.Platform{Name: "telegram", Title: "Telegram"})
	apps.Register(gateway.Platform{Name: discordconfig.Name, Title: "Discord"})
	r := &registrant{apps: apps, seen: map[string]sight{}, asking: map[string]bool{}}
	defs := map[string]tools.Def{}
	for _, def := range r.Tools() {
		defs[def.Name] = def
		if def.Toolset != def.Name || def.Schema == nil || def.About == "" || len(def.About) > 70 || strings.HasSuffix(def.About, ".") {
			t.Errorf("%s is declared as %+v", def.Name, def)
		}
	}
	if len(defs) != 2 {
		t.Fatalf("%d tools are declared", len(defs))
	}
	on := func(platform string) (chat, manage bool) {
		env := &tools.Env{Config: cfg, Platform: platform}
		return defs["discord"].Check(env), defs["discord_admin"].Check(env)
	}
	set := func(key string, value any) {
		t.Helper()
		if err := cfg.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}

	// Tools remain disabled until enabled in config, require a token, and are hidden on other platforms.
	set(discordconfig.Token, "TOKEN")
	if chat, manage := on("discord"); chat || manage {
		t.Error("tools should be disabled before ServerTools is set")
	}
	set(discordconfig.ServerTools, discordconfig.ToolsChat)
	if chat, manage := on("discord"); !chat || manage {
		t.Errorf("with ToolsChat enabled, got chat=%v, manage=%v", chat, manage)
	}
	set(discordconfig.ServerTools, discordconfig.ToolsManage)
	for platform, want := range map[string]bool{"discord": true, "Discord": true, "tui": true, "": true, "telegram": false} {
		if chat, manage := on(platform); chat != want || manage != want {
			t.Errorf("on platform %q, got chat=%v, manage=%v", platform, chat, manage)
		}
	}
	set(discordconfig.Token, "")
	if chat, manage := on("discord"); chat || manage {
		t.Error("tools should be disabled without a token")
	}
	set(discordconfig.Token, "TOKEN")

	// All actions appear initially. Once intents are detected without Guild Members, member actions are filtered out.
	env := &tools.Env{Config: cfg, Platform: "discord"}
	enum := func(name string) []string {
		parameters := defs[name].For(env)["parameters"].(map[string]any)
		return parameters["properties"].(map[string]any)["action"].(map[string]any)["enum"].([]string)
	}
	if got := enum("discord"); strings.Join(got, " ") != "search_members fetch_messages create_thread" {
		t.Errorf("initial discord actions = %v", got)
	}
	for wait := time.Now().Add(5 * time.Second); time.Now().Before(wait); time.Sleep(10 * time.Millisecond) {
		r.mu.Lock()
		found := r.seen[mark("TOKEN")].Detected
		r.mu.Unlock()
		if found {
			break
		}
	}
	if got := enum("discord"); strings.Join(got, " ") != "fetch_messages create_thread" {
		t.Errorf("filtered discord actions without members intent = %v", got)
	}
	if got := enum("discord_admin"); strings.Join(got, " ") != "list_guilds server_info list_channels channel_info list_roles list_pins pin_message "+
		"unpin_message delete_message add_role remove_role" {
		t.Errorf("discord_admin actions = %v", got)
	}
	described := defs["discord"].For(env)["description"].(string)
	if !strings.HasPrefix(described, "Read and participate in a Discord server.\n\nAvailable actions:\n  fetch_messages(channel_id)  — recent messages") ||
		!strings.Contains(described, "NOTE: Bot does NOT have the MESSAGE_CONTENT privileged intent. fetch_messages will return") {
		t.Errorf("unexpected discord description: %q", described)
	}
	if managed := defs["discord_admin"].For(env)["description"].(string); !strings.Contains(managed, "  add_role(guild_id, user_id, role_id)  — assign a role") ||
		!strings.Contains(managed, "list_pins will return") || strings.Contains(managed, "member_info") {
		t.Errorf("unexpected discord_admin description: %q", managed)
	}
	// Detected intent capabilities are cached on disk across registrant instances.
	if d.count("GET /applications/@me") != 1 {
		t.Errorf("GET /applications/@me called %d times, want 1", d.count("GET /applications/@me"))
	}
	again := &registrant{apps: apps, seen: map[string]sight{}, asking: map[string]bool{}}
	if seen := again.sight(cfg); !seen.Detected || seen.Members || seen.Content || d.count("GET /applications/@me") != 1 {
		t.Errorf("cached sight = %+v after %d calls", seen, d.count("GET /applications/@me"))
	}
	// When all intents are enabled, all actions appear without a missing-intent note.
	d.mu.Lock()
	d.flags = 1<<14 | 1<<18
	d.mu.Unlock()
	r.mu.Lock()
	r.seen[mark("TOKEN")] = sight{Members: true, Content: true, Detected: true}
	r.mu.Unlock()
	if got := enum("discord"); len(got) != 3 || strings.Contains(defs["discord"].For(env)["description"].(string), "NOTE:") {
		t.Errorf("unexpected actions with full intents: %v", got)
	}

	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(args)
		var decoded map[string]any
		json.Unmarshal(raw, &decoded)
		answer := defs[name].Handler(context.Background(), &tools.Call{Name: name, Args: decoded, RawArgs: string(raw), Env: env})
		var out map[string]any
		if err := json.Unmarshal([]byte(answer), &out); err != nil {
			t.Fatalf("%s answered %q", name, answer)
		}
		return out
	}
	last := func() string { asked := d.calls(); return asked[len(asked)-1] }
	sent := func() map[string]any { d.mu.Lock(); defer d.mu.Unlock(); return d.bodies[len(d.bodies)-1] }

	// Server read actions
	if got := call("discord_admin", map[string]any{"action": "list_guilds"}); got["count"] != float64(2) ||
		got["guilds"].([]any)[0].(map[string]any)["name"] != "The Lab" || got["guilds"].([]any)[1].(map[string]any)["owner"] != false {
		t.Errorf("list_guilds = %v", got)
	}
	if got := call("discord_admin", map[string]any{"action": "server_info", "guild_id": "100"}); got["member_count"] != float64(42) ||
		got["online_count"] != float64(5) || got["owner_id"] != "7" || last() != "GET /guilds/100?with_counts=true" {
		t.Errorf("server_info = %v, request=%q", got, last())
	}
	listed := call("discord_admin", map[string]any{"action": "list_channels", "guild_id": "100"})
	groups := listed["channel_groups"].([]any)
	names := func(group any) string {
		var out []string
		for _, each := range group.(map[string]any)["channels"].([]any) {
			out = append(out, each.(map[string]any)["name"].(string)+":"+each.(map[string]any)["type"].(string))
		}
		return strings.Join(out, " ")
	}
	if listed["total_channels"] != float64(4) || len(groups) != 3 || groups[0].(map[string]any)["category"] != nil ||
		names(groups[0]) != "rules:text odd:unknown(99)" || groups[1].(map[string]any)["category"].(map[string]any)["name"] != "Archive" ||
		names(groups[1]) != "" || names(groups[2]) != "general:text voice:voice" {
		t.Errorf("list_channels = %v", listed)
	}
	if got := call("discord_admin", map[string]any{"action": "channel_info", "channel_id": "12"}); got["type"] != "text" || got["guild_id"] != "100" ||
		got["rate_limit_per_user"] != float64(0) || got["last_message_id"] != "900" {
		t.Errorf("channel_info = %v", got)
	}
	roles := call("discord_admin", map[string]any{"action": "list_roles", "guild_id": "100"})["roles"].([]any)
	if len(roles) != 3 || roles[0].(map[string]any)["name"] != "Admin" || roles[0].(map[string]any)["color"] != "#e74c3c" ||
		roles[1].(map[string]any)["color"] != "#0000ff" || roles[2].(map[string]any)["color"] != nil || roles[1].(map[string]any)["managed"] != true {
		t.Errorf("list_roles = %v", roles)
	}
	if got := call("discord_admin", map[string]any{"action": "member_info", "guild_id": "100", "user_id": "7"}); got["nickname"] != "The Countess" ||
		got["display_name"] != "Ada" || got["avatar"] != "a1" || got["joined_at"] != "2024-01-01T00:00:00Z" || got["bot"] != false {
		t.Errorf("member_info = %v", got)
	}
	found := call("discord", map[string]any{"action": "search_members", "guild_id": "100", "query": "ad a", "limit": 500})
	if found["count"] != float64(2) || last() != "GET /guilds/100/members/search?limit=100&query=ad+a" {
		t.Errorf("search_members = %v, request=%q", found, last())
	}
	if first := found["members"].([]any)[0].(map[string]any); first["username"] != "ada" || first["avatar"] != nil || first["joined_at"] != nil {
		t.Errorf("unexpected member summary: %v", first)
	}

	// Message read actions
	read := call("discord", map[string]any{"action": "fetch_messages", "channel_id": "12", "before": "950", "limit": "5"})
	if read["count"] != float64(2) || last() != "GET /channels/12/messages?before=950&limit=5" {
		t.Errorf("fetch_messages = %v, request=%q", read, last())
	}
	first := read["messages"].([]any)[0].(map[string]any)
	if first["content"] != "ship it" || first["pinned"] != true || first["author"].(map[string]any)["display_name"] != "Ada" ||
		first["attachments"].([]any)[0].(map[string]any)["filename"] != "plan.pdf" || first["attachments"].([]any)[0].(map[string]any)["proxy_url"] != nil ||
		first["reactions"].([]any)[0].(map[string]any)["count"] != float64(3) {
		t.Errorf("unexpected message entry: %v", first)
	}
	if second := read["messages"].([]any)[1].(map[string]any); second["content"] != "" || second["author"].(map[string]any)["bot"] != true ||
		len(second["attachments"].([]any)) != 0 {
		t.Errorf("unexpected empty-content message entry: %v", second)
	}
	if call("discord", map[string]any{"action": "fetch_messages", "channel_id": "12"}); last() != "GET /channels/12/messages?limit=50" {
		t.Errorf("default fetch_messages request = %q", last())
	}
	pinned := call("discord_admin", map[string]any{"action": "list_pins", "channel_id": "12"})["pinned_messages"].([]any)[0].(map[string]any)
	if len([]rune(pinned["content"].(string))) != 200 || pinned["author"] != "ada" {
		t.Errorf("unexpected pinned message entry: %v", pinned)
	}

	// Mutating actions
	if got := call("discord_admin", map[string]any{"action": "pin_message", "channel_id": "12", "message_id": "900"}); got["success"] != true ||
		got["message"] != "Message 900 pinned." || last() != "PUT /channels/12/pins/900" {
		t.Errorf("pin_message = %v, request=%q", got, last())
	}
	if got := call("discord_admin", map[string]any{"action": "unpin_message", "channel_id": "12", "message_id": "900"}); got["message"] != "Message 900 unpinned." ||
		last() != "DELETE /channels/12/pins/900" {
		t.Errorf("unpin_message = %v, request=%q", got, last())
	}
	if got := call("discord_admin", map[string]any{"action": "delete_message", "channel_id": "12", "message_id": "900"}); got["message"] != "Message 900 deleted." ||
		last() != "DELETE /channels/12/messages/900" {
		t.Errorf("delete_message = %v, request=%q", got, last())
	}
	if got := call("discord_admin", map[string]any{"action": "remove_role", "guild_id": "100", "user_id": "7", "role_id": "200"}); got["message"] !=
		"Role 200 removed from user 7." || last() != "DELETE /guilds/100/members/7/roles/200" {
		t.Errorf("remove_role = %v, request=%q", got, last())
	}
	if got := call("discord", map[string]any{"action": "create_thread", "channel_id": "12", "name": "Plans", "auto_archive_duration": 60}); got["thread_id"] != "950" ||
		got["name"] != "Plans" || last() != "POST /channels/12/threads" || sent()["type"] != float64(11) || sent()["auto_archive_duration"] != float64(60) {
		t.Errorf("standalone create_thread = %v, request=%q, body=%v", got, last(), sent())
	}
	if got := call("discord", map[string]any{"action": "create_thread", "channel_id": "12", "name": "Plans", "message_id": "900", "auto_archive_duration": 7}); got["success"] != true ||
		last() != "POST /channels/12/messages/900/threads" || sent()["type"] != nil || sent()["auto_archive_duration"] != float64(1440) {
		t.Errorf("message create_thread = %v, request=%q, body=%v", got, last(), sent())
	}

	// Validation and API error formatting. Malformed IDs must not reach Discord.
	before := len(d.calls())
	for _, c := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"discord", map[string]any{"action": "list_guilds"}, "Unknown action: list_guilds"},
		{"discord_admin", map[string]any{}, "Unknown action: "},
		{"discord_admin", map[string]any{"action": "add_role", "guild_id": "100"}, `Missing required parameters for "add_role": user_id, role_id`},
		{"discord", map[string]any{"action": "fetch_messages", "channel_id": "12/../../guilds/100"}, `channel_id must be a numeric Discord ID, got "12/../../guilds/100"`},
		{"discord", map[string]any{"action": "fetch_messages", "channel_id": "12", "after": "now"}, `after must be a numeric Discord ID`},
	} {
		if got := call(c.tool, c.args); !strings.HasPrefix(got["error"].(string), c.want) {
			t.Errorf("%v gave %v, want %q", c.args, got, c.want)
		}
	}
	if unknown := call("discord", map[string]any{"action": "list_guilds"}); len(unknown["available_actions"].([]any)) != 3 {
		t.Errorf("cross-tool action error = %v", unknown)
	}
	if len(d.calls()) != before {
		t.Errorf("malformed request reached Discord: %v", d.calls()[before:])
	}
	if got := call("discord_admin", map[string]any{"action": "add_role", "guild_id": "100", "user_id": "7", "role_id": "201"}); got["error"] !=
		`Discord API 403 (forbidden) on "add_role". Either the bot lacks MANAGE_ROLES, or the target role sits higher than the bot's highest role. Roles `+
			`can only be assigned below the bot's own position in the role hierarchy. (Raw: {"message":"Missing Permissions","code":50013}`+"\n)" {
		t.Errorf("forbidden add_role = %v", got)
	}
	if got := call("discord_admin", map[string]any{"action": "channel_info", "channel_id": "13"}); !strings.HasPrefix(got["error"].(string),
		`Discord API 403 (forbidden) on "channel_info". Bot cannot view this channel (missing VIEW_CHANNEL). (Raw: `) {
		t.Errorf("forbidden channel_info = %v", got)
	}
	if got := call("discord_admin", map[string]any{"action": "channel_info", "channel_id": "404"}); !strings.HasPrefix(got["error"].(string),
		`Discord API error 404: {"message":"Unknown Channel","code":10003}`) {
		t.Errorf("404 channel_info = %v", got)
	}

	// ServerActions restricts which actions are offered and callable.
	set(discordconfig.ServerActions, []string{"fetch_messages", " list_pins "})
	if got := enum("discord"); strings.Join(got, " ") != "fetch_messages" {
		t.Errorf("filtered discord actions = %v", got)
	}
	if got := enum("discord_admin"); strings.Join(got, " ") != "list_pins" {
		t.Errorf("filtered discord_admin actions = %v", got)
	}
	if got := call("discord", map[string]any{"action": "create_thread", "channel_id": "12", "name": "x"}); got["error"] !=
		`Action "create_thread" is not in Allowed actions in the Discord settings. Allowed: fetch_messages, list_pins` {
		t.Errorf("disallowed action = %v", got)
	}
	set(discordconfig.ServerActions, []string{"list_pins"})
	if chat, manage := on("discord"); chat || !manage {
		t.Errorf("with only list_pins allowed, got chat=%v, manage=%v", chat, manage)
	}
	set(discordconfig.ServerActions, discordconfig.ServerActionNames)
	set(discordconfig.Token, "WRONG")
	if got := call("discord", map[string]any{"action": "fetch_messages", "channel_id": "12"}); !strings.HasPrefix(got["error"].(string), "Discord API error 401: ") {
		t.Errorf("401 error = %v", got)
	}
}

// TestActionsAndChannelKinds verifies the action table and the Allowed actions setting list the same actions, and that channel type
// numbers without a name read as unknown.
func TestActionsAndChannelKinds(t *testing.T) {
	var names []string
	for _, each := range actions() {
		names = append(names, each.name)
	}
	if got, want := slices.Sorted(slices.Values(names)), slices.Sorted(slices.Values(discordconfig.ServerActionNames)); !slices.Equal(got, want) {
		t.Errorf("actions name %v, ServerActionNames lists %v", got, want)
	}
	for value, want := range map[any]string{float64(0): "text", float64(5): "announcement", float64(16): "media", float64(1): "unknown(1)",
		float64(-1): "unknown(-1)", float64(17): "unknown(17)", "0": "unknown(0)", nil: "unknown(<nil>)"} {
		if got := channelKind(value); got != want {
			t.Errorf("channelKind(%#v) = %q, want %q", value, got, want)
		}
	}
}
