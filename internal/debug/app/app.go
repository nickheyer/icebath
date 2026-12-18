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
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the screen ID for the debug report
const Screen = "debug"

// reportContext and pastesContext are the keymap contexts for the report and for the list of kept pastes
const (
	reportContext = "debug"
	pastesContext = "debug.pastes"
)

var debugKeys = []keys.Action{
	{ID: "debug.share", Context: reportContext, Label: "share", Doc: "Upload the report after you confirm", Default: []string{"s"}},
	{ID: "debug.copy", Context: reportContext, Label: "copy", Doc: "Copy the report to the clipboard", Default: []string{"c"}},
	{ID: "debug.pastes", Context: reportContext, Label: "pastes", Doc: "Show the reports shared and kept online", Default: []string{"p"}},
	{ID: "debug.full", Context: reportContext, Label: "full report", Doc: "Switch between the public summary and the full report",
		Default: []string{"f"}},
	{ID: "debug.delete", Context: pastesContext, Label: "delete", Doc: "Delete the selected paste now", Default: []string{"d"}},
	{ID: "debug.address", Context: pastesContext, Label: "copy", Doc: "Copy the selected paste's URL", Default: []string{"c"}},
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
		Short:   "Share a diagnostic report with secrets redacted",
		Slash:   []string{"debug"},
		Usage:   "[full] [lines] | pending | delete <address>... [@profile]",
		Actions: debugKeys,
		Where:   map[string]string{reportContext: "the debug report", pastesContext: "the shared reports"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, words := profile.Split(argument)
			r := &report{kit: kit, service: service, profile: name}
			fields := strings.Fields(words)
			switch verb := strings.ToLower(strs.First(fields)); {
			case verb == "pending" || verb == "pastes":
				if len(fields) > 1 {
					return kit.WM.Toast("Usage: /debug [full] [lines] | pending | delete <address>... [@profile]", wm.Warn, wm.DefaultToastTTL)
				}
				return r.openPastes()
			case verb == "delete":
				if len(fields) < 2 {
					return kit.WM.Toast("Usage: /debug delete <address>... [@profile]", wm.Warn, wm.DefaultToastTTL)
				}
				return r.deleteNow(fields[1:])
			}
			for _, field := range fields {
				if strings.EqualFold(field, "full") {
					r.full = true
					continue
				}
				n, err := strconv.Atoi(field)
				if err != nil || n < 0 {
					return kit.WM.Toast("Usage: /debug [full] [lines] | pending | delete <address>... [@profile]", wm.Warn, wm.DefaultToastTTL)
				}
				r.lines = n
			}
			return r.open()
		},
	}}
}

// report holds the debug report UI state, upload notice, collected parts, and share links.
type report struct {
	kit     *tui.Kit
	service debugv1connect.DebugServiceClient
	// Target profile name (empty for active profile) and per-log line limit (0 for default).
	profile string
	lines   int
	// Full shows the masked report with logs instead of the allowlisted public summary.
	full bool
	hub  *cards.Hub
	page *cards.Page
	// Collected report bundle and resulting upload links.
	collected *debugv1.CollectResponse
	shared    *debugv1.ShareResponse
	// sharing is true while an upload is in progress to prevent duplicate uploads.
	sharing bool
	reading bool
}

func (r *report) open() tea.Cmd {
	r.page = cards.NewPage(r.kit.Env, cards.PageSpec{
		Title:   "Debug report",
		Key:     Screen,
		Context: reportContext,
		Lines:   r.text,
		Actions: map[string]func(*cards.Page) tea.Cmd{
			"debug.share": func(p *cards.Page) tea.Cmd {
				if r.collected == nil || r.shared != nil || r.sharing {
					return nil
				}
				p.Confirm(cards.Question{Text: "Upload this report where anyone with the link can read it?", Verb: "Share"}, r.share)
				return nil
			},
			"debug.full": func(*cards.Page) tea.Cmd {
				r.full = !r.full
				return r.collect()
			},
			"debug.copy": func(*cards.Page) tea.Cmd {
				if r.collected == nil || len(r.collected.GetParts()) == 0 {
					return nil
				}
				parts := make([]string, len(r.collected.GetParts()))
				for i, part := range r.collected.GetParts() {
					parts[i] = strings.TrimRight(part.GetText(), "\n")
				}
				return tea.Batch(clip.Copy(strings.Join(parts, "\n")+"\n"), r.hub.Done("Copied the report."))
			},
			"debug.pastes": func(*cards.Page) tea.Cmd { return r.pastes() },
			"hub.refresh":  func(*cards.Page) tea.Cmd { return r.collect() },
		},
		Hints: func(*cards.Page) []wm.Hint {
			hints := []wm.Hint{{Action: "debug.copy", Label: "copy"}}
			if r.collected != nil && r.shared == nil {
				hints = append(hints, wm.Hint{Action: "debug.share", Label: "share"})
			}
			toggle := "full report"
			if r.full {
				toggle = "summary"
			}
			return append(hints, wm.Hint{Action: "debug.full", Label: toggle}, wm.Hint{Action: "debug.pastes", Label: "pastes"},
				wm.Hint{Action: "hub.refresh", Label: "refresh"})
		},
	})
	hub, cmd := r.kit.Show(Screen, r.page)
	r.hub = hub
	return tea.Batch(cmd, r.collect())
}

// collect collects the report again in its uploaded form and forgets the share result for the previous report
func (r *report) collect() tea.Cmd {
	r.reading, r.shared = true, nil
	if r.full {
		r.hub.Busy("Collecting the full report and masking its secrets...")
	} else {
		r.hub.Busy("Collecting a redacted diagnostic summary...")
	}
	full := r.full
	return tui.AsyncTo(r.hub, func() func() tea.Cmd {
		collected, err := r.service.Collect(r.kit.Env.Ctx, &debugv1.CollectRequest{Profile: r.profile, Lines: int32(r.lines), Full: full})
		return func() tea.Cmd {
			r.reading = false
			if err != nil {
				// Clear any prior report so the user cannot share a stale snapshot.
				r.collected = nil
				return r.hub.Fail(lang.Reason(err))
			}
			r.collected = collected
			r.hub.Quiet()
			return nil
		}
	})
}

// share uploads exactly the collected report, once: while an upload runs, asking again does nothing, and after one that failed
// the report can be shared again.
func (r *report) share() tea.Cmd {
	if r.sharing {
		return nil
	}
	r.sharing = true
	r.hub.Busy("Uploading the report...")
	token := r.collected.GetToken()
	return tui.Async(func() func() tea.Cmd {
		shared, err := r.service.Share(r.kit.Env.Ctx, &debugv1.ShareRequest{Profile: r.profile, Token: token})
		return func() tea.Cmd {
			r.sharing = false
			if err != nil {
				return r.hub.Fail(lang.Reason(err))
			}
			r.shared = shared
			if failures := shared.GetFailures(); len(failures) > 0 {
				return r.hub.Fail("Some logs were not shared: " + strings.Join(failures, " "))
			}
			return r.hub.Done("Shared the debug report.")
		}
	})
}

// text formats the upload notice (or share links) and collected report parts for display.
func (r *report) text(w int) []string {
	t := r.kit.Env.Theme
	if r.collected == nil {
		return nil
	}
	notice := "Nothing has been uploaded yet. Choosing Share uploads it. Review the report below before sharing."
	if detail := strings.TrimSpace(r.collected.GetNotice()); detail != "" {
		notice += " " + detail
	}
	head := []string{render.Warm(notice, t)}
	if r.shared != nil {
		links := make([]render.Fact, len(r.shared.GetLinks()))
		for i, link := range r.shared.GetLinks() {
			links[i] = render.Fact{Label: link.GetTitle(), Value: link.GetAddress() + ", " + until(link)}
		}
		head = render.Section("Links", render.Facts(links, w, t), t)
	}
	blocks := [][]string{head}
	for _, part := range r.collected.GetParts() {
		text := strings.Split(render.Untab(strings.TrimRight(part.GetText(), "\n")), "\n")
		blocks = append(blocks, render.Section(part.GetTitle()+", "+strs.Size(float64(len(part.GetText()))), text, t))
	}
	return render.Blocks(blocks...)
}

// until describes how long link remains hosted on its paste service.
func until(link *debugv1.Link) string {
	switch {
	case link.GetUntil() == nil:
		return "on " + link.GetService() + " permanently"
	case link.GetDeletes():
		return "on " + link.GetService() + ", deleted at " + link.GetUntil().AsTime().Local().Format(time.DateTime)
	}
	return "on " + link.GetService() + " until " + link.GetUntil().AsTime().Local().Format(time.DateTime) + " (cannot be deleted early)"
}
