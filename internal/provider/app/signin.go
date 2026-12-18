package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/browser"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// signinContext is the keymap context for active sign-in flows.
const signinContext = "providers.signin"

var signinKeys = []keys.Action{
	{ID: "providers.signin.open", Context: signinContext, Label: "open", Doc: "Open the sign-in link in the local browser", Default: []string{"o"}},
	{ID: "providers.signin.copy", Context: signinContext, Label: "copy", Doc: "Copy the sign-in link", Default: []string{"c"}},
	{ID: "providers.signin.code", Context: signinContext, Label: "code", Doc: "Copy the verification code for the sign-in page"},
}

// textKept caps buffered sign-in output in bytes, dropping the oldest lines when exceeded.
const textKept = 16 << 10

// SignIns creates a Connector for interactive credential sign-in flows on spec.
func SignIns(conn *connect.Client, spec string, ways ...credentials.SignIn) Connector {
	settings := configv1connect.NewConfigServiceClient(conn)
	connector := Connector{Spec: spec}
	for _, way := range ways {
		connector.Ways = append(connector.Ways, Way{Title: way.Title, About: way.About, Kind: way.Type, Open: func(kit *tui.Kit, target Target) tea.Cmd {
			return (&signing{kit: kit, settings: settings, target: target, way: way}).run()
		}})
	}
	return connector
}

// signing manages the UI state and output buffer for an interactive sign-in flow.
type signing struct {
	kit      *tui.Kit
	settings configv1connect.ConfigServiceClient
	target   Target
	way      credentials.SignIn
	// ended and note track completion and busy footer state on the UI thread.
	ended bool
	note  int
	mu    sync.Mutex
	// text holds sign-in output trimmed to textKept; wrote increments on new output or link updates.
	text  []byte
	wrote int
	// Cached filtered output lines and the wrote counter they correspond to.
	said   []string
	saidAt int
	saidOK bool
	link   string
	code   string
}

func (s *signing) Write(data []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.text = append(s.text, data...)
	if over := len(s.text) - textKept; over > 0 {
		rest := s.text[over:]
		if cut := bytes.IndexByte(rest, '\n'); cut >= 0 {
			rest = rest[cut+1:]
		}
		s.text = slices.Clone(rest)
	}
	s.wrote++
	return len(data), nil
}

// cleanLine strips ANSI escapes, tool tags, bidi controls, and line breaks from untrusted sign-in text.
func cleanLine(text string) string {
	return strs.Line(term.StripToolMetadata(term.SanitizeDisplay(text)))
}

// sayings returns buffered output lines excluding empty lines and lines duplicating link or code (caller must hold s.mu).
func (s *signing) sayings() []string {
	if s.saidOK && s.saidAt == s.wrote {
		return s.said
	}
	link, code := cleanLine(s.link), cleanLine(s.code)
	var said []string
	for _, line := range toolsapp.Text(string(s.text)) {
		switch {
		case strings.TrimSpace(line) == "":
		case link != "" && strings.Contains(line, link), code != "" && strings.Contains(line, code):
		default:
			said = append(said, line)
		}
	}
	s.said, s.saidAt, s.saidOK = said, s.wrote, true
	return said
}

// lines renders the sign-in instructions, link/code facts, and buffered output for width w.
func (s *signing) lines(w int) []string {
	t := s.kit.Env.Theme
	s.mu.Lock()
	link, code, said := cleanLine(s.link), cleanLine(s.code), s.sayings()
	s.mu.Unlock()
	name := cleanLine(s.target.Provider.GetDisplayName())
	var steps []string
	switch {
	case link != "" && code != "":
		steps = []string{"Open the link, sign in to " + name + ", and enter the code."}
	case link != "":
		steps = []string{"Open the link and sign in to " + name + "."}
	}
	where := render.Facts([]render.Fact{{Label: "Link", Value: render.Warm(link, t)}, {Label: "Code", Value: render.Heading(code, t)}}, w, t)
	output := make([]string, len(said))
	for i, line := range said {
		output[i] = render.Dim(strings.TrimSpace(line), t)
	}
	return render.Blocks(steps, where, output)
}

// run opens the sign-in page and executes the sign-in flow off the UI thread.
func (s *signing) run() tea.Cmd {
	ctx, cancel := context.WithCancel(s.kit.Env.Ctx)
	hub := s.target.Hub
	page := cards.NewPage(s.kit.Env, cards.PageSpec{
		Title:  s.way.Title,
		Key:    "providers.signin." + s.way.Spec,
		Lines:  s.lines,
		Follow: true,
		// Redraw only when output or link state changes while running.
		Frame: func() (int, bool) {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.wrote, !s.ended
		},
		Context: signinContext,
		Closed: func(*cards.Page) tea.Cmd {
			cancel()
			return nil
		},
		Hints: func(*cards.Page) []wm.Hint {
			s.mu.Lock()
			defer s.mu.Unlock()
			var hints []wm.Hint
			if s.link != "" {
				hints = append(hints, wm.Hint{Action: "providers.signin.open"}, wm.Hint{Action: "providers.signin.copy"})
			}
			if s.code != "" {
				hints = append(hints, wm.Hint{Action: "providers.signin.code"})
			}
			return hints
		},
		Actions: map[string]func(*cards.Page) tea.Cmd{
			"providers.signin.open": func(*cards.Page) tea.Cmd { return s.open(hub) },
			"providers.signin.copy": func(*cards.Page) tea.Cmd { return s.copy(hub, s.shown(true), "the sign-in link") },
			"providers.signin.code": func(*cards.Page) tea.Cmd { return s.copy(hub, s.shown(false), "the code") },
		},
	})
	show := func() tea.Cmd { return hub.Push(page) }
	if s.target.Next != nil {
		show = func() tea.Cmd { return s.target.Next(page) }
	}
	prompter := &credentials.Prompter{
		Ctx: ctx,
		Out: s,
		Ask: func(label string, secret bool) (string, bool) { return s.ask(ctx, hub, label, secret) },
		Show: func(link, code string) {
			s.mu.Lock()
			s.link, s.code = link, code
			s.wrote++
			s.mu.Unlock()
			s.kit.Apply(func() tea.Cmd {
				if !s.ended {
					s.note = hub.Busy("Waiting for you to finish signing in...")
				}
				return nil
			})
		},
		Open:    func(link string) error { return browser.Open(ctx, link) },
		Browser: true,
		Options: map[string]string{},
		Env:     s.target.Getenv,
		Profile: s.target.Profile,
	}
	// Fall back to process environment when no profile getenv callback is provided.
	if prompter.Env == nil {
		prompter.Env = os.Getenv
	}
	s.note = hub.Busy("Starting sign-in to " + s.target.Provider.GetDisplayName() + "...")
	return tea.Batch(show(), tui.Async(func() func() tea.Cmd {
		// Load provider settings off the UI thread before starting the sign-in flow.
		prompter.Settings = s.values(ctx)
		signed, err := s.way.Run(prompter)
		// Cancel if the user closed the page; once succeeded, finish persisting without cancellation to avoid partial state.
		left := ctx.Err() != nil
		var account *providerv1.Account
		if err == nil && !left {
			account, err = s.target.Keep(context.WithoutCancel(ctx), signed.Fields, signed.Identity)
		}
		return func() tea.Cmd {
			cancel()
			s.ended = true
			hub.Over(s.note)
			switch {
			case err == nil && !left:
				return s.target.Done(account)
			case left:
				// Closed callback also triggers when the dialog leaves the screen.
				return hub.Fail("Sign-in cancelled because the page closed. Start again to connect.")
			}
			return hub.Fail(failure(err, s.target.Provider.GetDisplayName()))
		}
	}))
}

// failure formats an actionable error message for a failed sign-in.
func failure(err error, name string) string {
	name = cleanLine(name)
	switch {
	case credentials.Cancelled(err):
		return "Sign-in cancelled. Go back and try again."
	case credentials.Unreachable(err):
		return "icebath could not reach " + name + ". Check your internet connection or proxy, then go back and try again."
	}
	reason := strings.TrimSuffix(strings.TrimSpace(cleanLine(lang.Reason(err))), ".")
	if refused, ok := errors.AsType[*credentials.AuthError](err); ok {
		reason = strings.TrimSuffix(strings.TrimSpace(cleanLine(refused.Message)), ".")
		if refused.Code == credentials.Expired {
			return reason + ". Go back and try again to get a new code."
		}
	}
	// Format non-empty reason as a separate sentence.
	if reason != "" {
		reason = " " + strs.Capital(reason) + "."
	}
	return "Sign-in failed." + reason + " Go back and try again, or choose another connection method."
}

// shown returns the sign-in link (when link is true) or code.
func (s *signing) shown(link bool) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if link {
		return s.link
	}
	return s.code
}

// ask prompts the user with a modal input over the sign-in page and blocks until submitted or cancelled.
func (s *signing) ask(ctx context.Context, hub *cards.Hub, label string, secret bool) (string, bool) {
	// answer receives submitted text, or nil if the prompt was dismissed without input.
	answer := make(chan *string, 1)
	field := cards.Field{Label: strings.TrimRight(strings.TrimSpace(cleanLine(label)), ":")}
	if secret {
		field.Kind = cards.FieldSecret
	}
	s.kit.Apply(func() tea.Cmd {
		if ctx.Err() != nil {
			return nil
		}
		return s.kit.AskOr(hub, s.way.Title, field, "Continue", func(text string) tea.Cmd {
			answer <- &text
			return nil
		}, func() tea.Cmd {
			answer <- nil
			return nil
		})
	})
	select {
	case text := <-answer:
		if text == nil {
			return "", false
		}
		return *text, true
	case <-ctx.Done():
		return "", false
	}
}

func (s *signing) open(hub *cards.Hub) tea.Cmd {
	link := s.shown(true)
	if link == "" {
		return nil
	}
	hub.Busy("Opening sign-in link in browser...")
	return tui.Async(func() func() tea.Cmd {
		err := browser.Open(s.kit.Env.Ctx, link)
		return func() tea.Cmd {
			if err != nil {
				return hub.Fail("Could not open browser. Copy the link and open it manually.")
			}
			return hub.Done("Opened sign-in link in browser.")
		}
	})
}

func (s *signing) copy(hub *cards.Hub, text, what string) tea.Cmd {
	if text == "" {
		return nil
	}
	hub.Busy("Copying " + what + "...")
	return tui.Async(func() func() tea.Cmd {
		ok := clip.WriteText(s.kit.Env.Ctx, text)
		return func() tea.Cmd {
			if !ok {
				return hub.Fail("Could not copy " + what + ". Select and copy it manually.")
			}
			return hub.Done("Copied " + what + ".")
		}
	})
}

// values returns direct profile settings under the provider's section, keyed by setting name.
func (s *signing) values(ctx context.Context) map[string]string {
	values := map[string]string{}
	if s.target.Provider.GetSection() == "" {
		return values
	}
	listed, err := s.settings.List(ctx, &configv1.ListRequest{Profile: s.target.Profile})
	if err != nil {
		return values
	}
	prefix := s.target.Provider.GetSection() + "."
	for _, setting := range listed.GetSettings() {
		if name, ok := strings.CutPrefix(setting.GetKey(), prefix); ok && !strings.Contains(name, ".") {
			values[name] = setting.GetValue()
		}
	}
	return values
}
