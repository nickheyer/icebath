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

// How often an open sign-in page checks whether it is still on screen
const watchEvery = 2 * time.Second

// Opens the link in the browser on this computer, telling the hub when it could not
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

// Copies the link, telling the hub how that went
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

// Asks for the address the browser ended on when the browser could not reach icebath during a sign-in. An empty profile means the
// window's profile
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

// Sign-in running on a hub page
type signing struct {
	kit     *tui.Kit
	hub     *cards.Hub
	service mcpv1connect.McpServiceClient
	page    *cards.Page
	// Profile that owns the server, where empty means the window's profile, then the server name
	profile string
	name    string
	id      string
	link    string
	code    string
	// Where the browser comes back to once the user approved
	redirect    string
	ended       bool
	failed      string
	keepOnError bool
	cancel      context.CancelFunc
	// Run once the user closed the page before the sign-in ended
	stopped []func() tea.Cmd
	// The sign-in was stopped because its page left the screen
	halted bool
	// When the page opened. The spinner frames are counted from this time
	since time.Time
}

// Signs in to a server on a page pushed on the hub, with the catalog note for the installing user at the top. The user opens the link in
// this computer's browser, copies it, or pastes the address the browser ended on, until the server approves or the sign-in fails.
// Done gets the last event. Closing the page stops the sign-in and then runs stopped, for a caller with something to take back
func signin(kit *tui.Kit, hub *cards.Hub, service mcpv1connect.McpServiceClient, request *mcpv1.LoginRequest, note string,
	keepOnError bool, done func(event *mcpv1.LoginEvent) tea.Cmd, stopped ...func() tea.Cmd) tea.Cmd {
	ctx, cancel := context.WithCancel(kit.Env.Ctx)
	s := &signing{kit: kit, hub: hub, service: service, profile: request.GetProfile(), name: request.GetName(),
		keepOnError: keepOnError, cancel: cancel, stopped: stopped, since: time.Now()}
	var noted []string
	if note = drawable(note); strings.TrimSpace(note) != "" {
		noted = strings.Split(note, "\n")
	}
	// The server names itself and gives the link, the code, the address it sends the browser back to and the reason a sign-in failed, so
	// the page shows each of them made safe to draw
	name := plain(s.name)
	s.page = cards.NewPage(kit.Env, cards.PageSpec{
		Title:   "Sign in to " + name,
		Key:     Screen + ":signin:" + s.name,
		Context: signinContext,
		Lines: func(int) []string {
			t := kit.Env.Theme
			// The sign-in stopped when this page left the screen, and a toast reported it. When the page shows again, it says what to do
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
			return render.Blocks(noted, []string{ask, render.Warm(plain(s.link), t)}, []string{waiting})
		},
		// The spinner beside the waiting line turns until the sign-in ends
		Frame: func() (int, bool) {
			if s.ended {
				return -1, false
			}
			return cards.SpinFrame(s.since), true
		},
		// The page leaving the hub, by the way back or with the hub leaving the screen, stops the sign-in at once
		Closed: func(*cards.Page) tea.Cmd { return s.halt() },
		Hints: func(*cards.Page) []wm.Hint {
			if s.halted || s.ended || s.link == "" {
				return nil
			}
			hints := []wm.Hint{{Action: "mcp.signin.open"}, {Action: "mcp.signin.copy"}}
			if s.code == "" {
				hints = append(hints, wm.Hint{Action: "mcp.signin.paste"})
			}
			return hints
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

// Runs a page key action while the sign-in still runs, and does nothing once it stopped
func (s *signing) live(act func() tea.Cmd) tea.Cmd {
	if s.halted {
		return nil
	}
	return act()
}

// Reads the sign-in events: shows and opens the link, then passes the outcome to done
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
		// The server ends every sign-in with a final event. A stream that stops without that event ended early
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
			s.id, s.link, s.code, s.redirect = event.GetId(), event.GetLink(), event.GetCode(), event.GetRedirect()
			if first && !s.ended {
				return open(s.kit, s.hub, s.link)
			}
			return nil
		})
	}
}

// Stops the sign-in once its page is off screen, for example a menu page the user left by moving to another area. No event reports
// that to the page, so until the sign-in ends it asks the page alone every few seconds, and the other cards are not drawn again for it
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

// Stops the sign-in once its page left the hub or the hub is off screen, on the UI loop
func (s *signing) check() tea.Cmd {
	if s.ended || s.hub.Holds(s.page) && s.hub.Shown() {
		return nil
	}
	return s.halt()
}

// Stops a sign-in that has not ended, on the UI loop: its partial setup is undone and the server is notified, and a toast says it stopped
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
	told := func() tea.Cmd { return s.hub.Done("Stopped signing in to " + s.name + ".") }
	if s.id == "" {
		return tea.Batch(append(after, told())...)
	}
	id := s.id
	return tui.Async(func() func() tea.Cmd {
		s.service.CancelLogin(context.WithoutCancel(s.kit.Env.Ctx), &mcpv1.CancelLoginRequest{Profile: s.profile, Id: id})
		return func() tea.Cmd { return tea.Batch(append(after, told())...) }
	})
}
