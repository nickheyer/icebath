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
)

type command struct {
	name    string
	aliases []string
	usage   string
	help    string
	run     func(c *chat, argument string) (tea.Cmd, bool)
}

// Usage lines the window shows when one of these commands gets a wrong argument, in the same words the slash list shows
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
		{name: "branch", aliases: []string{"fork"}, usage: "[title]", help: "Clone this session and continue there", run: (*chat).branch},
		{name: "save", usage: saveUsageLine, help: "Save this session to a file", run: (*chat).saveTo},
		{name: "rewind", usage: rewindUsage, help: "Go back to an earlier message to change it", run: (*chat).rewind},
		{name: "model", usage: agentslash.ModelUsage, help: "Choose this session's model", run: (*chat).model},
		{name: "reasoning", usage: "[level|reset|show|hide|full] [--model]", help: "Set reasoning effort or display",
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
		{name: "prompt", usage: "[text]", help: "Write your next message in your editor, then send it", run: (*chat).compose},
		{name: "copy", usage: copyUsage, help: "Copy selected text or a previous reply",
			run: (*chat).copy},
		{name: "paste", help: "Attach the image on the clipboard to the message", run: (*chat).paste},
		{name: "image", usage: imageUsage, help: "Attach an image or PDF pages to the message", run: (*chat).attachImage},
		{name: "stash", usage: stashUsage, help: "Restore or list saved drafts", run: (*chat).stash},
		{name: "help", aliases: []string{"commands"}, usage: "[skills|words]", help: "List the commands, or only the matching ones", run: (*chat).help},
		{name: "quit", aliases: []string{"exit"}, usage: "[--delete]", help: "Quit icebath, and with --delete delete this session", run: (*chat).quit},
		{name: "agents", aliases: []string{"subagents"}, usage: "[pause|resume|status]", help: "Show subagents or pause new launches",
			run: (*chat).agents},
		{name: "replay", usage: replayUsage, help: "Show the subagents from a finished reply", run: (*chat).replayTree},
		{name: "replay-diff", usage: replayDiffUsage, help: "Compare the subagents of two replies", run: (*chat).replayDiff},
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

// Tells the session's pre_command hooks about a slash command the app runs, giving the command's known name, the name typed and the
// arguments, along with the session's profile. Nothing is sent for a window with no session yet or for a command the window does not know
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

// Every command the window lists and completes, with each name kept once for the first command that claims it: icebath's own commands,
// then the screen commands, then the server commands. Built again as a slash command is typed, so the taken map finds a name by its key
// rather than by a scan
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
	// icebath's own commands first, then the ones that load a skill, each by name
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

// Heading for a command where commands and skills are listed together: the group the server gives it for what brought it, otherwise
// Skills or Commands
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
	// A name a screen answers that no list shows is still a command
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

// fresh opens a new window with a new session beside this one: on the profile named after @, otherwise on this session's profile, titled
// with the rest of the argument. This window and its session stay unchanged.
func (c *chat) fresh(argument string) (tea.Cmd, bool) {
	return c.begin("/new", argument, func(next *chat) tea.Cmd {
		return c.kit.WM.OpenHere(next)
	}), true
}

// clear ends this window's session and puts a new session in this window: on the profile named after @, otherwise on this session's
// profile, titled with the rest of the argument. Ending stops the session's reply and tells its hooks about the end. A window that has no
// session yet, or may not write its session, starts over without ending anything.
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
		// The new session's first message carries the replaced session's ID, so on_session_reset learns about both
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
					next.log.note("The previous session was not ended. " + sessions.Told(lang.Window(), err, nil))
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
		return tea.Batch(c.kit.WM.Replace(c, next), ended)
	}), true
}

// begin makes a window with a new session for a command and gives it to place. The session runs on the profile named after @ in the
// argument, otherwise on this session's profile, and takes the rest of the argument as its title. A named profile is looked up first, so
// an unknown profile name leaves every window unchanged.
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
	looking := c.await("Looking for the profile " + on + "...")
	return tui.Async(func() func() tea.Cmd {
		_, err := c.desk.settings.Get(c.kit.Env.Ctx, &configv1.GetRequest{Key: agentconfig.Model, Profile: on})
		return func() tea.Cmd {
			looking()
			if err != nil {
				c.say(echo, "No new session was started. "+lang.Reason(err))
				return nil
			}
			return start()
		}
	})
}

// Returns the profile the menu opens on from this window: the session's profile, empty when that profile is already the one in use, or the
// window's profile while the session state has no profile
func (c *chat) menuProfile() string {
	if state := c.log.state; state.GetProfile() != "" {
		if state.GetProfileInUse() {
			return ""
		}
		return state.GetProfile()
	}
	return c.profile
}

// Command that opens only the given job in an area. With a word after it, the command goes to the server as a shortcut to the same control
func jobOf(screen, job string) func(c *chat, argument string) (tea.Cmd, bool) {
	return func(c *chat, argument string) (tea.Cmd, bool) {
		if argument != "" {
			return nil, false
		}
		return c.kit.Open(screen, profile.Join(c.menuProfile(), job)), true
	}
}

// /resume [@profile] <title|id>: finds the session the words name in that profile, otherwise in this session's profile, and puts its window
// in place of this one, or goes to the window that already shows it
func (c *chat) resume(argument string) (tea.Cmd, bool) {
	named, name := profile.Split(argument)
	if name == "" {
		return c.kit.Open(sessionsScreen, profile.Join(named, "")), true
	}
	echo := "/resume " + strings.TrimSpace(argument)
	on := cmp.Or(named, c.on())
	looking := c.await("Looking for the session " + name + "...")
	return tui.Async(func() func() tea.Cmd {
		response, err := c.desk.sessions.Resolve(c.kit.Env.Ctx, &sessionsv1.ResolveRequest{Ref: name, Profile: on, Tip: true})
		return func() tea.Cmd {
			looking()
			if err != nil {
				c.say(echo, "No session matches "+name+". /sessions lists them all.")
				return nil
			}
			return c.desk.swap(c, response.GetSession(), "")
		}
	}), true
}

// Opens only this session's model in Settings. With words after it, the command goes to the server as the shortcut to the same control
func (c *chat) model(argument string) (tea.Cmd, bool) {
	return jobOf(agentScreen, jobModel)(c, argument)
}

// Opens only this session's reasoning effort in Settings, shows or hides the model's reasoning in this window with hide, show or full,
// and sends any other word to the server as the shortcut to the effort
func (c *chat) reasoning(argument string) (tea.Cmd, bool) {
	// Setting value and choice title for the Reasoning display, in the words the settings use
	thinking, shown := "", ""
	switch strings.ToLower(strings.TrimSpace(argument)) {
	case "":
		return jobOf(agentScreen, jobReasoning)(c, argument)
	case "hide":
		thinking, shown = agentconfig.ThinkingHidden, "Hidden"
	case "full":
		thinking, shown = agentconfig.ThinkingOpen, "Expanded"
	case "show":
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

// history opens a page with every message the user and the agent wrote in the session, each in full.
func (c *chat) history(string) (tea.Cmd, bool) {
	var lines []string
	turn := 0
	for _, e := range c.log.entries {
		who := ""
		switch e.message.GetRole() {
		case sessionsv1.Role_ROLE_USER:
			who = "You"
		case sessionsv1.Role_ROLE_ASSISTANT:
			who = "Agent"
		default:
			continue
		}
		turn++
		// The messages are stored text, drawn through safe like the transcript draws them
		body := strings.TrimSpace(safe(e.message.GetText()))
		switch calls := len(e.message.GetToolCalls()); {
		case body != "":
		case calls > 0:
			body = "*Used " + strs.Count(calls, "tool") + ".*"
		default:
			body = "*No messages.*"
		}
		lines = append(lines, fmt.Sprintf("**%s · %d**", who, turn), "", body, "")
	}
	if len(lines) == 0 {
		c.say("/history", "This session has no messages yet.")
		return nil, true
	}
	text := strings.Join(lines, "\n")
	// The messages are rendered off the UI loop for the width and the look, which takes a while for a long session. One rendering runs at a
	// time with a renderer only this page uses. Until the first lines come the page shows a spinner with a note, then it shows the same lines
	// on every frame, and keeps showing the earlier lines while lines for another width or look are rendered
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
	return c.kit.WM.ShowOverlay(c.kit.Hub(c.key+":history", page)), true
}

func (c *chat) copy(number string) (tea.Cmd, bool) {
	back := 1
	echo := strings.TrimSpace("/copy " + number)
	// With no number, what the mouse swept is copied, unless a reply ended here since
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
		c.say(echo, "There is no reply to copy yet.")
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

// Lists every command with its usage and what it does, icebath's commands in one table and skill commands in another. With words, it lists
// only the commands with every word typed somewhere in their name, usage, aliases or help, and with the word skills it lists only the skills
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
		head := "| Command | What it does |"
		if skill {
			head = "| Skill | What it is for |"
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

// /quit: the window quits through its own Quit rather than tea.Quit, because Quit also takes the pictures out of the terminal and gives right
// to left ordering back to a terminal that orders that text itself. With --delete, it asks to confirm, deletes the session, then quits
func (c *chat) quit(argument string) (tea.Cmd, bool) {
	id := c.id
	if argument != "--delete" || id == "" {
		return c.kit.WM.Run(keys.QuitID), true
	}
	on, service := c.on(), c.desk.sessions
	return c.confirm("quit --delete", "Permanently delete this session and its messages, then quit icebath.", func() tea.Cmd {
		deleting := c.await("Deleting the session...")
		return tui.Async(func() func() tea.Cmd {
			// The window holds no read of the session, so the first delete leaves the counts to the server
			_, err := sessions.Resend(c.kit.Env.Ctx, nil, sessions.Reread(service, id, on),
				func(ctx context.Context, read *sessionsv1.Session) (*sessionsv1.DeleteResponse, error) {
					revision, generation := sessions.Fences(read)
					return service.Delete(ctx, &sessionsv1.DeleteRequest{Id: id, Profile: on, ExpectedRevision: revision, ExpectedGeneration: generation})
				})
			return func() tea.Cmd {
				deleting()
				if err != nil {
					c.say("/quit --delete", "The session was not deleted, so icebath stays open. "+sessions.Told(lang.Window(), err, windowClearing))
					return nil
				}
				return c.kit.WM.Run(keys.QuitID)
			}
		})
	}), true
}
