// Package tips holds the tips about icebath's commands that a chat hears with the notice of a session someone started with a reset
// word. Every entry has a stable catalog key named after the command it is about, so a language catalog translates it by key and a
// key never moves to another tip when the catalog changes.
//
// A tip is given to a chat app that is offered every slash command the tip names, by the rule that decides the commands a caller is
// listed and can run (slash.Command.Refusal). A chat therefore never hears a tip about a command it cannot run.
package tips

import (
	"math/rand/v2"
	"regexp"
	"slices"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// Tip is one catalog entry.
type Tip struct {
	// Key identifies the entry in language catalogs, such as "tip:background:text".
	Key string
	// Text is the English text.
	Text string
	// Commands are the slash commands the text names, without their slash, in the order it names them.
	Commands []string
}

// In returns the text of t in said's language: the entry the language's catalogs hold under t's key, else the English text.
func (t Tip) In(said *lang.Language) string {
	return said.Copy(t.Key, t.Text)
}

// Told returns text as a tip a chat reads among other messages: "Tip: " and the text, in said's language.
func Told(said *lang.Language, text string) string {
	return said.T("Tip: %s", text)
}

// tipText is one tip as written in the catalog.
type tipText struct {
	key, text string
}

// tipTexts lists the tips in catalog order. Each entry describes a command a chat app can run and never advertises a service. The
// commands a tip is matched against are read from its text, so the two cannot drift apart.
var tipTexts = []tipText{
	{key: "tip:background:text", text: "/background <prompt> runs a task in a separate session while you keep working in this one."},
	{key: "tip:btw:text", text: "/btw <question> asks a side question about this session without interrupting the reply."},
	{key: "tip:queue:text", text: "/queue <message> sends a message after the current reply finishes instead of interrupting it."},
	{key: "tip:steer:text", text: "/steer <message> nudges the agent and its subagents at their next step without stopping the reply."},
	{key: "tip:busy:text", text: "/busy chooses what happens to a message you send while the agent is replying: queue, steer, or interrupt."},
	{key: "tip:retry:text", text: "/retry sends your last message again for a new reply."},
	{key: "tip:undo:text", text: "/undo takes back your last message and its reply. /undo 3 takes back the last three."},
	{key: "tip:new:text", text: "/new ends this session and starts a fresh one in its place."},
	{key: "tip:continue:text", text: "/continue resumes a reply that was interrupted when icebath stopped."},
	{key: "tip:rollback:text", text: "/rollback restores files the agent changed from an earlier checkpoint."},
	{key: "tip:plan:text", text: "/plan has the agent write a markdown plan without doing the work yet."},
	{key: "tip:review:text", text: "/review has a subagent review the work you just discussed."},
	{key: "tip:goal:text", text: "/goal sets a goal the agent keeps working toward until it is verified complete."},
	{key: "tip:subgoal:text", text: "/subgoal adds extra criteria to the active goal."},
	{key: "tip:init:text", text: "/init analyzes this project and writes or updates its AGENTS.md."},
	{key: "tip:recap:text", text: "/recap summarizes this session's recent turns, tools, and the files they touched."},
	{key: "tip:reasoning:text", text: "/reasoning sets how much the model thinks before it answers, for this session or for the model everywhere."},
	{key: "tip:fast:text", text: "/fast asks for a faster response tier in this session, where the provider offers one."},
	{key: "tip:yolo:text", text: "/yolo skips approval prompts for the rest of this session. Run it again to be asked again."},
	{key: "tip:personality:text", text: "/personality changes how the agent talks."},
	{key: "tip:usage:text", text: "/usage shows the tokens this session used and your account's limits where the provider reports them."},
	{key: "tip:insights:text", text: "/insights summarizes your recent sessions: usage, tools, and activity."},
	{key: "tip:stop:text", text: "/stop stops this session's background processes and subagents."},
	{key: "tip:processes:text", text: "/processes lists background processes the agent started and lets you stop them."},
	{key: "tip:verbose:text", text: "/verbose cycles how much tool progress this chat app shows: off, new, all, verbose, or log."},
	{key: "tip:resume:text", text: "/resume lists your earlier sessions and switches this chat to one of them."},
	{key: "tip:projects:text", text: "/projects groups session folders into projects."},
	{key: "tip:skills:text", text: "/skills lists your skills and searches the skills hub for new ones."},
	{key: "tip:learn:text", text: "/learn creates a skill from a folder, a web page, or this session."},
	{key: "tip:memory:text", text: "/memory shows the changes to the agent's notes that wait for your approval, and approves or rejects " +
		"them."},
	{key: "tip:extensions:text", text: "/extensions lists this profile's extensions and the catalog of others."},
	{key: "tip:cron:text", text: "/cron schedules prompts that run on their own and deliver their results where you choose."},
	{key: "tip:kanban:text", text: "/kanban manages tasks on a board that several agents can share."},
	{key: "tip:rooms:text", text: "/rooms lets several profiles talk together in one room."},
	{key: "tip:voice:text", text: "/voice on answers your voice messages with voice, and /voice tts reads every reply aloud."},
	{key: "tip:language:text", text: "/language changes the language icebath speaks in this session."},
	{key: "tip:snapshot:text", text: "/snapshot takes a quick snapshot of your settings, sessions, and keys, which your icebath client can " +
		"restore later."},
	{key: "tip:doctor:text", text: "/doctor checks this installation and offers to fix the problems it finds."},
	{key: "tip:disk-cleanup:text", text: "/disk-cleanup removes temporary files the agent left behind."},
	{key: "tip:moa:text", text: "/moa sends a message through a mixture of agents and combines their answers."},
}

// commandName matches a slash command named in a tip: a slash at the start of the text or after a space, then the name.
var commandName = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?:^|\s)/([a-z][a-z0-9-]*)`)
})

// named returns the slash commands text names, without their slash, each once and in the order of first mention.
func named(text string) []string {
	var out []string
	for _, match := range commandName().FindAllStringSubmatch(text, -1) {
		if !slices.Contains(out, match[1]) {
			out = append(out, match[1])
		}
	}
	return out
}

// All returns every tip in catalog order.
func All() []Tip {
	out := make([]Tip, len(tipTexts))
	for i, tip := range tipTexts {
		out[i] = Tip{Key: tip.key, Text: tip.text, Commands: named(tip.text)}
	}
	return out
}

// For returns the tips for the chat app named platform in catalog order: those whose every named command is offered to that chat app
// among commands.
func For(commands *slash.Registry, cfg *config.Config, platform string) []Tip {
	if commands == nil {
		return nil
	}
	offered := commands.Offered(cfg, surface.Client{Surface: platform}, "")
	var out []Tip
	for _, tip := range All() {
		if !slices.ContainsFunc(tip.Commands, func(name string) bool { return slash.Find(offered, name) < 0 }) {
			out = append(out, tip)
		}
	}
	return out
}

// Random returns one tip of tips chosen at random, and false when there is none.
func Random(tips []Tip) (Tip, bool) {
	if len(tips) == 0 {
		return Tip{}, false
	}
	return tips[rand.IntN(len(tips))], true
}
