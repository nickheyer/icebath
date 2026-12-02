package access

import (
	"cmp"
	"slices"
	"strings"

	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The command that tells the sender who they are to the app and which commands they may run
const whoami = "whoami"

// Commands everyone let in may run where the commands are limited, besides those the profile lists
var floor = []string{"help", whoami}

// Commands the engine answers itself in the chat, which reach nothing else, each as what lists the commands of the chat tells of it
func Answered() []slash.Command {
	return []slash.Command{{Name: whoami, Help: "Show who you are to the chat app, and the commands you may run here"}}
}

// The command a message starts with, in lower case and without its slash and whatever names the bot after an at sign; empty for a message
// that is no command, such as one that starts with a path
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

// Who may run which commands where the message was written, as the app's settings for direct chats or for chats of several people say:
// whether the commands are limited there, whether the sender may run every one, and the commands everyone else may run besides /help and
// /whoami. The commands are limited once the list of the people who may run every one names someone, and an approver may always run
// every one. A direct chat whose own list of commands holds none goes by the list of chats of several people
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

// Names of commands as a list of the settings writes them, in lower case without their slash, each once and in order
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

// The commands everyone may run where the commands are limited, then those the profile lists, each by its name once
func permitted(allowed []string) []string {
	var out []string
	for _, name := range slices.Concat(floor, allowed) {
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// The same commands each with its slash, as the sender reads them
func runnable(allowed []string) []string {
	out := permitted(allowed)
	for i, name := range out {
		out[i] = "/" + name
	}
	return out
}

// What the sender of /whoami is told: the id the app knows them by with the other names it gave, where they write, the commands they may
// run there and whether they may let others in
func (a *Access) identity(p policy, request Request, several, limited, all bool, allowed []string) string {
	where := "a chat of your own with the bot"
	if several {
		where = "a chat of several people"
	}
	lines := []string{"You are " + cmp.Or(strings.TrimSpace(request.User), "someone the app did not name") + " on " + a.Title(p.cfg, p.app) +
		", writing in " + where + "."}
	if aliases := strs.Unique(request.Aliases); len(aliases) > 0 {
		lines = append(lines, "The app also knows you as "+strs.And(aliases)+".")
	}
	switch {
	case !limited:
		lines = append(lines, "You may run every command here.")
	case all:
		lines = append(lines, "You may run every command here, as one of the command admins.")
	default:
		lines = append(lines, "You may run "+strs.And(runnable(allowed))+" here.")
	}
	if p.approver(known(append([]string{request.User}, request.Aliases...)...)) {
		lines = append(lines, "You may let others in with /pairing, in a chat of your own with the bot.")
	}
	return strings.Join(lines, "\n")
}

// What the sender of a command they may not run is told: the commands they may run there
func refusal(command string, allowed []string) string {
	return "Only the command admins may run /" + command + " here. You may run " + strs.And(runnable(allowed)) + "."
}
