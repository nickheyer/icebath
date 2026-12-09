package app

import (
	"context"
	"errors"
	"io"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/browser"
	spotifyv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/spotify/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/spotify/v1/spotifyv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Keymap context for a sign-in in progress
const signinContext = "spotify.signin"

// How often an open sign-in page checks whether it is still on screen
const watchEvery = 2 * time.Second

// One sign-in to Spotify on a hub page. The user opens the link in this computer's browser, copies it, or pastes the address the browser
// ended on, until Spotify answers, the sign-in fails, or the page leaves and stops it
type signing struct {
	kit     *tui.Kit
	hub     *cards.Hub
	service spotifyv1connect.SpotifyServiceClient
	page    *cards.Page
	// Profile to sign in. An empty value means the window's profile
	profile  string
	id       string
	link     string
	redirect string
	ended    bool
	// The sign-in stopped because its page left the screen
	halted bool
	cancel context.CancelFunc
	since  time.Time
	// Run once the sign-in ended, given the signed-in account name or the failure reason
	done func(name, failure string) tea.Cmd
}

// Signs the profile in on a page pushed on the hub, opening the link in the browser on this computer as soon as the link arrives
func signin(kit *tui.Kit, hub *cards.Hub, service spotifyv1connect.SpotifyServiceClient, profile string,
	done func(name, failure string) tea.Cmd) tea.Cmd {
	ctx, cancel := context.WithCancel(kit.Env.Ctx)
	s := &signing{kit: kit, hub: hub, service: service, profile: profile, cancel: cancel, since: time.Now(), done: done}
	s.page = cards.NewPage(kit.Env, cards.PageSpec{
		Title:   "Sign in to Spotify",
		Key:     Screen + ":signin",
		Context: signinContext,
		Lines:   s.lines,
		Frame: func() (int, bool) {
			if s.ended {
				return -1, false
			}
			return cards.SpinFrame(s.since), true
		},
		Closed: func(*cards.Page) tea.Cmd { return s.halt() },
		Hints: func(*cards.Page) []wm.Hint {
			if s.halted || s.link == "" {
				return nil
			}
			return []wm.Hint{{Action: "spotify.signin.open"}, {Action: "spotify.signin.copy"}, {Action: "spotify.signin.paste"}}
		},
		Actions: map[string]func(*cards.Page) tea.Cmd{
			"spotify.signin.open":  func(*cards.Page) tea.Cmd { return s.live(s.open) },
			"spotify.signin.copy":  func(*cards.Page) tea.Cmd { return s.live(s.copy) },
			"spotify.signin.paste": func(*cards.Page) tea.Cmd { return s.live(s.paste) },
		},
	})
	go s.run(ctx)
	go s.watch(ctx)
	return hub.Push(s.page)
}

// Page lines: the link and what the sign-in waits for, or a note that it stopped
func (s *signing) lines(int) []string {
	t := s.kit.Env.Theme
	// The sign-in stopped when this page left the screen, and a toast reported it. When the page shows again, it says what to do
	if s.halted {
		return []string{render.Dim("Go back and sign in again.", t)}
	}
	if s.link == "" {
		return []string{cards.Spinning("Starting the sign-in...", s.since, t)}
	}
	wait := "icebath waits for Spotify to send your browser back to " + s.redirect + ". If your browser runs on a different computer, " +
		"that page doesn't load, so paste the address it ended on."
	waiting := cards.Spinning(wait, s.since, t)
	if s.ended {
		waiting = render.Dim(wait, t)
	}
	return render.Blocks([]string{"Open this link, sign in to Spotify and allow icebath:", render.Warm(s.link, t)}, []string{waiting})
}

// Runs a page key action while the sign-in still runs, and does nothing once it stopped
func (s *signing) live(act func() tea.Cmd) tea.Cmd {
	if s.halted {
		return nil
	}
	return act()
}

// Reads the sign-in events: shows and opens the link, then reports how the sign-in ended
func (s *signing) run(ctx context.Context) {
	defer s.cancel()
	finish := func(name, failure string) {
		s.kit.Apply(func() tea.Cmd {
			if s.ended {
				return nil
			}
			s.ended = true
			return tea.Batch(s.hub.Close(s.page), s.done(name, failure))
		})
	}
	stream, err := s.service.SignIn(ctx, &spotifyv1.SignInRequest{Profile: s.profile})
	if err != nil {
		finish("", lang.Reason(err))
		return
	}
	defer stream.Close()
	for {
		event, err := stream.Receive()
		switch {
		case errors.Is(err, io.EOF):
			finish("", "Sign-in ended without a result.")
			return
		case err != nil:
			if ctx.Err() == nil {
				finish("", lang.Reason(err))
			}
			return
		case event.GetDone():
			finish(event.GetName(), event.GetError())
			return
		}
		s.kit.Apply(func() tea.Cmd {
			first := s.link == ""
			s.id, s.link, s.redirect = event.GetId(), event.GetLink(), event.GetRedirect()
			if first && !s.ended {
				return s.open()
			}
			return nil
		})
	}
}

// Checks every few seconds until the sign-in ends, and stops it once its page is off screen
func (s *signing) watch(ctx context.Context) {
	ticker := time.NewTicker(watchEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		s.kit.Env.Send(cards.PageChange{Page: s.page, Change: func() tea.Cmd {
			if s.ended || s.hub.Holds(s.page) && s.hub.Shown() {
				return nil
			}
			return s.halt()
		}})
	}
}

// Stops a sign-in that has not ended, on the UI loop, tells the server, and says in a toast that it stopped
func (s *signing) halt() tea.Cmd {
	if s.ended {
		return nil
	}
	s.ended, s.halted = true, true
	s.cancel()
	if s.id == "" {
		return s.hub.Done("Stopped signing in to Spotify.")
	}
	id := s.id
	return tui.Async(func() func() tea.Cmd {
		s.service.CancelSignIn(context.WithoutCancel(s.kit.Env.Ctx), &spotifyv1.CancelSignInRequest{Profile: s.profile, Id: id})
		return func() tea.Cmd { return s.hub.Done("Stopped signing in to Spotify.") }
	})
}

// Opens the link in the browser on this computer, telling the hub when it could not
func (s *signing) open() tea.Cmd {
	link := s.link
	if link == "" {
		return nil
	}
	return tui.Async(func() func() tea.Cmd {
		err := browser.Open(s.kit.Env.Ctx, link)
		return func() tea.Cmd {
			if err != nil {
				return s.hub.Fail("The browser didn't open. Copy the link and open it yourself.")
			}
			return nil
		}
	})
}

// Copies the link, telling the hub how that went
func (s *signing) copy() tea.Cmd {
	link := s.link
	if link == "" {
		return nil
	}
	s.hub.Busy("Copying the link...")
	return tui.Async(func() func() tea.Cmd {
		ok := clip.WriteText(s.kit.Env.Ctx, link)
		return func() tea.Cmd {
			if !ok {
				return s.hub.Fail("Couldn't copy the link. Select it on screen and copy it yourself.")
			}
			return s.hub.Done("Copied the link.")
		}
	})
}

// Asks for the address the browser ended on and passes it to the sign-in
func (s *signing) paste() tea.Cmd {
	if s.id == "" {
		return nil
	}
	id := s.id
	field := cards.Field{Label: "Address", Help: "The address your browser showed after you allowed icebath. It counts even if the page " +
		"there did not load."}
	return s.kit.Ask(s.hub, "Paste the address", field, "Send", func(text string) tea.Cmd {
		s.hub.Busy("Sending the address...")
		return tui.Call(s.hub, func() (*spotifyv1.PasteResponse, error) {
			return s.service.Paste(s.kit.Env.Ctx, &spotifyv1.PasteRequest{Profile: s.profile, Id: id, Pasted: text})
		}, func(*spotifyv1.PasteResponse) tea.Cmd {
			s.hub.Busy("Sent the address. Finishing the sign-in...")
			return nil
		})
	})
}
