package tools

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	yuanbaoconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/yuanbao/config"
	yuanbao "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/yuanbao/gateway"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Toolset the tools belong to
const toolset = "yuanbao"

// How the model writes a name that calls a member
const mentionHint = "To @mention a user, you MUST use the format: space + @ + nickname + space (e.g. \" @Alice \")."

// How many stickers a search gives unless it says, and at most
const (
	searchDefault = 10
	searchMost    = 50
)

// What the id of a group's chat starts with, and what the model may write before the id of a chat with one person
const (
	groupPrefix  = "group:"
	directPrefix = "direct:"
)

const groupCodeAbout = "The unique group identifier (group_code)."

// What the tools ask of the host of the chat apps
type host interface {
	Connection(profile, name string) (gateway.Connection, error)
	Where(profile, session string) (string, gateway.Chat, bool)
	Lets(profile, name string, chat gateway.Chat, person gateway.Person) bool
	SayFrom(ctx context.Context, profile, name string, chat gateway.Chat, session, markdown string) (gateway.Sent, error)
}

type registrant struct {
	// The host of the chat apps, nil while there is none
	host func() host
}

func Register(registry *tools.Registry, apps *gateway.Registry) {
	registry.Register(registrant{host: func() host {
		if found := apps.Host(); found != nil {
			return found
		}
		return nil
	}})
}

// A call that failed in a way the model is told of, with what else helps it go on
type failure struct {
	said  string
	extra map[string]any
}

func (f *failure) Error() string { return f.said }

func failed(format string, args ...any) error { return &failure{said: fmt.Sprintf(format, args...)} }

// Runs a tool and gives its result as the model reads it: what it found, or that it failed and why
func (r registrant) run(do func(ctx context.Context, call *tools.Call) (map[string]any, error)) tools.Handler {
	return func(ctx context.Context, call *tools.Call) string {
		result, err := do(ctx, call)
		if err == nil {
			result["success"] = true
			return tools.JSON(result)
		}
		out := map[string]any{"success": false, "error": strs.Full(err.Error())}
		if told, ok := errors.AsType[*failure](err); ok {
			out["error"] = told.said
			for name, value := range told.extra {
				out[name] = value
			}
		}
		return tools.JSON(out)
	}
}

// The profile's connection to Yuanbao
func (r registrant) connection(call *tools.Call) (gateway.Connection, error) {
	host := r.host()
	if host == nil {
		return nil, failed("Yuanbao is not connected")
	}
	conn, err := host.Connection(call.Env.Config.Profile(), yuanbaoconfig.Name)
	if err != nil {
		return nil, failed("Yuanbao is not connected")
	}
	return conn, nil
}

// The profile's bot on Yuanbao
func (r registrant) bot(call *tools.Call) (yuanbao.Bot, error) {
	conn, err := r.connection(call)
	if err != nil {
		return nil, err
	}
	bot, ok := conn.(yuanbao.Bot)
	if !ok {
		return nil, failed("Yuanbao is not connected")
	}
	return bot, nil
}

// The chat on Yuanbao the session of the call talks to, empty for a session of another app or of none
func (r registrant) here(call *tools.Call) string {
	host := r.host()
	if host == nil {
		return ""
	}
	app, chat, ok := host.Where(call.Env.Config.Profile(), call.SessionID)
	if !ok || app != yuanbaoconfig.Name {
		return ""
	}
	return chat.ID
}

// The tools are offered in a session of Yuanbao, and in any session while the profile's bot is connected
func (r registrant) offered(env *tools.Env) bool {
	host := r.host()
	if env == nil || env.Config == nil || host == nil {
		return false
	}
	if strings.EqualFold(env.Platform, yuanbaoconfig.Name) {
		return true
	}
	_, err := host.Connection(env.Config.Profile(), yuanbaoconfig.Name)
	return err == nil
}

// An argument of the call as text
func text(call *tools.Call, name string) string {
	switch value := call.Args[name].(type) {
	case string:
		return strings.TrimSpace(value)
	case float64:
		return strconv.FormatFloat(value, 'f', -1, 64)
	}
	return ""
}

func (r registrant) Tools() []tools.Def {
	def := func(name, title, about, icon, subject string, effect tools.Effect, schema map[string]any,
		do func(ctx context.Context, call *tools.Call) (map[string]any, error)) tools.Def {
		return tools.Def{Name: name, Toolset: toolset, Title: title, About: about, Group: "Yuanbao", Icon: icon, Subject: subject, Schema: schema,
			Handler: r.run(do), Check: r.offered, Effect: effect, Unfocused: true,
			// What a group and its members are called is written by whoever is there, and is read as what they wrote
			Untrusted: name == "yb_query_group_info" || name == "yb_query_group_members",
			Lacks:     func(*tools.Env) string { return "It needs Yuanbao connected." }}
	}
	return []tools.Def{
		def("yb_query_group_info", "Yuanbao group", "Look up a group of Yuanbao", tools.IconFind, "group_code", tools.ReadOnly,
			tools.Schema("Query a group's name, owner and member count (a group is '派/Pai' in the app).", []string{"group_code"},
				map[string]any{"group_code": tools.Property("string", groupCodeAbout)}), r.group),
		def("yb_query_group_members", "Yuanbao members", "List or find the members of a group of Yuanbao", tools.IconFind, "name", tools.ReadOnly,
			tools.Schema("Query members of a group (called '派/Pai' in the app). Use this tool when you need to @mention someone, find a user "+
				"by name, list bots (including Yuanbao AI), or list all members. IMPORTANT: You MUST call this tool before @mentioning any "+
				"user, because you need the exact nickname to construct the @mention format.", []string{"group_code", "action"},
				map[string]any{
					"group_code": tools.Property("string", groupCodeAbout),
					"action": map[string]any{"type": "string", "enum": []string{"find", "list_bots", "list_all"},
						"description": "find — search a user by name (use when you need to @mention or look up someone); list_bots — list bots " +
							"and Yuanbao AI assistants; list_all — list all members."},
					"name": tools.Property("string", "User name to search (partial match, case-insensitive). Required for 'find'. Use the name "+
						"the user mentioned in the conversation."),
					"mention": tools.Property("boolean", "Set to true when you need to @mention/at someone in your reply. The response will "+
						"include the exact @mention format to use."),
				}), r.members),
		def("yb_send_dm", "Yuanbao message", "Write to a member of a group of Yuanbao alone", tools.IconWrite, "name", tools.Mutates,
			tools.Schema("Send a private message (DM / 私信) to a group member by name, with optional media. It looks the user up in the "+
				"group member list (or pass user_id if known). Use it when someone asks to privately message a user. Supports text, images, "+
				"and file attachments.", []string{},
				map[string]any{
					"group_code": tools.Property("string", "The group where the target user belongs. Extract from chat_id: "+
						"'group:328306697' → '328306697'. Required when user_id is not provided."),
					"name": tools.Property("string", "Target user's display name (partial match, case-insensitive). Required when user_id "+
						"is not provided."),
					"message": tools.Property("string", "The message text to send as a DM. Can be empty if only sending media."),
					"user_id": tools.Property("string", "Target user's account ID. If provided, skips the member lookup. Usually obtained "+
						"from a previous yb_query_group_members call."),
					"media_files": map[string]any{"type": "array",
						"description": "Optional list of media files to send along with the DM. Images (.jpg/.png/.gif/.webp/.bmp) are sent as " +
							"image messages; other files are sent as document attachments.",
						"items": map[string]any{"type": "object", "required": []string{"path"}, "properties": map[string]any{
							"path":     tools.Property("string", "Absolute local file path of the media to send."),
							"is_voice": tools.Property("boolean", "Whether this file is a voice message (default false)."),
						}}},
				}), r.direct),
		def("yb_search_sticker", "Yuanbao stickers", "Search the stickers of Yuanbao", tools.IconSearch, "query", tools.ReadOnly,
			tools.Schema("Search the built-in Yuanbao sticker (TIM face / 表情包) catalogue by keyword. Returns the top matching candidates "+
				"with sticker_id, name, and description. Use this BEFORE yb_send_sticker to discover the right sticker_id. Sticker = 贴纸 = "+
				"TIM face — NOT a message reaction. Prefer sending a sticker over bare Unicode emoji when reacting/expressing emotion.",
				[]string{}, map[string]any{
					"query": tools.Property("string", "Search keyword (Chinese or English, e.g. '666', '比心', 'cool', '吃瓜'). Empty string "+
						"returns the first N stickers."),
					"limit": tools.Property("integer", "Max number of candidates to return (default 10, max 50)."),
				}), r.search),
		def("yb_send_sticker", "Yuanbao sticker", "Send one of the stickers of Yuanbao", tools.IconWrite, "sticker", tools.Mutates,
			tools.Schema("Send a built-in sticker (TIMFaceElem / 贴纸表情) to the current Yuanbao chat. Call yb_search_sticker first if you "+
				"don't know the sticker_id/name. Sticker = 贴纸 = TIM face — NOT a message reaction. CRITICAL: Whenever the user asks you to "+
				"send a sticker / 贴纸 / 表情包, you MUST use this tool. DO NOT draw a PNG via execute_code / Pillow / matplotlib and then "+
				"send it as an image — that produces a fake 'sticker' image instead of a real TIM face and is the WRONG path. If no suitable "+
				"sticker_id is known, call yb_search_sticker first. When the recent thread shows users sending stickers, prefer matching "+
				"that tone by replying with a sticker instead of (or in addition to) text.", []string{}, map[string]any{
				"sticker": tools.Property("string", "Sticker name (e.g. '六六六', '比心', 'ok') or numeric sticker_id (e.g. '278'). Empty "+
					"string sends a random built-in sticker."),
				"chat_id": tools.Property("string", "Target chat. Defaults to the current session. Format: 'direct:{account_id}', "+
					"'group:{group_code}', or bare account_id."),
				"reply_to": tools.Property("string", "Optional ref_msg_id to quote-reply (group chat only)."),
			}), r.sticker),
	}
}

// Name, owner and member count of a group
func (r registrant) group(ctx context.Context, call *tools.Call) (map[string]any, error) {
	code := text(call, "group_code")
	if code == "" {
		return nil, failed("group_code is required")
	}
	bot, err := r.bot(call)
	if err != nil {
		return nil, err
	}
	info, err := bot.Group(ctx, code)
	if err != nil {
		return nil, err
	}
	return map[string]any{"group_code": code, "group_name": info.Name, "member_count": info.Members,
		"owner": map[string]any{"user_id": info.Owner, "nickname": info.OwnedBy}, "note": "The group is called \"派 (Pai)\" in the app."}, nil
}

// A member as the model is told of them
func shown(one yuanbao.Member) map[string]any {
	return map[string]any{"user_id": one.ID, "nickname": one.Name, "role": one.Kind}
}

// Members of a group: all of them, only the bots, or those whose name holds a word
func (r registrant) members(ctx context.Context, call *tools.Call) (map[string]any, error) {
	code, name := text(call, "group_code"), text(call, "name")
	if code == "" {
		return nil, failed("group_code is required")
	}
	bot, err := r.bot(call)
	if err != nil {
		return nil, err
	}
	all, err := bot.Members(ctx, code)
	if err != nil {
		return nil, err
	}
	if len(all) == 0 {
		return nil, failed("No members found in this group.")
	}
	listing := func(said string, listed []yuanbao.Member) map[string]any {
		rows := make([]any, len(listed))
		for i, one := range listed {
			rows[i] = shown(one)
		}
		out := map[string]any{"msg": said, "members": rows}
		if wanted, _ := call.Args["mention"].(bool); wanted {
			out["mention_hint"] = mentionHint
		}
		return out
	}
	switch action := strs.Filled(text(call, "action"), "list_all"); {
	case action == "list_bots":
		var bots []yuanbao.Member
		for _, one := range all {
			if one.Kind == "yuanbao_ai" || one.Kind == "bot" {
				bots = append(bots, one)
			}
		}
		if len(bots) == 0 {
			return nil, failed("No bots found in this group.")
		}
		return listing(fmt.Sprintf("Found %d bot(s).", len(bots)), bots), nil
	case action == "find" && name != "":
		var matched []yuanbao.Member
		for _, one := range all {
			if strings.Contains(strings.ToLower(one.Name), strings.ToLower(name)) {
				matched = append(matched, one)
			}
		}
		if len(matched) > 0 {
			return listing(fmt.Sprintf("Found %d member(s) matching %q.", len(matched), name), matched), nil
		}
		// Nobody is called so, which the model is told with everyone there is
		none := listing(fmt.Sprintf("No match for %q. All members listed below.", name), all)
		return nil, &failure{said: none["msg"].(string), extra: none}
	}
	return listing(fmt.Sprintf("Found %d member(s).", len(all)), all), nil
}

// The best stickers for a word, the first of them all for none
func (r registrant) search(_ context.Context, call *tools.Call) (map[string]any, error) {
	query := text(call, "query")
	limit := searchDefault
	switch given := call.Args["limit"].(type) {
	case float64:
		if given != 0 {
			limit = int(given)
		}
	case int:
		if given != 0 {
			limit = given
		}
	case string:
		if number, err := strconv.Atoi(strings.TrimSpace(given)); err == nil && number != 0 {
			limit = number
		}
	}
	limit = max(1, min(searchMost, limit))
	found := yuanbao.Stickers(query, limit)
	results := make([]any, len(found))
	for i, one := range found {
		results[i] = map[string]any{"sticker_id": one.ID, "name": one.Name, "description": one.About, "package_id": yuanbao.StickerPack}
	}
	return map[string]any{"query": query, "count": len(found), "results": results}, nil
}

// The chat an id the model wrote names: a group, or one person with or without the word for it before their id
func place(id string) gateway.Chat {
	if strings.HasPrefix(id, groupPrefix) {
		return gateway.Chat{ID: id, Kind: gateway.Group}
	}
	return gateway.Chat{ID: strings.TrimPrefix(id, directPrefix), Kind: gateway.Direct}
}

// Sends a sticker by its name or number, any one for none, to the chat of the session unless another is named
func (r registrant) sticker(ctx context.Context, call *tools.Call) (map[string]any, error) {
	target := strs.Filled(text(call, "chat_id"), r.here(call))
	if target == "" {
		return nil, failed("chat_id is required (no active yuanbao session detected)")
	}
	conn, err := r.connection(call)
	if err != nil {
		return nil, err
	}
	wanted := text(call, "sticker")
	one, ok := yuanbao.AnySticker(), true
	if wanted != "" {
		one, ok = yuanbao.StickerOf(wanted)
	}
	if !ok {
		return nil, failed("Sticker not found: %q. Use yb_search_sticker first to discover available stickers.", wanted)
	}
	chat := place(target)
	sticker := gateway.File{Kind: gateway.Sticker, ID: one.ID, Name: one.Name}
	sent, err := conn.Send(ctx, chat, gateway.Outgoing{Reply: text(call, "reply_to"), Files: []gateway.File{sticker}})
	if err != nil {
		return nil, err
	}
	return map[string]any{"chat_id": chat.ID, "sticker": map[string]any{"sticker_id": one.ID, "name": one.Name}, "message_id": sent.ID(),
		"note": "Sticker delivered to the chat. If you have additional text to say, reply now; otherwise end your turn without generating text."}, nil
}

// A file as a message names it for the chat: its path within quotes it holds none of, false for a path that holds them all
func named(path string) (string, bool) {
	for _, quote := range []string{`"`, "'", "`"} {
		if !strings.Contains(path, quote) && !strings.Contains(path, "\n") {
			return "MEDIA:" + quote + path + quote, true
		}
	}
	return "", false
}

// Sends a message, with files when the call names some, to one member of a group alone: the one found by name among the group's
// members, or the one whose id the call gives
func (r registrant) direct(ctx context.Context, call *tools.Call) (map[string]any, error) {
	// The group is the one the call names, otherwise the group of the session's chat
	code := text(call, "group_code")
	if here, grouped := strings.CutPrefix(r.here(call), groupPrefix); code == "" && grouped {
		code = here
	}
	message, _ := call.Args["message"].(string)
	if given, set := call.Args["message"]; set && given != nil {
		if _, isText := given.(string); !isText {
			return nil, failed("message must be text")
		}
	}
	var lines []string
	if files, _ := call.Args["media_files"].([]any); len(files) > 0 {
		for _, each := range files {
			var path string
			switch file := each.(type) {
			case map[string]any:
				path, _ = file["path"].(string)
			case []any:
				if len(file) > 0 {
					path, _ = file[0].(string)
				}
			}
			if path = strings.TrimSpace(path); path == "" {
				continue
			}
			line, ok := named(path)
			if !ok {
				return nil, failed("The path %q can't be sent: it holds every kind of quote.", path)
			}
			lines = append(lines, line)
		}
	}
	if strings.TrimSpace(message) == "" && len(lines) == 0 {
		return nil, failed("message or media_files is required")
	}
	bot, err := r.bot(call)
	if err != nil {
		return nil, err
	}
	name, user := text(call, "name"), text(call, "user_id")
	called := name
	if user == "" {
		if code == "" {
			return nil, failed("group_code is required when user_id is not provided")
		}
		if name == "" {
			return nil, failed("name is required when user_id is not provided")
		}
		all, err := bot.Members(ctx, code)
		if err != nil {
			return nil, err
		}
		var matched []yuanbao.Member
		for _, one := range all {
			if strings.Contains(strings.ToLower(one.Name), strings.ToLower(name)) {
				matched = append(matched, one)
			}
		}
		switch len(matched) {
		case 0:
			return nil, failed("No member matching %q found in group %s.", name, code)
		case 1:
			user, called = matched[0].ID, strs.Filled(matched[0].Name, name)
		default:
			candidates := make([]any, len(matched))
			for i, one := range matched {
				candidates[i] = map[string]any{"user_id": one.ID, "nickname": one.Name}
			}
			return nil, &failure{said: fmt.Sprintf("Multiple members match %q. Please specify which one.", name),
				extra: map[string]any{"candidates": candidates}}
		}
	}
	if user == "" {
		return nil, failed("Could not resolve user_id")
	}
	host, profile := r.host(), call.Env.Config.Profile()
	chat := gateway.Chat{ID: user, Kind: gateway.Direct, Scope: code}
	// The bot writes on its own only to someone the profile lets write to it
	if !host.Lets(profile, yuanbaoconfig.Name, chat, gateway.Person{ID: user, Name: called}) {
		return nil, failed("DM access denied for this user")
	}
	body := strings.TrimSpace(strings.Join(append([]string{strings.TrimSpace(message)}, lines...), "\n"))
	// The files are named as the session's commands see them, which the host reads out of a sandbox where they run in one
	sent, err := host.SayFrom(ctx, profile, yuanbaoconfig.Name, chat, call.SessionID, body)
	if err != nil {
		return nil, err
	}
	return map[string]any{"user_id": user, "nickname": called, "message_id": sent.ID(),
		"note": fmt.Sprintf("DM sent to %q successfully.", called)}, nil
}
