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

// Wait before watching the connections again after the stream broke
const rewatch = 3 * time.Second

// States a connection target no longer waits in
var resolved = map[string]bool{"connected": true, "skipped": true, "not_connected": true}

// targetWords maps each connection target state to the words that show it
var targetWords = map[string]string{"pending": "Waiting for you", "initiated": "Connecting", "connected": "Connected", "skipped": "Skipped",
	"failed": "Failed", "not_connected": "Not connected"}

// Words on the button that answers a target, by what the agent asked
var verbs = map[string]string{"install": "Add", "enable": "Enable", "authorize": "Sign in to"}

// asked is the line above the servers on a connection card, and explains why the card appeared
const asked = "The agent asked to connect these MCP servers, which give it more tools."

// connections keeps a card for each operation that the agent starts with a manage_connections call, and shows the card while its operation
// waits on the user
type connections struct {
	kit     *tui.Kit
	service mcpv1connect.McpServiceClient
	cards   map[string]*connection
	// profile is the window profile from the last switch, and the watcher follows operations in this profile. It is empty before the first
	// switch, and the server then uses the active window profile
	profile string
	// stop ends the stream for the watched profile. It is nil before the first stream opens
	stop context.CancelFunc
	// epoch counts the streams opened so far. The watcher drops an update from a stream that ended for a profile switch
	epoch int
}

// connection is the card for one operation
type connection struct {
	op *mcpv1.Operation
	// profile is the operation profile. Every answer for the operation sends this profile
	profile string
	hub     *cards.Hub
	// subject records what the hub view shows: the target name, its state and its link
	subject string
	// hidden reports whether the user put the card away. The next operation change shows the card again
	hidden bool
	ended  bool
}

// watch follows operations in every session for the window profile until the window switches profiles or the app ends. It opens the stream
// again whenever the stream breaks, and first ends the stream for the profile it watched before
func (c *connections) watch() {
	if c.stop != nil {
		c.stop()
	}
	ctx, stop := context.WithCancel(c.kit.Env.Ctx)
	c.epoch++
	c.stop = stop
	profile, epoch := c.profile, c.epoch
	// current drops each update from a stream that a newer stream replaced, because that update belongs to a profile the window left
	current := func(then func() tea.Cmd) func() tea.Cmd {
		return func() tea.Cmd {
			if c.epoch != epoch {
				return nil
			}
			return then()
		}
	}
	go func() {
		for ctx.Err() == nil {
			stream, err := c.service.Watch(ctx, &mcpv1.WatchRequest{Profile: profile})
			if err == nil {
				for {
					op, err := stream.Receive()
					if err != nil {
						if !errors.Is(err, io.EOF) && ctx.Err() == nil {
							c.kit.Apply(current(c.clear))
						}
						break
					}
					c.kit.Apply(current(func() tea.Cmd { return c.update(profile, op) }))
				}
				stream.Close()
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(rewatch):
			}
		}
	}()
}

// switched handles an active profile change: it drops the cards for the old profile and watches operations in the new profile. It does
// nothing when the watched profile has not changed
func (c *connections) switched(kit *tui.Kit, value string) tea.Cmd {
	var name string
	yaml.Unmarshal([]byte(value), &name)
	c.kit = kit
	if name == c.profile && c.stop != nil {
		return nil
	}
	c.profile = name
	cleared := c.clear()
	c.watch()
	return cleared
}

// clear drops every card when the server that ran their operations is gone or the window is on another profile
func (c *connections) clear() tea.Cmd {
	var cmds []tea.Cmd
	for id, card := range c.cards {
		card.ended = true
		cmds = append(cmds, c.kit.WM.DismissCard(card.hub))
		delete(c.cards, id)
	}
	return tea.Batch(cmds...)
}

// update shows the current operation state. It closes the card once the operation settles, and otherwise shows the view for the target that
// waits on the user. It skips a new operation from a session that no window in this app shows, and leaves that operation to the app that
// shows the session. A new card keeps the watched profile, and every answer from the card uses that profile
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

// Shows every open card again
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

// active returns the first operation target that waits on the user: a target that is not resolved, or a target that connected but could not
// list its tools. It returns nil when no target waits
func active(op *mcpv1.Operation) *mcpv1.Target {
	for _, target := range op.GetTargets() {
		if !resolved[target.GetState()] || target.GetState() == "connected" && target.GetDiscoveryError() != "" {
			return target
		}
	}
	return nil
}

// lines returns what the card is, then a line for each target with the same mark and words as the tool's result, then when the agent
// stops waiting, each a block.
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

// view builds the card view for the target that waits on the user, and returns the subject that identifies the view
func (c *connections) view(card *connection) (wm.Card, string) {
	op := card.op
	target := active(op)
	t := c.kit.Env.Theme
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
			return c.service.Respond(c.kit.Env.Ctx, &mcpv1.RespondRequest{Id: id, Answers: answers, Settle: settle, Profile: card.profile})
		}, func(*mcpv1.RespondResponse) tea.Cmd {
			card.hub.Quiet()
			return nil
		})
	}
	// since is the time the view was built. The spinner on a view that waits for the server counts from this time
	since := time.Now()
	// page builds a card page. A waiting page shows its text beside a spinner, and the spinner turns while the page is on screen
	page := func(subject string, lines func() []string, hints []wm.Hint, actions map[string]func(*cards.Page) tea.Cmd, waits bool) (wm.Card, string) {
		// Enter is the continue key. When a page has no continue action, Enter runs the first button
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
	if target == nil {
		return page("finishing", func() []string { return []string{cards.Spinning("Finishing...", since, c.kit.Env.Theme)} }, nil, nil, true)
	}
	// The server names itself, words its instructions and its errors, and gives the sign-in link, so what the card shows of them is made
	// safe to draw, while the calls keep the name and the link as the server gave them
	name, shown := target.GetName(), plain(target.GetName())
	subject := name + ":" + target.GetState() + ":" + target.GetConnectUrl()
	notes := func() []string {
		var out []string
		for _, line := range []string{target.GetInstructions(), target.GetDiscoveryError()} {
			if line = plain(line); line != "" {
				out = append(out, line)
			}
		}
		return out
	}
	skip := func(*cards.Page) tea.Cmd { return answer("skipped", nil, false) }
	wake := func(*cards.Page) tea.Cmd {
		id := op.GetId()
		card.hub.Busy("Checking " + shown + " again...")
		return tui.Call(card.hub, func() (*mcpv1.WakeResponse, error) {
			return c.service.Wake(c.kit.Env.Ctx, &mcpv1.WakeRequest{Id: id, Profile: card.profile})
		}, func(*mcpv1.WakeResponse) tea.Cmd { return card.hub.Done("Checking " + shown + " again.") })
	}
	link := strings.TrimSpace(target.GetConnectUrl())
	switch {
	case target.GetState() == "connected":
		return page(subject, func() []string {
			return append([]string{render.Good("Signed in to "+shown+", but its tools aren't listed yet.", t)}, notes()...)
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
					return c.service.Retry(c.kit.Env.Ctx, &mcpv1.RetryRequest{Id: id, Names: []string{name}, Profile: card.profile})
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
			return append(notes(), "Finish connecting "+shown+" in your browser at this link:", render.Warm(plain(link), t))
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
	verb := cmp.Or(verbs[target.GetAction()], "Connect")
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
