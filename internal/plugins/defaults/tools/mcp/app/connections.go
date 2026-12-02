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

// Words the states of a connection target are shown by
var targetWords = map[string]string{"pending": "Waiting for you", "initiated": "Connecting", "connected": "Connected", "skipped": "Skipped",
	"failed": "Failed", "not_connected": "Not connected"}

// Words on the button that answers a target, by what the agent asked
var verbs = map[string]string{"install": "Add", "enable": "Turn on", "authorize": "Sign in to"}

// What a connection card is, said above its servers
const asked = "The agent asked to connect these MCP servers, which give it more tools."

// Connection cards of the operations the agent's manage_connections calls run, one per operation, drawn while it waits on the user
type connections struct {
	kit     *tui.Kit
	service mcpv1connect.McpServiceClient
	cards   map[string]*connection
	// Profile the window runs on as last heard, whose operations are watched; empty before, which the server reads as the window's
	profile string
	// Ends the stream of the profile watched, nil before one is opened
	stop context.CancelFunc
	// Streams opened so far, so what one ended for a switch of profile still hands over is dropped
	epoch int
}

// Card of one operation
type connection struct {
	op *mcpv1.Operation
	// Profile the operation is of, which every answer to it names
	profile string
	hub     *cards.Hub
	// What the view in the hub was built for: the target, its state and link
	subject string
	// The user put the card away; the next change of the operation shows it again
	hidden bool
	ended  bool
}

// Watches the operations of every session of the profile the window runs on until the window switches to another or the app ends, the
// stream opened again whenever it breaks; the stream of the profile watched before ends
func (c *connections) watch() {
	if c.stop != nil {
		c.stop()
	}
	ctx, stop := context.WithCancel(c.kit.Env.Ctx)
	c.epoch++
	c.stop = stop
	profile, epoch := c.profile, c.epoch
	// What a stream hands over once a newer one took its place is of a profile the window left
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

// The window switched to another profile: the cards of the one it left go, and the operations of the one it is on are watched from now on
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

// Drops every card, the server that ran their operations gone or the window on another profile
func (c *connections) clear() tea.Cmd {
	var cmds []tea.Cmd
	for id, card := range c.cards {
		card.ended = true
		cmds = append(cmds, c.kit.WM.DismissCard(card.hub))
		delete(c.cards, id)
	}
	return tea.Batch(cmds...)
}

// Shows the operation as it stands: its card closed once it settled, else the view of the target that waits on the user. An operation of
// a session no window of this app shows is left to the app that shows it. The card answers the operation on the profile it was watched on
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
			return c.kit.WM.Toast("The agent waits until you finish connecting. Type /connections to see what it waits on.", wm.Info, wm.DefaultToastTTL)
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
		return c.kit.WM.Toast("No connection is waiting for you.", wm.Info, wm.DefaultToastTTL)
	}
	return tea.Batch(cmds...)
}

// First target of the operation that waits on the user: one not resolved, or one that connected while its tools could not be read
func active(op *mcpv1.Operation) *mcpv1.Target {
	for _, target := range op.GetTargets() {
		if !resolved[target.GetState()] || target.GetState() == "connected" && target.GetDiscoveryError() != "" {
			return target
		}
	}
	return nil
}

// What the card is, then a line for each target: its name, state and detail
func (c *connections) lines(op *mcpv1.Operation) []string {
	t := c.kit.Env.Theme
	out := []string{asked, ""}
	for _, target := range op.GetTargets() {
		line := target.GetName() + " · " + cmp.Or(targetWords[target.GetState()], target.GetState())
		if detail := strings.TrimSpace(target.GetDetail()); detail != "" {
			line += " · " + detail
		}
		switch target.GetState() {
		case "connected":
			line = render.Good(line, t)
		case "failed":
			line = render.Warm(line, t)
		case "skipped", "not_connected":
			line = render.Dim(line, t)
		}
		out = append(out, line)
	}
	// When the agent stops waiting and goes on with the servers it has
	if op.GetDeadline() != nil && op.GetSettled() == "" {
		out = append(out, "", render.Dim("The agent waits until "+op.GetDeadline().AsTime().Local().Format("15:04")+", then goes on with the servers it has.", t))
	}
	return out
}

// View of the card for the target that waits on the user, and what it was built for
func (c *connections) view(card *connection) (wm.Card, string) {
	op := card.op
	target := active(op)
	t := c.kit.Env.Theme
	answer := func(status string, env map[string]string, settle bool) tea.Cmd {
		var answers []*mcpv1.TargetAnswer
		busy := "Going on…"
		if target != nil && !settle {
			answers = append(answers, &mcpv1.TargetAnswer{Name: target.GetName(), Status: status, Env: env})
			busy = "Skipping " + target.GetName() + "…"
			if status == "approved" {
				busy = "Connecting " + target.GetName() + "…"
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
	// When the view was built, which the spinner of a view that waits on the server turns from
	since := time.Now()
	// A page of the card; one that waits says so beside a spinner, which turns while it shows
	page := func(subject string, lines func() []string, hints []wm.Hint, actions map[string]func(*cards.Page) tea.Cmd, waits bool) (wm.Card, string) {
		// Enter, the key of going on, runs the first button where going on is not offered
		if _, own := actions["mcp.connection.continue"]; !own && len(hints) > 0 {
			actions["mcp.connection.continue"] = actions[hints[0].Action]
		}
		spec := cards.PageSpec{
			Title:   "MCP connection",
			Key:     Screen + ".connection:" + op.GetId() + ":" + subject,
			Context: connectionContext,
			Lines: func(int) []string {
				return append(c.lines(card.op), append([]string{""}, lines()...)...)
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
		return page("finishing", func() []string { return []string{cards.Spinning("Finishing…", since, c.kit.Env.Theme)} }, nil, nil, true)
	}
	name := target.GetName()
	subject := name + ":" + target.GetState() + ":" + target.GetConnectUrl()
	notes := func() []string {
		var out []string
		for _, line := range []string{target.GetInstructions(), target.GetDiscoveryError()} {
			if line = strings.TrimSpace(line); line != "" {
				out = append(out, line)
			}
		}
		return out
	}
	skip := func(*cards.Page) tea.Cmd { return answer("skipped", nil, false) }
	wake := func(*cards.Page) tea.Cmd {
		id := op.GetId()
		card.hub.Busy("Checking " + name + " again…")
		return tui.Call(card.hub, func() (*mcpv1.WakeResponse, error) {
			return c.service.Wake(c.kit.Env.Ctx, &mcpv1.WakeRequest{Id: id, Profile: card.profile})
		}, func(*mcpv1.WakeResponse) tea.Cmd { return card.hub.Say("Checking "+name+" again…", cards.NoteInfo) })
	}
	link := strings.TrimSpace(target.GetConnectUrl())
	switch {
	case target.GetState() == "connected":
		return page(subject, func() []string {
			return append([]string{render.Good("Signed in to "+name+", but its tools aren't listed yet.", t)}, notes()...)
		}, []wm.Hint{{Action: "mcp.connection.continue"}}, map[string]func(*cards.Page) tea.Cmd{
			"mcp.connection.continue": func(*cards.Page) tea.Cmd { return answer("", nil, true) },
		}, false)
	case target.GetState() == "failed":
		return page(subject, func() []string {
			out := notes()
			if strings.TrimSpace(target.GetDetail()) == "" {
				out = append(out, "Couldn't connect "+name+".")
			}
			return out
		}, []wm.Hint{{Action: "mcp.connection.retry"}, {Action: "mcp.connection.skip"}}, map[string]func(*cards.Page) tea.Cmd{
			"mcp.connection.retry": func(*cards.Page) tea.Cmd {
				id := op.GetId()
				card.hub.Busy("Trying " + name + " again…")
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
			return append(notes(), "Finish connecting "+name+" in your browser at this link:", render.Warm(link, t))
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
			return append(notes(), cards.Spinning("Connecting "+name+"…", since, c.kit.Env.Theme))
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
		help := cmp.Or(strs.Full(spec.GetPrompt()), "The value "+name+" asks for.")
		if !spec.GetRequired() {
			help = strings.TrimSpace(help + "\nLeave empty to go without it.")
		}
		fields = append(fields, cards.Field{ID: spec.GetName(), Label: spec.GetName(), Kind: kind, Value: spec.GetDefault(), Required: spec.GetRequired(),
			Help: help})
	}
	verb := cmp.Or(verbs[target.GetAction()], "Connect")
	return cards.NewForm(c.kit.Env, cards.FormSpec{
		Title:  verb + " " + name,
		Intro:  append(append(c.lines(op), notes()...), "Esc goes on without "+name+"."),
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
