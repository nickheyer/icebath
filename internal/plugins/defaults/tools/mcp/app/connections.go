package app

import (
	"cmp"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

	mcpv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/mcp/v1/mcpv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Reconnect delay after the operation watch stream drops.
const rewatch = 3 * time.Second

// Terminal target states that no longer block the operation.
var resolved = []string{"connected", "skipped", "not_connected"}

// targetWord returns the display label for a connection target state, or "" for a state without one.
func targetWord(state string) string {
	switch state {
	case "pending":
		return "Waiting for you"
	case "initiated":
		return "Connecting"
	case "connected":
		return "Connected"
	case "skipped":
		return "Skipped"
	case "failed":
		return "Failed"
	case "not_connected":
		return "Not connected"
	}
	return ""
}

// actionVerb returns the button label for a requested operation action, or "" for an action without one.
func actionVerb(action string) string {
	switch action {
	case "install":
		return "Add"
	case "enable":
		return "Enable"
	case "authorize":
		return "Sign in to"
	}
	return ""
}

// Header line displayed above the target list on connection cards.
const asked = "The agent asked to connect these MCP servers, which give it more tools."

// connections manages overlay cards for pending manage_connections operations. It watches each session the terminal shows on its own,
// because the server draws a card only for a session a client watches and returns links to every other session.
type connections struct {
	kit     *tui.Kit
	service mcpv1connect.McpServiceClient
	cards   map[string]*connection
	// Active window profile, followed so a profile switch resyncs the watched sessions.
	profile string
	// True once Startup Open has run after SessionDesk registration and layout restoration.
	started bool
	// Cancels every watch stream and the session list subscription.
	stop context.CancelFunc
	// One watch stream per shown session, read and written only on the UI loop, under ctx.
	streams map[tui.Shown]*stream
	ctx     context.Context
}

// stream is the watch of one shown session.
type stream struct {
	cancel context.CancelFunc
}

// connection tracks the overlay card state for a single operation.
type connection struct {
	op *mcpv1.Operation
	// Operation profile sent with all user responses.
	profile string
	hub     *cards.Hub
	// Current view identifier (target name, state, and connect URL).
	subject string
	// True if the user dismissed the card; reopened on the next operation update.
	hidden bool
	ended  bool
}

// reset stops active session and operation watchers and clears connection state for the finished run.
func (c *connections) reset() {
	if c.stop != nil {
		c.stop()
		c.stop = nil
	}
	c.started = false
	c.streams = nil
	c.ctx = nil
	clear(c.cards)
}

// open registers the session watcher after Startup hooks have configured SessionDesk and restored saved sessions.
func (c *connections) open(kit *tui.Kit) tea.Cmd {
	if c.kit != kit {
		c.reset()
	}
	c.kit = kit
	c.started = true
	if kit != nil && kit.Env != nil && kit.Env.Ctx != nil {
		context.AfterFunc(kit.Env.Ctx, func() {
			kit.Apply(func() tea.Cmd {
				if c.kit == kit {
					c.reset()
				}
				return nil
			})
		})
	}
	return c.watch()
}

// watch restarts the subscriptions: one operation watch per session the terminal shows, resynced whenever the session list changes.
func (c *connections) watch() tea.Cmd {
	if c.stop != nil {
		c.stop()
	}
	ctx, stop := context.WithCancel(c.kit.Env.Ctx)
	unwatch := c.kit.WatchSessions(c.sync)
	c.stop = func() {
		unwatch()
		stop()
	}
	c.streams = map[tui.Shown]*stream{}
	c.ctx = ctx
	return c.sync()
}

// sync starts a watch for every newly shown session and stops the watch of a session no longer shown, dismissing its cards.
func (c *connections) sync() tea.Cmd {
	if c.streams == nil {
		return nil
	}
	wanted := map[tui.Shown]bool{}
	for _, shown := range c.kit.Shown() {
		wanted[shown] = true
		if c.streams[shown] == nil {
			c.follow(shown)
		}
	}
	var cmds []tea.Cmd
	for shown, st := range c.streams {
		if wanted[shown] {
			continue
		}
		st.cancel()
		delete(c.streams, shown)
		cmds = append(cmds, c.forget(shown))
	}
	return tea.Batch(cmds...)
}

// follow streams the operations of one shown session, reconnecting on stream failure until the session is no longer shown.
func (c *connections) follow(shown tui.Shown) {
	ctx, cancel := context.WithCancel(c.ctx)
	st := &stream{cancel: cancel}
	c.streams[shown] = st
	// Discard updates from a stream that sync already stopped.
	current := func(then func() tea.Cmd) func() tea.Cmd {
		return func() tea.Cmd {
			if c.streams[shown] != st {
				return nil
			}
			return then()
		}
	}
	go func() {
		for ctx.Err() == nil {
			watched, err := c.service.Watch(ctx, &mcpv1.WatchRequest{Profile: shown.Profile, Session: shown.ID})
			if err == nil {
				for {
					op, err := watched.Receive()
					if err != nil {
						if !errors.Is(err, io.EOF) && ctx.Err() == nil {
							c.kit.Apply(current(func() tea.Cmd { return c.forget(shown) }))
						}
						break
					}
					c.kit.Apply(current(func() tea.Cmd { return c.update(shown.Profile, op) }))
				}
				watched.Close()
			}
			t := time.NewTimer(rewatch)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
		}
	}()
}

// forget dismisses the cards of one session whose stream dropped; the reconnected stream replays its open operation.
func (c *connections) forget(shown tui.Shown) tea.Cmd {
	var cmds []tea.Cmd
	for id, card := range c.cards {
		if card.op.GetSession() == shown.ID && card.profile == shown.Profile {
			card.ended = true
			cmds = append(cmds, c.kit.WM.DismissCard(card.hub))
			delete(c.cards, id)
		}
	}
	return tea.Batch(cmds...)
}

// switched follows the active window profile and resyncs the watched sessions when it changes.
func (c *connections) switched(kit *tui.Kit, value string) tea.Cmd {
	var name string
	yaml.Unmarshal([]byte(value), &name)
	if c.kit != kit {
		c.reset()
		c.kit = kit
	}
	if !c.started {
		c.profile = name
		return nil
	}
	if name == c.profile && c.stop != nil {
		return nil
	}
	c.profile = name
	if c.stop == nil {
		return c.watch()
	}
	return c.sync()
}

// update applies an operation update, dismissing settled cards or updating the active target view.
func (c *connections) update(profile string, op *mcpv1.Operation) tea.Cmd {
	card := c.cards[op.GetId()]
	if card != nil && card.op.GetSeq() > op.GetSeq() {
		return nil
	}
	if card == nil && op.GetSettled() == "" && op.GetSession() != "" && !slices.Contains(c.kit.Sessions(), op.GetSession()) {
		return nil
	}
	if op.GetSettled() != "" {
		if card == nil {
			return nil
		}
		card.ended = true
		delete(c.cards, op.GetId())
		return c.kit.WM.DismissCard(card.hub)
	}
	if card == nil {
		card = &connection{profile: profile}
		c.cards[op.GetId()] = card
	}
	changed := card.op == nil || card.op.GetSeq() != op.GetSeq()
	card.op = op
	view, subject := c.view(card)
	if card.hub == nil {
		card.hub, card.subject = c.kit.Hub(Screen+".connection:"+op.GetId(), view), subject
		card.hub.OnClose(func() tea.Cmd {
			if card.ended || card.hidden {
				return nil
			}
			card.hidden = true
			return c.kit.WM.Toast("The agent is waiting for connections. Open /connections to finish setup.", wm.Info, wm.DefaultToastTTL)
		})
		return c.kit.WM.ShowOverlay(card.hub)
	}
	var cmds []tea.Cmd
	if subject != card.subject {
		card.subject = subject
		cmds = append(cmds, card.hub.Swap(view))
	}
	if card.hidden && changed {
		card.hidden = false
		cmds = append(cmds, c.kit.WM.ShowOverlay(card.hub))
	}
	return tea.Batch(cmds...)
}

// reopen displays all hidden pending connection cards.
func (c *connections) reopen() tea.Cmd {
	var cmds []tea.Cmd
	for _, card := range c.cards {
		if card.hub != nil {
			card.hidden = false
			cmds = append(cmds, c.kit.WM.ShowOverlay(card.hub))
		}
	}
	if len(cmds) == 0 {
		return c.kit.WM.Toast("No pending connections.", wm.Info, wm.DefaultToastTTL)
	}
	return tea.Batch(cmds...)
}

// active returns the first target waiting on user input or with a tool discovery error, or nil if none.
func active(op *mcpv1.Operation) *mcpv1.Target {
	for _, target := range op.GetTargets() {
		if !slices.Contains(resolved, target.GetState()) || target.GetState() == "connected" && target.GetDiscoveryError() != "" {
			return target
		}
	}
	return nil
}

// lines formats the connection card header, target status rows, and deadline footer.
func (c *connections) lines(op *mcpv1.Operation) []string {
	t := c.kit.Env.Theme
	targets := make([]string, len(op.GetTargets()))
	for i, target := range op.GetTargets() {
		mark, line := targetLine(target.GetName(), target.GetState(), target.GetDetail(), 0, t)
		targets[i] = mark + " " + line
	}
	var deadline []string
	if op.GetDeadline() != nil && op.GetSettled() == "" {
		deadline = []string{render.Dim("The agent waits until "+op.GetDeadline().AsTime().Local().Format("15:04")+", then continues with the "+
			"connected servers.", t)}
	}
	return render.Blocks([]string{asked}, targets, deadline)
}

// view builds the card view for the next pending target and returns its subject key.
func (c *connections) view(card *connection) (wm.Card, string) {
	op := card.op
	target := active(op)
	answer := func(status string, env map[string]string, settle bool) tea.Cmd {
		var answers []*mcpv1.TargetAnswer
		busy := "Going on..."
		if target != nil && !settle {
			answers = append(answers, &mcpv1.TargetAnswer{Name: target.GetName(), Status: status, Env: env})
			busy = "Skipping " + plain(target.GetName()) + "..."
			if status == "approved" {
				busy = "Connecting " + plain(target.GetName()) + "..."
			}
		}
		id := op.GetId()
		card.hub.Busy(busy)
		return tui.Call(card.hub, func() (*mcpv1.RespondResponse, error) {
			return c.service.Respond(c.kit.Env.Ctx, &mcpv1.RespondRequest{Id: id, Answers: answers, Settle: settle, Profile: card.profile,
				Session: op.GetSession()})
		}, func(*mcpv1.RespondResponse) tea.Cmd {
			card.hub.Quiet()
			return nil
		})
	}
	// Start time for the waiting spinner animation.
	since := time.Now()
	// page constructs a card page with an optional spinner frame.
	page := func(subject string, lines func() []string, hints []wm.Hint, actions map[string]func(*cards.Page) tea.Cmd, waits bool) (wm.Card, string) {
		// Default Enter to the first hint action when no continue action is defined.
		if _, own := actions["mcp.connection.continue"]; !own && len(hints) > 0 {
			actions["mcp.connection.continue"] = actions[hints[0].Action]
		}
		spec := cards.PageSpec{
			Title:   "MCP connection",
			Key:     Screen + ".connection:" + op.GetId() + ":" + subject,
			Context: connectionContext,
			Lines: func(int) []string {
				return render.Blocks(c.lines(card.op), lines())
			},
			Hints:   func(*cards.Page) []wm.Hint { return hints },
			Actions: actions,
		}
		if waits {
			spec.Frame = func() (int, bool) { return cards.SpinFrame(since), true }
		}
		return cards.NewPage(c.kit.Env, spec), subject
	}
	if display := op.GetDisplay(); display != nil {
		return page("display", func() []string {
			out := []string{"The agent asked you to look over your MCP servers. Connect any you want from /mcp, then continue."}
			if suggested := display.GetSuggested(); len(suggested) > 0 {
				names := make([]string, len(suggested))
				for i, name := range suggested {
					names[i] = plain(name)
				}
				out = append(out, "Suggested: "+strings.Join(names, ", ")+".")
			}
			return out
		}, []wm.Hint{{Action: "mcp.connection.continue"}}, map[string]func(*cards.Page) tea.Cmd{
			"mcp.connection.continue": func(*cards.Page) tea.Cmd { return answer("", nil, true) },
		}, false)
	}
	if target == nil {
		return page("finishing", func() []string { return []string{cards.Spinning("Finishing...", since, c.kit.Env.Theme)} }, nil, nil, true)
	}
	// Sanitize untrusted server names, instructions, and links for display while keeping raw values for RPC calls.
	name, shown := target.GetName(), plain(target.GetName())
	subject := name + ":" + target.GetState() + ":" + target.GetConnectUrl()
	notes := func() []string {
		var out []string
		for _, line := range []string{target.GetInstructions(), target.GetDiscoveryError()} {
			if line = plain(line); line != "" {
				out = append(out, line)
			}
		}
		// What the server will run or contact, shown before the user consents.
		if launch := target.GetLaunch(); launch != nil && target.GetState() == "pending" {
			verb := "Runs"
			if launch.GetKind() == "remote" {
				verb = "Contacts"
			}
			out = append(out, verb+": "+plain(launch.GetTarget()))
			if env := launch.GetEnv(); len(env) > 0 {
				out = append(out, "Adds environment variables: "+plain(strings.Join(env, ", ")))
			}
			if cwd := launch.GetCwd(); cwd != "" {
				out = append(out, "Starts in: "+plain(cwd))
			}
		}
		return out
	}
	skip := func(*cards.Page) tea.Cmd { return answer("skipped", nil, false) }
	wake := func(*cards.Page) tea.Cmd {
		id := op.GetId()
		card.hub.Busy("Checking " + shown + " again...")
		return tui.Call(card.hub, func() (*mcpv1.WakeResponse, error) {
			return c.service.Wake(c.kit.Env.Ctx, &mcpv1.WakeRequest{Id: id, Profile: card.profile, Session: op.GetSession()})
		}, func(*mcpv1.WakeResponse) tea.Cmd { return card.hub.Done("Checking " + shown + " again.") })
	}
	link := strings.TrimSpace(target.GetConnectUrl())
	switch {
	case target.GetState() == "connected":
		return page(subject, func() []string {
			return append([]string{render.Good("Signed in to "+shown+", but its tools aren't listed yet.", c.kit.Env.Theme)}, notes()...)
		}, []wm.Hint{{Action: "mcp.connection.continue"}}, map[string]func(*cards.Page) tea.Cmd{
			"mcp.connection.continue": func(*cards.Page) tea.Cmd { return answer("", nil, true) },
		}, false)
	case target.GetState() == "failed":
		return page(subject, func() []string {
			out := notes()
			if strings.TrimSpace(target.GetDetail()) == "" {
				out = append(out, "Couldn't connect "+shown+".")
			}
			return out
		}, []wm.Hint{{Action: "mcp.connection.retry"}, {Action: "mcp.connection.skip"}}, map[string]func(*cards.Page) tea.Cmd{
			"mcp.connection.retry": func(*cards.Page) tea.Cmd {
				id := op.GetId()
				card.hub.Busy("Trying " + shown + " again...")
				return tui.Call(card.hub, func() (*mcpv1.RetryResponse, error) {
					return c.service.Retry(c.kit.Env.Ctx, &mcpv1.RetryRequest{Id: id, Names: []string{name}, Profile: card.profile,
						Session: op.GetSession()})
				}, func(*mcpv1.RetryResponse) tea.Cmd {
					card.hub.Quiet()
					return nil
				})
			},
			"mcp.connection.skip": skip,
		}, false)
	case link != "":
		hints := []wm.Hint{{Action: "mcp.connection.open"}, {Action: "mcp.connection.copy"}, {Action: "mcp.connection.wake"}, {Action: "mcp.connection.skip"}}
		if target.GetSignin() != "" {
			hints = append(hints, wm.Hint{Action: "mcp.connection.paste"})
		}
		view, subject := page(subject, func() []string {
			return append(notes(), "Finish connecting "+shown+" in your browser at this link:", render.Warm(plain(link), c.kit.Env.Theme))
		}, hints, map[string]func(*cards.Page) tea.Cmd{
			"mcp.connection.open":  func(*cards.Page) tea.Cmd { return open(c.kit, card.hub, link) },
			"mcp.connection.copy":  func(*cards.Page) tea.Cmd { return copyLink(c.kit, card.hub, link) },
			"mcp.connection.paste": func(*cards.Page) tea.Cmd { return paste(c.kit, card.hub, c.service, card.profile, target.GetSignin()) },
			"mcp.connection.wake":  wake,
			"mcp.connection.skip":  skip,
		}, false)
		return view, subject
	case target.GetState() == "initiated":
		return page(subject, func() []string {
			return append(notes(), cards.Spinning("Connecting "+shown+"...", since, c.kit.Env.Theme))
		}, []wm.Hint{{Action: "mcp.connection.wake"}, {Action: "mcp.connection.skip"}}, map[string]func(*cards.Page) tea.Cmd{
			"mcp.connection.wake": wake,
			"mcp.connection.skip": skip,
		}, true)
	}
	var fields []cards.Field
	for _, spec := range target.GetRequired() {
		kind := cards.FieldText
		if spec.GetSecret() {
			kind = cards.FieldSecret
		}
		help := cmp.Or(strs.Full(plain(spec.GetPrompt())), "The value "+shown+" asks for.")
		fields = append(fields, cards.Field{ID: spec.GetName(), Label: plain(spec.GetName()), Kind: kind, Value: plain(spec.GetDefault()),
			Required: spec.GetRequired(), Help: help})
	}
	verb := cmp.Or(actionVerb(target.GetAction()), "Connect")
	return cards.NewForm(c.kit.Env, cards.FormSpec{
		Title:  verb + " " + shown,
		Intro:  render.Blocks(c.lines(op), append(notes(), "Esc continues without "+shown+".")),
		Fields: fields,
		Submit: strings.TrimSuffix(verb, " to"),
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			env := map[string]string{}
			for _, spec := range target.GetRequired() {
				if value := strings.TrimSpace(values[spec.GetName()]); value != "" {
					env[spec.GetName()] = value
				}
			}
			return answer("approved", env, false)
		},
		Cancel: func(*cards.Form) tea.Cmd { return answer("skipped", nil, false) },
	}), subject
}
