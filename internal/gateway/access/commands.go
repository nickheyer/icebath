package access

import (
	"cmp"
	"slices"
	"strings"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/config"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// whoami reports the sender's app identity and allowed commands.
const whoami = "whoami"

// approve and deny answer a pending prompt. Holding approve grants deny.
const (
	approve = "approve"
	deny    = "deny"
)

// refusalShown bounds the commands a refusal lists, so a long allowlist never floods the chat; /whoami lists them all.
const refusalShown = 12

// floor lists the commands every allowed sender can run when commands are restricted, in addition to profile-configured commands.
var floor = []string{"help", whoami}

// Always reports whether every admitted sender can run the command whatever the command restrictions of the chat name.
func Always(command string) bool {
	return slices.Contains(floor, strings.ToLower(command))
}

// Answered returns slash commands handled directly by the access engine without forwarding.
func Answered() []slash.Command {
	return []slash.Command{{Name: whoami, Help: "Show your chat app identity and the commands you can run here"}}
}

// command parses a leading slash command in lowercase without its leading slash or @bot suffix.
// Returns empty for non-command text such as a file path.
func commanded(text string) string {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "/") {
		return ""
	}
	fields := strings.Fields(text[1:])
	if len(fields) == 0 {
		return ""
	}
	word, _, _ := strings.Cut(strings.ToLower(fields[0]), "@")
	odd := func(r rune) bool { return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '-' }
	if word == "" || strings.ContainsFunc(word, odd) {
		return ""
	}
	return word
}

// commands resolves command restrictions for the chat context: whether commands are restricted, whether the sender can run all
// commands, and which commands non-admins can run besides /help and /whoami.
// Commands become restricted when the admin list is non-empty; approvers can always run all commands.
// Direct chats without an explicit list fall back to the group chat command list. Whoever may run approve may also run deny, since
// whoever may approve a pending prompt may also refuse it.
func (p policy) commands(who names, several bool) (limited, all bool, allowed []string) {
	admins, commands := accessconfig.CommandAdmins, accessconfig.UserCommands
	if several {
		admins, commands = accessconfig.GroupCommandAdmins, accessconfig.GroupUserCommands
	}
	listed := p.list(admins)
	if len(listed) == 0 {
		return false, true, nil
	}
	allowed = bare(p.list(commands))
	if !several && len(allowed) == 0 {
		allowed = bare(p.list(accessconfig.GroupUserCommands))
	}
	if slices.Contains(allowed, approve) && !slices.Contains(allowed, deny) {
		allowed = append(allowed, deny)
		slices.Sort(allowed)
	}
	return true, p.approver(who) || len(who) > 0 && who.listed(listed), allowed
}

// configured parses command names from settings into lowercase without leading slashes, deduplicated in order.
func bare(entries []string) []string {
	var out []string
	for _, entry := range entries {
		if name := strings.ToLower(strings.TrimLeft(strings.TrimSpace(entry), "/")); name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// base returns the commands available to all allowed senders when restricted, followed by configured commands, deduplicated.
func permitted(allowed []string) []string {
	var out []string
	for _, name := range slices.Concat(floor, allowed) {
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// Commanding reports, without recording anything, whether the sender of request may run command under the chat's command
// restrictions, whether they are an admin there (a command admin of the chat's kind, or an access approver), who may run every
// command and answer prompts raised for others, and whether commands are restricted in the chat at all. Holding approve also lets a
// sender run deny.
func (a *Access) Commanding(cfg *config.Config, request Request, command string) (may, admin, limited bool) {
	app := normal(request.Platform)
	if app == "" || !config.Named(app) {
		return false, false, true
	}
	p := policy{cfg: cfg, app: app, view: cfg.View(gatewayconfig.Platform(app))}
	who := known(append([]string{request.User}, request.Aliases...)...)
	limited, all, allowed := p.commands(who, request.Kind == Group || request.Kind == Channel)
	admin = limited && all || p.approver(who)
	command = strings.ToLower(strings.TrimLeft(strings.TrimSpace(command), "/"))
	may = !limited || all || slices.Contains(floor, command) || slices.Contains(allowed, command)
	return may, admin, limited
}

// Allowed returns the commands the sender of request may run under the chat's command restrictions, /help and /whoami first, or nil
// when commands are not restricted there or the sender may run every command: the list a message from them carries
// (Decision.Commands). A chat app that is not named runs nothing but /help and /whoami.
func (a *Access) Allowed(cfg *config.Config, request Request) []string {
	app := normal(request.Platform)
	if app == "" || !config.Named(app) {
		return permitted(nil)
	}
	p := policy{cfg: cfg, app: app, view: cfg.View(gatewayconfig.Platform(app))}
	who := known(append([]string{request.User}, request.Aliases...)...)
	limited, all, allowed := p.commands(who, request.Kind == Group || request.Kind == Channel)
	if !limited || all {
		return nil
	}
	return permitted(allowed)
}

// call resolves the registered command a typed command calls and the argument after it, false when the registry is not handed over
// or knows no such command (or the command is off for the profile).
func (a *Access) call(cfg *config.Config, command, text string) (slash.Command, string, bool) {
	a.mu.Lock()
	registry := a.commands
	a.mu.Unlock()
	if registry == nil {
		return slash.Command{}, "", false
	}
	text, argument := strings.TrimSpace(text), ""
	if at := strings.IndexFunc(text, unicode.IsSpace); at >= 0 {
		argument = strings.TrimSpace(text[at:])
	}
	return registry.Command(cfg, strings.TrimSpace("/"+command+" "+argument))
}

// permits reports whether a sender limited to the allowed names may make the call text makes with the typed command, and how a
// refusal names that call. /help and /whoami are always permitted. A form of a registered command needs the form's own name and is
// named by its usage; the rest of the command needs the command's name or one of its aliases. A command the registry does not know
// needs its typed name.
func (a *Access) permits(cfg *config.Config, command, text string, allowed []string) (string, bool) {
	if slices.Contains(floor, command) {
		return "/" + command, true
	}
	known, argument, ok := a.call(cfg, command, text)
	if !ok {
		return "/" + command, slices.Contains(allowed, command)
	}
	if form, ok := known.Form(argument); ok {
		return "/" + known.Name + " " + form.Usage, known.Permitted(argument, allowed)
	}
	return "/" + command, slices.Contains(floor, known.Name) || known.Permitted(argument, allowed)
}

// runnable lists the commands a sender limited to the allowed names can run, /help and /whoami first, each with its slash.
func runnable(allowed []string) []string {
	out := permitted(allowed)
	for i, name := range out {
		out[i] = "/" + name
	}
	return out
}

// identity formats the /whoami reply with the sender's app ID, aliases, chat context, allowed commands, and approver status.
func (a *Access) identity(p policy, request Request, several, limited, all bool, allowed []string) string {
	where := "a direct chat with the bot"
	if several {
		where = "a group chat"
	}
	lines := []string{"You are " + cmp.Or(strings.TrimSpace(request.User), "an unnamed user") + " on " + a.Title(p.cfg, p.app) +
		", writing in " + where + "."}
	if aliases := strs.Unique(request.Aliases); len(aliases) > 0 {
		lines = append(lines, "The app also lists you as "+strs.And(aliases)+".")
	}
	switch {
	case !limited:
		lines = append(lines, "You can run all commands here.")
	case all:
		lines = append(lines, "You can run all commands here (command admin).")
	default:
		lines = append(lines, "You can run "+strs.And(runnable(allowed))+" here.")
	}
	if p.approver(known(append([]string{request.User}, request.Aliases...)...)) {
		lines = append(lines, "You can approve others with /pairing in a direct chat with the bot.")
	}
	return strings.Join(lines, "\n")
}

// refusal formats the error message when a sender lacks permission to make a call, shown as permits names it. It lists at most
// refusalShown commands and points to /whoami for the rest.
func refusal(shown string, allowed []string) string {
	can := runnable(allowed)
	if len(can) <= refusalShown {
		return "Only command admins can run " + shown + " here. You can run " + strs.And(can) + "."
	}
	return "Only command admins can run " + shown + " here. You can run " + strings.Join(can[:refusalShown], ", ") +
		" and more. Use /whoami for the full list."
}
