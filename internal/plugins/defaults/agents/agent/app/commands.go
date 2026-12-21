package app

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentslash "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/slash"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	slashv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/slash/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

type command struct {
	name    string
	aliases []string
	usage   string
	help    string
	run     func(c *chat, argument string) (tea.Cmd, bool)
}

// Usage strings shown when command arguments are invalid.
const (
	rewindUsage     = "[n | clone n]"
	copyUsage       = "[n]"
	replayUsage     = "[n|last|list|all|load <path>]"
	replayDiffUsage = "<baseline> <candidate>"
	saveUsageLine   = "[md|jsonl|html|qmd|trace|trajectory] [file] [redact]"
)

func locals() []command {
	return []command{
		{name: "new", usage: "[@profile] [title]", help: "Open a new window with a new session", run: (*chat).fresh},
		{name: "clear", aliases: []string{"reset"}, usage: "[@profile] [title]", help: "End this session and start a new one in this window",
			run: (*chat).clear},
		{name: "resume", usage: "[@profile] [title|id]", help: "Open a past session in this window", run: (*chat).resume},
		{name: "branch", aliases: []string{"fork"}, usage: "[title]", help: "Clone this session into a new one", run: (*chat).branch},
		{name: "save", usage: saveUsageLine, help: "Save this session to a file", run: (*chat).saveTo},
		{name: "rewind", usage: rewindUsage, help: "Go back to an earlier message to change it", run: (*chat).rewind},
		{name: "model", usage: agentslash.ModelUsage, help: "Choose this session's model", run: (*chat).model},
		{name: "reasoning", usage: "[level|reset|show|hide|full|clamp] [--model|--global]", help: "Set reasoning effort or display",
			run: (*chat).reasoning},
		{name: "busy", usage: agentslash.BusyUsage, help: "Choose what Enter does during a reply",
			run: jobOf(agentScreen, jobBusy)},
		{name: "fast", usage: agentslash.FastUsage, help: "Use faster replies at a higher price",
			run: jobOf(agentScreen, jobSpeed)},
		{name: "personality", usage: "[name|none]", help: "Choose the agent's personality", run: jobOf(agentScreen, jobPersonality)},
		{name: "delegation", usage: agentslash.DelegationUsage, help: "Choose where subagents run", run: jobOf(subagentScreen, jobMethod)},
		{name: "queue", aliases: []string{"q"}, usage: agentslash.QueueUsage,
			help: "Queue a message or edit the queue", run: (*chat).queue},
		{name: "moa", usage: agentslash.MoaUsage, help: "Send a message through a mixture of agents", run: (*chat).moa},
		{name: "history", help: "Show this session's messages", run: (*chat).history},
		{name: "prompt", aliases: []string{"compose"}, usage: "[text]", help: "Write your next message in your editor, then send it",
			run: (*chat).compose},
		{name: "copy", usage: copyUsage, help: "Copy selected text or a previous reply",
			run: (*chat).copy},
		{name: "paste", help: "Attach the image on the clipboard to the message", run: (*chat).paste},
		{name: "image", usage: imageUsage, help: "Attach an image or PDF pages to the message", run: (*chat).attachImage},
		{name: "stash", usage: stashUsage, help: "Restore or list saved drafts", run: (*chat).stash},
		{name: "help", aliases: []string{"commands"}, usage: "[skills|words]", help: "List commands, optionally filtered by keyword", run: (*chat).help},
		{name: "quit", aliases: []string{"exit"}, usage: "[--delete]", help: "Quit icebath, optionally deleting this session with --delete", run: (*chat).quit},
		{name: "delete", help: "Delete this session permanently and start a new one", run: (*chat).deleteSession},
		{name: "agents", aliases: []string{"subagents"}, usage: "[pause|resume|status]", help: "Show subagents or pause new launches",
			run: (*chat).agents},
		{name: "replay", usage: replayUsage, help: "Show the subagents from a finished reply", run: (*chat).replayTree},
		{name: "replay-diff", usage: replayDiffUsage, help: "Compare subagents between two replies", run: (*chat).replayDiff},
	}
}

func (c *chat) local(text string) (tea.Cmd, bool) {
	word, argument, _ := strings.Cut(strings.TrimSpace(text), " ")
	name, ok := strings.CutPrefix(word, "/")
	if !ok {
		return nil, false
	}
	for _, command := range locals() {
		if command.name == name || slices.Contains(command.aliases, name) {
			return command.run(c, strings.TrimSpace(argument))
		}
	}
	return nil, false
}

// observe notifies pre_command hooks about a locally executed slash command.
func (c *chat) observe(id, profile, text string) {
	known, ok := c.command(text)
	if id == "" || !ok {
		return
	}
	word, argument, _ := strings.Cut(strings.TrimSpace(text), " ")
	request := &agentv1.ObserveRequest{SessionId: id, Command: known.GetName(), Alias: strings.TrimPrefix(word, "/"), Args: strings.TrimSpace(argument),
		Profile: profile}
	ctx := c.kit.Env.Ctx
	go c.desk.agents.Observe(ctx, request)
}

// catalog builds the deduplicated list of local, screen, and server slash commands.
func (c *chat) catalog() []*slashv1.Command {
	var catalog []*slashv1.Command
	taken := map[string]bool{}
	add := func(command *slashv1.Command) {
		if !taken[command.GetName()] {
			taken[command.GetName()] = true
			catalog = append(catalog, command)
		}
	}
	for _, command := range locals() {
		add(&slashv1.Command{Name: command.name, Aliases: command.aliases, Usage: command.usage, Help: command.help})
	}
	for _, screen := range c.kit.Screens() {
		if len(screen.Slash) > 0 {
			add(&slashv1.Command{Name: screen.Slash[0], Aliases: screen.Slash[1:], Usage: screen.Usage, Help: screen.Short})
		}
	}
	for _, command := range c.commands {
		add(command)
	}
	// Sort built-in commands before skill commands, alphabetically within each group.
	slices.SortFunc(catalog, func(a, b *slashv1.Command) int {
		if a.GetSkill() != b.GetSkill() {
			if b.GetSkill() {
				return -1
			}
			return 1
		}
		return strings.Compare(a.GetName(), b.GetName())
	})
	return catalog
}

// heading returns the group heading for a command or skill.
func heading(command *slashv1.Command) string {
	switch {
	case command.GetGroup() != "":
		return command.GetGroup()
	case command.GetSkill():
		return "Skills"
	}
	return "Commands"
}

func (c *chat) command(text string) (*slashv1.Command, bool) {
	word, _, _ := strings.Cut(strings.TrimSpace(text), " ")
	name, ok := strings.CutPrefix(word, "/")
	if !ok {
		return nil, false
	}
	for _, command := range c.catalog() {
		if command.GetName() == name || slices.Contains(command.GetAliases(), name) {
			return command, true
		}
	}
	// Also match hidden screen aliases.
	for _, screen := range c.kit.Screens() {
		if slices.Contains(screen.Aliases, name) {
			return &slashv1.Command{Name: name, Usage: screen.Usage, Help: screen.Short}, true
		}
	}
	return nil, false
}

func (c *chat) say(command, text string) {
	c.log.note("`" + command + "`\n\n" + text)
}

// fresh opens a new window with a new session, leaving this window unchanged.
func (c *chat) fresh(argument string) (tea.Cmd, bool) {
	return c.begin("/new", argument, func(next *chat) tea.Cmd {
		return tea.Batch(c.kit.WM.OpenHere(next), c.tip())
	}), true
}

// tip shows one tip as a new session starts, when the tips setting is on and the server sent some.
func (c *chat) tip() tea.Cmd {
	if tip := c.kit.Tip(); tip != "" && c.desk.display.tips {
		return c.kit.WM.Toast("Tip: "+tip, wm.Info, 10*time.Second)
	}
	return nil
}

// clear ends the current session and starts a fresh one in this window.
func (c *chat) clear(argument string) (tea.Cmd, bool) {
	return c.begin("/clear", argument, func(next *chat) tea.Cmd {
		id, conv, on := c.id, c.conversation, c.on()
		if id == "" || c.readOnly() {
			next.left = c.left
			return c.kit.WM.Replace(c, next)
		}
		// Immediately forget the ending session from hotbar state and guard against Ongoing
		// re-inserting it while the async End RPC settles.
		ids := append([]string{id, conv}, c.lineage...)
		c.desk.forget(ids...)
		if c.desk.ending == nil {
			c.desk.ending = map[string]bool{}
		}
		c.desk.ending[id] = true
		if conv != "" {
			c.desk.ending[conv] = true
		}
		c.desk.restatus()
		// Pass the replaced session ID so on_session_reset hooks receive both IDs.
		next.left = id
		ctx, agents, service := c.kit.Env.Ctx, c.desk.agents, c.desk.sessions
		ended := tui.AsyncTo(next, func() func() tea.Cmd {
			response, err := sessions.Resend(ctx, nil, sessions.Reread(service, id, on),
				func(ctx context.Context, _ *sessionsv1.Session) (*agentv1.EndResponse, error) {
					return agents.End(ctx, &agentv1.EndRequest{SessionId: id, Profile: on})
				})
			return func() tea.Cmd {
				if err != nil {
					delete(c.desk.ending, id)
					delete(c.desk.ending, conv)
					c.desk.restatus()
					next.log.note("Could not end the previous session. " + sessions.Told(lang.Window(), err, nil))
					return nil
				}
				if c.desk.registry.of(id) == nil {
					delete(c.desk.ending, id)
					delete(c.desk.ending, conv)
				}
				for _, message := range response.GetMessages() {
					next.log.note(message)
				}
				return nil
			}
		})
		return tea.Batch(c.kit.WM.Replace(c, next), ended, c.tip())
	}), true
}

// begin creates a new session window via place, validating any @profile prefix first.
func (c *chat) begin(command, argument string, place func(next *chat) tea.Cmd) tea.Cmd {
	on, title := profile.Split(argument)
	echo := strings.TrimSpace(command + " " + argument)
	start := func() tea.Cmd {
		next := c.desk.start(nil, cmp.Or(on, c.on()))
		next.named = strings.TrimSpace(title)
		return place(next)
	}
	if on == "" || on == c.on() {
		return start()
	}
	looking := c.await("Checking profile " + on + "...")
	return tui.Async(func() func() tea.Cmd {
		_, err := c.desk.settings.Get(c.kit.Env.Ctx, &configv1.GetRequest{Key: agentconfig.Model, Profile: on})
		return func() tea.Cmd {
			looking()
			if err != nil {
				c.say(echo, "Could not start a new session. "+lang.Reason(err))
				return nil
			}
			return start()
		}
	})
}

// menuProfile returns the profile to open in settings menus, or "" if using the active profile.
func (c *chat) menuProfile() string {
	if state := c.log.state; state.GetProfile() != "" {
		if state.GetProfileInUse() {
			return ""
		}
		return state.GetProfile()
	}
	return c.profile
}

// jobOf opens a settings sub-view when called with no arguments, otherwise passes through to the server.
func jobOf(screen, job string) func(c *chat, argument string) (tea.Cmd, bool) {
	return func(c *chat, argument string) (tea.Cmd, bool) {
		if argument != "" {
			return nil, false
		}
		return c.kit.Open(screen, profile.Join(c.menuProfile(), job)), true
	}
}

// resume resolves a session by title or ID and opens it in this window.
func (c *chat) resume(argument string) (tea.Cmd, bool) {
	named, name := profile.Split(argument)
	if name == "" {
		return c.kit.Open(sessionsScreen, profile.Join(named, "")), true
	}
	echo := "/resume " + strings.TrimSpace(argument)
	on := cmp.Or(named, c.on())
	looking := c.await("Finding session " + name + "...")
	return tui.Async(func() func() tea.Cmd {
		response, err := c.desk.sessions.Resolve(c.kit.Env.Ctx, &sessionsv1.ResolveRequest{Ref: name, Profile: on, Tip: true})
		return func() tea.Cmd {
			looking()
			if err != nil {
				c.say(echo, "No session matches "+name+". /sessions lists them all.")
				return nil
			}
			// A kanban worker's transcript is continued by the board alone, so it is refused before a window opens on it.
			if found := response.GetSession(); found.GetSource() == sessions.SourceKanban {
				c.say(echo, sessions.KanbanRefusal(found.GetId()).Error())
				return nil
			}
			return c.desk.swap(c, response.GetSession(), "")
		}
	}), true
}

// model opens the session model picker when called without arguments.
func (c *chat) model(argument string) (tea.Cmd, bool) {
	return jobOf(agentScreen, jobModel)(c, argument)
}

// reasoning toggles reasoning visibility or opens the reasoning effort picker.
func (c *chat) reasoning(argument string) (tea.Cmd, bool) {
	// Map reasoning subcommands to their config values and display labels.
	thinking, shown := "", ""
	switch strings.ToLower(strings.TrimSpace(argument)) {
	case "":
		return jobOf(agentScreen, jobReasoning)(c, argument)
	case "hide", "off":
		thinking, shown = agentconfig.ThinkingHidden, "Hidden"
	case "full", "all":
		thinking, shown = agentconfig.ThinkingOpen, "Expanded"
	case "clamp", "collapse", "short":
		thinking, shown = agentconfig.ThinkingFolded, "Collapsed"
	case "show", "on":
		thinking, shown = agentconfig.ThinkingFolded, "Collapsed"
		if c.thinking == agentconfig.ThinkingOpen {
			thinking, shown = agentconfig.ThinkingOpen, "Expanded"
		}
	default:
		return nil, false
	}
	c.thinking = thinking
	c.refold(":thinking")
	told := "Reasoning display is now " + shown + " in this session."
	if thinking == agentconfig.ThinkingFolded {
		told += " Click a Reasoning line to open it."
	}
	c.say("/reasoning "+argument, told)
	return nil, true
}

// history opens a modal page displaying the full message history of the session.
func (c *chat) history(string) (tea.Cmd, bool) {
	lines := c.historyLines()
	if len(lines) == 0 {
		c.say("/history", "This session has no messages yet.")
		return nil, true
	}
	return c.historyPage(lines), true
}

// historyLines returns the markdown lines of the session's messages as /history shows them, each under who sent it.
func (c *chat) historyLines() []string {
	var lines []string
	turn := 0
	for _, e := range c.log.entries {
		who, text := "", e.message.GetText()
		switch e.message.GetRole() {
		case sessionsv1.Role_ROLE_USER:
			switch e.message.GetDisplay() {
			case "hidden":
				// Only the model reads it, and the transcript does not show it.
				continue
			case extensionCardDisplay:
				// An extension posted it, so it goes under the extension's name with the card's own text.
				card, _ := cardOf(e.message)
				who, text = cmp.Or(safeLine(card.Title), safeLine(card.Extension), "Extension"), cmp.Or(card.Text, text)
			default:
				who = "You"
			}
		case sessionsv1.Role_ROLE_ASSISTANT:
			who = "Agent"
		default:
			continue
		}
		turn++
		// Sanitize stored message text before rendering.
		body := strings.TrimSpace(safe(text))
		switch calls := len(e.message.GetToolCalls()); {
		case body != "":
		case calls > 0:
			body = "*Used " + strs.Count(calls, "tool") + ".*"
		default:
			body = "*No messages.*"
		}
		lines = append(lines, fmt.Sprintf("**%s · %d**", who, turn), "", body, "")
	}
	return lines
}

// historyPage opens the modal page that shows the /history lines.
func (c *chat) historyPage(lines []string) tea.Cmd {
	text := strings.Join(lines, "\n")
	// Render long histories asynchronously in the background with a loading spinner.
	type drawnAt struct {
		width int
		look  theme.ID
	}
	md := render.NewMarkdown()
	var page *cards.Page
	var wrapped []string
	var drawn, asked drawnAt
	rendering, since := false, time.Now()
	page = cards.NewPage(c.kit.Env, cards.PageSpec{
		Title: "History",
		Key:   c.key + ":history",
		Lines: func(w int) []string {
			t := c.kit.Env.Theme
			now := drawnAt{width: w, look: t.ID()}
			if wrapped != nil && drawn == now {
				return wrapped
			}
			if asked != now {
				asked, since = now, time.Now()
			}
			if !rendering {
				rendering = true
				go func() {
					rendered := md.Lines(text, w, t)
					c.kit.Env.Send(cards.PageChange{Page: page, Change: func() tea.Cmd {
						rendering, wrapped, drawn = false, rendered, now
						return nil
					}})
				}()
			}
			if wrapped != nil {
				return wrapped
			}
			return []string{cards.Spinning("Rendering the messages...", since, t)}
		},
		Frame: func() (int, bool) {
			if rendering {
				return cards.SpinFrame(since), true
			}
			return -1, false
		},
	})
	return c.kit.WM.ShowOverlay(c.kit.Hub(c.key+":history", page))
}

func (c *chat) copy(number string) (tea.Cmd, bool) {
	back := 1
	echo := strings.TrimSpace("/copy " + number)
	// Without a number, copy the active text selection if no reply arrived since.
	if swept, at := c.kit.WM.Selected(); number == "" && swept != "" && !at.Before(c.answered) {
		c.say(echo, "Copied "+strs.Count(utf8.RuneCountInString(swept), "character")+" from selection.")
		return clip.Copy(swept), true
	}
	if number != "" {
		var err error
		if back, err = strconv.Atoi(number); err != nil || back < 1 {
			c.say(echo, "Usage: /copy "+copyUsage+". 1 is the last reply, 2 the one before it.")
			return nil, true
		}
	}
	replies := c.log.replies()
	switch {
	case len(replies) == 0:
		c.say(echo, "No reply to copy yet.")
		return nil, true
	case back > len(replies):
		c.say(echo, "This session has only "+strs.Count(len(replies), "reply")+". Pick a number from 1 to "+strconv.Itoa(len(replies))+".")
		return nil, true
	case back == 1:
		c.say(echo, "Copied the last reply.")
	default:
		c.say(echo, "Copied reply "+strconv.Itoa(back)+" from the end.")
	}
	return clip.Copy(replies[len(replies)-back]), true
}

// help renders filtered tables of commands and skills.
func (c *chat) help(filter string) (tea.Cmd, bool) {
	only := strings.EqualFold(filter, "skills")
	words := strings.Fields(strings.ToLower(filter))
	if only {
		words = nil
	}
	tables := map[bool]*strings.Builder{false: {}, true: {}}
	for _, command := range c.catalog() {
		line := strings.TrimSpace("/" + command.GetName() + " " + command.GetUsage())
		said := strings.ToLower(line + " " + strings.Join(command.GetAliases(), " ") + " " + command.GetHelp())
		if only && !command.GetSkill() || slices.ContainsFunc(words, func(word string) bool { return !strings.Contains(said, word) }) {
			continue
		}
		fmt.Fprintf(tables[command.GetSkill()], "| `%s` | %s |\n", strings.ReplaceAll(line, "|", "\\|"), command.GetHelp())
	}
	echo := strings.TrimSpace("/help " + filter)
	var out strings.Builder
	for _, skill := range []bool{false, true} {
		if tables[skill].Len() == 0 {
			continue
		}
		head := "| Command | Description |"
		if skill {
			head = "| Skill | Description |"
		}
		if out.Len() > 0 {
			out.WriteString("\n")
		}
		out.WriteString(head + "\n|---|---|\n" + tables[skill].String())
	}
	switch {
	case out.Len() > 0:
		c.say(echo, out.String())
	case only:
		c.say(echo, "No skills installed. Open /skills to add a skill.")
	default:
		c.say(echo, "No command matches “"+filter+"”. /help lists them all.")
	}
	return nil, true
}

// deleteSession permanently deletes the current session and replaces its window with a fresh draft.
func (c *chat) deleteSession(string) (tea.Cmd, bool) {
	id, conv, on, name := c.id, c.conversation, c.on(), c.Title()
	switch {
	case id == "":
		c.say("/delete", "No session to delete.")
		return nil, true
	case c.readOnly():
		c.say("/delete", c.runBy())
		return nil, true
	case c.log.busy:
		c.say("/delete", "A reply is still running. Stop it first, then delete the session.")
		return nil, true
	}
	return c.confirm("delete", "Permanently delete this session and its messages.", func() tea.Cmd {
		c.desk.cancelRelease(id, conv)
		if c.desk.ending == nil {
			c.desk.ending = map[string]bool{}
		}
		c.desk.ending[id] = true
		if conv != "" {
			c.desk.ending[conv] = true
		}
		deleting := c.await("Deleting the session...")
		return tui.Async(func() func() tea.Cmd {
			response, err := c.desk.deleteSession(c.kit.Env.Ctx, nil, id, on)
			return func() tea.Cmd {
				deleting()
				if err != nil {
					delete(c.desk.ending, id)
					if conv != "" {
						delete(c.desk.ending, conv)
					}
					c.desk.restatus()
					c.say("/delete", "Could not delete session. "+sessions.Told(lang.Window(), err, windowClearing))
					return nil
				}
				gone := map[string]bool{id: true}
				ids := append([]string{id, conv}, c.lineage...)
				if conv != "" {
					gone[conv] = true
				}
				for _, removed := range response.GetIds() {
					if removed != "" && !gone[removed] {
						gone[removed] = true
						ids = append(ids, removed)
					}
				}
				c.desk.forget(ids...)
				closed, _ := c.desk.closeDeleted(gone, nil)
				if c.desk.registry == nil || c.desk.registry.of(id) == nil {
					for removed := range gone {
						delete(c.desk.ending, removed)
					}
				}
				c.desk.restatus()
				return tea.Batch(closed, c.kit.WM.Toast("Deleted "+name+".", wm.Success, wm.DefaultToastTTL))
			}
		})
	}), true
}

// quit exits via keys.QuitID to restore terminal state, optionally deleting the session with --delete.
func (c *chat) quit(argument string) (tea.Cmd, bool) {
	id, conv := c.id, c.conversation
	if argument != "--delete" || id == "" {
		return c.kit.WM.Run(keys.QuitID), true
	}
	on := c.on()
	return c.confirm("quit --delete", "Permanently delete this session and its messages, then quit icebath.", func() tea.Cmd {
		c.desk.cancelRelease(id, conv)
		if c.desk.ending == nil {
			c.desk.ending = map[string]bool{}
		}
		c.desk.ending[id] = true
		if conv != "" {
			c.desk.ending[conv] = true
		}
		deleting := c.await("Deleting the session...")
		return tui.Async(func() func() tea.Cmd {
			_, err := c.desk.deleteSession(c.kit.Env.Ctx, nil, id, on)
			return func() tea.Cmd {
				deleting()
				if err != nil {
					delete(c.desk.ending, id)
					if conv != "" {
						delete(c.desk.ending, conv)
					}
					c.say("/quit --delete", "Could not delete session, so icebath stays open. "+sessions.Told(lang.Window(), err, windowClearing))
					return nil
				}
				return c.kit.WM.Run(keys.QuitID)
			}
		})
	}), true
}
