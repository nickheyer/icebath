package gateway

import (
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// refusedPress answers a button press from someone the chat's access rules do not let use the bot there.
const refusedPress = "You are not allowed to use this bot here, so the button did nothing. Ask an admin of this bot to approve you."

// answerer is a chat member answering a prompt icebath posted, with what the chat's command restrictions let them do there.
type answerer struct {
	from Person
	// admin is true for an admin of the chat, who may answer prompts raised for others, and limited is true when the chat restricts
	// commands at all.
	admin, limited bool
	// runs reports whether the chat lets them run a slash command; answering an approval is the same as typing /approve or /deny.
	runs func(command string) bool
}

// answererOf resolves the chat member from on route r. The command restrictions are the ones of the profile whose bot received the
// chat, as for any slash command typed there.
func (g *Gateway) answererOf(link *Link, r *route, from Person) answerer {
	bot := link
	if link.parent != nil {
		bot = link.parent
	}
	chat := r.chat()
	request := access.Request{Platform: link.Platform.Name, Chat: chat.ID, Kind: kindOf(chat.Kind), Thread: chat.Thread, User: from.ID,
		Aliases: from.Aliases, Name: from.Name, Roles: from.Roles}
	_, admin, limited := g.access.Commanding(bot.Config, request, "")
	return answerer{from: from, admin: admin, limited: limited, runs: func(command string) bool {
		may, _, _ := g.access.Commanding(bot.Config, request, command)
		return may
	}}
}

// names reports whether id names the answerer by their ID or an alias.
func (a answerer) names(id string) bool {
	id = strings.TrimSpace(id)
	return id != "" && (id == a.from.ID || slices.Contains(a.from.Aliases, id))
}

// listed reports whether approvers name the answerer, ignoring the wildcard.
func (a answerer) listed(approvers []string) bool {
	return slices.ContainsFunc(approvers, func(id string) bool { return id != "*" && a.names(id) })
}

// approverList returns the profile's approvers exactly as an approval prompt raised now records them, so a question and an approval
// in the same chat answer to the same people.
func approverList(link *Link) []string {
	return approvals.Context{Config: link.Config}.Authority().Approvers
}

// mayAnswer returns the check the agent runs against an approval prompt's recorded authority before taking choice from who, and
// records why it refused in why. With approvers narrowed, the requester, a listed approver, or an admin answers. Under the wildcard
// default the chat's command restrictions decide: answering is typing /approve or /deny, or for a slash command's confirmation (floor
// names it) running that command, so where commands are restricted only someone allowed to run it answers. Approvers-only prompts take approvals from listed approvers and admins alone, while anyone in
// the chat may still deny.
func mayAnswer(who answerer, choice, floor string, why *string) func(approvals.Authority) bool {
	deny := approvals.Canonical(choice) == approvals.Deny
	command := "approve"
	switch {
	case floor != "":
		command = floor
	case deny:
		command = "deny"
	}
	return func(auth approvals.Authority) bool {
		switch {
		case who.from.ID == "":
			*why = "Only a chat member icebath can identify can answer this prompt."
			return false
		case auth.ApproversOnly && deny:
			return true
		case auth.ApproversOnly:
			if !slices.Contains(auth.Approvers, "*") && (who.listed(auth.Approvers) || who.admin) {
				return true
			}
			*why = "Only a listed approver or an admin of this chat can approve this."
			return false
		case slices.Contains(auth.Approvers, "*"):
			if who.runs(command) {
				return true
			}
			*why = "Answering this prompt runs /" + command + ", which only an admin of this chat can run here."
			return false
		case who.names(auth.RequesterID) || who.listed(auth.Approvers) || who.admin:
			return true
		}
		*why = "Only " + strs.Filled(auth.RequesterName, auth.RequesterID, "the person who asked") + ", a listed approver, or an admin of " +
			"this chat can answer this prompt."
		return false
	}
}

// opensOnly reports whether the pending question batch on r answers only to the person who opened it and the chat's admins: a
// question a command or an extension asked in a shared chat.
func opensOnly(r *route) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.asking != nil && r.asking.From != "" && r.questioner.ID != "" && shared(r.Chat)
}

// questionAsker returns the person a question card in r's chat answers to, for chat apps that let only them and admins press its
// buttons, or nobody when anyone in the chat may answer.
func questionAsker(r *route) Person {
	if !opensOnly(r) {
		return Person{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.questioner
}

// questionRefusal returns why from may not answer the pending question batch on r, or empty when they may. Anyone answers in a direct
// chat. A question a command or extension opened answers to its opener and the chat's admins, or to anyone when no opener is known.
// The agent's own question follows the profile's approvers: the wildcard default lets anyone in the chat answer, while a list limits
// answers to the questioner, the listed approvers, and the chat's admins, and to the approvers and admins alone when the reply belongs
// to no single sender.
func (g *Gateway) questionRefusal(link *Link, r *route, from Person) string {
	r.mu.Lock()
	by, chat := r.questioner, r.Chat
	opened := r.asking != nil && r.asking.From != ""
	r.mu.Unlock()
	// A question nobody is recorded as opening answers to anyone, so a card is never left with nobody able to answer it.
	if !shared(chat) || opened && by.ID == "" {
		return ""
	}
	approvers := approverList(link)
	if !opened && slices.Contains(approvers, "*") {
		return ""
	}
	who := g.answererOf(link, r, from)
	if by.ID != "" && who.names(by.ID) || who.admin || !opened && who.listed(approvers) {
		return ""
	}
	if opened {
		return "Only " + strs.Filled(by.Name, by.ID) + " or an admin of this chat can answer this."
	}
	if by.ID == "" {
		return "Only a listed approver or an admin of this chat can answer this question."
	}
	return "Only " + strs.Filled(by.Name, by.ID) + ", a listed approver, or an admin of this chat can answer this question."
}

// confirmedCommand returns the slash command an approval prompt confirms, or empty for any other approval: a confirmation's command is
// the registered slash command its prompt names.
func (g *Gateway) confirmedCommand(link *Link, approval Approval) string {
	text := strings.TrimSpace(approval.Command)
	if g.commands == nil || !strings.HasPrefix(text, "/") || strings.ContainsAny(text, " \t\n") {
		return ""
	}
	if command, _, ok := g.commands.Command(link.Config, text); ok {
		return command.Name
	}
	return ""
}
