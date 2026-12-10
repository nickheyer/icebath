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
var resolved = map[string]bool{"connected": true, "skipped": true, "not_connected": true}

// Display labels for connection target states.
var targetWords = map[string]string{"pending": "Waiting for you", "initiated": "Connecting", "connected": "Connected", "skipped": "Skipped",
	"failed": "Failed", "not_connected": "Not connected"}

// Action button labels keyed by requested operation action.
var verbs = map[string]string{"install": "Add", "enable": "Enable", "authorize": "Sign in to"}

// Header line displayed above the target list on connection cards.
const asked = "The agent asked to connect these MCP servers, which give it more tools."

// connections manages overlay cards for pending manage_connections operations.
type connections struct {
	kit     *tui.Kit
	service mcpv1connect.McpServiceClient
	cards   map[string]*connection
	// Watched window profile; empty falls back to the active window profile on the server.
	profile string
	// Cancels the active watch stream.
	stop context.CancelFunc
	// Stream generation counter used to discard updates from superseded streams.
	epoch int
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

// watch subscribes to operation updates for the watched profile, reconnecting on stream failure.
func (c *connections) watch() {
	if c.stop != nil {
		c.stop()
	}
	ctx, stop := context.WithCancel(c.kit.Env.Ctx)
	c.epoch++
	c.stop = stop
	profile, epoch := c.profile, c.epoch
	// Discard updates from superseded watch streams after a profile switch.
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

// switched updates the watched profile and clears stale cards when the active profile changes.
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

// clear dismisses all active connection cards.
func (c *connections) clear() tea.Cmd {
	var cmds []tea.Cmd
	for id, card := range c.cards {
		card.ended = true
		cmds = append(cmds, c.kit.WM.DismissCard(card.hub))
		delete(c.cards, id)
	}
	return tea.Batch(cmds...)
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
		if !resolved[target.GetState()] || target.GetState() == "connected" && target.GetDiscoveryError() != "" {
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
