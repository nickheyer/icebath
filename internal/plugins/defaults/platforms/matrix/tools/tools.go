package tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	matrixconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/matrix/config"
	matrix "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/matrix/gateway"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// toolset groups the Matrix room management tools.
const toolset = "matrix"

type registrant struct {
	// Chat app registry whose host holds the live connections, nil before chat apps start.
	apps *gateway.Registry
}

// Register registers the Matrix room, invitation, presence and status tools, which act through the profile's live Matrix connection.
func Register(registry *tools.Registry, apps *gateway.Registry) {
	registry.Register(registrant{apps: apps})
}

// account returns the live Matrix connection of the call's profile.
func (r registrant) account(call *tools.Call) (matrix.Account, string) {
	found := r.apps.Host()
	if found == nil || call.Env == nil || call.Env.Config == nil {
		return nil, "Error: Matrix is not connected."
	}
	conn, err := found.Connection(call.Env.Config.Profile(), matrixconfig.Name)
	if err != nil {
		return nil, "Error: Matrix is not connected."
	}
	account, ok := conn.(matrix.Account)
	if !ok {
		return nil, "Error: Matrix is not connected."
	}
	return account, ""
}

// offered reports whether a Matrix homeserver is configured for env.
func offered(env *tools.Env) bool {
	return env != nil && env.Config != nil && strings.TrimSpace(env.Config.GetString(matrixconfig.Homeserver)) != ""
}

// text extracts a trimmed string argument.
func text(call *tools.Call, name string) string {
	value, _ := call.Args[name].(string)
	return strings.TrimSpace(value)
}

// names extracts a list of strings from an array or comma-separated argument.
func names(call *tools.Call, name string) []string {
	var out []string
	switch held := call.Args[name].(type) {
	case []any:
		for _, each := range held {
			if word, _ := each.(string); strings.TrimSpace(word) != "" {
				out = append(out, strings.TrimSpace(word))
			}
		}
	case string:
		for _, each := range strings.Split(held, ",") {
			if each = strings.TrimSpace(each); each != "" {
				out = append(out, each)
			}
		}
	}
	return out
}

// create creates a room.
func (r registrant) create(ctx context.Context, call *tools.Call) string {
	account, missing := r.account(call)
	if account == nil {
		return missing
	}
	direct, _ := call.Args["direct"].(bool)
	encrypted, _ := call.Args["encrypted"].(bool)
	room, err := account.CreateRoom(ctx, matrix.RoomSpec{Name: text(call, "name"), Topic: text(call, "topic"), Invite: names(call, "invite"),
		Direct: direct, Encrypted: encrypted})
	if err != nil {
		return "Error: " + strs.Full(err.Error())
	}
	return "Created room " + room + "."
}

// invite invites a user to a room.
func (r registrant) invite(ctx context.Context, call *tools.Call) string {
	room, user := text(call, "room_id"), text(call, "user_id")
	if room == "" || user == "" {
		return "Error: room_id and user_id are required."
	}
	account, missing := r.account(call)
	if account == nil {
		return missing
	}
	if err := account.Invite(ctx, room, user); err != nil {
		return "Error: " + strs.Full(err.Error())
	}
	return "Invited " + user + " to " + room + "."
}

// presence sets the bot's presence.
func (r registrant) presence(ctx context.Context, call *tools.Call) string {
	state := strs.Filled(text(call, "state"), "online")
	account, missing := r.account(call)
	if account == nil {
		return missing
	}
	if err := account.Presence(ctx, state, text(call, "status")); err != nil {
		return "Error: " + strs.Full(err.Error())
	}
	return "Presence set to " + state + "."
}

// status reports the Matrix connection state without secrets.
func (r registrant) status(ctx context.Context, call *tools.Call) string {
	account, missing := r.account(call)
	if account == nil {
		return missing
	}
	d := account.Diagnostics(ctx)
	yes := func(on bool) string {
		if on {
			return "yes"
		}
		return "no"
	}
	age := "never"
	if d.SyncAge > 0 {
		age = strs.Span(d.SyncAge) + " ago"
	}
	return strings.Join([]string{
		"Homeserver: " + d.Homeserver, "User: " + d.User,
		fmt.Sprintf("Access token set: %s  Password set: %s  Device known: %s", yes(d.TokenSet), yes(d.PasswordSet), yes(d.DeviceKnown)),
		fmt.Sprintf("Joined rooms: %d  Last sync: %s", d.Joined, age),
		fmt.Sprintf("Encryption: %s  Recovery key set: %s  Key store: %s", yes(d.Encrypted), yes(d.RecoveryKeySet), d.CryptoStore),
	}, "\n")
}

func (r registrant) Tools() []tools.Def {
	def := func(name, title, about, icon, subject string, effect tools.Effect, description string, required []string,
		properties map[string]any, handler tools.Handler) tools.Def {
		return tools.Def{Name: name, Toolset: toolset, Title: title, About: about, Group: "Matrix", Icon: icon, Subject: subject,
			Schema: tools.Schema(description, required, properties), Handler: handler, Check: offered, Effect: effect, Unfocused: true,
			Parallel: effect == tools.ReadOnly, Lacks: func(*tools.Env) string { return "Requires a configured Matrix account." }}
	}
	return []tools.Def{
		def("matrix_create_room", "Matrix room", "Create a Matrix room", tools.IconWrite, "name", tools.Mutates,
			"Create a Matrix room as the bot, optionally a direct chat, end-to-end encrypted, and with people invited.", nil,
			map[string]any{
				"name":      tools.Property("string", "Room name."),
				"topic":     tools.Property("string", "Room topic."),
				"invite":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Matrix IDs to invite, in @name:server format."},
				"direct":    map[string]any{"type": "boolean", "description": "Create a direct chat with the invitees.", "default": false},
				"encrypted": map[string]any{"type": "boolean", "description": "Turn on end-to-end encryption.", "default": false},
			}, r.create),
		def("matrix_invite", "Matrix invite", "Invite someone to a Matrix room", tools.IconWrite, "user_id", tools.Mutates,
			"Invite a Matrix user to a room the bot is in.", []string{"room_id", "user_id"}, map[string]any{
				"room_id": tools.Property("string", "Room ID, starting with !."),
				"user_id": tools.Property("string", "Matrix ID to invite, in @name:server format."),
			}, r.invite),
		def("matrix_presence", "Matrix presence", "Set the bot's Matrix presence", tools.IconEdit, "state", tools.Mutates,
			"Set the bot's Matrix presence and status message.", nil, map[string]any{
				"state":  map[string]any{"type": "string", "enum": []string{"online", "unavailable", "offline"}, "default": "online"},
				"status": tools.Property("string", "Status message shown beside the presence."),
			}, r.presence),
		def("matrix_status", "Matrix status", "Show the Matrix connection state", tools.IconRead, "", tools.ReadOnly,
			"Show the Matrix account, sync and encryption state, without secrets.", nil, map[string]any{}, r.status),
	}
}
