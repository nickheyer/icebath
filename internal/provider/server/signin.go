package server

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// replaceWait bounds how long a new sign-in waits for the one it replaces to end, which a client that stopped reading can hold up.
	replaceWait = 10 * time.Second
)

// signInFlow tracks an active server-side provider sign-in flow and its prompt state.
type signInFlow struct {
	id      string
	profile string
	// key names the profile and provider the flow signs in to, and a flow started for the same key replaces this one.
	key     string
	cancel  context.CancelFunc
	stream  providerv1connect.ProviderServiceStartSignInServerStream
	answers chan string
	// done is closed once the flow ran to its end, when the callback port it listened on is free again.
	done chan struct{}

	// sendMu serializes writes to the stream. A write waits for the client to read it, so nothing that answers the client waits on
	// this lock.
	sendMu sync.Mutex
	closed bool
	err    error

	// mu guards the fields below. AnswerSignIn reads them while a step may still be on its way to the client.
	mu       sync.Mutex
	question int32
	asking   bool
	// link is the last sign-in link sent, and redirect the loopback address where the flow awaits the browser. listening is that
	// address as the flow itself reported it, for a link that leaves it out.
	link, redirect, listening string
	// back is the callback listener the flow opened last, as its prompter told (credentials.Prompter.Opened), and nil before it opened
	// one. A pasted address goes to back alone: never to a listener found by the address the flow names, which another sign-in can
	// listen at, before this flow listens, after its listener closed, or when it names an address it never listens at itself.
	back *credentials.Callback
	// replaced is true once a newer flow for the same provider took this one's place.
	replaced bool
	// relays is true when the client catches the browser's return on the user's computer, which is not the server's, and hands it over
	// with AnswerSignIn.relayed. Every step with a redirect then tells the client to relay it.
	relays bool
}

// send writes one step event to the client stream and cancels the flow if the stream fails.
func (f *signInFlow) send(step *providerv1.SignInStep) error {
	f.sendMu.Lock()
	defer f.sendMu.Unlock()
	if f.closed {
		return f.err
	}
	step.Id = f.id
	if err := f.stream.Send(step); err != nil {
		f.closed = true
		f.err = err
		f.cancel()
		return err
	}
	return nil
}

// beginAsk advances the prompt sequence counter and marks the flow as awaiting user input. An answer that reached the flow after the
// question it was for had been answered is dropped here, under the lock answer takes, so it can never answer this question instead.
func (f *signInFlow) beginAsk() int32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	select {
	case <-f.answers:
	default:
	}
	f.question++
	f.asking = true
	return f.question
}

// answer hands text to the question the flow is asking when q names it, or when q is zero, which names whichever question is open.
// It reports whether the flow was asking at all. The check and the hand-off are one step under the lock that beginAsk opens the next
// question under, so an answer meant for an earlier question never reaches a later one.
func (f *signInFlow) answer(q int32, text string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.asking {
		return false
	}
	if q == 0 || q == f.question {
		select {
		case f.answers <- text:
		default:
		}
	}
	return true
}

// endAsk clears the awaiting-input flag if q is still the active prompt sequence number.
func (f *signInFlow) endAsk(q int32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.question == q {
		f.asking = false
	}
}

// linked records link as sent and returns the loopback address where its sign-in sends the browser back: the address in the link,
// else the address the flow reported, else empty. The callback listener the flow opened learns the state the link gives, which the
// browser brings back, before the link leaves the server, so a return or a pasted address with another sign-in's state, or none, is
// refused at the callback and never taken for this one's. Lock order: f.mu, then the callback's.
func (f *signInFlow) linked(link string) string {
	redirect := loopbackRedirect(link)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.link = link
	redirect = cmp.Or(redirect, f.listening)
	if redirect != "" {
		f.redirect = redirect
		if f.back != nil {
			f.back.Expect(linkState(link))
		}
	}
	return redirect
}

// linkState returns the state parameter of link, which the provider sends back with the browser, or empty when the link has none.
func linkState(link string) string {
	parsed, err := url.Parse(strings.TrimSpace(link))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(parsed.Query().Get("state"))
}

// listen records redirect as the address the flow reported it listens at, or that it stopped listening when redirect is empty.
func (f *signInFlow) listen(redirect string) {
	redirect = strings.TrimSpace(redirect)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listening = redirect
}

// opened records back as the callback listener the flow opened, which a pasted address goes to from now on.
func (f *signInFlow) opened(back *credentials.Callback) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.back = back
}

// replace ends the flow for a newer one that signs in to the same provider.
func (f *signInFlow) replace() {
	f.mu.Lock()
	f.replaced = true
	f.mu.Unlock()
	f.cancel()
}

// fail ends a flow that stopped without a sign-in with the last step, which tells its client why: a newer flow replaced it, or
// what err says, and returns that step once its client got it. ctx is the client's request, and a client that left gets nothing, since
// its stream is gone, which fail returns as the error. label names the provider.
func (f *signInFlow) fail(ctx context.Context, err error, label string) (*providerv1.SignInStep, error) {
	f.mu.Lock()
	replaced := f.replaced
	f.mu.Unlock()
	step := unsigned(err, label)
	switch {
	case replaced:
		told := "A newer sign-in to this provider replaced this one."
		step = &providerv1.SignInStep{Done: true, Failure: providerv1.SignInFailure_SIGN_IN_FAILURE_REPLACED, Error: told,
			Advice: []string{told}}
	case ctx.Err() != nil:
		return nil, ctx.Err()
	}
	if err := f.send(step); err != nil {
		return nil, err
	}
	return step, nil
}

// put streams step, a question, and blocks until it is answered or the flow is cancelled.
func (f *signInFlow) put(ctx context.Context, writer *stepWriter, step *providerv1.SignInStep) (string, bool) {
	writer.flush()
	q := f.beginAsk()
	defer f.endAsk(q)
	step.Question = q
	if err := f.send(step); err != nil {
		return "", false
	}
	select {
	case text := <-f.answers:
		return text, true
	case <-ctx.Done():
		return "", false
	}
}

// ask returns a Prompter.Ask callback that streams a prompt step and blocks until answered or canceled.
func (f *signInFlow) ask(ctx context.Context, writer *stepWriter) func(label string, secret bool) (string, bool) {
	return func(label string, secret bool) (string, bool) {
		return f.put(ctx, writer, &providerv1.SignInStep{Ask: label, Secret: secret})
	}
}

// file returns a Prompter.File callback that streams a question for a file, which a client on the user's computer may answer with the
// contents of a file the user picks there, and blocks until answered or canceled.
func (f *signInFlow) file(ctx context.Context, writer *stepWriter) func(label string) (string, bool) {
	return func(label string) (string, bool) {
		return f.put(ctx, writer, &providerv1.SignInStep{Ask: label, File: true})
	}
}

// show returns a Prompter.Show callback that streams a verification link, an optional user code, and the loopback address the
// browser is redirected to. A client whose browser cannot reach that address relays the browser's return from there, or has the user
// paste the address the browser ended on.
func (f *signInFlow) show(writer *stepWriter) func(link, code string) {
	return func(link, code string) {
		writer.flush()
		link, code = strings.TrimSpace(link), strings.TrimSpace(code)
		if link == "" && code == "" {
			return
		}
		redirect := f.linked(link)
		_ = f.send(&providerv1.SignInStep{Link: link, Code: code, Redirect: redirect, Relay: f.relays && redirect != ""})
	}
}

// open returns a Prompter.Open callback. The server opens no browser: it sends the link as a step that asks the client to open it in
// the user's browser now.
func (f *signInFlow) open(writer *stepWriter) func(link string) error {
	return func(link string) error {
		link = strings.TrimSpace(link)
		if link == "" {
			return nil
		}
		writer.flush()
		redirect := f.linked(link)
		return f.send(&providerv1.SignInStep{Link: link, Open: true, Redirect: redirect, Relay: f.relays && redirect != ""})
	}
}

// stepWriter buffers Prompter.Out text and emits completed non-empty lines as SignInStep.Say events.
type stepWriter struct {
	flow *signInFlow
	mu   sync.Mutex
	buf  []byte
}

func newStepWriter(flow *signInFlow) *stepWriter {
	return &stepWriter{flow: flow}
}

func (w *stepWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.buf = append(w.buf, p...)
	var lines []string
	for {
		cut := bytes.IndexByte(w.buf, '\n')
		if cut < 0 {
			break
		}
		line := strings.TrimRight(string(w.buf[:cut]), "\r")
		w.buf = w.buf[cut+1:]
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	w.mu.Unlock()
	if len(lines) > 0 {
		if err := w.flow.send(&providerv1.SignInStep{Say: lines}); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// flush emits any buffered trailing line that did not end with a newline.
func (w *stepWriter) flush() {
	w.mu.Lock()
	text := strings.TrimRight(string(w.buf), "\r\n")
	w.buf = nil
	w.mu.Unlock()
	if strings.TrimSpace(text) != "" {
		_ = w.flow.send(&providerv1.SignInStep{Say: []string{text}})
	}
}

// stopSignIns cancels all active sign-in flows during server shutdown.
func (s *service) stopSignIns() {
	s.signInMu.Lock()
	active := slices.Collect(maps.Values(s.flows))
	clear(s.flows)
	s.signInMu.Unlock()
	for _, f := range active {
		f.cancel()
	}
}

// SignInMethods lists the ways to connect every provider kind, or one kind, or one provider, or one account of it again: the sign-ins
// of the kind, then its key ways, then the sign-ins only instructions stand for. A flow that serves other kinds too is listed for each
// of them as reached through its own kind, and a kind that is signed in to outside icebath is listed with the instructions for it.
func (s *service) SignInMethods(ctx context.Context, request *providerv1.SignInMethodsRequest) (*providerv1.SignInMethodsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	filter := strings.TrimSpace(request.GetSpec())
	// held are the accounts of the provider asked about, and again the account to connect again, both empty without a provider.
	var held []*providerv1.Account
	var again *providerv1.Account
	targeted := false
	if name := strings.TrimSpace(request.GetProvider()); name != "" {
		asked, owner, _, err := s.holder(ctx, cfg.Profile(), name)
		if err != nil {
			return nil, err
		}
		targeted, filter = true, cmp.Or(filter, asked.Spec.Name)
		look := s.credentials.Look()
		for _, account := range owner.Accounts {
			held = append(held, s.account(owner, account, "", look))
		}
		if account := strings.TrimSpace(request.GetAccount()); account != "" {
			at := slices.IndexFunc(held, func(have *providerv1.Account) bool { return have.GetName() == account })
			if at < 0 {
				return nil, connect.NewError(connect.CodeNotFound, asked.Label()+" has no account named "+account+".")
			}
			again = held[at]
		}
	} else if strings.TrimSpace(request.GetAccount()) != "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Name the provider of the account to connect again.")
	}
	if spec, ok := s.providers.Spec(filter); ok {
		filter = spec.Name
	}
	response := &providerv1.SignInMethodsResponse{}
	seen := map[string]bool{}
	add := func(kind string, way credentials.SignIn) {
		name := signInName(way)
		key := strings.ToLower(kind + "\x00" + name)
		if kind == "" || name == "" || seen[key] || filter != "" && !strings.EqualFold(kind, filter) {
			return
		}
		seen[key] = true
		method := &providerv1.SignInMethod{
			Spec:          kind,
			Name:          name,
			Title:         cmp.Or(strings.TrimSpace(way.Title), name),
			About:         strings.TrimSpace(way.About),
			Type:          strings.TrimSpace(way.Type),
			Elsewhere:     way.Elsewhere,
			Outside:       way.Run == nil,
			Browser:       way.Browser,
			Attended:      way.Attended,
			Exclusive:     way.Exclusive,
			Shared:        way.Shared,
			ReadsComputer: way.Local,
			Loopback:      way.Loopback,
			AsksFile:      way.File,
			Kind:          signInKind(way),
		}
		if method.About == "" && method.GetType() == credentials.OAuth {
			method.About = "Sign in with your browser"
		}
		if !strings.EqualFold(kind, way.Spec) {
			method.Through = way.Spec
			through := way.Spec
			if spec, ok := s.providers.Spec(way.Spec); ok {
				through = spec.Label()
			}
			method.About = strings.TrimPrefix(strings.TrimSuffix(method.About, ".")+". Saves the account to a "+through+" provider", ". ")
		}
		switch {
		case again != nil && (method.Outside || method.Through != "" || (method.Kind == providerv1.SignInKind_SIGN_IN_KIND_SIGN_IN) != again.GetSignsIn()):
			// Connecting an account again keeps the way it connects: a sign-in again for one that signs in, a key for one that holds a key,
			// and never a way that saves to a provider of another kind.
			return
		case targeted && again == nil && method.Through == "":
			method.NeedsName = sameWay(held, method.Kind)
		}
		response.Methods = append(response.Methods, method)
	}
	for _, way := range s.ways(ctx, cfg) {
		if way.Run == nil && way.Elsewhere == "" {
			continue
		}
		add(way.Spec, way)
		if way.Run == nil {
			continue
		}
		for _, extra := range slices.Sorted(maps.Keys(way.For)) {
			add(extra, way)
		}
	}
	// The ways the server cannot run come last: they only say how to sign in outside icebath.
	slices.SortStableFunc(response.Methods, func(a, b *providerv1.SignInMethod) int { return cmp.Compare(btoi(a.Outside), btoi(b.Outside)) })
	return response, nil
}

// ways returns every way to connect a provider kind of the profile of cfg: the sign-ins of the credential sources, then the key ways of
// each kind that takes keys.
func (s *service) ways(ctx context.Context, cfg *config.Config) []credentials.SignIn {
	ways := s.credentials.SignInsIn(ctx, cfg)
	for _, spec := range s.providers.Specs() {
		ways = append(ways, keyWays(spec)...)
	}
	return ways
}

// signInKind tells what a way to connect does by its type: a key the user types, the variable that holds one, or a sign-in.
func signInKind(way credentials.SignIn) providerv1.SignInKind {
	switch strings.TrimSpace(way.Type) {
	case credentials.APIKey:
		return providerv1.SignInKind_SIGN_IN_KIND_API_KEY
	case credentials.KeyEnv:
		return providerv1.SignInKind_SIGN_IN_KIND_KEY_ENV
	}
	if way.Key {
		return providerv1.SignInKind_SIGN_IN_KIND_API_KEY
	}
	return providerv1.SignInKind_SIGN_IN_KIND_SIGN_IN
}

// sameWay reports whether one of accounts is connected the way kind connects: a pasted key, a key from an environment variable, or a
// sign-in, which another program's sign-in counts as.
func sameWay(accounts []*providerv1.Account, kind providerv1.SignInKind) bool {
	return slices.ContainsFunc(accounts, func(account *providerv1.Account) bool {
		switch kind {
		case providerv1.SignInKind_SIGN_IN_KIND_API_KEY:
			return !account.GetSignsIn() && account.GetKeyEnv() == "" && account.GetKeyCmd() == ""
		case providerv1.SignInKind_SIGN_IN_KIND_KEY_ENV:
			return account.GetKeyEnv() != ""
		}
		return account.GetSignsIn()
	})
}

// signInName returns the name that starts a sign-in flow: its own name, else its type, else its title.
func signInName(way credentials.SignIn) string {
	return cmp.Or(strings.TrimSpace(way.Name), strings.TrimSpace(way.Type), strings.TrimSpace(way.Title))
}

// StartSignIn runs a provider sign-in flow on the server, streaming its progress and prompts, saves the account it signs in, and ends
// with that account. A flow started for a provider that already has one under way replaces it, once the older one let go of its
// callback port. A client that disconnects cancels a flow that is still waiting, and a flow that already signed in saves its account.
// A request whose request ID an earlier one carried waits for that one's flow to end and gets its flow ID and its last step, without a
// second flow. A flow its client left before it ended keeps no last step, so the same request ID then starts a flow of its own.
func (s *service) StartSignIn(ctx context.Context, request *providerv1.StartSignInRequest,
	stream providerv1connect.ProviderServiceStartSignInServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	wait := request.GetTimeoutSeconds()
	if math.IsNaN(wait) || math.IsInf(wait, 0) || wait < 0 {
		return connect.NewError(connect.CodeInvalidArgument, "Sign-in timeout must be a non-negative number of seconds.")
	}
	plan, err := s.resolveSignIn(ctx, cfg, request)
	if err != nil {
		return err
	}
	ran := false
	last, err := s.signIns.Once(ctx, scoped(cfg.Profile(), plan.spec, plan.provider), request.GetRequestId(),
		func() (*providerv1.SignInStep, error) {
			ran = true
			return s.signIn(ctx, cfg, plan, request, stream)
		})
	if ran || err != nil {
		return err
	}
	if err := stream.Send(&providerv1.SignInStep{Id: last.GetId()}); err != nil {
		return err
	}
	return stream.Send(last)
}

// signIn runs the flow plan resolved for request, streaming its steps, and returns its last step. That is the last step its client got,
// or the last step of a flow that obtained a credential, which stands whether or not its client got it, since a sign-in used up at the
// provider cannot be repeated. A flow whose client left before its end, or did not get its last step, returns the error instead.
func (s *service) signIn(ctx context.Context, cfg *config.Config, plan signInPlan, request *providerv1.StartSignInRequest,
	stream providerv1connect.ProviderServiceStartSignInServerStream) (*providerv1.SignInStep, error) {
	flowCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	f := &signInFlow{
		id:      strs.Random(8),
		profile: cfg.Profile(),
		key:     cfg.Profile() + "\x00" + plan.spec + "\x00" + plan.provider,
		cancel:  cancel,
		stream:  stream,
		answers: make(chan string, 1),
		done:    make(chan struct{}),
	}
	defer close(f.done)
	s.signInMu.Lock()
	if s.flows == nil {
		s.flows = map[string]*signInFlow{}
	}
	var older []*signInFlow
	for _, other := range s.flows {
		if other.key == f.key {
			older = append(older, other)
		}
	}
	s.flows[f.id] = f
	s.signInMu.Unlock()
	defer func() {
		s.signInMu.Lock()
		delete(s.flows, f.id)
		s.signInMu.Unlock()
	}()
	// Every older flow is told at once, so none goes on waiting for another older flow while this one waits for it.
	for _, other := range older {
		other.replace()
	}
	for _, other := range older {
		let := time.NewTimer(replaceWait)
		select {
		case <-other.done:
		case <-let.C:
		case <-flowCtx.Done():
			let.Stop()
			// A flow ended while it waits, by a still newer flow, by CancelSignIn, or by the server stopping, says so as any flow does.
			return f.fail(ctx, errors.Join(credentials.ErrCancelled, flowCtx.Err()), plan.label)
		}
		let.Stop()
	}
	if err := f.send(&providerv1.SignInStep{}); err != nil {
		return nil, err
	}
	// A wait longer than a duration holds lasts as long as one can, rather than wrapping around to a negative or arbitrary length.
	timeout := time.Duration(math.MaxInt64)
	if nanos := request.GetTimeoutSeconds() * float64(time.Second); nanos < float64(math.MaxInt64) {
		timeout = time.Duration(nanos)
	}
	elsewhere := browserElsewhere(ctx, request)
	f.relays = elsewhere && request.GetRelay()
	writer := newStepWriter(f)
	// The flow always sends its links to the client, which is where the user is. Where the browser's return cannot reach the server
	// by itself and the client does not relay it, the flow gives the steps for a pasted address instead.
	prompter := &credentials.Prompter{
		Ctx:       flowCtx,
		Out:       writer,
		Ask:       f.ask(flowCtx, writer),
		File:      f.file(flowCtx, writer),
		Show:      f.show(writer),
		Open:      f.open(writer),
		Listening: f.listen,
		Opened:    f.opened,
		Remote:    elsewhere && !f.relays,
		Relayed:   f.relays,
		Timeout:   timeout,
		Options:   plan.options,
		Settings:  plan.settings,
		Env:       cfg.Getenv,
		Profile:   cfg.Profile(),
		Folder:    cfg.ProfileDir(cfg.Profile()),
	}
	if plan.way.Local && elsewhere {
		// What the way reads, another program's sign-in, a program or credential files, is on the server's computer and not the user's.
		prompter.Say("This way signs in with what the computer icebath runs on has, not with what your computer has.")
	}
	if again := request.GetAccount(); again != "" && signInKind(plan.way) != providerv1.SignInKind_SIGN_IN_KIND_SIGN_IN {
		if instance, ok := s.providers.Instance(cfg, plan.provider); ok {
			again = instance.AccountTitle(again)
		}
		prompter.Say("This replaces the key of account %s.", again)
	}
	signed, err := plan.way.Run(prompter)
	writer.flush()
	if err != nil {
		return f.fail(ctx, err, plan.label)
	}
	// The sign-in worked, so its account is saved even when the client left meanwhile: a sign-in used up at the provider and saved
	// nowhere could not be repeated.
	step, err := s.keepSignIn(context.WithoutCancel(ctx), cfg, plan, request, signed)
	if err != nil {
		// A file the flow kept for an account that was never saved goes with it.
		for _, value := range signed.Fields {
			if path, ok := value.(string); ok && credentials.Kept(prompter.Folder, path) {
				if gone := os.Remove(path); gone != nil && !errors.Is(gone, fs.ErrNotExist) {
					log.Warn().Str("file", path).Err(gone).Msg("Failed to delete the key file of a sign-in whose account was not saved")
				}
			}
		}
		told := strs.Full(rpcReason(err))
		step = &providerv1.SignInStep{Done: true, Failure: providerv1.SignInFailure_SIGN_IN_FAILURE_UNSAVED, Error: told,
			Advice: []string{"The sign-in worked, and the account could not be saved. " + told}}
	}
	// The credential is used up either way, so the last step stands whether or not the client got it.
	_ = f.send(step)
	step.Id = f.id
	return step, nil
}

// unsigned builds the last step of a flow that ended without a sign-in: what kind of failure it was, the reason, and what to tell the
// user. label names the provider.
func unsigned(err error, label string) *providerv1.SignInStep {
	step := &providerv1.SignInStep{Done: true, Failure: providerv1.SignInFailure_SIGN_IN_FAILURE_FAILED, Error: strs.Full(err.Error()),
		Advice: credentials.FailureLines(err, label)}
	refused, isRefused := errors.AsType[*credentials.AuthError](err)
	switch {
	case credentials.Cancelled(err):
		step.Failure, step.Error = providerv1.SignInFailure_SIGN_IN_FAILURE_CANCELLED, credentials.ErrCancelled.Error()
	case credentials.Unreachable(err):
		step.Failure = providerv1.SignInFailure_SIGN_IN_FAILURE_UNREACHABLE
	case isRefused:
		step.Error = strs.Full(refused.Message)
		if refused.Code == credentials.Expired {
			step.Failure = providerv1.SignInFailure_SIGN_IN_FAILURE_EXPIRED
		}
	}
	return step
}

// rpcReason returns the message of a Connect error without its code, or the text of any other error.
func rpcReason(err error) string {
	if refused, ok := errors.AsType[*connect.Error](err); ok {
		return refused.Message()
	}
	return err.Error()
}

// keepSignIn saves what a finished sign-in returned as an account of the provider the flow was for, and builds the last step from it.
// A flow started for a provider kind with no provider named adds the provider first, and takes it away again when the account cannot
// be saved. The credential fields go from the flow into the profile and to no client.
func (s *service) keepSignIn(ctx context.Context, cfg *config.Config, plan signInPlan, request *providerv1.StartSignInRequest,
	signed credentials.Signed) (*providerv1.SignInStep, error) {
	name, added := plan.provider, false
	if name == "" {
		// Add hands back the provider a kind with an address of its own already has at that address, and that provider and its
		// accounts are the user's: the sign-in neither reports it as added nor takes it away when the account cannot be saved.
		existed := map[string]bool{}
		for _, instance := range s.providers.Every(cfg) {
			existed[instance.ID] = true
		}
		instance, err := s.providers.Add(cfg, plan.spec, "", "", strings.TrimSpace(request.GetSettings()[providerconfig.BaseURL]))
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		name, added = instance.ID, !existed[instance.ID]
	}
	fields := map[string]string{}
	for field, value := range signed.Fields {
		if value == nil {
			continue
		}
		encoded, err := yaml.Marshal(value)
		if err != nil {
			return nil, err
		}
		fields[field] = strings.TrimSuffix(string(encoded), "\n")
	}
	again := request.GetAccount() != ""
	if instance, ok := s.providers.Instance(cfg, name); ok && !again {
		again = s.signedAs(instance, signed.Identity) != ""
	}
	// A key the user typed is checked strictly, so a key the provider cannot be reached to check is refused and nothing is kept. A
	// credential a sign-in just obtained is kept unless the provider itself refuses it.
	typed := signInKind(plan.way) != providerv1.SignInKind_SIGN_IN_KIND_SIGN_IN
	connected, err := s.connect(ctx, &providerv1.ConnectRequest{Profile: cfg.Profile(), Provider: name, Account: request.GetAccount(),
		Title: request.GetTitle(), Identity: signed.Identity, Fields: fields}, !typed)
	if err != nil {
		if added {
			if _, gone := s.remove(ctx, cfg, name); gone != nil {
				log.Warn().Str("provider", name).Err(gone).Msg("Failed to remove the provider a sign-in added and could not save an account to")
			}
		}
		return nil, err
	}
	kept, ok := s.providers.Instance(cfg, name)
	if !ok {
		return nil, connect.NewError(connect.CodeInternal, "Account saved, but failed to reload its provider.")
	}
	return &providerv1.SignInStep{Done: true, Identity: signed.Identity, Account: connected.GetAccount(), Added: added, Again: again,
		Provider: s.message(cfg, kept, s.transports.Factories(), s.credentials.Look())}, nil
}

// AnswerSignIn submits a prompt answer, a pasted browser redirect URL, or the browser's return a client relayed to an active provider
// sign-in flow. A request whose request ID an earlier one for the same flow carried gets that one's answer and hands the flow nothing
// more, so an answer sent again never answers the flow's next question, and gets the answer it had after the flow ended.
func (s *service) AnswerSignIn(ctx context.Context, request *providerv1.AnswerSignInRequest) (*providerv1.AnswerSignInResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.answeredSignIn.Once(ctx, scoped(cfg.Profile(), request.GetId()), request.GetRequestId(),
		func() (*providerv1.AnswerSignInResponse, error) {
			return s.answerSignIn(cfg, request)
		})
}

// answerSignIn hands what request carries to the sign-in flow it names in the profile of cfg.
func (s *service) answerSignIn(cfg *config.Config, request *providerv1.AnswerSignInRequest) (*providerv1.AnswerSignInResponse, error) {
	s.signInMu.Lock()
	f := s.flows[request.GetId()]
	s.signInMu.Unlock()
	if f != nil && f.profile != cfg.Profile() {
		f = nil
	}
	if relayed := strings.TrimSpace(request.GetRelayed()); relayed != "" {
		return relay(f, relayed)
	}
	if f == nil {
		return nil, connect.NewError(connect.CodeNotFound, "Sign-in flow is no longer active.")
	}
	pasted := strings.TrimSpace(request.GetPasted())
	if pasted == "" {
		f.answer(request.GetQuestion(), request.GetText())
		return &providerv1.AnswerSignInResponse{}, nil
	}
	// A pasted address answers the question the flow asks for it, and otherwise goes to the callback listener the flow awaits.
	if f.answer(request.GetQuestion(), pasted) {
		return &providerv1.AnswerSignInResponse{}, nil
	}
	f.mu.Lock()
	redirect, back := f.redirect, f.back
	f.mu.Unlock()
	if redirect == "" && back == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "Sign-in flow is not currently waiting for a browser callback.")
	}
	if err := deliverLoopback(back, pasted); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	return &providerv1.AnswerSignInResponse{}, nil
}

// relay hands the browser's return a client caught on the user's computer to f, the flow it was for, as the flow's own listener would
// have taken it, and answers with the page for the browser. A flow that is gone, or that opened no listener here, gets the page that
// says the sign-in stopped waiting, so the browser is always answered.
func relay(f *signInFlow, relayed string) (*providerv1.AnswerSignInResponse, error) {
	address, err := url.Parse(relayed)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "The relayed address cannot be read. Send the path and query the browser "+
			"asked for.")
	}
	gone := &providerv1.AnswerSignInResponse{Page: credentials.Page("", false, false)}
	if f == nil {
		return gone, nil
	}
	f.mu.Lock()
	back := f.back
	f.mu.Unlock()
	if back == nil {
		return gone, nil
	}
	if path := address.EscapedPath(); path != "" && path != back.Path() && address.Path != back.Path() {
		return nil, connect.NewError(connect.CodeInvalidArgument, "The relayed address does not end at "+back.Path()+", where this sign-in "+
			"waits for the browser.")
	}
	page, took := back.Returned(address.Query())
	return &providerv1.AnswerSignInResponse{Page: page, Accepted: took}, nil
}

// CancelSignIn stops an active provider sign-in flow and ends its stream.
func (s *service) CancelSignIn(ctx context.Context, request *providerv1.CancelSignInRequest) (*providerv1.CancelSignInResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	s.signInMu.Lock()
	f := s.flows[request.GetId()]
	s.signInMu.Unlock()
	if f != nil && f.profile == cfg.Profile() {
		f.cancel()
	}
	return &providerv1.CancelSignInResponse{}, nil
}

// signInPlan is a sign-in flow resolved for a request: the flow, what it is run with, and where its account is saved.
type signInPlan struct {
	way               credentials.SignIn
	options, settings map[string]string
	// spec is the provider kind the account is saved to, and provider the configured provider of that kind, empty when the sign-in adds
	// one. label names the provider to the user.
	spec, provider, label string
}

// resolveSignIn finds the flow that a StartSignIn request asks for and the provider that gets its account. A flow that one provider
// kind reaches through another kind's sign-in saves its account to a provider of that other kind: the provider the request named,
// else the first configured, else a new provider.
func (s *service) resolveSignIn(ctx context.Context, cfg *config.Config, request *providerv1.StartSignInRequest) (signInPlan, error) {
	plan := signInPlan{settings: map[string]string{}}
	asked := strings.TrimSpace(request.GetSpec())
	if resolved, ok := s.providers.Spec(asked); ok {
		asked = resolved.Name
	}
	ways := s.ways(ctx, cfg)
	var target *provider.Instance
	if name := strings.TrimSpace(request.GetProvider()); name != "" {
		instance, err := s.instance(ctx, cfg.Profile(), name)
		if err != nil {
			return plan, err
		}
		asked = cmp.Or(asked, instance.Spec.Name)
		if !strings.EqualFold(asked, instance.Spec.Name) {
			// The provider may be of the kind that the asked kind signs in through, and then only that kind's flows count.
			ways = slices.DeleteFunc(ways, func(way credentials.SignIn) bool {
				_, reached := way.For[asked]
				return !reached || !strings.EqualFold(way.Spec, instance.Spec.Name)
			})
			if len(ways) == 0 {
				return plan, connect.NewError(connect.CodeInvalidArgument,
					fmt.Sprintf("Provider %s uses spec %s, not %s.", instance.ID, instance.Spec.Name, asked))
			}
		}
		target = &instance
	}
	if asked == "" {
		return plan, connect.NewError(connect.CodeInvalidArgument, "Specify a provider or provider spec to sign in.")
	}
	method := strings.TrimSpace(request.GetMethod())
	way, preset, ok := matchSignIn(ways, asked, method)
	if !ok {
		for _, outside := range ways {
			if outside.Run == nil && outside.Elsewhere != "" && strings.EqualFold(outside.Spec, asked) && named(outside, method) {
				return plan, connect.NewError(connect.CodeFailedPrecondition, outside.Elsewhere)
			}
		}
		if method != "" {
			return plan, connect.NewError(connect.CodeNotFound, fmt.Sprintf("No sign-in method named %s is available for %s.", method, asked))
		}
		return plan, connect.NewError(connect.CodeNotFound, fmt.Sprintf("No sign-in method is available for %s.", asked))
	}
	// The account belongs to the flow's own kind, which differs from the asked kind for a flow reached through another kind.
	plan.way, plan.spec = way, way.Spec
	if target != nil && !strings.EqualFold(target.Spec.Name, way.Spec) {
		// The named provider is of the asked kind, and the account goes to a provider of the flow's kind.
		target = nil
	}
	if target == nil && !strings.EqualFold(way.Spec, asked) {
		// The provider with the kind's own name comes first, then the first other provider of that kind.
		instances := s.providers.Every(cfg)
		slices.SortStableFunc(instances, func(a, b provider.Instance) int {
			return cmp.Compare(btoi(a.ID != way.Spec), btoi(b.ID != way.Spec))
		})
		for _, instance := range instances {
			if strings.EqualFold(instance.Spec.Name, way.Spec) {
				target = &instance
				break
			}
		}
	}
	if target != nil {
		plan.provider, plan.label, plan.settings = target.ID, target.Label(), providerSettings(*target)
	}
	if plan.label == "" {
		plan.label = plan.spec
		if spec, ok := s.providers.Spec(plan.spec); ok {
			plan.label = cmp.Or(spec.DisplayName, spec.Name)
		}
	}
	plan.options = maps.Clone(preset)
	if plan.options == nil {
		plan.options = map[string]string{}
	}
	for key, value := range request.GetSettings() {
		plan.settings[key] = value
		plan.options[key] = value
	}
	return plan, nil
}

// btoi orders false before true.
func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// named reports whether method asks for way by name, type, or title. An empty method asks for any flow.
func named(way credentials.SignIn, method string) bool {
	for _, name := range []string{way.Name, way.Type, way.Title} {
		if method == "" || strings.EqualFold(strings.TrimSpace(name), method) {
			return true
		}
	}
	return false
}

// matchSignIn finds the flow the server runs for specName under method. A flow of the kind itself comes before one the kind reaches
// through another kind, which is returned with the options that kind presets, and with no method named an OAuth flow comes first.
func matchSignIn(ways []credentials.SignIn, specName, method string) (credentials.SignIn, map[string]string, bool) {
	var fallback credentials.SignIn
	var fallbackPreset map[string]string
	found := false
	for _, own := range []bool{true, false} {
		for _, way := range ways {
			if way.Run == nil || !named(way, method) {
				continue
			}
			preset, reached := way.For[specName]
			if own && !strings.EqualFold(way.Spec, specName) || !own && !reached {
				continue
			}
			if own {
				preset = nil
			}
			if method != "" || way.Type == credentials.OAuth {
				return way, preset, true
			}
			if !found {
				fallback, fallbackPreset, found = way, preset, true
			}
		}
		if found {
			return fallback, fallbackPreset, true
		}
	}
	return credentials.SignIn{}, nil, false
}

// providerSettings returns direct non-secret scalar settings from instance for sign-in flows.
func providerSettings(instance provider.Instance) map[string]string {
	out := map[string]string{}
	cfg := instance.Settings.Config()
	if cfg == nil {
		return out
	}
	prefix := instance.Settings.Prefix() + "."
	for _, section := range cfg.Sections() {
		if section.Key != instance.Settings.Prefix() {
			continue
		}
		for _, setting := range section.Settings {
			if setting.Secret {
				continue
			}
			name, ok := strings.CutPrefix(setting.Key, prefix)
			if !ok || strings.Contains(name, ".") {
				continue
			}
			if value := strings.TrimSpace(instance.Settings.GetString(name)); value != "" {
				out[name] = value
			}
		}
	}
	return out
}

// loopbackRedirect returns the loopback address the sign-in at link redirects the browser to, read from its redirect_uri or callback_url
// query parameter, or empty when it names none.
func loopbackRedirect(link string) string {
	parsed, err := url.Parse(strings.TrimSpace(link))
	if err != nil {
		return ""
	}
	query := parsed.Query()
	for _, param := range []string{"redirect_uri", "callback_url"} {
		target := strings.TrimSpace(query.Get(param))
		dest, err := url.Parse(target)
		if target == "" || err != nil || (dest.Scheme != "http" && dest.Scheme != "https") || dest.Port() == "" {
			continue
		}
		if httpx.Loopback(dest.Hostname()) {
			return target
		}
	}
	return ""
}

// deliverLoopback hands a pasted browser address to back, the callback listener the sign-in flow opened, as the browser would have had
// it reached that listener. The flow runs in this process, so the address goes to its listener here, not over the network: a loopback
// name is never resolved, which can be slow and give the IPv6 loopback first where the listener holds the IPv4 one, and nothing else
// listening at the same port, another program on another loopback or another sign-in's listener, ever receives the pasted code. back
// is nil when the flow opened no listener here: a flow still under way that has not opened one yet, or that has the address pasted
// into a question of its own, so it is told to wait for that question rather than that the sign-in ended.
func deliverLoopback(back *credentials.Callback, pasted string) error {
	query := strings.TrimSpace(pasted)
	if _, after, found := strings.Cut(query, "?"); found {
		query = after
	}
	query, _, _ = strings.Cut(query, "#")
	values, err := url.ParseQuery(query)
	if err != nil || values.Get("code") == "" && values.Get("error") == "" {
		return errors.New("The pasted URL does not contain a code or error parameter. Copy the full URL from the browser's address bar, even if the page did not load.")
	}
	if back == nil {
		return errors.New("This sign-in is not listening for the browser here, so the pasted address was not handed to it. If the sign-in " +
			"asks for the address, paste it there.")
	}
	return back.Deliver(pasted)
}
