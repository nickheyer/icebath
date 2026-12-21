// Package tips holds the catalog of short tips about icebath's features and the example prompts an empty message box shows. Each
// entry has a stable catalog key, so a language pack translates it by key or by its English text.
//
// Nothing here says which client a tip is for. A tip is given to a caller that is offered every slash command the tip names, by the
// rule that decides the commands the caller is listed and can run (slash.Command.Refusal), and that declared every client feature
// the tip is about. A tip is therefore never shown for a command or an affordance the caller's client does not have.
package tips

import (
	"fmt"
	"math/rand/v2"
	"regexp"
	"slices"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/surface"
)

// Client features a tip about the message box is given for. A client declares the ones it has in ServerService.Declare.
const (
	// ShellLines is a message box that runs a line starting with ! as a shell command in the session's folder.
	ShellLines = "composer.shell"
	// Mentions is a message box that completes a file or folder after @.
	Mentions = "composer.mentions"
	// ImagePaste is a message box that takes a pasted image and sends it with the message.
	ImagePaste = "composer.images"
)

// Tip is one catalog entry.
type Tip struct {
	// Key identifies the entry in language catalogs, for example "tips.t001".
	Key string
	// Text is the English text.
	Text string
	// Commands are the slash commands the text names, without their slash, in the order it names them.
	Commands []string
	// Needs are the client features the tip is about.
	Needs []string
	// Local marks a tip about something a command does only on icebath's own surfaces, though the command also runs in a chat app.
	Local bool
}

// tipText is one startup tip as written in the catalog.
type tipText struct {
	text  string
	needs []string
	local bool
}

// tipTexts lists the startup tips in catalog order. Each entry describes a command or feature icebath provides and never advertises a
// service. The commands a tip is matched against are read from its text, so the two cannot drift apart.
var tipTexts = []tipText{
	{text: "/background <prompt> runs a task in a separate session while you keep working in this one."},
	{text: "/btw <question> asks a side question about this session without interrupting the reply."},
	{text: "/queue <message> sends a message after the current reply finishes instead of interrupting it."},
	{text: "/steer <message> nudges the agent and its subagents at their next step without stopping the reply."},
	{text: "/busy chooses what Enter does while the agent is replying: queue, steer, or interrupt."},
	{text: "/retry sends your last message again for a new reply."},
	{text: "/undo takes back your last message and its reply. /undo 3 takes back the last three."},
	{text: "/new ends this session and starts a fresh one in its place."},
	{text: "/continue resumes a reply that was interrupted when icebath stopped."},
	{text: "/rollback restores files the agent changed from an earlier checkpoint."},
	{text: "/checkpoints shows how much checkpoint storage your sessions use and frees it."},
	{text: "/plan has the agent write a markdown plan without doing the work yet."},
	{text: "/review has a subagent review the work you just discussed."},
	{text: "/goal sets a goal the agent keeps working toward until it is verified complete."},
	{text: "/subgoal adds extra criteria to the active goal."},
	{text: "/init analyzes this project and writes or updates its AGENTS.md."},
	{text: "/recap summarizes this session's recent turns, tools, and the files they touched."},
	{text: "/reasoning sets how much the model thinks before it answers, for this session or for the model everywhere."},
	{text: "/fast asks for a faster response tier in this session, where the provider offers one."},
	{text: "/yolo skips approval prompts for the rest of this session. Run it again to be asked again."},
	{text: "/personality changes how the agent talks."},
	{text: "/usage shows the tokens this session used and your account's limits where the provider reports them."},
	{text: "/insights summarizes your recent sessions: usage, tools, and activity."},
	{text: "/stop stops this session's background processes and subagents."},
	{text: "/processes lists background processes the agent started and lets you stop them."},
	{text: "/verbose cycles how many tool calls a reply shows: off, new, all, or verbose."},
	{text: "/verbose focus shows only your prompt and the final reply, and counts the tool lines it hid.", local: true},
	{text: "/detail chooses how much of each message to show, from minimal to everything."},
	{text: "/statusbar toggles the status bar or moves it to the top or bottom of the screen."},
	{text: "/style changes the app's colors and borders. /style set accent #ff8800 changes one color of the active style."},
	{text: "/theme switches between light and dark colors, or matches your terminal."},
	{text: "/palette searches every command. Most commands also have a keyboard shortcut."},
	{text: "/keys edits, imports, or exports your keyboard shortcuts, and turns vi keys on or off."},
	{text: "/mouse changes mouse tracking, so your terminal can select text again."},
	{text: "/suspend puts icebath in the background. Type fg in your shell to come back."},
	{text: "/redraw repaints the whole screen if something looks wrong."},
	{text: "/search finds messages across your sessions."},
	{text: "/sessions finds a session and opens, renames, or archives it."},
	{text: "/projects groups session folders into projects."},
	{text: "/worktree creates, lists, and cleans up git worktrees for parallel work."},
	{text: "/terminal opens a shell in a new window beside your sessions."},
	{text: "Start a line with ! to run a shell command in the session's folder without asking the model, for example !git status.", needs: []string{ShellLines}},
	{text: "Type @ in the message box to mention a file or folder, so the agent reads it with your message.", needs: []string{Mentions}},
	{text: "Paste an image into the message box to send it with your message to a model that can see.", needs: []string{ImagePaste}},
	{text: "/skills turns skills on or off and installs new ones."},
	{text: "/learn creates a skill from a folder, a web page, or this session."},
	{text: "/memory shows what the agent remembers about you and lets you edit it."},
	{text: "/extensions finds, installs, and manages extensions, including styles and widgets."},
	{text: "/cron schedules prompts that run on their own and deliver their results where you choose."},
	{text: "/kanban manages tasks on a board that several agents can share."},
	{text: "/rooms lets several profiles talk together in one room."},
	{text: "/profiles switches to another profile, with its own settings, memory, and sessions."},
	{text: "/browser connects the agent to your own browser, so it can use pages where you are signed in."},
	{text: "/computer lets the agent see and use the apps on your screen."},
	{text: "/voice lets you talk to the agent and hear its replies."},
	{text: "/language changes the language icebath speaks."},
	{text: "/secrets loads API keys from a password manager or a command instead of a file."},
	{text: "/snapshots takes quick snapshots of your settings, sessions, and keys that you can restore later."},
	{text: "/export saves a profile to a file you can share or move to another computer."},
	{text: "/doctor checks this installation and offers to fix the problems it finds."},
	{text: "/disk-cleanup removes temporary files the agent left behind."},
	{text: "/pet chooses, installs, or creates a pet that keeps you company while the agent works."},
	{text: "/handoff continues this session in a chat app's home chat, so you can pick it up on your phone.", local: true},
	{text: "/moa sends a message through a mixture of agents and combines their answers."},
}

// placeholderTexts are the example prompts for an empty message box. They fit any project or none.
var placeholderTexts = []string{
	"Summarize what changed in this folder today",
	"Find the bug behind the failing check and fix it",
	"Explain how this project is organized",
	"Draft a reply to the last message in my inbox",
	"Plan a weekend trip with a packing list",
	"Turn these notes into a short report",
	"Compare three options and recommend one",
	"Clean up the downloads folder and tell me what you removed",
	"Write a script that renames these files by date",
	"Research a topic and give me the key sources",
	"Check this document for mistakes and unclear sentences",
	"Set up a reminder to review my goals every Monday",
}

// tipWidth and placeholderWidth are the zero-padded digit counts of the catalog keys.
const (
	tipWidth         = 3
	placeholderWidth = 2
)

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

// All returns every startup tip in catalog order.
func All() []Tip {
	out := make([]Tip, len(tipTexts))
	for i, tip := range tipTexts {
		out[i] = Tip{Key: key("tips.t", tipWidth, i), Text: tip.text, Commands: named(tip.text), Needs: tip.needs, Local: tip.local}
	}
	return out
}

// For returns the startup tips for client in catalog order: those whose every named command is offered to client among commands, and
// whose client features client declared. A client that names no surface asks about no client in particular and gets every tip.
func For(commands *slash.Registry, cfg *config.Config, client surface.Client) []Tip {
	if client.Unnamed() {
		return All()
	}
	var offered []slash.Command
	if commands != nil {
		offered = commands.Offered(cfg, client, "")
	}
	var out []Tip
	for _, tip := range All() {
		if tip.Local && !surface.IsLocal(client.Surface) {
			continue
		}
		if slices.ContainsFunc(tip.Needs, func(feature string) bool { return !client.Has(feature) }) {
			continue
		}
		if slices.ContainsFunc(tip.Commands, func(name string) bool { return slash.Find(offered, name) < 0 }) {
			continue
		}
		out = append(out, tip)
	}
	return out
}

// Placeholders returns every example prompt for an empty message box in catalog order.
func Placeholders() []Tip {
	out := make([]Tip, len(placeholderTexts))
	for i, text := range placeholderTexts {
		out[i] = Tip{Key: key("tips.placeholder.p", placeholderWidth, i), Text: text}
	}
	return out
}

// key returns the catalog key of the entry at index: prefix followed by its one-based number padded to width digits.
func key(prefix string, width, index int) string {
	return fmt.Sprintf("%s%0*d", prefix, width, index+1)
}

// Random returns one tip of tips chosen at random, and false when there is none.
func Random(tips []Tip) (Tip, bool) {
	if len(tips) == 0 {
		return Tip{}, false
	}
	return tips[rand.IntN(len(tips))], true
}
