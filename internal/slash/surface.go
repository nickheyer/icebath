package slash

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/surface"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Clients returns the client kinds the command is for, or nil when it is for every kind. They are the kinds the setting the command
// edits applies to, so a command that changes how a terminal draws is offered where that setting exists and nowhere else.
func (c Command) Clients(cfg *config.Config) []string {
	key := c.Setting
	if key == "" && c.UiAction != nil && c.UiAction.Kind == UiActionOpenSetting {
		key = c.UiAction.Target
	}
	if key == "" || cfg == nil {
		return nil
	}
	section, setting, ok := cfg.Setting(key)
	if !ok {
		return nil
	}
	return config.EffectiveClients(section, setting)
}

// Refusal is the one rule for who gets a command. It says in a sentence why the command is not offered to client in folder, or returns
// "" when it is. Listing, completion, help, startup tips and running a command all ask it, so a client is never shown a command it
// cannot run and never runs one it was not shown.
//
// A command is offered when every one of these holds:
//   - the folder is inside the project the command belongs to, when it belongs to one,
//   - the surface is not one the command is turned off on,
//   - the surface is icebath's own when the command is LocalOnly, and when the surface is not and the command has a ChatGate, the
//     surface has a chat for the command to act on and the ChatGate setting is on,
//   - the client is of a kind the setting the command edits applies to (Clients),
//   - the client declared every client feature the command needs (Needs).
//
// The last two are skipped for a caller that names no surface, which asks about no client in particular and gets the whole catalog.
func (c Command) Refusal(cfg *config.Config, client surface.Client, folder string) string {
	name := "/" + c.Name
	if !c.Of(folder) {
		return name + " is not available in this folder."
	}
	if surface.Among(c.Off, client.Surface) {
		return name + " is turned off in this app."
	}
	if !surface.IsLocal(client.Surface) {
		if c.LocalOnly {
			return name + " is not available here. It works in an icebath client and on the command line."
		}
		// Away from icebath's own surfaces a gated command acts on the chat it was sent from, which a surface with no chat thread, such
		// as a code editor or a webhook, does not have: offered there, it could only fail.
		if c.ChatGate != "" && surface.IsNonMessaging(client.Surface) {
			return name + " works in an icebath client, on the command line and in chat apps."
		}
		if c.ChatGate != "" && (cfg == nil || !cfg.GetBool(c.ChatGate)) {
			return name + " is turned off for chat apps."
		}
	}
	if client.Unnamed() {
		return ""
	}
	if kinds := c.Clients(cfg); len(kinds) > 0 && !slices.Contains(kinds, client.Of()) {
		said := make([]string, len(kinds))
		for i, kind := range kinds {
			said[i] = surface.Said(kind)
		}
		return name + " works only in " + strs.Or(said) + "."
	}
	if at := slices.IndexFunc(c.Needs, func(feature string) bool { return !client.Has(feature) }); at >= 0 {
		return name + " is done by the client itself, and this client does not offer it."
	}
	return ""
}

// Visible reports whether the command is offered to client in folder (Refusal).
func (c Command) Visible(cfg *config.Config, client surface.Client, folder string) bool {
	return c.Refusal(cfg, client, folder) == ""
}

// Offered returns the commands of cfg that are offered to client in folder, in registry order.
func (r *Registry) Offered(cfg *config.Config, client surface.Client, folder string) []Command {
	return slices.DeleteFunc(r.Commands(cfg), func(c Command) bool { return !c.Visible(cfg, client, folder) })
}
