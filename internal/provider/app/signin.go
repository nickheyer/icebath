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
	"github.com/nickheyer/icebath/v2/pkg/browser"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// signinContext is the keymap context for an active sign-in
const signinContext = "providers.signin"

var signinKeys = []keys.Action{
	{ID: "providers.signin.open", Context: signinContext, Label: "open", Doc: "Open the sign-in link in the browser on this computer", Default: []string{"o"}},
	{ID: "providers.signin.copy", Context: signinContext, Label: "copy", Doc: "Copy the sign-in link", Default: []string{"c"}},
	{ID: "providers.signin.code", Context: signinContext, Label: "code", Doc: "Copy the code to enter on the sign-in page"},
}

// textKept is the memory budget for what a sign-in program prints, in bytes: past it the oldest output is dropped at a line end. The page
// shows everything kept.
const textKept = 16 << 10

// SignIns returns a connector with the sign-ins that a plugin adds for one provider kind. Each sign-in runs on its own page, which shows
// the sign-in output, the link to open and the code to type there with keys to open and copy them, asks questions in a form, and keeps
// the resulting fields in the account
func SignIns(conn *connect.Client, spec string, ways ...credentials.SignIn) Connector {
	settings := configv1connect.NewConfigServiceClient(conn)
	connector := Connector{Spec: spec}
	for _, way := range ways {
		connector.Ways = append(connector.Ways, Way{Title: way.Title, Kind: way.Type, Open: func(kit *tui.Kit, target Target) tea.Cmd {
			return (&signing{kit: kit, settings: settings, target: target, way: way}).run()
		}})
	}
	return connector
}

// One sign-in on its page
type signing struct {
	kit      *tui.Kit
	settings configv1connect.ConfigServiceClient
	target   Target
	way      credentials.SignIn
	// Whether the sign-in ended, and the number of the busy note that shows while it runs. Only the UI loop reads and writes them
	ended bool
	note  int
	mu    sync.Mutex
	// text has the sign-in output, which Write trims from the front to the textKept budget. wrote counts the writes and shown links since
	// the sign-in started
	text  []byte
	wrote int
	// Last lines of what it said that the page shows, and the count of writes they were made at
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

// sayings returns every kept line the sign-in printed that the link and the code do not repeat, made again only when it printed more or
// showed a link. The caller holds the lock.
func (s *signing) sayings() []string {
	if s.saidOK && s.saidAt == s.wrote {
		return s.said
	}
	var said []string
	for line := range strings.SplitSeq(strings.TrimRight(string(s.text), "\n"), "\n") {
		switch {
		case strings.TrimSpace(line) == "":
		case s.link != "" && strings.Contains(line, s.link), s.code != "" && strings.Contains(line, s.code):
		default:
			said = append(said, line)
		}
	}
	s.said, s.saidAt, s.saidOK = said, s.wrote, true
	return said
}

// lines returns the page's lines at width w: the step to take with the link and the code, then the kept sign-in output that the link and
// the code do not repeat. The wait shows in the foot, and the outcome in a toast.
func (s *signing) lines(w int) []string {
	t := s.kit.Env.Theme
	s.mu.Lock()
	link, code, said := s.link, s.code, s.sayings()
	s.mu.Unlock()
	name := s.target.Provider.GetDisplayName()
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

// run opens the page as the next step in the job that started it and runs the sign-in. Going back from the page stops the sign-in. After
// the sign-in, its result is saved and the job continues the way the target says.
func (s *signing) run() tea.Cmd {
	ctx, cancel := context.WithCancel(s.kit.Env.Ctx)
	hub := s.target.Hub
	page := cards.NewPage(s.kit.Env, cards.PageSpec{
		Title:  s.way.Title,
		Key:    "providers.signin." + s.way.Spec,
		Lines:  s.lines,
		Follow: true,
		// The page draws again only when the sign-in said something more, which it checks at each frame while the sign-in runs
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
	// A page without its own variables reads the variables that this computer gave the window
	if prompter.Env == nil {
		prompter.Env = os.Getenv
	}
	s.note = hub.Busy("Starting the sign-in to " + s.target.Provider.GetDisplayName() + "...")
	return tea.Batch(show(), tui.Async(func() func() tea.Cmd {
		// The provider's settings are read here, off the UI thread, before the sign-in that reads them starts
		prompter.Settings = s.values(ctx)
		signed, err := s.way.Run(prompter)
		// A sign-in the user left is dropped. One that finished while they stayed is kept to the end even if they leave meanwhile, so
		// neither a provider nor an account is left half made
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
				// The page also hears that it closed when its dialog leaves the screen
				return hub.Fail("The sign-in stopped because its page closed. Start it again to connect.")
			}
			return hub.Fail(failure(err, s.target.Provider.GetDisplayName()))
		}
	}))
}

// Why a sign-in failed and what to do next, in words a user can act on
func failure(err error, name string) string {
	switch {
	case credentials.Cancelled(err):
		return "The sign-in was cancelled. Go back and try again."
	case credentials.Unreachable(err):
		return "icebath could not reach " + name + ". Check your internet connection or proxy, then go back and try again."
	}
	reason := strings.TrimSuffix(strings.TrimSpace(lang.Reason(err)), ".")
	if refused, ok := errors.AsType[*credentials.AuthError](err); ok {
		reason = strings.TrimSuffix(strings.TrimSpace(refused.Message), ".")
		if refused.Code == credentials.Expired {
			return reason + ". Go back and try again to get a new code."
		}
	}
	// The reason becomes its own sentence
	if reason != "" {
		reason = " " + strs.Capital(reason) + "."
	}
	return "The sign-in failed." + reason + " Go back and try again, or pick another way to connect."
}

// Link or code shown on the page
func (s *signing) shown(link bool) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if link {
		return s.link
	}
	return s.code
}

// Asks for a line in a form over the page, waiting until it is sent or the sign-in stops
func (s *signing) ask(ctx context.Context, hub *cards.Hub, label string, secret bool) (string, bool) {
	// answer receives the typed text, or nil when the form closes without an answer and the question can no longer be answered
	answer := make(chan *string, 1)
	field := cards.Field{Label: strings.TrimRight(strings.TrimSpace(label), ":")}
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
	hub.Busy("Opening the sign-in link in your browser...")
	return tui.Async(func() func() tea.Cmd {
		err := browser.Open(s.kit.Env.Ctx, link)
		return func() tea.Cmd {
			if err != nil {
				return hub.Fail("The browser did not open. Copy the link and open it yourself.")
			}
			return hub.Done("Opened the sign-in link in your browser.")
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
				return hub.Fail("Could not copy " + what + ". Select it on the screen and copy it yourself.")
			}
			return hub.Done("Copied " + what + ".")
		}
	})
}

// values returns the profile settings in the provider section, keyed by the name after the section prefix. The map is empty while the
// provider has no section or when the settings cannot be read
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
