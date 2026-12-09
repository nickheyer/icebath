// Package app draws the Updates page in the settings menu. The page shows the running build and how it was installed, the channel it
// follows, the result of the last check for a newer version, every update step while the update runs, the update history and the update
// settings
package app

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	updatesconfig "github.com/nickheyer/icebath/v2/internal/update/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	updatev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/update/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/update/v1/updatev1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen identifies the Updates screen. notices identifies a screen without a page that shows update notices in the window
const (
	Screen  = "update"
	notices = "update.notices"
)

type screens struct {
	// local connects to the server in this process. That server relays requests from an update in another process to this window, such as
	// a request to close once its work is done
	local *connect.Client
}

func Register(host *app.App, local *connect.Client) {
	host.Register(screens{local: local})
}

func (s screens) Screens(conn *connect.Client) []tui.Screen {
	service := updatev1connect.NewUpdateServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	return []tui.Screen{{
		ID:    Screen,
		Group: tui.GroupApp,
		Order: 62,
		Title: "Updates",
		Short: "Update icebath and choose a release channel",
		Slash: []string{"update"},
		Usage: "[check|plan|channel|channels|history|show|settle|id ...]",
		Area:  updatesconfig.Key,
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			return (&page{kit: kit, service: service, settings: settings, profile: name}).open(strings.TrimSpace(rest))
		},
	}, {
		ID: notices,
		Start: func(kit *tui.Kit) tea.Cmd {
			follow(kit, service, false)
			follow(kit, updatev1connect.NewUpdateServiceClient(s.local), true)
			return nil
		},
	}}
}

// The page of updates
type page struct {
	kit      *tui.Kit
	service  updatev1connect.UpdateServiceClient
	settings configv1connect.ConfigServiceClient
	// profile selects the profile for the settings rows. Empty selects the profile in use
	profile string
	hub     *cards.Hub
	list    *cards.List
	options *configapp.Rows
	status  *updatev1.StatusResponse
	history []*updatev1.Receipt
	loaded  bool
	err     error
	rows    []row
	// lines has the output lines from the update this page started, and updating reports whether that update is running
	lines    []string
	updating bool
}

// row is one page row: an update fact or action, a past update from the history, or a setting
type row struct {
	kind    string
	receipt *updatev1.Receipt
	setting *configv1.Setting
}

// Kinds of rows
const (
	rowVersion = "version"
	rowChannel = "channel"
	rowNewest  = "newest"
	rowUpdate  = "update"
	rowOwed    = "owed"
	rowUpdates = "receipt"
)

func (p *page) open(words string) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Updates",
		Glyph:   t.Glyphs.Server,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		// The build is one line over the rows and the last check sits in the frame's trailer, so no row moves when the updates are
		// read again
		Intro:   p.intro,
		Status:  p.checked,
		Columns: configapp.Columns,
		Rows: func() [][]string {
			p.rows = p.order()
			cells := make([][]string, len(p.rows))
			for i, r := range p.rows {
				cells[i] = p.cells(r)
			}
			return cells
		},
		Group: func(i int) string {
			switch r := p.rows[i]; {
			case r.receipt != nil:
				return "Update history"
			case r.setting != nil:
				return "Settings"
			}
			return "Installed version"
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			return p.detail(p.rows[i])
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			if facts := p.facts(p.rows[i]); facts != nil {
				return facts
			}
			return p.options.Facts(p.rows[i].setting)
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			switch r := p.rows[i]; r.kind {
			case rowChannel:
				return []wm.Hint{{Action: "hub.use", Label: "pick"}}
			case rowNewest:
				return []wm.Hint{{Action: "hub.use", Label: "check"}}
			case rowUpdate:
				return []wm.Hint{{Action: "hub.use", Label: "update"}}
			case rowOwed:
				return []wm.Hint{{Action: "hub.use", Label: "settle"}}
			case "":
				if r.setting != nil {
					return p.options.Hints(r.setting)
				}
			}
			return []wm.Hint{}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				switch r := p.rows[i]; {
				case r.setting != nil:
					return p.options.Change(r.setting)
				case r.kind == rowChannel:
					return p.pickChannel()
				case r.kind == rowNewest:
					return p.look()
				case r.kind == rowUpdate:
					return p.plan(l, false)
				case r.kind == rowOwed:
					return p.settle()
				}
				return nil
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if setting := p.rows[i].setting; setting != nil {
					return p.options.Reset(l, setting)
				}
				return nil
			},
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.options = configapp.NewRows(p.kit, p.hub, p.settings, p.profile)
	p.options.Watch(p.list)
	note := p.hub.Busy("Checking for icebath updates...")
	reads := 2
	read := func() tea.Cmd {
		if reads--; reads == 0 {
			p.hub.Over(note)
		}
		return nil
	}
	cmds := []tea.Cmd{cmd, p.load(read), p.options.Load(read)}
	if words != "" {
		cmds = append(cmds, p.command(words))
	}
	return tea.Batch(cmds...)
}

// load reads the update status and the update receipts, then runs then. A failed read raises a toast with the reason when the failure is
// new.
func (p *page) load(then func() tea.Cmd) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		ctx := p.kit.Env.Ctx
		status, err := p.service.Status(ctx, &updatev1.StatusRequest{})
		var history *updatev1.HistoryResponse
		if err == nil {
			history, err = p.service.History(ctx, &updatev1.HistoryRequest{})
		}
		return func() tea.Cmd {
			fresh := err != nil && (p.err == nil || lang.Reason(err) != lang.Reason(p.err))
			p.loaded, p.err = true, err
			if err == nil {
				p.status, p.history = status, history.GetReceipts()
			}
			p.list.Refresh()
			if fresh {
				return tea.Batch(p.hub.Fail(lang.Reason(err)), then())
			}
			return then()
		}
	})
}

// Reads the page again
func (p *page) reload() tea.Cmd {
	return p.load(func() tea.Cmd { return nil })
}

// intro returns the line over the rows: the build, once the updates were read.
func (p *page) intro() []string {
	if p.status == nil {
		return nil
	}
	return []string{p.status.GetBuild().GetLine()}
}

// checked returns the frame's trailer: when updates were last checked, for an install without its own signing key.
func (p *page) checked() string {
	if p.status == nil || p.status.GetKeyed() {
		return ""
	}
	return p.status.GetChecked()
}

func (p *page) order() []row {
	var rows []row
	if p.status != nil {
		rows = append(rows, row{kind: rowVersion}, row{kind: rowChannel}, row{kind: rowNewest})
		if p.status.GetRefusal() == "" {
			rows = append(rows, row{kind: rowUpdate})
		}
		if len(p.status.GetOwed()) > 0 || p.status.GetInterrupted() != "" {
			rows = append(rows, row{kind: rowOwed})
		}
	}
	for _, r := range p.history {
		rows = append(rows, row{kind: rowUpdates, receipt: r})
	}
	everyday, rare := p.options.Own(updatesconfig.Key)
	for _, setting := range append(everyday, rare...) {
		rows = append(rows, row{setting: setting})
	}
	return rows
}

func (p *page) cells(r row) []string {
	t := p.kit.Env.Theme
	st := p.status
	switch r.kind {
	case rowVersion:
		return []string{"Version", "", st.GetBuild().GetShown()}
	case rowChannel:
		return []string{"Channel", "", st.GetChannel()}
	case rowNewest:
		o := st.GetOffer()
		switch {
		case o == nil:
			return []string{"Newest", "", render.Dim("Not checked", t)}
		case o.GetFailure() != "":
			return []string{"Newest", "", render.Warm("Last check failed", t)}
		case o.GetNewer():
			return []string{"Newest", "", render.Good(o.GetVersion()+" is out", t)}
		}
		return []string{"Newest", "", render.Dim(cmp.Or(o.GetVersion(), st.GetBuild().GetShown())+" (up to date)", t)}
	case rowUpdate:
		if p.updating {
			return []string{"Update", "", render.Cool("In progress", t)}
		}
		return []string{"Update", "", ""}
	case rowOwed:
		return []string{"Unfinished steps", "", render.Warm(fmt.Sprintf("%d", max(len(st.GetOwed()), 1)), t)}
	case rowUpdates:
		rec := r.receipt
		shown := rec.GetFrom().GetShown()
		if rec.GetTo() != nil {
			shown += " → " + rec.GetTo().GetShown()
		}
		return []string{rec.GetStarted().AsTime().Local().Format("2006-01-02 15:04"), outcome(rec.GetOutcome(), t), shown}
	}
	return p.options.Cells(r.setting)
}

// Whether a stream ended because the server said all it had
func isEnd(err error) bool {
	return errors.Is(err, io.EOF)
}

// An outcome in its colour
func outcome(word string, t theme.Theme) string {
	switch word {
	case "success", "current":
		return render.Good(word, t)
	case "partial", "held", "running":
		return render.Warm(word, t)
	case "failed", "interrupted", "refused":
		return render.Bad(word, t)
	}
	return word
}

func (p *page) detail(r row) []string {
	t := p.kit.Env.Theme
	st := p.status
	switch r.kind {
	case rowVersion:
		var extra []string
		if in := st.GetInstall(); in.GetSteward() == "" && in.GetCheckout() != "" {
			extra = []string{"Updates the source checkout and rebuilds icebath."}
		}
		return render.Blocks([]string{st.GetBuild().GetLine()}, extra)
	case rowChannel:
		return render.Blocks(
			[]string{"Update channel: " + st.GetChannel() + chosen(st.GetFrom()) + "."},
			[]string{render.Dim("Stable follows releases, and main follows main-branch builds.", t)},
		)
	case rowNewest:
		o := st.GetOffer()
		if o == nil {
			return []string{"Updates have not been checked yet."}
		}
		return []string{o.GetSaid()}
	case rowUpdate:
		if len(p.lines) > 0 {
			return p.lines
		}
		return []string{"Update to the latest " + st.GetChannel() + " build after reviewing the plan."}
	case rowOwed:
		var lines, steps []string
		if interrupted := st.GetInterrupted(); interrupted != "" {
			lines = append(lines, interrupted)
		}
		for _, step := range st.GetOwed() {
			steps = append(steps, cmp.Or(st.GetFailures()[step], step))
		}
		return render.Blocks(lines, render.Section("Steps left", steps, t))
	case rowUpdates:
		return receiptLines(r.receipt, t)
	}
	return p.options.Detail(r.setting)
}

// facts returns the labeled values about the version and newest rows: the build's commit and time, the program and how it was installed,
// and the newest build's change page and check time. Other rows have none of their own.
func (p *page) facts(r row) []render.Fact {
	st := p.status
	switch r.kind {
	case rowVersion:
		b, in := st.GetBuild(), st.GetInstall()
		built := ""
		if b.GetTime() != nil {
			built = b.GetTime().AsTime().Local().Format(time.DateTime)
		}
		facts := []render.Fact{{Label: "Commit", Value: b.GetCommit()}, {Label: "Built", Value: built}, {Label: "Program", Value: in.GetProgram()}}
		switch {
		case in.GetSteward() != "":
			facts = append(facts, render.Fact{Label: "Installed by", Value: in.GetSteward()})
		case in.GetCheckout() != "":
			facts = append(facts, render.Fact{Label: "Source checkout", Value: in.GetCheckout()})
		case in.GetTree() != "":
			facts = append(facts, render.Fact{Label: "Install script", Value: in.GetTree()})
		}
		return facts
	case rowNewest:
		if o := st.GetOffer(); o != nil {
			return []render.Fact{{Label: "Changes", Value: o.GetPage()}, {Label: "Checked", Value: strs.Relative(o.GetChecked().AsTime())}}
		}
	}
	return nil
}

// Why the install follows its channel, in words after its name
func chosen(from string) string {
	switch from {
	case "record":
		return " (saved choice)"
	case "stamp":
		return " (set at installation)"
	}
	return " (default)"
}

// One update kept, as the detail under its row says it
func receiptLines(r *updatev1.Receipt, t theme.Theme) []string {
	lines := []string{fmt.Sprintf("Update %s, %s.", r.GetId(), r.GetOutcome())}
	if r.GetReason() != "" {
		lines = append(lines, r.GetReason())
	}
	for _, step := range r.GetSteps() {
		mark := render.Good(t.Glyphs.Success, t)
		if !step.GetOk() {
			mark = render.Bad(t.Glyphs.Fail, t)
		}
		lines = append(lines, mark+" "+step.GetDetail())
	}
	for _, proc := range r.GetProcesses() {
		lines = append(lines, render.Dim(fmt.Sprintf("%s %d: %s", proc.GetPurpose(), proc.GetPid(),
			cmp.Or(proc.GetOutcome(), proc.GetAnswer(), proc.GetWant())), t))
	}
	for _, f := range r.GetFollowups() {
		lines = append(lines, render.Warm("Unfinished step: "+f.GetReason()+" "+f.GetRetry(), t))
	}
	for _, a := range r.GetActions() {
		lines = append(lines, render.Warm("To do: "+a.GetReason(), t))
	}
	return lines
}

// pickChannel lets the user pick the channel that this install follows: stable, main or a channel from the channel archive
func (p *page) pickChannel() tea.Cmd {
	p.hub.Busy("Reading the channels...")
	return tui.Call(p.hub, func() (*updatev1.ChannelsResponse, error) {
		return p.service.Channels(p.kit.Env.Ctx, &updatev1.ChannelsRequest{})
	}, func(listed *updatev1.ChannelsResponse) tea.Cmd {
		p.hub.Quiet()
		var choices []tui.Choice
		current := ""
		for _, c := range listed.GetChannels() {
			detail := c.GetAbout()
			if c.GetInto() != "" {
				detail = strings.TrimSpace(detail + " Retired into " + c.GetInto() + ".")
			}
			choices = append(choices, tui.Choice{ID: c.GetName(), Title: cmp.Or(c.GetTitle(), c.GetName()), Detail: detail})
			if c.GetCurrent() {
				current = c.GetName()
			}
		}
		var intro []string
		if problem := listed.GetProblem(); problem != "" {
			intro = append(intro, problem)
		}
		return p.kit.PickFrom(p.hub, "Channel", intro, "Follow", choices, current, func(choice tui.Choice) tea.Cmd {
			p.hub.Busy("Saving the channel...")
			return tui.Call(p.hub, func() (*updatev1.ChannelResponse, error) {
				return p.service.Channel(p.kit.Env.Ctx, &updatev1.ChannelRequest{Name: choice.ID})
			}, func(set *updatev1.ChannelResponse) tea.Cmd {
				return tea.Batch(p.hub.Done(set.GetSaid()), p.reload())
			})
		})
	})
}

// Looks for a newer version now
func (p *page) look() tea.Cmd {
	p.hub.Busy("Looking for a newer version...")
	return tui.Call(p.hub, func() (*updatev1.CheckResponse, error) {
		return p.service.Check(p.kit.Env.Ctx, &updatev1.CheckRequest{})
	}, func(found *updatev1.CheckResponse) tea.Cmd {
		note := p.hub.Done(found.GetOffer().GetSaid())
		if found.GetOffer().GetFailure() != "" {
			note = p.hub.Fail(found.GetOffer().GetSaid())
		}
		return tea.Batch(note, p.reload())
	})
}

// plan shows what an update would do and asks before it goes ahead. When the user agrees, the update runs
func (p *page) plan(l *cards.List, yes bool) tea.Cmd {
	if p.updating {
		return nil
	}
	p.hub.Busy("Preparing the update plan...")
	return tui.Call(p.hub, func() (*updatev1.PlanResponse, error) {
		return p.service.Plan(p.kit.Env.Ctx, &updatev1.PlanRequest{})
	}, func(planned *updatev1.PlanResponse) tea.Cmd {
		p.hub.Quiet()
		p.lines = planned.GetSaid()
		p.list.Refresh()
		if !planned.GetMoves() {
			return p.hub.Done(cmp.Or(planned.GetWaits(), "This is the newest build of "+planned.GetChannel()+"."))
		}
		verb, text := "Update", "Update icebath to "+planned.GetVersion()+"?"
		if planned.GetBack() {
			verb, text = "Downgrade", "Downgrade icebath to "+planned.GetVersion()+"?"
		}
		l.Confirm(cards.Question{Text: text, Verb: verb}, func() tea.Cmd { return p.apply(l, planned.GetBack() || yes) })
		return nil
	})
}

// apply runs the update and shows each step under its row when the step arrives. When the update needs more agreement on the way, apply
// asks the user and runs the update again with that agreement
func (p *page) apply(l *cards.List, yes bool) tea.Cmd {
	p.updating, p.lines = true, nil
	p.list.Refresh()
	p.hub.Busy("Updating icebath...")
	kit := p.kit
	return tui.Async(func() func() tea.Cmd {
		stream, err := p.service.Apply(kit.Env.Ctx, &updatev1.ApplyRequest{Options: &updatev1.Options{Yes: yes, By: "screen"}})
		if err == nil {
			defer stream.Close()
		}
		var question string
		var done *updatev1.Receipt
		for err == nil {
			var event *updatev1.ApplyResponse
			if event, err = stream.Receive(); err != nil {
				break
			}
			line, status := event.GetLine(), event.GetStatus()
			question = cmp.Or(event.GetQuestion(), question)
			if r := event.GetReceipt(); r != nil {
				done = r
			}
			kit.Apply(func() tea.Cmd {
				if line != "" {
					p.lines = append(p.lines, line)
					p.list.Refresh()
				}
				if status != "" {
					p.hub.Busy(status)
				}
				return nil
			})
		}
		return func() tea.Cmd {
			p.updating = false
			p.hub.Quiet()
			switch {
			case question != "":
				l.Confirm(cards.Question{Text: question, Verb: "Continue"}, func() tea.Cmd { return p.apply(l, true) })
				return p.reload()
			case err != nil && !isEnd(err):
				return tea.Batch(p.hub.Fail(lang.Reason(err)), p.reload())
			case done != nil:
				return tea.Batch(p.hub.Done(cmp.Or(done.GetReason(), "Update complete: "+done.GetOutcome()+".")), p.reload())
			}
			return p.reload()
		}
	})
}

// Settles what an update left part way or still owes
func (p *page) settle() tea.Cmd {
	p.hub.Busy("Completing remaining update steps...")
	return tui.Call(p.hub, func() (*updatev1.SettleResponse, error) {
		return p.service.Settle(p.kit.Env.Ctx, &updatev1.SettleRequest{})
	}, func(settled *updatev1.SettleResponse) tea.Cmd {
		return tea.Batch(p.hub.Done(strings.Join(settled.GetSaid(), " ")), p.reload())
	})
}

// command runs words typed after /update on this page, and a toast says what they answered.
func (p *page) command(words string) tea.Cmd {
	return tui.Call(p.hub, func() (*updatev1.CommandResponse, error) {
		return p.service.Command(p.kit.Env.Ctx, &updatev1.CommandRequest{Line: words})
	}, func(said *updatev1.CommandResponse) tea.Cmd {
		return tea.Batch(p.hub.Done(strings.Join(strings.Fields(said.GetSaid()), " ")), p.reload())
	})
}
