package app

import (
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	debugv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/debug/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/debug/v1/debugv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the debug report
const Screen = "debug"

// Keymap contexts of the report and of the list of pastes kept
const (
	reportContext = "debug"
	pastesContext = "debug.pastes"
)

var debugKeys = []keys.Action{
	{ID: "debug.share", Context: reportContext, Label: "share", Doc: "Upload the report as it shows, after you say yes", Default: []string{"s"}},
	{ID: "debug.copy", Context: reportContext, Label: "copy", Doc: "Copy the report as it shows, to paste it yourself", Default: []string{"c"}},
	{ID: "debug.pastes", Context: reportContext, Label: "pastes", Doc: "Show the reports shared and kept online", Default: []string{"p"}},
	{ID: "debug.delete", Context: pastesContext, Label: "delete", Doc: "Delete the paste in hand now", Default: []string{"d"}},
	{ID: "debug.address", Context: pastesContext, Label: "copy", Doc: "Copy the address of the paste in hand", Default: []string{"c"}},
}

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := debugv1connect.NewDebugServiceClient(conn)
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupApp,
		Order:   66,
		Title:   "Debug report",
		Short:   "Share a report of this install to ask for help, its secrets masked",
		Slash:   []string{"debug"},
		Usage:   "[lines] | pending | delete <address>... [@profile]",
		Actions: debugKeys,
		Where:   map[string]string{reportContext: "the debug report", pastesContext: "the shared reports"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, words := profile.Split(argument)
			r := &report{kit: kit, service: service, profile: name}
			fields := strings.Fields(words)
			switch verb := strings.ToLower(strs.First(fields)); {
			case verb == "pending" || verb == "pastes":
				return r.openPastes()
			case verb == "delete" && len(fields) > 1:
				return r.deleteNow(fields[1:])
			case verb != "":
				r.lines, _ = strconv.Atoi(verb)
			}
			return r.open()
		},
	}}
}

// The debug report of one profile as it will leave: what the person is told first, every part as it is uploaded, and the links once
// it was shared
type report struct {
	kit     *tui.Kit
	service debugv1connect.DebugServiceClient
	// Profile reported, the one in use when empty, and the lines of each log asked for, the settings' count for zero
	profile string
	lines   int
	hub     *cards.Hub
	page    *cards.Page
	// The report as collected, and what sharing it came to
	collected *debugv1.CollectResponse
	shared    *debugv1.ShareResponse
	reading   bool
	err       error
}

func (r *report) open() tea.Cmd {
	r.page = cards.NewPage(r.kit.Env, cards.PageSpec{
		Title:   "Debug report",
		Key:     Screen,
		Context: reportContext,
		Lines:   r.text,
		Actions: map[string]func(*cards.Page) tea.Cmd{
			"debug.share": func(p *cards.Page) tea.Cmd {
				if r.collected == nil || r.shared != nil {
					return nil
				}
				p.Confirm(cards.Question{Text: "Upload this report where anyone with the link can read it?", Verb: "Share"}, r.share)
				return nil
			},
			"debug.copy": func(*cards.Page) tea.Cmd {
				if r.collected == nil || len(r.collected.GetParts()) == 0 {
					return nil
				}
				return tea.Batch(clip.Copy(r.collected.GetParts()[0].GetText()), r.hub.Done("Copied the report. Paste it where you ask for help."))
			},
			"debug.pastes": func(*cards.Page) tea.Cmd { return r.pastes() },
			"hub.refresh":  func(*cards.Page) tea.Cmd { return r.collect() },
		},
		Hints: func(*cards.Page) []wm.Hint {
			hints := []wm.Hint{}
			if r.collected != nil && r.shared == nil {
				hints = append(hints, wm.Hint{Action: "debug.share", Label: "share"})
			}
			return append(hints, wm.Hint{Action: "debug.copy", Label: "copy"}, wm.Hint{Action: "debug.pastes", Label: "pastes"},
				wm.Hint{Action: "hub.refresh", Label: "again"})
		},
	})
	hub, cmd := r.kit.Show(Screen, r.page)
	r.hub = hub
	return tea.Batch(cmd, r.collect())
}

// Collects the report again as it will leave, what was shared of the last one forgotten
func (r *report) collect() tea.Cmd {
	r.reading, r.shared = true, nil
	r.hub.Busy("Collecting the report and masking its secrets...")
	return tui.AsyncTo(r.hub, func() func() tea.Cmd {
		collected, err := r.service.Collect(r.kit.Env.Ctx, &debugv1.CollectRequest{Profile: r.profile, Lines: int32(r.lines)})
		return func() tea.Cmd {
			r.reading = false
			r.hub.Quiet()
			if err != nil {
				r.err = err
				return r.hub.Fail(tui.Reason(err))
			}
			r.collected, r.err = collected, nil
			return nil
		}
	})
}

// Uploads exactly the report collected
func (r *report) share() tea.Cmd {
	r.hub.Busy("Uploading the report...")
	token := r.collected.GetToken()
	return tui.Call(r.hub, func() (*debugv1.ShareResponse, error) {
		return r.service.Share(r.kit.Env.Ctx, &debugv1.ShareRequest{Profile: r.profile, Token: token})
	}, func(shared *debugv1.ShareResponse) tea.Cmd {
		r.shared = shared
		if len(shared.GetFailures()) > 0 {
			return r.hub.Fail("Some logs were not shared. The page says why.")
		}
		return r.hub.Done("Shared. Send the links to whoever helps you.")
	})
}

// Lines of the page: the links once shared, else what the person is told before it leaves; then each part as it is uploaded
func (r *report) text(w int) []string {
	t := r.kit.Env.Theme
	wrap := func(text string) []string { return strings.Split(render.Wrap(text, max(w, 1)), "\n") }
	var lines []string
	switch {
	case r.err != nil:
		return wrap(render.Bad(tui.Reason(r.err), t))
	case r.collected == nil:
		return nil
	case r.shared != nil:
		lines = append(lines, render.Good("Shared as:", t))
		for _, link := range r.shared.GetLinks() {
			lines = append(lines, wrap(link.GetTitle()+": "+link.GetAddress()+", "+until(link))...)
		}
		for _, failure := range r.shared.GetFailures() {
			lines = append(lines, wrap(render.Warm("Not shared: "+failure, t))...)
		}
		lines = append(lines, "", render.Dim("Send these links to whoever helps you. "+r.kit.Env.Keys.Display("debug.pastes")+
			" lists the reports kept online and deletes one sooner.", t))
	default:
		lines = append(lines, wrap(render.Warm(r.collected.GetNotice(), t))...)
		lines = append(lines, "", render.Dim(r.kit.Env.Keys.Display("debug.share")+" shares what follows, exactly as it shows. "+
			r.kit.Env.Keys.Display("debug.copy")+" copies the report to paste it yourself.", t))
	}
	for _, part := range r.collected.GetParts() {
		lines = append(lines, "", render.Cool("─── "+part.GetTitle()+", "+strs.Size(float64(len(part.GetText())))+" ───", t))
		lines = append(lines, strings.Split(strings.TrimRight(part.GetText(), "\n"), "\n")...)
	}
	return lines
}

// What becomes of a paste and when, in words
func until(link *debugv1.Link) string {
	switch {
	case link.GetUntil() == nil:
		return "on " + link.GetService() + " for good"
	case link.GetDeletes():
		return "on " + link.GetService() + ", deleted at " + link.GetUntil().AsTime().Local().Format(time.DateTime)
	}
	return "on " + link.GetService() + " until " + link.GetUntil().AsTime().Local().Format(time.DateTime) + ", which can't be deleted sooner"
}
