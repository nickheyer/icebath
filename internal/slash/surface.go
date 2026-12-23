package slash

import (
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/surface"
)

// Refuses is the one rule for who gets a command. It says in a sentence why the command is not offered to caller in folder, or returns
// "" when it is. Listing, completion, help, the tips a chat hears and running a command all ask it, so a caller is never shown a
// command it cannot run and never runs one it was not shown.
//
// A command is offered when every one of these holds:
//   - the folder is inside the project the command belongs to, when it belongs to one,
//   - the surface is not one the command is turned off on,
//   - the surface is icebath's own when the command is LocalOnly, and when the surface is not and the command has a ChatGate, the
//     surface has a chat for the command to act on and the ChatGate setting is on,
//   - the command admits the kind of caller, and the connection is what its rules for the whole command ask for (Command.Kept),
//   - the client declared every client feature the command needs (Needs).
//
// The last is skipped for a caller that names no surface, which asks about no client in particular and is told about every one.
func (c Command) Refuses(cfg *config.Config, caller Caller, folder string) string {
	client := caller.Client
	name := "/" + c.Name
	if !c.Of(folder) {
		return name + " is not available in this folder."
	}
	if surface.Among(c.Off, client.Surface) {
		return name + " is turned off in this app."
	}
	if !surface.IsLocal(client.Surface) {
		if c.LocalOnly {
			return name + " is not available here. It works in an icebath client."
		}
		// Away from icebath's own surfaces a gated command acts on the chat it was sent from, which a surface with no chat thread, such
		// as a code editor or a webhook, does not have: offered there, it could only fail.
		if c.ChatGate != "" && surface.IsNonMessaging(client.Surface) {
			return name + " works in an icebath client and in chat apps."
		}
		if c.ChatGate != "" && (cfg == nil || !cfg.GetBool(c.ChatGate)) {
			return name + " is turned off for chat apps."
		}
	}
	if why := c.Kept(caller, ""); why != "" {
		return why
	}
	if client.Unnamed() {
		return ""
	}
	if at := slices.IndexFunc(c.Needs, func(feature string) bool { return !client.Has(feature) }); at >= 0 {
		return name + " needs a client that offers " + c.Needs[at] + ", and this client does not."
	}
	return ""
}

// RefusesCall says why caller may not send the command with argument in folder, or returns "": what Refuses says of the command, and
// else what its rules say of the verb the argument starts with (VerbOf). A runner asks it before the command does anything, such as
// claiming the session it runs in.
func (c Command) RefusesCall(cfg *config.Config, caller Caller, folder, argument string) string {
	if why := c.Refuses(cfg, caller, folder); why != "" {
		return why
	}
	if verb := VerbOf(argument); verb != "" {
		return c.Kept(caller, verb)
	}
	return ""
}

// Refusal is Refuses for a caller known by its client alone: the checks of its rules that need the connection are left to the run of
// the command, which reads it from the request.
func (c Command) Refusal(cfg *config.Config, client surface.Client, folder string) string {
	return c.Refuses(cfg, Caller{Client: client}, folder)
}

// Shown reports whether the command is offered to caller in folder (Refuses).
func (c Command) Shown(cfg *config.Config, caller Caller, folder string) bool {
	return c.Refuses(cfg, caller, folder) == ""
}

// Visible reports whether the command is offered to client in folder (Refusal).
func (c Command) Visible(cfg *config.Config, client surface.Client, folder string) bool {
	return c.Refusal(cfg, client, folder) == ""
}

// Offering returns the commands of cfg that are offered to caller in folder, in the order Commands gives them.
func (r *Registry) Offering(cfg *config.Config, caller Caller, folder string) []Command {
	return slices.DeleteFunc(r.Commands(cfg), func(c Command) bool { return !c.Shown(cfg, caller, folder) })
}

// Offered returns the commands of cfg that are offered to client in folder (Offering for a caller known by its client alone).
func (r *Registry) Offered(cfg *config.Config, client surface.Client, folder string) []Command {
	return r.Offering(cfg, Caller{Client: client}, folder)
}
