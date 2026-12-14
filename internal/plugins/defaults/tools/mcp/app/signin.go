package app

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/browser"
	mcpv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/mcp/v1/mcpv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Polling interval to check whether the sign-in page is still visible.
const watchEvery = 2 * time.Second

// open opens link in the system browser and shows an error toast on failure.
func open(kit *tui.Kit, hub *cards.Hub, link string) tea.Cmd {
	if link == "" {
		return nil
	}
	return tui.Async(func() func() tea.Cmd {
		err := browser.Open(kit.Env.Ctx, link)
		return func() tea.Cmd {
			if err != nil {
				return hub.Fail("The browser didn't open. Copy the link and open it yourself.")
			}
			return nil
		}
	})
}

// copyLink copies link to the clipboard and reports the result.
func copyLink(kit *tui.Kit, hub *cards.Hub, link string) tea.Cmd {
	if link == "" {
		return nil
	}
	hub.Busy("Copying the link...")
	return tui.Async(func() func() tea.Cmd {
		ok := clip.WriteText(kit.Env.Ctx, link)
		return func() tea.Cmd {
			if !ok {
				return hub.Fail("Couldn't copy the link. Select it on screen and copy it yourself.")
			}
			return hub.Done("Copied the link.")
		}
	})
}

// paste prompts for the browser's final redirect URL when the local callback is unreachable.
func paste(kit *tui.Kit, hub *cards.Hub, service mcpv1connect.McpServiceClient, profile, id string) tea.Cmd {
	if id == "" {
		return nil
	}
	field := cards.Field{Label: "Address",
		Help: "Paste the browser's final URL after approval, even if that page failed to load."}
	return kit.Ask(hub, "Paste the address", field, "Send", func(text string) tea.Cmd {
		hub.Busy("Sending the address...")
		return tui.Call(hub, func() (*mcpv1.CallbackResponse, error) {
			return service.Callback(kit.Env.Ctx, &mcpv1.CallbackRequest{Profile: profile, Id: id, Pasted: text})
		}, func(*mcpv1.CallbackResponse) tea.Cmd {
			hub.Busy("Sent the address. Finishing the sign-in...")
			return nil
		})
	})
}

// signing manages an active OAuth sign-in page.
type signing struct {
	kit     *tui.Kit
	hub     *cards.Hub
	service mcpv1connect.McpServiceClient
	page    *cards.Page
	// Target profile (empty uses the active profile) and server name.
	profile string
	name    string
	id      string
	link    string
	code    string
	// Expected browser callback URL after user approval.
	redirect string
	// How to finish when the browser cannot reach the callback, such as when icebath runs on a machine reached over SSH.
	remote      string
	ended       bool
	failed      string
	keepOnError bool
	cancel      context.CancelFunc
	canceled    bool
	// Callbacks executed if the user closes the page before sign-in finishes.
	stopped []func() tea.Cmd
	// True if sign-in was cancelled because the page left the screen.
	halted bool
	// Page open timestamp used for spinner animation frames.
	since time.Time
}

// signin opens a sign-in page on the hub, streams OAuth login events, and invokes done on completion.
func signin(kit *tui.Kit, hub *cards.Hub, service mcpv1connect.McpServiceClient, request *mcpv1.LoginRequest, note string,
	keepOnError bool, done func(event *mcpv1.LoginEvent) tea.Cmd, stopped ...func() tea.Cmd) tea.Cmd {
	ctx, cancel := context.WithCancel(kit.Env.Ctx)
	s := &signing{kit: kit, hub: hub, service: service, profile: request.GetProfile(), name: request.GetName(),
		keepOnError: keepOnError, cancel: cancel, stopped: stopped, since: time.Now()}
	var noted []string
	if note = drawable(note); strings.TrimSpace(note) != "" {
		noted = strings.Split(note, "\n")
	}
	// Sanitize untrusted server strings before display.
	name := plain(s.name)
	s.page = cards.NewPage(kit.Env, cards.PageSpec{
		Title:   "Sign in to " + name,
		Key:     Screen + ":signin:" + s.name,
		Context: signinContext,
		Lines: func(int) []string {
			t := kit.Env.Theme
			// Show recovery guidance if the page was halted while off-screen and then revisited.
			if s.halted {
				return []string{render.Dim("Go back and sign in again.", t)}
			}
			if s.failed != "" {
				return render.Blocks(noted, []string{render.Bad("Sign-in failed.", t), plain(s.failed)}, []string{render.Dim("Go back and try again.", t)})
			}
			if s.link == "" {
				return render.Blocks(noted, []string{cards.Spinning("Starting the sign-in...", s.since, t)})
			}
			ask := "Approve icebath in your browser at this link:"
			if s.code != "" {
				ask = "Open this link on any device and enter the code " + render.Good(plain(s.code), t) + " there:"
			}
			wait := "icebath waits for " + name + " to approve. If your browser can't reach icebath, paste the address it ended on."
			if s.redirect != "" {
				wait = "icebath waits for " + name + " to approve, which sends your browser back to " + plain(s.redirect) + ". If your browser " +
					"can't reach that address, paste the address it ended on."
			}
			if s.code != "" {
				wait = "icebath waits for " + name + " to approve."
			}
			waiting := cards.Spinning(wait, s.since, t)
			if s.ended {
				waiting = render.Dim(wait, t)
			}
			if s.remote != "" && s.code == "" {
				return render.Blocks(noted, []string{ask, render.Warm(plain(s.link), t)}, []string{waiting}, []string{render.Dim(plain(s.remote), t)})
			}
			return render.Blocks(noted, []string{ask, render.Warm(plain(s.link), t)}, []string{waiting})
		},
		// Animate the waiting spinner until sign-in ends.
		Frame: func() (int, bool) {
			if s.ended {
				return -1, false
			}
			return cards.SpinFrame(s.since), true
		},
		// Cancel sign-in immediately when the page closes.
		Closed: func(*cards.Page) tea.Cmd { return s.halt() },
		Hints: func(*cards.Page) []wm.Hint {
			if s.halted || s.ended {
				return nil
			}
			if s.link == "" {
				return []wm.Hint{{Action: "hub.back", Label: "cancel"}}
			}
			hints := []wm.Hint{{Action: "mcp.signin.open"}, {Action: "mcp.signin.copy"}}
			if s.code == "" {
				hints = append(hints, wm.Hint{Action: "mcp.signin.paste"})
			}
			return append(hints, wm.Hint{Action: "hub.back", Label: "cancel"})
		},
		Actions: map[string]func(*cards.Page) tea.Cmd{
			"mcp.signin.open": func(*cards.Page) tea.Cmd { return s.live(func() tea.Cmd { return open(kit, hub, s.link) }) },
			"mcp.signin.copy": func(*cards.Page) tea.Cmd { return s.live(func() tea.Cmd { return copyLink(kit, hub, s.link) }) },
			"mcp.signin.paste": func(*cards.Page) tea.Cmd {
				return s.live(func() tea.Cmd { return paste(kit, hub, service, s.profile, s.id) })
			},
		},
	})
	go s.run(ctx, request, done)
	go s.watch(ctx)
	return hub.Push(s.page)
}

// live runs act only if the sign-in has not been halted.
func (s *signing) live(act func() tea.Cmd) tea.Cmd {
	if s.halted {
		return nil
	}
	return act()
}

// run consumes login stream events, opening the auth URL and invoking finish on completion.
func (s *signing) run(ctx context.Context, request *mcpv1.LoginRequest, done func(event *mcpv1.LoginEvent) tea.Cmd) {
	defer s.cancel()
	finish := func(event *mcpv1.LoginEvent) {
		s.kit.Apply(func() tea.Cmd {
			if s.ended {
				return nil
			}
			s.ended = true
			if event.GetError() != "" || event.GetNoToken() {
				s.failed = event.GetError()
				if s.failed == "" {
					s.failed = "The sign-in did not complete."
				}
				if s.keepOnError {
					cards.Stir()
					return tea.Batch(done(event), s.kit.WM.Touch(s.hub))
				}
			}
			return tea.Batch(s.hub.Close(s.page), done(event))
		})
	}
	stream, err := s.service.Login(ctx, request)
	if err != nil {
		finish(&mcpv1.LoginEvent{Done: true, Error: lang.Reason(err)})
		return
	}
	defer stream.Close()
	for {
		event, err := stream.Receive()
		switch {
		// Every login flow ends with a final Done event, so EOF without Done indicates an early disconnect.
		case errors.Is(err, io.EOF):
			finish(&mcpv1.LoginEvent{Done: true, Error: "Sign-in ended without a result."})
			return
		case err != nil:
			if ctx.Err() == nil {
				finish(&mcpv1.LoginEvent{Done: true, Error: lang.Reason(err)})
			}
			return
		case event.GetDone():
			finish(event)
			return
		}
		s.kit.Apply(func() tea.Cmd {
			first := s.link == ""
			if id := event.GetId(); id != "" {
				s.id = id
			}
			if link := event.GetLink(); link != "" {
				s.link = link
			}
			if code := event.GetCode(); code != "" {
				s.code = code
			}
			if redirect := event.GetRedirect(); redirect != "" {
				s.redirect = redirect
			}
			if remote := event.GetNote(); remote != "" {
				s.remote = remote
			}
			if s.halted {
				if id := s.id; id != "" && !s.canceled {
					s.canceled = true
					return tui.Async(func() func() tea.Cmd {
						s.service.CancelLogin(context.WithoutCancel(s.kit.Env.Ctx), &mcpv1.CancelLoginRequest{Profile: s.profile, Id: id})
						return func() tea.Cmd { return nil }
					})
				}
				return nil
			}
			cards.Stir()
			if first && s.link != "" && !s.ended {
				return open(s.kit, s.hub, s.link)
			}
			return nil
		})
	}
}

// watch polls page visibility every few seconds to cancel sign-in if the user navigates away.
func (s *signing) watch(ctx context.Context) {
	ticker := time.NewTicker(watchEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		s.kit.Env.Send(cards.PageChange{Page: s.page, Change: s.check})
	}
}

// check halts sign-in if the page is no longer visible in the hub.
func (s *signing) check() tea.Cmd {
	if s.ended || s.hub.Holds(s.page) && s.hub.Shown() {
		return nil
	}
	return s.halt()
}

// halt cancels an in-progress sign-in, runs rollback callbacks, and notifies the server.
func (s *signing) halt() tea.Cmd {
	if s.ended {
		return nil
	}
	s.ended, s.halted = true, true
	s.cancel()
	var after []tea.Cmd
	for _, stopped := range s.stopped {
		after = append(after, stopped())
	}
	told := func() tea.Cmd { return s.hub.Done("Stopped signing in to " + plain(s.name) + ".") }
	if s.id == "" || s.canceled {
		return tea.Batch(append(after, told())...)
	}
	s.canceled = true
	id := s.id
	return tui.Async(func() func() tea.Cmd {
		s.service.CancelLogin(context.WithoutCancel(s.kit.Env.Ctx), &mcpv1.CancelLoginRequest{Profile: s.profile, Id: id})
		return func() tea.Cmd { return tea.Batch(append(after, told())...) }
	})
}
