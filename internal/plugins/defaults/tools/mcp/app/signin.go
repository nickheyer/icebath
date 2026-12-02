package app

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/browser"
	mcpv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/mcp/v1/mcpv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// How often an open sign in page looks whether it is still in view
const watchEvery = 2 * time.Second

// Opens the link in the browser of this computer, telling the hub when it could not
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
	hub.Busy("Copying the link…")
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

// Asks the address the browser ended on, for a sign in of the profile, the window's when empty, whose browser could not reach icebath
func paste(kit *tui.Kit, hub *cards.Hub, service mcpv1connect.McpServiceClient, profile, id string) tea.Cmd {
	if id == "" {
		return nil
	}
	field := cards.Field{Label: "Address",
		Help: "The address your browser showed after you approved, such as http://127.0.0.1:8765/callback?code=abc. It counts even if the page there failed to load."}
	return kit.Ask(hub, "Paste the address", field, "Send", func(text string) tea.Cmd {
		hub.Busy("Sending the address…")
		return tui.Call(hub, func() (*mcpv1.CallbackResponse, error) {
			return service.Callback(kit.Env.Ctx, &mcpv1.CallbackRequest{Profile: profile, Id: id, Pasted: text})
		}, func(*mcpv1.CallbackResponse) tea.Cmd {
			hub.Busy("Sent the address. Finishing the sign-in…")
			return nil
		})
	})
}

// Sign in running on a page of a hub
type signing struct {
	kit     *tui.Kit
	hub     *cards.Hub
	service mcpv1connect.McpServiceClient
	page    *cards.Page
	// Profile the server is of, the window's when empty, and the server
	profile string
	name    string
	id      string
	link    string
	code    string
	// Where the browser comes back to once the person approved
	redirect string
	ended    bool
	cancel   context.CancelFunc
	// Run once the person closed the page before the sign-in ended
	stopped []func() tea.Cmd
	// The sign-in was stopped because its page left the screen
	halted bool
	// When the page opened, which the spinner beside what the sign-in waits on turns from
	since time.Time
}

// Signs in to a server on a page pushed on the hub, the note of the catalog for the person who installs it at its top: the link opened in
// this computer's browser, copied, or the address the browser ended on pasted, until the server approves it or it fails; done gets the
// last event, closing the page stops it, and stopped then runs, for a caller with something to take back
func signin(kit *tui.Kit, hub *cards.Hub, service mcpv1connect.McpServiceClient, request *mcpv1.LoginRequest, note string,
	done func(event *mcpv1.LoginEvent) tea.Cmd, stopped ...func() tea.Cmd) tea.Cmd {
	ctx, cancel := context.WithCancel(kit.Env.Ctx)
	s := &signing{kit: kit, hub: hub, service: service, profile: request.GetProfile(), name: request.GetName(), cancel: cancel, stopped: stopped,
		since: time.Now()}
	var noted []string
	if note != "" {
		noted = strings.Split(note, "\n")
	}
	s.page = cards.NewPage(kit.Env, cards.PageSpec{
		Title:   "Sign in to " + s.name,
		Key:     Screen + ":signin:" + s.name,
		Context: signinContext,
		Lines: func(int) []string {
			t := kit.Env.Theme
			// The sign-in stopped as this page left the screen; shown again, the page says so in place of waiting for good
			if s.halted {
				return []string{render.Warm("Signing in to "+s.name+" stopped when this page left the screen.", t),
					render.Dim("Go back and sign in again.", t)}
			}
			var out []string
			if len(noted) > 0 {
				out = append(slices.Clone(noted), "")
			}
			if s.link == "" {
				return append(out, cards.Spinning("Starting the sign-in…", s.since, t))
			}
			out = append(out, "Approve icebath in your browser at this link:")
			if s.code != "" {
				out[len(out)-1] = "Open this link on any device and enter the code " + render.Good(s.code, t) + " there:"
			}
			wait := "icebath waits for " + s.name + " to approve. If your browser can't reach icebath, paste the address it ended on."
			if s.redirect != "" {
				wait = "icebath waits for " + s.name + " to approve, which sends your browser back to " + s.redirect + ". If your browser can't " +
					"reach that address, paste the address it ended on."
			}
			if s.code != "" {
				wait = "icebath waits for " + s.name + " to approve."
			}
			if s.ended {
				return append(out, render.Warm(s.link, t), "", render.Dim(wait, t))
			}
			return append(out, render.Warm(s.link, t), "", cards.Spinning(wait, s.since, t))
		},
		// The spinner beside what the sign-in waits on turns until it ended
		Frame: func() (int, bool) {
			if s.ended {
				return -1, false
			}
			return cards.SpinFrame(s.since), true
		},
		// The page leaving the hub, by the way back or with the hub leaving the screen, stops the sign-in at once
		Closed: func(*cards.Page) tea.Cmd { return s.halt() },
		Hints: func(*cards.Page) []wm.Hint {
			if s.halted {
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

// Runs what a key of the page does while the sign-in still runs, nothing once it stopped
func (s *signing) live(act func() tea.Cmd) tea.Cmd {
	if s.halted {
		return nil
	}
	return act()
}

// Reads the sign in's events: the link shown and opened, the outcome handed to done
func (s *signing) run(ctx context.Context, request *mcpv1.LoginRequest, done func(event *mcpv1.LoginEvent) tea.Cmd) {
	defer s.cancel()
	finish := func(event *mcpv1.LoginEvent) {
		s.kit.Apply(func() tea.Cmd {
			if s.ended {
				return nil
			}
			s.ended = true
			return tea.Batch(s.hub.Close(s.page), done(event))
		})
	}
	stream, err := s.service.Login(ctx, request)
	if err != nil {
		finish(&mcpv1.LoginEvent{Done: true, Error: tui.Reason(err)})
		return
	}
	defer stream.Close()
	for {
		event, err := stream.Receive()
		switch {
		// The server ends a sign-in with how it ended; a stream that just stops left that out
		case errors.Is(err, io.EOF):
			finish(&mcpv1.LoginEvent{Done: true, Error: "The sign-in stopped without saying how it ended."})
			return
		case err != nil:
			if ctx.Err() == nil {
				finish(&mcpv1.LoginEvent{Done: true, Error: tui.Reason(err)})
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

// Stops the sign in once its page is no longer in view, such as the page of a menu whose area the person left, which nothing tells the
// page: every little while until the sign-in ends it asks the page alone, so the other cards are not drawn again for it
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

// Stops the sign-in once its page left the hub or the hub is not in view, on the UI loop
func (s *signing) check() tea.Cmd {
	if s.ended || s.hub.Holds(s.page) && s.hub.Shown() {
		return nil
	}
	return s.halt()
}

// Stops the sign-in that has not ended, on the UI loop: what it began is taken back and the server is told, the note then saying so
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
	if s.id == "" {
		return tea.Batch(after...)
	}
	id := s.id
	return tui.Async(func() func() tea.Cmd {
		s.service.CancelLogin(context.WithoutCancel(s.kit.Env.Ctx), &mcpv1.CancelLoginRequest{Profile: s.profile, Id: id})
		return func() tea.Cmd {
			return tea.Batch(append(after, s.hub.Done("Stopped signing in to "+s.name+"."))...)
		}
	})
}
