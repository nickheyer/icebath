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

// Screen is the emergency stop screen ID
const Screen = "pause"

// The first and the longest pause before a broken stop stream opens again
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

// watch keeps the stop state from the last read for the window. The bar shows that state while a stop holds the window profile
type watch struct {
	service pausev1connect.PauseServiceClient
	kit     *tui.Kit
	state   *pausev1.GetResponse
	list    *cards.List
	hub     *cards.Hub
	// failed is the reason that the screen's last stop read failed, and nil after a read that worked
	failed error
}

// start follows the server's stream of stops off the UI loop, and shows a stop over the window's profile on the bar.
// A broken stream opens again after a pause that grows to followPauseMost.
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

// take stores the stop state and refreshes the bar when a stop starts or stops holding the window profile
func (w *watch) take(response *pausev1.GetResponse) {
	held := w.state.GetHolding() != nil
	w.state = response
	if held != (response.GetHolding() != nil) {
		w.kit.Restatus()
	}
}

// Dial on the bar while a stop holds the window's profile, which opens the screen
func (w *watch) report(status *wm.Status) {
	if w.state.GetHolding() == nil {
		return
	}
	status.Dials = append(status.Dials, wm.Segment{Text: "⏸ Paused", Style: wm.Hot, Action: "open." + Screen})
}

// row is a screen row: an active stop that Enter lifts, an option that starts a stop, or a kind of held work that only informs the user
type row struct {
	stop     *pausev1.Stop
	pause    string
	held     *pausev1.Hold
	everyone bool
}

// open shows the screen: the active stops, the two ways to pause when no stop holds the window profile, and each kind of work that waits
// while paused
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
			return []string{"Pausing holds jobs, webhooks, loops and the board, and drops chat app messages."}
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
			// The count of held items waiting for the stop to be lifted, which /pause status shows too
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

// read fetches the current stop state for the screen
func (w *watch) read() tea.Cmd {
	ctx := w.kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		response, err := w.service.Get(ctx, &pausev1.GetRequest{})
		return func() tea.Cmd {
			w.failed = err
			if err != nil {
				w.list.Refresh()
				return w.hub.Fail("The emergency stop status could not be read. " + lang.Reason(err))
			}
			w.take(response)
			w.list.Refresh()
			return nil
		}
	})
}

// Puts a stop in force over everything or over the window's profile, saying what it did
func (w *watch) pause(everyone bool) tea.Cmd {
	w.hub.Busy("Pausing...")
	return tui.Call(w.hub, func() (*pausev1.PauseResponse, error) {
		return w.service.Pause(context.WithoutCancel(w.kit.Env.Ctx), &pausev1.PauseRequest{Everything: everyone})
	}, func(r *pausev1.PauseResponse) tea.Cmd {
		return tea.Batch(w.hub.Done(r.GetSaid()), w.read())
	})
}

// Lifts the stop, saying what runs again
func (w *watch) lift(stop *pausev1.Stop) tea.Cmd {
	w.hub.Busy("Lifting the stop...")
	return tui.Call(w.hub, func() (*pausev1.UnpauseResponse, error) {
		return w.service.Unpause(context.WithoutCancel(w.kit.Env.Ctx), &pausev1.UnpauseRequest{Profile: stop.GetProfile(),
			Everything: stop.GetProfile() == "", OnlyProfile: stop.GetProfile() != ""})
	}, func(r *pausev1.UnpauseResponse) tea.Cmd {
		return tea.Batch(w.hub.Done(r.GetSaid()), w.read())
	})
}

// since returns the row text for a stop: who started it, since when and why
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
