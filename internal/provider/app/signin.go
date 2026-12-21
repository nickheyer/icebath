package app

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/browser"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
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
	{ID: "providers.signin.paste", Context: signinContext, Label: "paste", Doc: "Paste the address the browser ended on, if it could not reach icebath", Default: []string{"p"}},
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
	service  providerv1connect.ProviderServiceClient
	settings configv1connect.ConfigServiceClient
	target   Target
	// method selects a server-managed built-in sign-in flow over ProviderService. When nil, way runs directly.
	method *providerv1.SignInMethod
	way    credentials.SignIn
	// ended and note track completion and busy footer state on the UI thread.
	ended bool
	note  int
	mu    sync.Mutex
	// flowID and canceled coordinate AnswerSignIn and CancelSignIn calls for server-managed sign-in streams.
	flowID   string
	canceled bool
	// text holds sign-in output trimmed to textKept; wrote increments on new output or link updates.
	text  []byte
	wrote int
	// Cached filtered output lines and the wrote counter they correspond to.
	said     []string
	saidAt   int
	saidOK   bool
	link     string
	code     string
	redirect string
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

// title returns the display title for this sign-in page.
func (s *signing) title() string {
	if s.method != nil {
		return cmp.Or(s.method.GetTitle(), s.method.GetName(), "Sign in")
	}
	return cmp.Or(s.way.Title, "Sign in")
}

// spec returns the provider spec name for this sign-in page.
func (s *signing) spec() string {
	if s.method != nil {
		return cmp.Or(s.target.Provider.GetSpec(), s.method.GetSpec())
	}
	return cmp.Or(s.way.Spec, s.target.Provider.GetSpec())
}

// flow returns the current server sign-in flow ID.
func (s *signing) flow() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.flowID
}

// cancelRemote sends CancelSignIn once when a server-managed sign-in flow is active.
func (s *signing) cancelRemote() {
	if s.method == nil || s.service == nil {
		return
	}
	s.mu.Lock()
	id := s.flowID
	if id == "" || s.canceled {
		s.mu.Unlock()
		return
	}
	s.canceled = true
	s.mu.Unlock()
	_, _ = s.service.CancelSignIn(context.WithoutCancel(s.kit.Env.Ctx), &providerv1.CancelSignInRequest{Profile: s.target.Profile, Id: id})
}

// lines renders the sign-in instructions, link/code facts, and buffered output for width w.
func (s *signing) lines(w int) []string {
	t := s.kit.Env.Theme
	s.mu.Lock()
	link, code, redirect, said := cleanLine(s.link), cleanLine(s.code), cleanLine(s.redirect), s.sayings()
	s.mu.Unlock()
	name := cleanLine(s.target.Provider.GetDisplayName())
	var steps []string
	switch {
	case link != "" && code != "":
		steps = []string{"Open the link, sign in to " + name + ", and enter the code."}
	case link != "" && redirect != "":
		steps = []string{"Open the link and sign in to " + name + ". If your browser cannot reach " + redirect + ", use paste to send the final browser address."}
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
	remote := s.kit.Env.Elsewhere || credentials.Remote()
	page := cards.NewPage(s.kit.Env, cards.PageSpec{
		Title:  s.title(),
		Key:    "providers.signin." + s.spec(),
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
			if s.method != nil {
				go s.cancelRemote()
			}
			return nil
		},
		Hints: func(*cards.Page) []wm.Hint {
			s.mu.Lock()
			link, code, redirect, flowID := s.link, s.code, s.redirect, s.flowID
			s.mu.Unlock()
			var hints []wm.Hint
			if link != "" {
				hints = append(hints, wm.Hint{Action: "providers.signin.open"}, wm.Hint{Action: "providers.signin.copy"})
			}
			if code != "" {
				hints = append(hints, wm.Hint{Action: "providers.signin.code"})
			}
			if s.method != nil && redirect != "" && code == "" && flowID != "" {
				hints = append(hints, wm.Hint{Action: "providers.signin.paste"})
			}
			return hints
		},
		Actions: map[string]func(*cards.Page) tea.Cmd{
			"providers.signin.open":  func(*cards.Page) tea.Cmd { return s.open(hub) },
			"providers.signin.copy":  func(*cards.Page) tea.Cmd { return s.copy(hub, s.shown(true), "the sign-in link") },
			"providers.signin.code":  func(*cards.Page) tea.Cmd { return s.copy(hub, s.shown(false), "the code") },
			"providers.signin.paste": func(*cards.Page) tea.Cmd { return s.paste(hub) },
		},
	})
	show := func() tea.Cmd { return hub.Push(page) }
	if s.target.Next != nil {
		show = func() tea.Cmd { return s.target.Next(page) }
	}
	s.note = hub.Busy("Starting sign-in to " + s.target.Provider.GetDisplayName() + "...")
	return tea.Batch(show(), tui.Async(func() func() tea.Cmd {
		var account *providerv1.Account
		var saved *providerv1.Provider
		var err error
		left := false
		if s.method != nil {
			// The server runs the flow and saves the account, so no credential reaches this app.
			var last *providerv1.SignInStep
			if last, err = s.runRPC(ctx, hub, remote); err == nil {
				account, saved = last.GetAccount(), last.GetProvider()
			}
			left = err != nil && ctx.Err() != nil
		} else {
			prompter := &credentials.Prompter{
				Ctx: ctx,
				Out: s,
				Ask: func(label string, secret bool) (string, bool) { return s.ask(ctx, hub, label, secret) },
				Show: func(link, code string) {
					s.updateShown(hub, link, code, "")
				},
				Open:     func(link string) error { return browser.Open(ctx, link) },
				Browser:  true,
				Options:  map[string]string{},
				Settings: s.values(ctx),
				// The sign-in runs in this app, so it reads the proxy and certificate variables of this app's own environment.
				Env:     os.Getenv,
				Profile: s.target.Profile,
			}
			var signed credentials.Signed
			signed, err = s.way.Run(prompter)
			// A closed page cancels the sign-in. One that already worked is saved in full, so nothing is left half done.
			left = ctx.Err() != nil
			if err == nil && !left {
				account, err = s.target.Keep(context.WithoutCancel(ctx), signed.Fields, signed.Identity)
			}
		}
		return func() tea.Cmd {
			cancel()
			s.ended = true
			hub.Over(s.note)
			switch {
			case err == nil && !left:
				if saved != nil && s.target.Saved != nil {
					s.target.Saved(saved)
				}
				return s.target.Done(account)
			case left:
				// Closed callback also triggers when the dialog leaves the screen.
				return hub.Fail("Sign-in cancelled because the page closed. Start again to connect.")
			}
			return hub.Fail(failure(err, s.target.Provider.GetDisplayName()))
		}
	}))
}

// updateShown records link, code, and redirect updates and updates the hub footer to waiting state.
func (s *signing) updateShown(hub *cards.Hub, link, code, redirect string) {
	s.mu.Lock()
	if link != "" {
		s.link = link
	}
	if code != "" {
		s.code = code
	}
	if redirect != "" {
		s.redirect = redirect
	}
	s.wrote++
	s.mu.Unlock()
	s.kit.Apply(func() tea.Cmd {
		if !s.ended {
			s.note = hub.Busy("Waiting for you to finish signing in...")
		}
		return nil
	})
}

// served is a sign-in the server ended without an account, with the reason it gave.
type served struct {
	step *providerv1.SignInStep
}

func (e *served) Error() string { return e.step.GetError() }

// runRPC drives a sign-in the server runs and returns its last step, which carries the account the server saved.
func (s *signing) runRPC(ctx context.Context, hub *cards.Hub, remote bool) (*providerv1.SignInStep, error) {
	request := &providerv1.StartSignInRequest{
		Profile: s.target.Profile,
		Spec:    s.spec(),
		Method:  s.method.GetName(),
		Remote:  remote,
		Account: s.target.Account.GetName(),
		Title:   s.target.Title,
	}
	if name := s.target.Provider.GetName(); name != "" {
		request.Provider = name
	} else if base := s.target.Provider.GetBaseUrl(); base != "" {
		request.Settings = map[string]string{providerconfig.BaseURL: base}
	}
	stream, err := s.service.StartSignIn(ctx, request)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	reading, stop := context.WithCancel(ctx)
	defer stop()
	// The stream is read apart from the questions the flow asks, so a flow that ends while a question is open, as when a newer sign-in
	// takes its place, ends here at once with what its last step says, instead of after a question nobody waits for is answered.
	steps := make(chan received)
	go func() {
		for {
			step, err := stream.Receive()
			select {
			case steps <- received{step: step, err: err}:
			case <-reading.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	opened := false
	var next *received
	for {
		var got received
		if next != nil {
			got, next = *next, nil
		} else {
			select {
			case got = <-steps:
			case <-ctx.Done():
				return nil, credentials.ErrCancelled
			}
		}
		step, err := got.step, got.err
		switch {
		case errors.Is(err, io.EOF):
			return nil, errors.New("Sign-in stream closed before completion.")
		case err != nil && ctx.Err() != nil:
			return nil, credentials.ErrCancelled
		case err != nil:
			return nil, err
		}
		s.took(ctx, hub, step, &opened)
		switch {
		case step.GetDone() && step.GetAccount() == nil:
			return nil, &served{step: step}
		case step.GetDone():
			return step, nil
		case step.GetAsk() != "":
			answer, ok, later := s.answer(ctx, hub, step, steps, &opened)
			if later != nil {
				// The flow ended, or its stream failed, while the question was open, so the question is withdrawn.
				next = later
				continue
			}
			if !ok {
				s.cancelRemote()
				return nil, credentials.ErrCancelled
			}
			_, err := s.service.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{
				Profile:  s.target.Profile,
				Id:       s.flow(),
				Text:     answer,
				Question: step.GetQuestion(),
			})
			switch {
			case connect.CodeOf(err) == connect.CodeNotFound:
				// The flow ended just as it was answered, and the last step on its stream says how.
			case err != nil:
				return nil, err
			}
		}
	}
}

// received is one read from a sign-in stream: a step, or the error that ended the stream.
type received struct {
	step *providerv1.SignInStep
	err  error
}

// took shows what step carries: its flow ID, output, link, code, and loopback address. The first link opens in this computer's
// browser unless the user's browser is elsewhere.
func (s *signing) took(ctx context.Context, hub *cards.Hub, step *providerv1.SignInStep, opened *bool) {
	if id := step.GetId(); id != "" {
		s.mu.Lock()
		s.flowID = id
		s.mu.Unlock()
	}
	for _, line := range step.GetSay() {
		_, _ = s.Write([]byte(line + "\n"))
	}
	if step.GetLink() == "" && step.GetCode() == "" && step.GetRedirect() == "" {
		return
	}
	s.updateShown(hub, step.GetLink(), step.GetCode(), step.GetRedirect())
	if link := step.GetLink(); link != "" && !*opened && !credentials.Remote() {
		*opened = true
		go func(target string) {
			_ = browser.Open(ctx, target)
		}(link)
	}
}

// answer asks the user the question step carries and returns the answer and whether one was given. Output the flow sends while the
// question is open is shown meanwhile. When the stream instead brings the flow's last step or fails, the question is withdrawn and
// that read is returned for the caller to handle.
func (s *signing) answer(ctx context.Context, hub *cards.Hub, step *providerv1.SignInStep, steps <-chan received,
	opened *bool) (string, bool, *received) {
	asking, withdraw := context.WithCancel(ctx)
	defer withdraw()
	type reply struct {
		text string
		ok   bool
	}
	replied := make(chan reply, 1)
	go func() {
		text, ok := s.ask(asking, hub, step.GetAsk(), step.GetSecret())
		replied <- reply{text: text, ok: ok}
	}()
	for {
		select {
		case got := <-replied:
			return got.text, got.ok, nil
		case got := <-steps:
			if got.err == nil && !got.step.GetDone() && got.step.GetAsk() == "" {
				s.took(ctx, hub, got.step, opened)
				continue
			}
			withdraw()
			<-replied
			return "", false, &got
		}
	}
}

// paste prompts for the browser's final redirect URL and sends it via ProviderService.AnswerSignIn.
func (s *signing) paste(hub *cards.Hub) tea.Cmd {
	if s.method == nil || s.service == nil {
		return nil
	}
	id := s.flow()
	if id == "" {
		return nil
	}
	field := cards.Field{
		Label: "Address",
		Help:  "Paste the browser's final URL after approval, even if that page failed to load.",
	}
	return s.kit.Ask(hub, "Paste the address", field, "Send", func(text string) tea.Cmd {
		hub.Busy("Sending the address...")
		return tui.Call(hub, func() (*providerv1.AnswerSignInResponse, error) {
			return s.service.AnswerSignIn(s.kit.Env.Ctx, &providerv1.AnswerSignInRequest{
				Profile: s.target.Profile,
				Id:      id,
				Pasted:  strings.TrimSpace(text),
			})
		}, func(*providerv1.AnswerSignInResponse) tea.Cmd {
			s.note = hub.Busy("Sent the address. Finishing sign-in...")
			return nil
		})
	})
}

// failure formats an actionable error message for a failed sign-in.
func failure(err error, name string) string {
	name = cleanLine(name)
	if ended, ok := errors.AsType[*served](err); ok {
		reason := strs.Sentence(cleanLine(ended.step.GetError()))
		switch ended.step.GetFailure() {
		case providerv1.SignInFailure_SIGN_IN_FAILURE_CANCELLED:
			return "Sign-in cancelled. Go back and try again."
		case providerv1.SignInFailure_SIGN_IN_FAILURE_UNREACHABLE:
			return "icebath could not reach " + name + ". Check your internet connection or proxy, then go back and try again."
		case providerv1.SignInFailure_SIGN_IN_FAILURE_EXPIRED:
			return reason + " Go back and try again to get a new code."
		case providerv1.SignInFailure_SIGN_IN_FAILURE_REPLACED:
			return reason
		case providerv1.SignInFailure_SIGN_IN_FAILURE_UNSAVED:
			return "The sign-in worked, and the account could not be saved. " + reason
		}
		return strings.TrimSpace("Sign-in failed. "+reason) + " Go back and try again, or choose another connection method."
	}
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
		// Sign-in questions take an empty answer, which many of them offer for their default, such as "leave empty for intl".
		return s.kit.AskAnyOr(hub, s.title(), field, "Continue", func(text string) tea.Cmd {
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
