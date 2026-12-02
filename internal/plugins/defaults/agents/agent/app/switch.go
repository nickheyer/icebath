package app

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// How often the app looks at what the server's open sessions do: while one works, and while none does
const (
	pollBusy = 1500 * time.Millisecond
	pollIdle = 10 * time.Second
)

// What an open session is doing, as the background notices tell it apart
const (
	phaseIdle    = "idle"
	phaseBusy    = "busy"
	phaseWaiting = "waiting"
)

// Id of this window, which the server counts the sessions it holds open by
func windowID() string {
	return "tui-" + strs.Random(8)
}

// Starts the desk's look at what the server's open sessions do, the first time a screen of the desk opens
func (d *desk) begin() tea.Cmd {
	if d.polling {
		return nil
	}
	d.polling = true
	return d.poll()
}

// Follows whether this terminal keeps a breadcrumb of the session it shows
func (d *desk) follow(_ *tui.Kit, value string) tea.Cmd {
	// A toggle written as ${NAME} comes as the text its variable holds, which reads as on or off as the server reads it; on for none
	var held any
	d.crumbs = yaml.Unmarshal([]byte(value), &held) != nil || held == nil || app.On(value)
	return nil
}

// Label a session is named by in notices: its title, else the start of its id
func label(id, title string) string {
	if title != "" {
		return title
	}
	return id[:min(12, len(id))]
}

// Notes the session a chat shows: this terminal's breadcrumb points at it, and it is no session left behind
func (d *desk) showing(c *chat) tea.Cmd {
	delete(d.left, c.id)
	return d.remember(c)
}

// Writes this terminal's breadcrumb to the chat's session, when breadcrumbs are kept
func (d *desk) remember(c *chat) tea.Cmd {
	id, directory := c.id, d.kit.Env.WorkDir()
	if !d.crumbs || id == "" {
		return nil
	}
	return tui.Async(func() func() tea.Cmd {
		// Breadcrumbs are kept by terminal, so they live in icebath's own folder rather than a profile's
		if root, _, err := profile.Home(); err == nil {
			sessions.Remember(root, id, directory)
		}
		return func() tea.Cmd { return nil }
	})
}

// Session a chat here left running on the server: the label notices name it by, and the profile it runs on
type leftSession struct {
	label, profile string
}

// Notes the session a chat leaves, which keeps running on the server, so the window hears when it finishes or waits on the user
func (d *desk) leave(c *chat) {
	if c.id == "" {
		return
	}
	// What the summary as the app quits says of it is kept, when the person wrote to it here
	d.remembered(c)
	d.left[c.id] = leftSession{label: label(c.id, c.title), profile: c.on()}
	if c.log.busy {
		d.phases[c.id] = phaseBusy
	}
}

// Whether a chat of this window shows the session
func (d *desk) shows(id string) *chat {
	for _, c := range d.chats {
		if c.id == id {
			return c
		}
	}
	return nil
}

// Shows the session in this chat in place of its own, which keeps running on the server when it was working
func (c *chat) switchTo(session *sessionsv1.Session) tea.Cmd {
	if session.GetId() == c.id {
		return nil
	}
	if other := c.desk.shows(session.GetId()); other != nil {
		return c.kit.WM.Focus(other)
	}
	running := c.log.busy
	c.reset()
	c.id, c.title, c.profile = session.GetId(), session.GetTitle(), cmp.Or(session.GetProfile(), c.profile)
	if running {
		c.log.note("Switched sessions. The one before keeps working, and /sessions lists it.")
	}
	cmds := []tea.Cmd{c.watch(openingWords), c.moved()}
	if c.title == "" {
		cmds = append(cmds, c.retitle())
	}
	return tea.Batch(cmds...)
}

// Looks at what the server's open sessions do, telling the window when one it left finishes its turn or waits on the user, and at what the
// server has to tell the person, and looks again
func (d *desk) poll() tea.Cmd {
	profiles := d.running()
	return tea.Batch(d.hear(), tui.Async(func() func() tea.Cmd {
		live, listed, err := d.live(profiles)
		return func() tea.Cmd {
			wait := pollIdle
			if err == nil {
				if d.heard(live, listed) {
					wait = pollBusy
				}
			}
			// The wait coming to its end changes nothing that shows, so nothing is drawn again for it
			return tui.After(d.kit.Env.Ctx, wait, d.poll)
		}
	}))
}

// Profiles the sessions of this window run on, read on the app's loop: the window's own by the empty name, then each other one a chat here
// shows a session of or a session it left runs on
func (d *desk) running() []string {
	profiles := []string{""}
	for _, c := range d.chats {
		if on := c.on(); c.id != "" && !slices.Contains(profiles, on) {
			profiles = append(profiles, on)
		}
	}
	for _, held := range d.left {
		if !slices.Contains(profiles, held.profile) {
			profiles = append(profiles, held.profile)
		}
	}
	return profiles
}

// Sessions the server holds open on each of the profiles, the window's for the empty name, each once, as the server lists each profile's
// apart, and the profiles whose sessions were listed. Only the first profile, the window's own, failing is an error: another one that
// fails, such as a profile deleted since, lists none this time
func (d *desk) live(profiles []string) ([]*agentv1.LiveSession, map[string]bool, error) {
	var live []*agentv1.LiveSession
	seen, listed := map[string]bool{}, map[string]bool{}
	for i, name := range profiles {
		response, err := d.agents.Live(d.kit.Env.Ctx, &agentv1.LiveRequest{Profile: name})
		switch {
		case err != nil && i == 0:
			return nil, nil, err
		case err != nil:
			continue
		}
		listed[name] = true
		for _, session := range response.GetSessions() {
			if !seen[session.GetSessionId()] {
				seen[session.GetSessionId()] = true
				live = append(live, session)
			}
		}
	}
	return live, listed, nil
}

// Asks the server what it has to tell the person, such as a session database it set aside, on the window's profile and on each other
// profile a chat here runs on, and shows each once
func (d *desk) hear() tea.Cmd {
	profiles := []string{""}
	for _, c := range d.chats {
		if on := c.on(); !slices.Contains(profiles, on) {
			profiles = append(profiles, on)
		}
	}
	return tui.Async(func() func() tea.Cmd {
		var notices []string
		for _, name := range profiles {
			if response, err := d.sessions.Notices(d.kit.Env.Ctx, &sessionsv1.NoticesRequest{Profile: name}); err == nil {
				notices = append(notices, response.GetNotices()...)
			}
		}
		return func() tea.Cmd {
			var cmds []tea.Cmd
			for _, text := range notices {
				// With no chat open the person still reads it, in a toast
				if !d.announce(text) {
					cmds = append(cmds, wm.Notify(text, wm.Warn))
				}
			}
			return tea.Batch(cmds...)
		}
	})
}

// Takes in what the sessions of this window do, those its chats show and those it left running, announcing the changes of those left;
// whether any works. The sessions other windows and profiles keep on the server are theirs alone, so they count for nothing here; one of a
// profile whose sessions were not listed this time is kept as it stood
func (d *desk) heard(live []*agentv1.LiveSession, listed map[string]bool) bool {
	working, unseen := false, 0
	open := map[string]bool{}
	for _, session := range live {
		id := session.GetSessionId()
		open[id] = true
		held, left := d.left[id]
		name := held.label
		shown := d.shows(id) != nil
		if !left && !shown {
			continue
		}
		phase := phaseIdle
		switch {
		case session.GetWaiting():
			phase = phaseWaiting
		case session.GetBusy():
			phase, working = phaseBusy, true
		}
		before := d.phases[id]
		d.phases[id] = phase
		if shown {
			continue
		}
		unseen++
		if before == phase {
			continue
		}
		switch {
		case phase == phaseWaiting:
			d.announce(fmt.Sprintf("The session “%s” in the background is waiting for your answer. %s lists your sessions.", name, d.sessionsKey()))
		case before == phaseBusy && phase == phaseIdle:
			d.announce(fmt.Sprintf("The session “%s” in the background finished its reply. %s lists your sessions.", name, d.sessionsKey()))
		}
	}
	// A session no longer open, unless its profile's could not be read
	gone := func(id string) bool {
		if open[id] {
			return false
		}
		on := ""
		if held, left := d.left[id]; left {
			on = held.profile
		} else if c := d.shows(id); c != nil {
			on = c.on()
		}
		return on == "" || listed[on]
	}
	for id := range d.phases {
		if gone(id) {
			delete(d.phases, id)
		}
	}
	for id := range d.left {
		if gone(id) {
			delete(d.left, id)
		}
	}
	d.unseen = unseen
	return working
}

// Key that opens the sessions screen, as notices name it
func (d *desk) sessionsKey() string {
	if bound := d.kit.WM.Keys().Display("open." + sessionsScreen); bound != "" {
		return bound
	}
	return "/sessions"
}

// Puts a line in the transcript the person looks at; false when no chat is open
func (d *desk) announce(text string) bool {
	target, _ := d.kit.Focused().(*chat)
	if target == nil && len(d.chats) > 0 {
		target = d.chats[len(d.chats)-1]
	}
	if target != nil {
		target.log.note(text)
	}
	return target != nil
}

// Dial on the bar counting the sessions this window left open on the server that none of its chats shows
func (d *desk) dial(status *wm.Status) {
	if d.unseen == 0 {
		return
	}
	// The bar asks on every frame, and the words are made again only once the count moved
	if d.unseenSaid.count != d.unseen {
		d.unseenSaid = unseenWords{count: d.unseen, text: strs.Count(d.unseen, "session") + " in the background"}
	}
	status.Dials = append(status.Dials, wm.Segment{Text: d.unseenSaid.text, Action: "open." + sessionsScreen})
}

// Words of the dial that counts the sessions in the background, and the count they were made for
type unseenWords struct {
	count int
	text  string
}
