package access

import (
	"cmp"
	"slices"
	"strings"

	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// whoami reports the sender's app identity and allowed commands.
const whoami = "whoami"

// floor lists the commands every allowed sender can run when commands are restricted, in addition to profile-configured commands.
var floor = []string{"help", whoami}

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

// permissions resolves command restrictions for the chat context: whether commands are restricted, whether the sender can run all
// commands, and which commands non-admins can run besides /help and /whoami.
// Commands become restricted when the admin list is non-empty; approvers can always run all commands.
// Direct chats without an explicit list fall back to the group chat command list.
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

// runnable prefixes each command name with a slash for user-facing output.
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

// refusal formats the error message when a sender lacks permission to run a command.
func refusal(command string, allowed []string) string {
	return "Only command admins can run /" + command + " here. You can run " + strs.And(runnable(allowed)) + "."
}
