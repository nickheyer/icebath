package app

import (
	"context"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/app"
	pausev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/pause/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/pause/v1/pausev1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the Emergency stop screen ID.
const Screen = "pause"

// Retry backoff bounds for the pause state watch stream.
const (
	followPause     = time.Second
	followPauseMost = time.Minute
)

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	w := &watch{service: pausev1connect.NewPauseServiceClient(conn)}
	return []tui.Screen{{
		ID:    Screen,
		Group: tui.GroupSafety,
		Order: 5,
		Title: "Emergency stop",
		Short: "Pause or resume background activity",
		Start: w.start,
		Open:  w.open,
	}}
}

// watch maintains the latest pause state and updates the status bar.
type watch struct {
	service pausev1connect.PauseServiceClient
	kit     *tui.Kit
	state   *pausev1.GetResponse
	list    *cards.List
	hub     *cards.Hub
	// failed stores the last fetch error, or nil on success
	failed error
}

// start streams pause state updates off the UI loop and updates the status bar indicator.
func (w *watch) start(kit *tui.Kit) tea.Cmd {
	w.kit = kit
	kit.Report(w.report)
	ctx := kit.Env.Ctx
	go func() {
		pause := followPause
		var last *pausev1.GetResponse
		for ctx.Err() == nil {
			stream, err := w.service.Watch(ctx, &pausev1.GetRequest{})
			if err == nil {
				for {
					var response *pausev1.GetResponse
					if response, err = stream.Receive(); err != nil {
						break
					}
					pause = followPause
					if proto.Equal(response, last) {
						continue
					}
					last = response
					kit.Apply(func() tea.Cmd {
						w.take(response)
						if w.list != nil {
							w.list.Refresh()
						}
						return nil
					})
				}
				stream.Close()
			}
			if ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(pause):
			}
			pause = min(2*pause, followPauseMost)
		}
	}()
	return nil
}

// take updates cached state and refreshes the status bar when holding status changes.
func (w *watch) take(response *pausev1.GetResponse) {
	held := w.state.GetHolding() != nil
	w.state = response
	if held != (response.GetHolding() != nil) {
		w.kit.Restatus()
	}
}

// report adds a status bar indicator while the active profile is paused.
func (w *watch) report(status *wm.Status) {
	if w.state.GetHolding() == nil {
		return
	}
	status.Dials = append(status.Dials, wm.Segment{Text: "⏸ Paused", Style: wm.Hot, Action: "open." + Screen})
}

// row represents an active stop, a pause action, or a suspended work category.
type row struct {
	stop     *pausev1.Stop
	pause    string
	held     *pausev1.Hold
	everyone bool
}

// open builds and displays the Emergency stop list screen.
func (w *watch) open(kit *tui.Kit, _ string) tea.Cmd {
	w.kit = kit
	t := kit.Env.Theme
	rows := func() []row {
		var out []row
		for _, stop := range w.state.GetStops() {
			out = append(out, row{stop: stop})
		}
		if w.state.GetHolding() == nil {
			out = append(out, row{pause: "Pause everything", everyone: true}, row{pause: "Pause this profile"})
		}
		for _, hold := range w.state.GetHolds() {
			out = append(out, row{held: hold})
		}
		return out
	}
	var shown []row
	w.list = cards.NewList(kit.Env, cards.ListSpec{
		Title:   "Emergency stop",
		Glyph:   t.Glyphs.Tools,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: []render.Column{{}, {Flex: 1}},
		Intro: func() []string {
			return []string{"Pausing suspends jobs, webhooks, loops, and the board, and drops chat app messages."}
		},
		IntroFacts: func() []render.Fact { return []render.Fact{{Label: "Commands", Value: "/pause, /unpause"}} },
		Rows: func() [][]string {
			shown = rows()
			cells := make([][]string, len(shown))
			for i, r := range shown {
				switch {
				case r.stop != nil:
					cells[i] = []string{render.Warm(strs.Capital(r.stop.GetScope())+" is paused", t), render.Dim(since(r.stop), t)}
				case r.pause != "":
					cells[i] = []string{r.pause, ""}
				default:
					cells[i] = []string{r.held.GetTitle(), render.Dim(r.held.GetResume(), t)}
				}
			}
			return cells
		},
		Group: func(i int) string {
			if shown[i].held != nil {
				return "Held while paused"
			}
			return ""
		},
		Detail: func(i int) []string {
			switch r := shown[i]; {
			case r.stop != nil:
				return []string{r.stop.GetNotice()}
			case r.held != nil:
				return []string{r.held.GetResume()}
			case r.everyone:
				return []string{"Every profile and every icebath on this computer, until the stop is lifted."}
			}
			return []string{"Only this window's profile, until the stop is lifted."}
		},
		Facts: func(i int) []render.Fact {
			// Show queued item counts when available, matching /pause status.
			if r := shown[i]; r.held != nil && r.held.GetWaiting() > 0 {
				return []render.Fact{{Label: "Waiting", Value: strs.Number(float64(r.held.GetWaiting()))}}
			}
			return nil
		},
		Empty: func() string { return tui.Waiting(w.state != nil || w.failed != nil, w.failed, "No stops yet.") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return nil
			}
			switch r := shown[i]; {
			case r.stop != nil:
				return []wm.Hint{{Action: "hub.use", Label: "lift"}}
			case r.pause != "":
				return []wm.Hint{{Action: "hub.use", Label: "pause"}}
			}
			return []wm.Hint{}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(shown) {
					return nil
				}
				switch r := shown[i]; {
				case r.stop != nil:
					return w.lift(r.stop)
				case r.pause != "":
					return w.pause(r.everyone)
				}
				return nil
			},
		},
	})
	hub, cmd := kit.Show(Screen, w.list)
	w.hub = hub
	return tea.Batch(cmd, w.read())
}

// read fetches the current pause state from the server.
func (w *watch) read() tea.Cmd {
	ctx := w.kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		response, err := w.service.Get(ctx, &pausev1.GetRequest{})
		return func() tea.Cmd {
			w.failed = err
			if err != nil {
				w.list.Refresh()
				return w.hub.Fail("Could not load emergency stop status. " + lang.Reason(err))
			}
			w.take(response)
			w.list.Refresh()
			return nil
		}
	})
}

// pause activates an emergency stop globally or for the current profile.
func (w *watch) pause(everyone bool) tea.Cmd {
	w.hub.Busy("Pausing...")
	return tui.Call(w.hub, func() (*pausev1.PauseResponse, error) {
		return w.service.Pause(context.WithoutCancel(w.kit.Env.Ctx), &pausev1.PauseRequest{Everything: everyone})
	}, func(r *pausev1.PauseResponse) tea.Cmd {
		return tea.Batch(w.hub.Done(r.GetSaid()), w.read())
	})
}

// lift removes an active emergency stop.
func (w *watch) lift(stop *pausev1.Stop) tea.Cmd {
	w.hub.Busy("Lifting stop...")
	return tui.Call(w.hub, func() (*pausev1.UnpauseResponse, error) {
		return w.service.Unpause(context.WithoutCancel(w.kit.Env.Ctx), &pausev1.UnpauseRequest{Profile: stop.GetProfile(),
			Everything: stop.GetProfile() == "", OnlyProfile: stop.GetProfile() != ""})
	}, func(r *pausev1.UnpauseResponse) tea.Cmd {
		return tea.Batch(w.hub.Done(r.GetSaid()), w.read())
	})
}

// since formats the actor, timestamp, and reason for a stop.
func since(stop *pausev1.Stop) string {
	var parts []string
	if stop.GetBy() != "" {
		parts = append(parts, "by "+stop.GetBy())
	}
	if at := stop.GetAt(); at != nil {
		parts = append(parts, "since "+at.AsTime().Local().Format("2 Jan 15:04"))
	}
	if stop.GetReason() != "" {
		parts = append(parts, "for "+stop.GetReason())
	}
	return strs.And(parts)
}
