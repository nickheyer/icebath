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

// Polling interval checking whether the sign-in page is still visible
const watchEvery = 2 * time.Second

// Manages an in-progress Spotify sign-in page, allowing open, copy, or manual redirect paste
type signing struct {
	kit     *tui.Kit
	hub     *cards.Hub
	service spotifyv1connect.SpotifyServiceClient
	page    *cards.Page
	// Target profile name. Empty uses the window's profile
	profile  string
	id       string
	link     string
	redirect string
	ended    bool
	// True if the sign-in was canceled when the page closed
	halted bool
	cancel context.CancelFunc
	since  time.Time
	// Callback invoked with the account name or failure message when sign-in finishes
	done func(name, failure string) tea.Cmd
}

// Pushes the Spotify sign-in page and opens the authorization link in the local browser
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

// Renders the sign-in page body
func (s *signing) lines(int) []string {
	t := s.kit.Env.Theme
	// Show instructions if the user returns after closing the page
	if s.halted {
		return []string{render.Dim("Go back and sign in again.", t)}
	}
	if s.link == "" {
		return []string{cards.Spinning("Starting sign-in...", s.since, t)}
	}
	wait := "Waiting for Spotify to redirect your browser to " + render.CleanLine(s.redirect) + ". If your browser is on another machine, " +
		"that page won't load, so paste the final redirect URL instead."
	waiting := cards.Spinning(wait, s.since, t)
	if s.ended {
		waiting = render.Dim(wait, t)
	}
	return render.Blocks([]string{"Open this link, sign in to Spotify and allow icebath:", render.Warm(render.CleanLine(s.link), t)}, []string{waiting})
}

// Runs a key action only if the sign-in flow is still active
func (s *signing) live(act func() tea.Cmd) tea.Cmd {
	if s.halted {
		return nil
	}
	return act()
}

// Streams sign-in progress events, opens the browser link, and reports completion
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

// Cancels the sign-in flow if the page leaves the screen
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

// Cancels an active sign-in flow on the UI loop and notifies the server
func (s *signing) halt() tea.Cmd {
	if s.ended {
		return nil
	}
	s.ended, s.halted = true, true
	s.cancel()
	if s.id == "" {
		return s.hub.Done("Canceled Spotify sign-in.")
	}
	id := s.id
	return tui.Async(func() func() tea.Cmd {
		s.service.CancelSignIn(context.WithoutCancel(s.kit.Env.Ctx), &spotifyv1.CancelSignInRequest{Profile: s.profile, Id: id})
		return func() tea.Cmd { return s.hub.Done("Canceled Spotify sign-in.") }
	})
}

// Opens the authorization link in the local browser
func (s *signing) open() tea.Cmd {
	link := s.link
	if link == "" {
		return nil
	}
	return tui.Async(func() func() tea.Cmd {
		err := browser.Open(s.kit.Env.Ctx, link)
		return func() tea.Cmd {
			if err != nil {
				return s.hub.Fail("Could not open the browser. Copy the link and open it manually.")
			}
			return nil
		}
	})
}

// Copies the authorization link to the clipboard
func (s *signing) copy() tea.Cmd {
	link := s.link
	if link == "" {
		return nil
	}
	s.hub.Busy("Copying link...")
	return tui.Async(func() func() tea.Cmd {
		ok := clip.WriteText(s.kit.Env.Ctx, link)
		return func() tea.Cmd {
			if !ok {
				return s.hub.Fail("Could not copy the link. Select it on screen and copy it manually.")
			}
			return s.hub.Done("Copied link.")
		}
	})
}

// Prompts for the final browser redirect URL and submits it to the server
func (s *signing) paste() tea.Cmd {
	if s.id == "" {
		return nil
	}
	id := s.id
	field := cards.Field{Label: "Address", Help: "The final URL shown in your browser after authorizing icebath, even if the page failed to load."}
	return s.kit.Ask(s.hub, "Paste redirect URL", field, "Send", func(text string) tea.Cmd {
		s.hub.Busy("Submitting redirect URL...")
		return tui.Call(s.hub, func() (*spotifyv1.PasteResponse, error) {
			return s.service.Paste(s.kit.Env.Ctx, &spotifyv1.PasteRequest{Profile: s.profile, Id: id, Pasted: text})
		}, func(*spotifyv1.PasteResponse) tea.Cmd {
			s.hub.Busy("Submitted URL. Finishing sign-in...")
			return nil
		})
	})
}
