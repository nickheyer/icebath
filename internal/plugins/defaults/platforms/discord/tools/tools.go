package tools

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	discordconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/discord/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Tool and toolset names for reading/participating vs. server management.
const (
	chatTool   = "discord"
	manageTool = "discord_admin"
)

// Base URL for the Discord REST API.
var base = "https://discord.com/api/v10"

// Request timeouts, intent-detection cache TTL, and response size limits.
const (
	callLimit   = 15 * time.Second
	detectLimit = 5 * time.Second
	detectedFor = 24 * time.Hour
	answerMost  = 4 << 20
	refusalMost = 64 << 10
)

// Discord application flag bits for privileged Guild Members and Message Content intents (standard and <100-guild variants).
const (
	seesMembers = 1<<14 | 1<<15
	seesContent = 1<<18 | 1<<19
)

// Readable names of the Discord channel types, indexed by type number. A type without a name here is unknown.
var channelKinds = [...]string{0: "text", 2: "voice", 4: "category", 5: "announcement", 10: "announcement_thread", 11: "public_thread",
	12: "private_thread", 13: "stage", 15: "forum", 16: "media"}

// Pattern matching a valid Discord snowflake ID.
var snowflake = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[0-9]{1,24}$`) })

// refusal represents a non-2xx HTTP response from the Discord API.
type refusal struct {
	Status int
	Body   string
}

func (r *refusal) Error() string { return fmt.Sprintf("Discord API error %d: %s", r.Status, r.Body) }

type object = map[string]any

// sight caches the bot's detected privileged intents. Until queried, both intents are assumed enabled.
type sight struct {
	Members  bool `json:"has_members_intent"`
	Content  bool `json:"has_message_content"`
	Detected bool `json:"detected"`
}

type registrant struct {
	apps *gateway.Registry

	mu sync.Mutex
	// Cached intent flags keyed by token hash, and tokens currently being queried.
	seen   map[string]sight
	asking map[string]bool
}

func Register(registry *tools.Registry, apps *gateway.Registry) {
	registry.Register(&registrant{apps: apps, seen: map[string]sight{}, asking: map[string]bool{}})
}

// request sends an authenticated Discord REST API request and decodes the JSON response (or nil for 204 No Content).
func request(ctx context.Context, cfg *config.Config, method, path string, query url.Values, body any, limit time.Duration) (any, error) {
	token := strings.TrimSpace(cfg.GetString(discordconfig.Token))
	if strings.ContainsAny(token, "\r\n") {
		return nil, errors.New("Bot token contains an invalid line break.")
	}
	address := base + path
	if len(query) > 0 {
		address += "?" + query.Encode()
	}
	var sent io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		sent = bytes.NewReader(data)
	}
	calling, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	call, err := http.NewRequestWithContext(calling, method, address, sent)
	if err != nil {
		return nil, err
	}
	call.Header.Set("Authorization", "Bot "+token)
	call.Header.Set("Content-Type", "application/json")
	call.Header.Set("User-Agent", "icebath (https://github.com/lotekrelay/icebath)")
	response, err := httpx.Client(cfg.Getenv, limit).Do(call)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(response.Body, refusalMost))
		return nil, &refusal{Status: response.StatusCode, Body: strings.ToValidUTF8(string(raw), "\ufffd")}
	}
	if response.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, answerMost+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > answerMost {
		return nil, &refusal{Status: http.StatusBadGateway, Body: fmt.Sprintf("Discord API response body exceeded %d bytes.", answerMost)}
	}
	var answer any
	if err := json.Unmarshal(raw, &answer); err != nil {
		return nil, fmt.Errorf("Discord returned invalid JSON: %w", err)
	}
	return answer, nil
}

// one extracts a JSON object from answer.
func one(answer any) (object, error) {
	found, ok := answer.(object)
	if !ok {
		return nil, errors.New("Discord returned a non-object response")
	}
	return found, nil
}

// many extracts a slice of JSON objects from answer.
func many(answer any) ([]object, error) {
	listed, ok := answer.([]any)
	if !ok {
		return nil, errors.New("Discord returned a non-array response")
	}
	out := make([]object, 0, len(listed))
	for _, each := range listed {
		if found, ok := each.(object); ok {
			out = append(out, found)
		}
	}
	return out, nil
}

// number extracts a float64 from a decoded JSON value.
func number(value any) float64 {
	n, _ := value.(float64)
	return n
}

// or returns value if non-nil, otherwise fallback.
func or(value, missing any) any {
	if value == nil {
		return missing
	}
	return value
}

// listing formats an array field with a count as JSON for the model.
func listing(name string, items []any) string {
	return tools.JSON(object{name: items, "count": len(items)})
}

// channelKind returns the human-readable name for a Discord channel type number.
func channelKind(value any) string {
	if n, isNumber := value.(float64); isNumber {
		if kind := int(n); kind >= 0 && kind < len(channelKinds) && channelKinds[kind] != "" {
			return channelKinds[kind]
		}
	}
	return fmt.Sprintf("unknown(%v)", value)
}

// member formats a Discord guild member object for tool output.
func member(m object, full bool) object {
	user, _ := m["user"].(object)
	row := object{"user_id": user["id"], "username": user["username"], "display_name": user["global_name"], "nickname": m["nick"],
		"bot": or(user["bot"], false), "roles": or(m["roles"], []any{})}
	if full {
		row["avatar"], row["joined_at"], row["premium_since"] = user["avatar"], m["joined_at"], m["premium_since"]
	}
	return row
}

// message formats a Discord message object for tool output.
func message(m object) object {
	author, _ := m["author"].(object)
	attachments := []any{}
	listed, _ := m["attachments"].([]any)
	for _, each := range listed {
		if file, ok := each.(object); ok {
			attachments = append(attachments, object{"filename": file["filename"], "url": file["url"], "size": file["size"]})
		}
	}
	reactions := []any{}
	marked, _ := m["reactions"].([]any)
	for _, each := range marked {
		if mark, ok := each.(object); ok {
			emoji, _ := mark["emoji"].(object)
			reactions = append(reactions, object{"emoji": emoji["name"], "count": or(mark["count"], 0)})
		}
	}
	return object{"id": m["id"], "content": or(m["content"], ""),
		"author": object{"id": author["id"], "username": author["username"], "display_name": author["global_name"],
			"bot": or(author["bot"], false)},
		"timestamp": m["timestamp"], "edited_timestamp": m["edited_timestamp"], "attachments": attachments, "reactions": reactions,
		"pinned": or(m["pinned"], false)}
}

// arguments wraps tool call parameters.
type arguments map[string]any

// text returns a trimmed string or numeric parameter value.
func (a arguments) text(name string) string {
	switch value := a[name].(type) {
	case string:
		return strings.TrimSpace(value)
	case float64:
		return strconv.FormatFloat(value, 'f', -1, 64)
	}
	return ""
}

// limit returns the clamped result limit (1..100), defaulting to usual.
func (a arguments) limit(usual int) string {
	n := usual
	switch value := a["limit"].(type) {
	case float64:
		n = int(value)
	case string:
		if parsed, err := strconv.Atoi(strings.TrimSpace(value)); err == nil {
			n = parsed
		}
	}
	if n < 1 {
		n = usual
	}
	return strconv.Itoa(min(n, 100))
}

// id returns a URL-escaped ID parameter.
func (a arguments) id(name string) string { return url.PathEscape(a.text(name)) }

// action defines a single Discord tool action.
type action struct {
	name string
	// Required parameter names in display order, and a brief description.
	needs []string
	about string
	// True for discord (chat/read) actions, false for discord_admin actions.
	chat bool
	// True if this action requires the Server Members privileged intent.
	members bool
	// Hint appended on HTTP 403 Forbidden responses.
	forbidden string
	// Approval prompt template and risk category for mutating actions (empty for read-only actions).
	asks, risk string
	run        func(ctx context.Context, cfg *config.Config, a arguments) (string, error)
}

// Risk descriptions for approval prompts.
const (
	pinRisk    = "pins messages on Discord"
	deleteRisk = "deletes messages on Discord"
	roleRisk   = "changes Discord member roles"
)

const (
	noManageMessages = "Bot lacks MANAGE_MESSAGES permission in this channel"
	noHistory        = "Bot cannot view this channel (missing VIEW_CHANNEL or READ_MESSAGE_HISTORY)."
	noRoles          = "Either the bot lacks MANAGE_ROLES, or the target role sits higher than the bot's highest role."
)

// written substitutes argument values into template placeholders, URL-escaping IDs when escaped is true.
func written(template string, a arguments, escaped bool) string {
	for _, name := range []string{"guild_id", "channel_id", "user_id", "role_id", "message_id"} {
		value := a.text(name)
		if escaped {
			value = a.id(name)
		}
		template = strings.ReplaceAll(template, "{"+name+"}", value)
	}
	return template
}

// change returns an action handler that performs a mutating API call and returns a JSON confirmation.
func change(method, path, done string) func(ctx context.Context, cfg *config.Config, a arguments) (string, error) {
	return func(ctx context.Context, cfg *config.Config, a arguments) (string, error) {
		if _, err := request(ctx, cfg, method, written(path, a, true), nil, nil, callLimit); err != nil {
			return "", err
		}
		return tools.JSON(object{"success": true, "message": written(done, a, false)}), nil
	}
}

// actions returns all supported Discord tool actions in display order. Every action must be listed in discordconfig.ServerActionNames,
// which the Allowed actions setting offers, so building the table panics on an action missing there.
var actions = sync.OnceValue(func() []action {
	all := []action{
		{name: "list_guilds", about: "list servers the bot is in", run: guilds},
		{name: "server_info", needs: []string{"guild_id"}, about: "server details + member counts", run: server},
		{name: "list_channels", needs: []string{"guild_id"}, about: "all channels grouped by category", run: channels},
		{name: "channel_info", needs: []string{"channel_id"}, about: "single channel details", run: channel,
			forbidden: "Bot cannot view this channel (missing VIEW_CHANNEL)."},
		{name: "list_roles", needs: []string{"guild_id"}, about: "roles sorted by position", run: roles},
		{name: "member_info", needs: []string{"guild_id", "user_id"}, about: "lookup a specific member", members: true, run: memberOf,
			forbidden: "Bot cannot see this guild member (missing Server Members intent or insufficient permissions)."},
		{name: "search_members", needs: []string{"guild_id", "query"}, about: "find members by name prefix", chat: true, members: true, run: search,
			forbidden: "Likely missing the Server Members privileged intent. Enable it in the Discord Developer Portal under your bot's settings."},
		{name: "fetch_messages", needs: []string{"channel_id"}, about: "recent messages, with optional before/after snowflakes", chat: true, run: messages,
			forbidden: noHistory},
		{name: "list_pins", needs: []string{"channel_id"}, about: "pinned messages in a channel", run: pins, forbidden: noHistory},
		{name: "pin_message", needs: []string{"channel_id", "message_id"}, about: "pin a message",
			asks:      "pin the message {message_id} in the Discord channel {channel_id}",
			risk:      pinRisk,
			run:       change(http.MethodPut, "/channels/{channel_id}/pins/{message_id}", "Message {message_id} pinned."),
			forbidden: noManageMessages + ". Ask the server admin to grant the bot a role with MANAGE_MESSAGES, or a per-channel overwrite."},
		{name: "unpin_message", needs: []string{"channel_id", "message_id"}, about: "unpin a message",
			asks:      "unpin the message {message_id} in the Discord channel {channel_id}",
			risk:      pinRisk,
			run:       change(http.MethodDelete, "/channels/{channel_id}/pins/{message_id}", "Message {message_id} unpinned."),
			forbidden: noManageMessages + "."},
		{name: "delete_message", needs: []string{"channel_id", "message_id"}, about: "delete a message",
			asks:      "delete the message {message_id} in the Discord channel {channel_id}",
			risk:      deleteRisk,
			run:       change(http.MethodDelete, "/channels/{channel_id}/messages/{message_id}", "Message {message_id} deleted."),
			forbidden: noManageMessages + ", or cannot view the channel/message."},
		{name: "create_thread", needs: []string{"channel_id", "name"}, about: "create a public thread, with an optional message_id anchor", chat: true,
			run: thread, forbidden: "Bot lacks CREATE_PUBLIC_THREADS in this channel, or cannot view it."},
		{name: "add_role", needs: []string{"guild_id", "user_id", "role_id"}, about: "assign a role",
			asks:      "give the role {role_id} to the member {user_id} of the Discord server {guild_id}",
			risk:      roleRisk,
			run:       change(http.MethodPut, "/guilds/{guild_id}/members/{user_id}/roles/{role_id}", "Role {role_id} added to user {user_id}."),
			forbidden: noRoles + " Roles can only be assigned below the bot's own position in the role hierarchy."},
		{name: "remove_role", needs: []string{"guild_id", "user_id", "role_id"}, about: "remove a role",
			asks:      "take the role {role_id} from the member {user_id} of the Discord server {guild_id}",
			risk:      roleRisk,
			run:       change(http.MethodDelete, "/guilds/{guild_id}/members/{user_id}/roles/{role_id}", "Role {role_id} removed from user {user_id}."),
			forbidden: noRoles},
	}
	for _, each := range all {
		if !slices.Contains(discordconfig.ServerActionNames, each.name) {
			panic("discord: the action " + each.name + " is missing from discordconfig.ServerActionNames")
		}
	}
	return all
})

func guilds(ctx context.Context, cfg *config.Config, _ arguments) (string, error) {
	answer, err := request(ctx, cfg, http.MethodGet, "/users/@me/guilds", nil, nil, callLimit)
	if err != nil {
		return "", err
	}
	listed, err := many(answer)
	if err != nil {
		return "", err
	}
	items := []any{}
	for _, g := range listed {
		items = append(items, object{"id": g["id"], "name": g["name"], "icon": g["icon"], "owner": or(g["owner"], false),
			"permissions": g["permissions"]})
	}
	return listing("guilds", items), nil
}

func server(ctx context.Context, cfg *config.Config, a arguments) (string, error) {
	answer, err := request(ctx, cfg, http.MethodGet, "/guilds/"+a.id("guild_id"), url.Values{"with_counts": {"true"}}, nil, callLimit)
	if err != nil {
		return "", err
	}
	g, err := one(answer)
	if err != nil {
		return "", err
	}
	return tools.JSON(object{"id": g["id"], "name": g["name"], "description": g["description"], "icon": g["icon"], "owner_id": g["owner_id"],
		"member_count": g["approximate_member_count"], "online_count": g["approximate_presence_count"], "features": or(g["features"], []any{}),
		"premium_tier": g["premium_tier"], "premium_subscription_count": g["premium_subscription_count"],
		"verification_level": g["verification_level"]}), nil
}

// channels returns guild channels grouped by category in position order (uncategorized first).
func channels(ctx context.Context, cfg *config.Config, a arguments) (string, error) {
	answer, err := request(ctx, cfg, http.MethodGet, "/guilds/"+a.id("guild_id")+"/channels", nil, nil, callLimit)
	if err != nil {
		return "", err
	}
	all, err := many(answer)
	if err != nil {
		return "", err
	}
	placed := func(a, b object) int { return cmp.Compare(number(a["position"]), number(b["position"])) }
	var categories []object
	under := map[string][]object{}
	for _, each := range all {
		if number(each["type"]) == 4 {
			categories = append(categories, each)
			id, _ := each["id"].(string)
			under[id] = []object{}
		}
	}
	slices.SortStableFunc(categories, placed)
	var loose []object
	total := 0
	for _, each := range all {
		if number(each["type"]) == 4 {
			continue
		}
		total++
		row := object{"id": each["id"], "name": or(each["name"], ""), "type": channelKind(each["type"]), "position": or(each["position"], 0),
			"topic": each["topic"], "nsfw": or(each["nsfw"], false)}
		parent, _ := each["parent_id"].(string)
		if _, known := under[parent]; known && parent != "" {
			under[parent] = append(under[parent], row)
		} else {
			loose = append(loose, row)
		}
	}
	rows := func(of []object) []any {
		slices.SortStableFunc(of, placed)
		out := make([]any, len(of))
		for i, each := range of {
			out[i] = each
		}
		return out
	}
	groups := []any{}
	if len(loose) > 0 {
		groups = append(groups, object{"category": nil, "channels": rows(loose)})
	}
	for _, category := range categories {
		id, _ := category["id"].(string)
		groups = append(groups, object{"category": object{"id": category["id"], "name": category["name"]}, "channels": rows(under[id])})
	}
	return tools.JSON(object{"channel_groups": groups, "total_channels": total}), nil
}

func channel(ctx context.Context, cfg *config.Config, a arguments) (string, error) {
	answer, err := request(ctx, cfg, http.MethodGet, "/channels/"+a.id("channel_id"), nil, nil, callLimit)
	if err != nil {
		return "", err
	}
	c, err := one(answer)
	if err != nil {
		return "", err
	}
	return tools.JSON(object{"id": c["id"], "name": c["name"], "type": channelKind(c["type"]), "guild_id": c["guild_id"], "topic": c["topic"],
		"nsfw": or(c["nsfw"], false), "position": c["position"], "parent_id": c["parent_id"],
		"rate_limit_per_user": or(c["rate_limit_per_user"], 0), "last_message_id": c["last_message_id"]}), nil
}

// roles returns guild roles sorted from highest position to lowest.
func roles(ctx context.Context, cfg *config.Config, a arguments) (string, error) {
	answer, err := request(ctx, cfg, http.MethodGet, "/guilds/"+a.id("guild_id")+"/roles", nil, nil, callLimit)
	if err != nil {
		return "", err
	}
	listed, err := many(answer)
	if err != nil {
		return "", err
	}
	slices.SortStableFunc(listed, func(a, b object) int { return cmp.Compare(number(b["position"]), number(a["position"])) })
	items := []any{}
	for _, role := range listed {
		var color any
		if shade := int64(number(role["color"])); shade != 0 {
			color = fmt.Sprintf("#%06x", shade)
		}
		items = append(items, object{"id": role["id"], "name": role["name"], "color": color, "position": or(role["position"], 0),
			"mentionable": or(role["mentionable"], false), "managed": or(role["managed"], false), "member_count": role["member_count"],
			"hoist": or(role["hoist"], false)})
	}
	return listing("roles", items), nil
}

func memberOf(ctx context.Context, cfg *config.Config, a arguments) (string, error) {
	answer, err := request(ctx, cfg, http.MethodGet, "/guilds/"+a.id("guild_id")+"/members/"+a.id("user_id"), nil, nil, callLimit)
	if err != nil {
		return "", err
	}
	found, err := one(answer)
	if err != nil {
		return "", err
	}
	return tools.JSON(member(found, true)), nil
}

func search(ctx context.Context, cfg *config.Config, a arguments) (string, error) {
	answer, err := request(ctx, cfg, http.MethodGet, "/guilds/"+a.id("guild_id")+"/members/search",
		url.Values{"query": {a.text("query")}, "limit": {a.limit(20)}}, nil, callLimit)
	if err != nil {
		return "", err
	}
	listed, err := many(answer)
	if err != nil {
		return "", err
	}
	items := []any{}
	for _, each := range listed {
		items = append(items, member(each, false))
	}
	return listing("members", items), nil
}

func messages(ctx context.Context, cfg *config.Config, a arguments) (string, error) {
	query := url.Values{"limit": {a.limit(50)}}
	for _, edge := range []string{"before", "after"} {
		if at := a.text(edge); at != "" {
			query.Set(edge, at)
		}
	}
	answer, err := request(ctx, cfg, http.MethodGet, "/channels/"+a.id("channel_id")+"/messages", query, nil, callLimit)
	if err != nil {
		return "", err
	}
	listed, err := many(answer)
	if err != nil {
		return "", err
	}
	items := []any{}
	for _, each := range listed {
		items = append(items, message(each))
	}
	return listing("messages", items), nil
}

// pins returns pinned messages in a channel with content truncated to 200 runes.
func pins(ctx context.Context, cfg *config.Config, a arguments) (string, error) {
	answer, err := request(ctx, cfg, http.MethodGet, "/channels/"+a.id("channel_id")+"/pins", nil, nil, callLimit)
	if err != nil {
		return "", err
	}
	listed, err := many(answer)
	if err != nil {
		return "", err
	}
	items := []any{}
	for _, each := range listed {
		content, _ := each["content"].(string)
		if cut := []rune(content); len(cut) > 200 {
			content = string(cut[:200])
		}
		author, _ := each["author"].(object)
		items = append(items, object{"id": each["id"], "content": content, "author": author["username"], "timestamp": each["timestamp"]})
	}
	return listing("pinned_messages", items), nil
}

// thread creates a public thread in a channel or under an existing message.
func thread(ctx context.Context, cfg *config.Config, a arguments) (string, error) {
	archive := 1440
	if given, ok := a["auto_archive_duration"].(float64); ok && slices.Contains([]int{60, 1440, 4320, 10080}, int(given)) {
		archive = int(given)
	}
	body := object{"name": a.text("name"), "auto_archive_duration": archive}
	path := "/channels/" + a.id("channel_id") + "/threads"
	if a.text("message_id") != "" {
		path = "/channels/" + a.id("channel_id") + "/messages/" + a.id("message_id") + "/threads"
	} else {
		body["type"] = 11
	}
	answer, err := request(ctx, cfg, http.MethodPost, path, nil, body, callLimit)
	if err != nil {
		return "", err
	}
	made, err := one(answer)
	if err != nil {
		return "", err
	}
	return tools.JSON(object{"success": true, "thread_id": made["id"], "name": made["name"]}), nil
}

// kept returns the cache file path for detected bot intent capabilities.
func kept(cfg *config.Config) string {
	return filepath.Join(gateway.Folder(cfg, discordconfig.Name), "capabilities.json")
}

// mark returns a short hash prefix identifying a bot token without exposing it.
func mark(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])[:16]
}

// remembered stores cached bot capabilities with a Unix timestamp.
type remembered struct {
	Sight sight   `json:"caps"`
	At    float64 `json:"ts"`
}

func read(path string) map[string]remembered {
	held := map[string]remembered{}
	if data, err := os.ReadFile(path); err == nil {
		json.Unmarshal(data, &held)
	}
	return held
}

// detect queries Discord for the bot application's enabled privileged intents.
func detect(ctx context.Context, cfg *config.Config) (sight, error) {
	answer, err := request(ctx, cfg, http.MethodGet, "/applications/@me", nil, nil, detectLimit)
	if err != nil {
		return sight{}, err
	}
	app, err := one(answer)
	if err != nil {
		return sight{}, err
	}
	flags := int64(number(app["flags"]))
	return sight{Members: flags&seesMembers != 0, Content: flags&seesContent != 0, Detected: true}, nil
}

// sight returns cached bot intent capabilities, triggering a background refresh if stale or missing.
func (r *registrant) sight(cfg *config.Config) sight {
	token := strings.TrimSpace(cfg.GetString(discordconfig.Token))
	if token == "" {
		// Without a bot token there is no application to ask Discord about, and the tools are not offered.
		return sight{Members: true, Content: true}
	}
	key := mark(token)
	r.mu.Lock()
	defer r.mu.Unlock()
	if known, ok := r.seen[key]; ok {
		return known
	}
	path := kept(cfg)
	if held, ok := read(path)[key]; ok && held.Sight.Detected && time.Since(time.Unix(int64(held.At), 0)) < detectedFor {
		r.seen[key] = held.Sight
		return held.Sight
	}
	everything := sight{Members: true, Content: true}
	if !r.asking[key] {
		r.asking[key] = true
		go func() {
			found, err := detect(context.Background(), cfg)
			r.mu.Lock()
			defer r.mu.Unlock()
			delete(r.asking, key)
			if err != nil {
				// Keep all actions enabled so Discord reports missing permissions at call time.
				log.Info().Str("profile", cfg.Profile()).Err(err).
					Msg("Could not detect Discord bot intents, offering all configured tool actions")
				r.seen[key] = everything
				return
			}
			r.seen[key] = found
			held := read(path)
			held[key] = remembered{Sight: found, At: float64(time.Now().Unix())}
			data, _ := json.Marshal(held)
			if os.MkdirAll(filepath.Dir(path), 0o700) == nil {
				staged := path + ".tmp"
				if os.WriteFile(staged, data, 0o600) == nil {
					os.Rename(staged, path)
				}
			}
		}()
	}
	return everything
}

// allowed returns the trimmed ServerActions list from cfg.
func allowed(cfg *config.Config) []string {
	var named []string
	for _, each := range cfg.GetStringSlice(discordconfig.ServerActions) {
		if each = strings.TrimSpace(each); each != "" {
			named = append(named, each)
		}
	}
	return named
}

// Configured returns the names of the Discord tools the profile's Discord settings offer: a bot token, a Server tools level that
// includes the tool, and at least one of its actions allowed. The bot's intents are not consulted, so a tool missing an intent still
// counts and Discord reports the missing permission when it is called.
func Configured(cfg *config.Config) []string {
	if cfg == nil || strings.TrimSpace(cfg.GetString(discordconfig.Token)) == "" {
		return nil
	}
	var out []string
	everything := sight{Members: true, Content: true}
	if len(offering(cfg, true, everything)) > 0 {
		out = append(out, chatTool)
	}
	if len(offering(cfg, false, everything)) > 0 {
		out = append(out, manageTool)
	}
	return out
}

// offers returns the actions enabled by the profile and supported by the bot's intents.
func (r *registrant) offers(cfg *config.Config, chat bool, seen sight) []action {
	return offering(cfg, chat, seen)
}

// offering returns the actions of the chat or server management tool enabled by the profile and supported by the intents seen.
func offering(cfg *config.Config, chat bool, seen sight) []action {
	level := cfg.GetString(discordconfig.ServerTools)
	if level != discordconfig.ToolsChat && level != discordconfig.ToolsManage || !chat && level != discordconfig.ToolsManage {
		return nil
	}
	only := allowed(cfg)
	var out []action
	for _, each := range actions() {
		if each.chat == chat && (seen.Members || !each.members) && slices.Contains(only, each.name) {
			out = append(out, each)
		}
	}
	return out
}

// purpose returns the chat tool's description and usage guidance, or the server management tool's when chat is false.
func purpose(chat bool) (string, string) {
	if chat {
		return "Read and participate in a Discord server.", "Use the channel_id from the current conversation context. Use search_members to " +
			"look up user IDs by name prefix."
	}
	return "Manage a Discord server via the REST API.", "Call list_guilds first to discover guild_ids, then list_channels for channel_ids. " +
		"Runtime errors will tell you if the bot lacks a specific per-guild permission (e.g. MANAGE_ROLES for add_role)."
}

// schema builds the JSON Schema for a Discord tool from its offered actions.
func schema(offered []action, seen sight, chat bool) map[string]any {
	names := make([]string, len(offered))
	lines := make([]string, len(offered))
	var blind []string
	for i, each := range offered {
		names[i] = each.name
		lines[i] = "  " + each.name + "(" + strings.Join(each.needs, ", ") + ")  — " + each.about
		if each.name == "fetch_messages" || each.name == "list_pins" {
			blind = append(blind, each.name)
		}
	}
	opening, guide := purpose(chat)
	description := opening + "\n\nAvailable actions:\n" + strings.Join(lines, "\n") + "\n\n" + guide
	if len(blind) > 0 && seen.Detected && !seen.Content {
		description += "\n\nNOTE: Bot does NOT have the MESSAGE_CONTENT privileged intent. " + strings.Join(blind, " and ") + " will return " +
			"message metadata (author, timestamps, attachments, reactions, pin state) but `content` will be empty for messages not sent " +
			"as a direct mention to the bot or in DMs. Enable the intent in the Discord Developer Portal to see all content."
	}
	text := func(about string) map[string]any { return tools.Property("string", about) }
	return tools.Schema(description, []string{"action"}, map[string]any{
		"action":   map[string]any{"type": "string", "enum": names},
		"guild_id": text("Discord server (guild) ID."), "channel_id": text("Discord channel ID."), "user_id": text("Discord user ID."),
		"role_id": text("Discord role ID."), "message_id": text("Discord message ID."),
		"query": text("Member name prefix to search for (search_members)."), "name": text("New thread name (create_thread)."),
		"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 100,
			"description": "Max results (default 50). Applies to fetch_messages, search_members."},
		"before": text("Snowflake ID for reverse pagination (fetch_messages)."),
		"after":  text("Snowflake ID for forward pagination (fetch_messages)."),
		"auto_archive_duration": map[string]any{"type": "integer", "enum": []int{60, 1440, 4320, 10080},
			"description": "Thread archive duration in minutes (create_thread, default 1440)."},
	})
}

// failed formats an error JSON response for the model.
func failed(said string, extra object) string {
	out := object{"error": said}
	for name, value := range extra {
		out[name] = value
	}
	return tools.JSON(out)
}

// run returns the tool handler for either the chat or admin Discord tool.
func (r *registrant) run(chat bool) tools.Handler {
	return func(ctx context.Context, call *tools.Call) string {
		cfg := call.Env.Config
		if strings.TrimSpace(cfg.GetString(discordconfig.Token)) == "" {
			return failed("Discord bot token is missing.", nil)
		}
		a := arguments(call.Args)
		wanted := a.text("action")
		var own []string
		var found *action
		all := actions()
		for i, each := range all {
			if each.chat != chat {
				continue
			}
			own = append(own, each.name)
			if each.name == wanted {
				found = &all[i]
			}
		}
		if found == nil {
			return failed("Unknown action: "+wanted, object{"available_actions": own})
		}
		if only := allowed(cfg); !slices.Contains(only, wanted) {
			said := fmt.Sprintf("Action %q is not in Allowed actions in the Discord settings.", wanted)
			if len(only) > 0 {
				said += " Allowed: " + strings.Join(only, ", ")
			}
			return failed(said, nil)
		}
		var missing []string
		for _, name := range found.needs {
			if a.text(name) == "" {
				missing = append(missing, name)
			}
		}
		if len(missing) > 0 {
			return failed(fmt.Sprintf("Missing required parameters for %q: %s", wanted, strings.Join(missing, ", ")), nil)
		}
		// Validate snowflake IDs so parameters cannot inject path traversal segments.
		ids := snowflake()
		for _, name := range []string{"guild_id", "channel_id", "user_id", "role_id", "message_id", "before", "after"} {
			if value := a.text(name); value != "" && !ids.MatchString(value) {
				return failed(fmt.Sprintf("%s must be a numeric Discord ID, got %q", name, value), nil)
			}
		}
		// Require interactive user approval for mutating actions when an approval callback is available.
		if found.asks != "" && call.Env.Approve != nil {
			if err := call.Env.Approve(ctx, "Allow the agent to "+written(found.asks, a, false)+"?", found.risk); err != nil {
				call.Display = "Cancelled by user."
				return failed(fmt.Sprintf("The user declined %q. It was not run. Do not retry without their permission.", wanted), nil)
			}
		}
		call.Starting(ctx)
		out, err := found.run(ctx, cfg, a)
		if err == nil {
			return out
		}
		if refused, answered := errors.AsType[*refusal](err); answered {
			if refused.Status == http.StatusForbidden {
				said := "Discord API 403 (forbidden) on " + strconv.Quote(wanted) + "."
				if found.forbidden != "" {
					said += " " + found.forbidden
				}
				return failed(said+" (Raw: "+refused.Body+")", nil)
			}
			return failed(refused.Error(), nil)
		}
		return failed("Unexpected error: "+err.Error(), nil)
	}
}

// offered reports whether the tool should be enabled in env (requires a bot token, enabled server tools, and non-other-platform session).
func (r *registrant) offered(chat bool) func(env *tools.Env) bool {
	return func(env *tools.Env) bool {
		if env == nil || env.Config == nil || strings.TrimSpace(env.Config.GetString(discordconfig.Token)) == "" {
			return false
		}
		if env.Platform != "" && !strings.EqualFold(env.Platform, discordconfig.Name) {
			if _, app := r.apps.Platform(env.Config, env.Platform); app {
				return false
			}
		}
		return len(r.offers(env.Config, chat, sight{Members: true, Content: true})) > 0
	}
}

func (r *registrant) Tools() []tools.Def {
	def := func(name, title, about string, chat bool) tools.Def {
		var own []action
		var risks []string
		for _, each := range actions() {
			if each.chat == chat {
				own = append(own, each)
				if each.risk != "" && !slices.Contains(risks, each.risk) {
					risks = append(risks, each.risk)
				}
			}
		}
		return tools.Def{Name: name, Toolset: name, Title: title, About: about, Group: "Discord", Icon: tools.IconServer, Subject: "action",
			Risks: risks, Schema: schema(own, sight{}, chat), Returns: discordReturns(),
			// Expose only allowed actions supported by the bot's intents, adding a note if message content is restricted.
			Dynamic: func(env *tools.Env) map[string]any {
				if env == nil || env.Config == nil {
					return nil
				}
				seen := r.sight(env.Config)
				offered := r.offers(env.Config, chat, seen)
				if len(offered) == 0 {
					return nil
				}
				return schema(offered, seen, chat)
			},
			Handler: r.run(chat), Check: r.offered(chat), Unfocused: true,
			// Mutating actions wait for the user to allow them, so the handler reports when each action starts.
			Starts: true,
			// Treat user-generated Discord content as untrusted data.
			Untrusted: true,
			Lacks: func(*tools.Env) string {
				return "Requires a Discord bot token and Server tools enabled in Discord settings."
			}}
	}
	return []tools.Def{
		def(chatTool, "Discord", "Read messages, find members, and start threads on Discord", true),
		def(manageTool, "Discord server", "Manage channels, roles, pins, and members on a Discord server", false),
	}
}

// discordReturns is the shape the Discord tools' results share: a list under the noun of what was listed with its count, the server,
// channel or member Discord returned, the channels grouped by category, or what a change did. Discord's own values keep the types
// Discord sent them in.
func discordReturns() map[string]any {
	sent := func(description string) map[string]any { return map[string]any{"description": description} }
	flag := func(description string) map[string]any { return tools.Property("boolean", description) }
	items := func(description string) map[string]any {
		return map[string]any{"type": "array", "items": map[string]any{"type": "object"}, "description": description}
	}
	return tools.Returned("", nil, map[string]any{
		"guilds": items("Servers the bot is in, each with id, name, icon, owner and permissions."),
		"roles": map[string]any{"type": "array", "description": "Roles of the server from highest to lowest, each with id, name, color, " +
			"position, mentionable, managed, member_count and hoist, or for a member the IDs of its roles."},
		"members":         items("Members found, each with user_id, username, display_name, nickname, bot and roles."),
		"messages":        items("Messages read, each with id, content, author, timestamp, edited_timestamp, attachments, reactions and pinned."),
		"pinned_messages": items("Pinned messages, in the shape of messages."),
		"count":           tools.Property("integer", "Number of items listed."),
		"channel_groups": map[string]any{"type": "array", "description": "Channels grouped by category, the ones in no category first.",
			"items": tools.Returned("", []string{"category", "channels"}, map[string]any{
				"category": map[string]any{"type": []any{"object", "null"}, "description": "The category, with id and name, or null."},
				"channels": items("Its channels, each with id, name, type, position, topic and nsfw."),
			})},
		"total_channels":             tools.Property("integer", "Channels in all."),
		"id":                         sent("ID of the server or channel."),
		"name":                       sent("Its name, or the name of a thread made."),
		"description":                sent("Description of the server."),
		"icon":                       sent("Icon hash of the server."),
		"owner_id":                   sent("Owner of the server."),
		"member_count":               sent("Approximate number of members."),
		"online_count":               sent("Approximate number of members online."),
		"features":                   items("Features of the server."),
		"premium_tier":               sent("Boost tier of the server."),
		"premium_subscription_count": sent("Number of boosts."),
		"verification_level":         sent("Verification level of the server."),
		"type":                       tools.Property("string", "Kind of channel."),
		"guild_id":                   sent("Server of the channel."),
		"topic":                      sent("Topic of the channel."),
		"nsfw":                       flag("True for an age-restricted channel."),
		"position":                   sent("Position of the channel."),
		"parent_id":                  sent("Category of the channel."),
		"rate_limit_per_user":        sent("Seconds a member waits between messages."),
		"last_message_id":            sent("Latest message of the channel."),
		"user_id":                    sent("ID of the member."),
		"username":                   sent("User name of the member."),
		"display_name":               sent("Display name of the member."),
		"nickname":                   sent("Nickname of the member on the server."),
		"bot":                        flag("True when the member is a bot."),
		"avatar":                     sent("Avatar hash of the member."),
		"joined_at":                  sent("When the member joined."),
		"premium_since":              sent("Since when the member boosts the server."),
		"success":                    flag("True when the change was made."),
		"message":                    tools.Property("string", "What the change did."),
		"thread_id":                  sent("ID of the thread made."),
		"error":                      tools.Property("string", "Why the action was not done."),
	})
}

// Groups links the Discord tools group to the Discord settings section.
func (r *registrant) Groups() []tools.Group {
	return []tools.Group{{Title: "Discord", Sections: []string{discordconfig.Key}}}
}
