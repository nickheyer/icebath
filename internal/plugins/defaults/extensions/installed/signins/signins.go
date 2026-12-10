// Sign-in methods that a profile's extensions bring for model provider accounts. Each method is offered among the ways to connect an
// account for the providers it lists. Its flow runs in the extension, inside the server, one step at a time, and each step is relayed to
// the window that started it. The granted key is kept in the account, never in the extension's files. The extension also renews an account
// before its key expires, checks it when a user asks, and signs it out at the provider when the account is removed
package signins

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cast"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	signinsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/signins/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/signins/v1/signinsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kind name that calls use for extension sign-ins
var kind = extensions.KindOf(&protocolv1.SignInMethod{})

const (
	// Time limit for one sign-in step in the extension, for example a device code poll that waits for the user
	stepLimit = 2 * time.Minute
	// Time limit for a browser to come back, and the limit for a renewal, a check or a sign-out
	browserWait = 10 * time.Minute
	quick       = 30 * time.Second
	// A key this close to expiring is renewed before it is used
	renewAhead = 5 * time.Minute
	// Failure code for a sign-in when its redirect port is taken
	busy = "signin_callback_busy"
)

// Profile folder for the certificates that https sign-in redirects use. Backups leave it out
const certs = "signins/certs"

// Event name for each call to an extension sign-in
const called = "icebath.extensions.signin.call"

// Call names for a sign-in in the measures
var calls = []string{"start", "renew", "check", "out"}

type signins struct {
	host     *extensions.Extensions
	config   *config.Config
	measures *monitoring.Registry
	mu       sync.Mutex
	// Running sign-ins, by id
	flights map[string]*flight
	// Last read sign-in data for each account an extension signed in, by profile, provider and account. The provider signs the account
	// out with it after the account is removed
	seen map[string]held
}

func Register(srv *server.Registry, cfg *config.Config, accounts *credentials.Registry, providers *provider.Registry, kept *backup.Registry,
	kinds *extensions.Registry, measures *monitoring.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "sign-in method", Spec: &protocolv1.SignInMethod{}, Grant: "signin",
		Trust:   "Signs you in to model providers: makes the sign-ins for their accounts, which it can renew and use to act as you there.",
		Private: true}}})
	s := &signins{host: kinds.Host(), config: cfg, measures: measures, flights: map[string]*flight{}, seen: map[string]held{}}
	srv.Register(s)
	accounts.Register(s)
	providers.Follow(s)
	kept.Register(s)
	measures.Register(s)
}

func (s *signins) Mount(services *connect.Server) {
	signinsv1connect.RegisterSignInServiceHandler(services, s)
}

// One sign-in method an extension registered
type method struct {
	extension *extensions.Extension
	key       string
	spec      *protocolv1.SignInMethod
}

// Sign-in methods the extensions the host made for the profile registered, running or stopped, in the order of their extensions' names
func (s *signins) methods(profile string) []method {
	guests := s.host.Known(profile)
	slices.SortFunc(guests, func(a, b *extensions.Guest) int { return strings.Compare(a.Extension().Name, b.Extension().Name) })
	var out []method
	for _, guest := range guests {
		for _, item := range extensions.Specs[protocolv1.SignInMethod](guest) {
			out = append(out, method{extension: guest.Extension(), key: item.Key, spec: item.Spec})
		}
	}
	return out
}

// Method name in the form accounts keep: the extension, then the method
func (m method) id() string {
	return m.extension.Name + "/" + cmp.Or(m.spec.GetName(), m.key)
}

// Finds the method an account refers to among the methods the profile's extensions bring
func (s *signins) method(profile, id string) (method, bool) {
	for _, m := range s.methods(profile) {
		if m.id() == id {
			return m, true
		}
	}
	return method{}, false
}

func (s *signins) Methods(ctx context.Context, request *signinsv1.MethodsRequest) (*signinsv1.MethodsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	// A profile's extensions are started the first time the profile is listed, so the sign-ins they bring can be shown
	if len(s.host.Known(cfg.Profile())) == 0 {
		s.host.Settled(ctx, cfg)
	}
	out := &signinsv1.MethodsResponse{}
	for _, m := range s.methods(cfg.Profile()) {
		out.Methods = append(out.Methods, &signinsv1.Method{Extension: m.extension.Name, Name: cmp.Or(m.spec.GetName(), m.key),
			Title: cmp.Or(m.spec.GetTitle(), m.extension.Title()), About: m.spec.GetAbout(), Providers: m.spec.GetProviders()})
	}
	return out, nil
}

// A running sign-in: the channel for the window's answers, the function that stops it, the redirect where the server waits for its
// browser, and the number for the newest question. Only an answer to that question is accepted
type flight struct {
	answers  chan string
	stop     context.CancelFunc
	mu       sync.Mutex
	back     *credentials.Callback
	question int32
}

// Numbers the question a step asks. An answer must give the same number
func (f *flight) asks(step *signinsv1.Step) *signinsv1.Step {
	if step.GetAsk() == "" {
		return step
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.question++
	step.Question = f.question
	return step
}

// Listens for a sign-in's browser at the loopback address the extension gave. An address with no port, or with port 0, gets any free
// port. Any other address keeps its port, and an https address is served over TLS
func listen(address, title, certs string) (*credentials.Callback, error) {
	parsed, err := url.Parse(strings.TrimSpace(address))
	if err == nil && parsed.Scheme == "http" && (parsed.Port() == "" || parsed.Port() == "0") {
		return credentials.Listen(cmp.Or(parsed.Hostname(), "127.0.0.1"), 0, cmp.Or(parsed.EscapedPath(), "/"), title, busy)
	}
	return credentials.ListenOn(address, title, busy, certs)
}

func (s *signins) Start(ctx context.Context, request *signinsv1.StartRequest, stream signinsv1connect.SignInServiceStartServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	began := time.Now()
	fields, identity, err := s.run(ctx, cfg, request, stream)
	s.told("start", began, err)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if credentials.Cancelled(err) {
			err = credentials.ErrCancelled
		}
		return stream.Send(&signinsv1.Step{Done: true, Error: strs.Full(err.Error())})
	}
	return stream.Send(&signinsv1.Step{Done: true, Fields: fields, Identity: identity})
}

// Runs the sign-in in the extension step by step, relaying each to the window and taking what the window and the browser answer, until a
// step grants it: what the account keeps, and who signed in
func (s *signins) run(ctx context.Context, cfg *config.Config, request *signinsv1.StartRequest,
	stream signinsv1connect.SignInServiceStartServerStream) (*structpb.Struct, string, error) {
	m, ok := s.method(cfg.Profile(), request.GetExtension()+"/"+request.GetMethod())
	if !ok || !slices.Contains(m.spec.GetProviders(), request.GetProvider()) {
		return nil, "", fmt.Errorf("The extension %s does not bring a sign-in %s for %s. Turn it on in /extensions.", request.GetExtension(),
			request.GetMethod(), request.GetProvider())
	}
	guest, err := s.host.Up(cfg, m.extension.Name)
	if err != nil {
		return nil, "", err
	}
	title := cmp.Or(m.spec.GetTitle(), m.extension.Title())
	id := strs.Random(8)
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	f := &flight{answers: make(chan string, 1), stop: stop}
	s.mu.Lock()
	s.flights[id] = f
	s.mu.Unlock()
	var step protocolv1.SignInStep
	done := false
	defer func() {
		s.mu.Lock()
		delete(s.flights, id)
		s.mu.Unlock()
		f.mu.Lock()
		if f.back != nil {
			f.back.Close()
		}
		f.mu.Unlock()
		// A flow that ends before it granted a key is cancelled in the extension, so the extension can free its state
		if !done && step.GetFlow() != "" {
			halt, cancel := context.WithTimeout(context.Background(), quick)
			defer cancel()
			guest.Ask(halt, kind, m.key, &protocolv1.SignInCancel{Flow: step.GetFlow()}, nil, quick)
		}
	}()
	started := &protocolv1.SignInStart{Provider: request.GetProvider(), Settings: request.GetSettings(), Remote: request.GetRemote()}
	if err := guest.Call(ctx, kind, m.key, started, &step, stepLimit); err != nil {
		return nil, "", err
	}
	state, redirect := "", ""
	for {
		if granted := step.GetGranted(); granted != nil {
			done = true
			return s.granted(m, granted)
		}
		shown := &signinsv1.Step{Id: id, Say: step.GetSay(), Link: step.GetLink(), Code: step.GetCode(), Ask: step.GetAsk(),
			Secret: step.GetSecret(), Redirect: redirect}
		if len(shown.GetSay()) > 0 || shown.GetLink() != "" || shown.GetCode() != "" || shown.GetAsk() != "" {
			if err := stream.Send(f.asks(shown)); err != nil {
				return nil, "", err
			}
		}
		answer := &protocolv1.SignInAnswer{Flow: step.GetFlow()}
		f.mu.Lock()
		back := f.back
		f.mu.Unlock()
		switch {
		case step.GetListen() != "":
			callback, err := listen(step.GetListen(), title, filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(certs)))
			if err != nil {
				return nil, "", err
			}
			f.mu.Lock()
			f.back = callback
			f.mu.Unlock()
			state, redirect = step.GetState(), callback.Redirect
			answer.Listening = callback.Redirect
		case step.GetAsk() != "":
			select {
			case text := <-f.answers:
				answer.Text = text
			case <-ctx.Done():
				return nil, "", credentials.ErrCancelled
			}
		case back != nil:
			code, err := s.browser(ctx, stream, f, back, id, state, title)
			if err != nil {
				return nil, "", err
			}
			f.mu.Lock()
			f.back = nil
			f.mu.Unlock()
			redirect, answer.Code = "", code
		}
		// An answer the window sent for an earlier question is dropped, so the next question waits for its own answer
		select {
		case <-f.answers:
		default:
		}
		if err := guest.Call(ctx, kind, m.key, answer, &step, stepLimit); err != nil {
			return nil, "", err
		}
	}
}

// Result when the wait for the browser ends
type waited struct {
	code string
	err  error
}

// Waits for the browser to come back with the sign-in code. Meanwhile it asks the user to press enter when the browser says they are
// signed in, or to paste the final address when that page does not load because the browser can't reach this computer
func (s *signins) browser(ctx context.Context, stream signinsv1connect.SignInServiceStartServerStream, f *flight, back *credentials.Callback,
	id, state, title string) (string, error) {
	codes := make(chan waited, 1)
	go func() {
		code, err := back.Wait(ctx, browserWait, state, title)
		codes <- waited{code: code, err: err}
	}()
	const question = "Press enter once your browser says you are signed in, or paste the address it ended on if that page did not load"
	if err := stream.Send(f.asks(&signinsv1.Step{Id: id, Ask: question})); err != nil {
		return "", err
	}
	for {
		select {
		case got := <-codes:
			return got.code, got.err
		case text := <-f.answers:
			if text = strings.TrimSpace(text); text == "" {
				continue
			}
			if err := back.Deliver(text); err != nil {
				if err := stream.Send(f.asks(&signinsv1.Step{Id: id, Say: []string{strs.Full(err.Error())}, Ask: question})); err != nil {
					return "", err
				}
			}
		}
	}
}

// Account fields for a granted sign-in: its key, the method that gave it, the data the extension needs for a renewal, and the time the
// key expires
func (s *signins) granted(m method, granted *protocolv1.SignInGranted) (*structpb.Struct, string, error) {
	if strings.TrimSpace(granted.GetApiKey()) == "" {
		return nil, "", errors.New("The sign-in did not give a key, so nothing was kept.")
	}
	fields := map[string]any{providerconfig.APIKeyField: granted.GetApiKey(), providerconfig.SignIn: m.id()}
	if kept := granted.GetKept(); len(kept) > 0 {
		data, err := json.Marshal(kept)
		if err != nil {
			return nil, "", err
		}
		fields[providerconfig.SignInKept] = string(data)
	}
	if expires := granted.GetExpires(); expires > 0 {
		fields[providerconfig.SignInExpires] = expires
	}
	out, err := structpb.NewStruct(fields)
	return out, granted.GetIdentity(), err
}

func (s *signins) Answer(_ context.Context, request *signinsv1.AnswerRequest) (*signinsv1.AnswerResponse, error) {
	s.mu.Lock()
	f := s.flights[request.GetId()]
	s.mu.Unlock()
	if f == nil {
		return nil, connect.NewError(connect.CodeNotFound, "That sign-in is no longer running.")
	}
	if pasted := strings.TrimSpace(request.GetPasted()); pasted != "" {
		f.mu.Lock()
		back := f.back
		f.mu.Unlock()
		if back == nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, "That sign-in is not waiting for a browser now.")
		}
		if err := back.Deliver(pasted); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		return &signinsv1.AnswerResponse{}, nil
	}
	// An answer to a question the sign-in no longer asks, such as one the browser answered first, changes nothing
	f.mu.Lock()
	current := request.GetQuestion() == f.question
	f.mu.Unlock()
	if !current {
		return &signinsv1.AnswerResponse{}, nil
	}
	select {
	case f.answers <- request.GetText():
	default:
	}
	return &signinsv1.AnswerResponse{}, nil
}

// Stops a sign-in, which ends its stream with a stopped result. A sign-in that already ended is not touched
func (s *signins) Cancel(_ context.Context, request *signinsv1.CancelRequest) (*signinsv1.CancelResponse, error) {
	s.mu.Lock()
	f := s.flights[request.GetId()]
	s.mu.Unlock()
	if f != nil {
		f.stop()
	}
	return &signinsv1.CancelResponse{}, nil
}

// Sign-in data an extension account keeps: the method name, the key, the extension's own data and the time the key expires
type held struct {
	method  string
	key     string
	kept    map[string]string
	expires time.Time
	// Kind of provider and the provider's settings
	provider string
	settings map[string]string
	profile  string
}

// Reads the account's extension sign-in data and remembers it for the sign-out. The second result is false when the account signed in
// another way
func (s *signins) held(account credentials.Account) (held, bool) {
	if account.Name == "" {
		return held{}, false
	}
	id := strings.TrimSpace(account.Fields.GetString(providerconfig.SignIn))
	if id == "" {
		return held{}, false
	}
	out := held{method: id, key: strings.TrimSpace(account.Fields.GetString(providerconfig.APIKeyField)), kept: map[string]string{},
		provider: account.Spec(), settings: map[string]string{}, profile: account.Fields.Profile()}
	json.Unmarshal([]byte(account.Fields.GetString(providerconfig.SignInKept)), &out.kept)
	if ms := cast.ToInt64(account.Fields.Get(providerconfig.SignInExpires)); ms > 0 {
		out.expires = time.UnixMilli(ms)
	}
	for _, name := range account.Provider.Settings.Names() {
		if value := account.Provider.Settings.GetString(name); value != "" {
			out.settings[name] = value
		}
	}
	s.mu.Lock()
	s.seen[out.profile+"|"+account.Provider.ID+"|"+account.Name] = out
	s.mu.Unlock()
	return out, true
}

func (h held) carried() *protocolv1.SignInHeld {
	return &protocolv1.SignInHeld{ApiKey: h.key, Kept: h.kept, Provider: h.provider, Settings: h.settings}
}

// Credential for an account that an extension sign-in signed in: its key, the key's expiry and its sign-in type
func (s *signins) Credential(account credentials.Account) (credentials.Credential, bool) {
	h, ok := s.held(account)
	if !ok || h.key == "" {
		return credentials.Credential{}, false
	}
	return credentials.Credential{APIKey: h.key, Origin: credentials.Saved, Expires: h.expires, Auth: provider.AuthOAuth}, true
}

// Whether an account's key from a renewing sign-in expires soon enough to be renewed first
func (s *signins) Due(account credentials.Account) bool {
	h, ok := s.held(account)
	if !ok || h.expires.IsZero() || time.Until(h.expires) > renewAhead {
		return false
	}
	m, found := s.method(h.profile, h.method)
	return found && m.spec.GetRenews()
}

// Renews the account's sign-in through its extension, keeping what it gave in the account. A sign-in the extension says must be made
// again leaves the account to sign in again
func (s *signins) Renew(ctx context.Context, account credentials.Account) (bool, error) {
	h, ok := s.held(account)
	if !ok {
		return false, nil
	}
	m, found := s.method(h.profile, h.method)
	if !found || !m.spec.GetRenews() {
		return false, nil
	}
	var granted protocolv1.SignInGranted
	began := time.Now()
	err := s.call(ctx, h.profile, m, &protocolv1.SignInRenew{Held: h.carried()}, &granted)
	s.told("renew", began, err)
	switch {
	case err != nil:
		return false, credentials.Failed(account.Spec(), "signin_renew_failed", "The extension "+m.extension.Title()+" could not renew the "+
			"sign-in: "+strs.Lower(strs.Full(err.Error())), false, err)
	case granted.GetRefused() != "":
		return false, credentials.Failed(account.Spec(), "signin_refused", "The extension "+m.extension.Title()+" refused to renew the sign-in: "+
			strs.Full(granted.GetRefused())+" Sign in again in /providers.", true, nil)
	case strings.TrimSpace(granted.GetApiKey()) == "":
		return false, credentials.Failed(account.Spec(), "signin_renew_empty", "The extension "+m.extension.Title()+" renewed the sign-in "+
			"with no key. Sign in again in /providers.", true, nil)
	}
	kept := ""
	if len(granted.GetKept()) > 0 {
		data, err := json.Marshal(granted.GetKept())
		if err != nil {
			return false, err
		}
		kept = string(data)
	}
	return true, account.Rewrite(map[string]any{providerconfig.APIKeyField: granted.GetApiKey(),
		providerconfig.SignInKept: cmp.Or(kept, account.Fields.GetString(providerconfig.SignInKept)), providerconfig.SignInExpires: granted.GetExpires()})
}

// Details for the account's sign-in beyond its key: the method and the expiry. When a user checks the account, the extension also says who
// signed in and whether the sign-in is still valid
func (s *signins) Report(ctx context.Context, account credentials.Account) ([]credentials.Detail, bool) {
	h, ok := s.held(account)
	if !ok {
		return nil, false
	}
	m, found := s.method(h.profile, h.method)
	details := []credentials.Detail{{Name: "Signed in with", Value: h.method}}
	if found {
		details[0].Value = cmp.Or(m.spec.GetTitle(), m.extension.Title()) + ", from the extension " + m.extension.Title()
	}
	if !h.expires.IsZero() {
		details = append(details, credentials.Detail{Name: "Key expires", Value: h.expires.Format(time.DateTime)})
	}
	if !found || !m.spec.GetChecks() || !credentials.Checks(ctx) {
		return details, true
	}
	var checked protocolv1.SignInChecked
	began := time.Now()
	err := s.call(ctx, h.profile, m, &protocolv1.SignInCheck{Held: h.carried()}, &checked)
	s.told("check", began, err)
	if err != nil {
		return append(details, credentials.Detail{Name: "Check", Value: strs.Full(err.Error())}), true
	}
	for _, detail := range checked.GetDetails() {
		details = append(details, credentials.Detail{Name: detail.GetName(), Value: detail.GetValue()})
	}
	if ended := checked.GetEnded(); ended != "" {
		details = append(details, credentials.Detail{Name: "Ended", Value: strs.Full(ended)})
	}
	return details, true
}

// Signs removed accounts out at the provider when an extension sign-in signed them in. It also covers accounts with a removed provider.
// It uses the data last read for each account and the extension that signed it in, when that extension ends sign-ins
func (s *signins) Follow(ctx context.Context, cfg *config.Config, change provider.Change) ([]string, error) {
	if change.To != "" {
		return nil, nil
	}
	prefix := cfg.Profile() + "|" + change.Provider + "|"
	var gone []held
	s.mu.Lock()
	for key, h := range s.seen {
		if strings.HasPrefix(key, prefix) && (change.Account == "" || key == prefix+change.Account) {
			gone = append(gone, h)
			delete(s.seen, key)
		}
	}
	s.mu.Unlock()
	var out []string
	for _, h := range gone {
		m, found := s.method(h.profile, h.method)
		if !found || !m.spec.GetSignsOut() {
			continue
		}
		began := time.Now()
		err := s.call(ctx, h.profile, m, &protocolv1.SignInOut{Held: h.carried()}, nil)
		s.told("out", began, err)
		if err == nil {
			out = append(out, "a sign-in for "+m.extension.Title()+" ended")
		}
	}
	return out, nil
}

// Sends a request to a sign-in method from the profile's extensions. The extension's code is started again when it stopped
func (s *signins) call(ctx context.Context, profile string, m method, request, result proto.Message) error {
	guest, err := s.host.Up(s.host.Config(profile), m.extension.Name)
	if err != nil {
		return err
	}
	return guest.Call(ctx, kind, m.key, request, result, quick)
}

// The certificates for https sign-in redirects stay out of backups, because they belong to this computer and are made again when missing
func (*signins) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: certs, Kind: backup.Never}}
}

// Tells monitoring how one call went
func (s *signins) told(what string, began time.Time, err error) {
	host := s.measures.Host()
	if host == nil {
		return
	}
	event := monitoring.Event{Name: called, Labels: map[string]string{"call": what, "outcome": "ok"},
		Values: map[string]float64{"duration": time.Since(began).Seconds()}}
	if err != nil {
		event.Labels["outcome"], event.Cause = "failed", monitoring.Classify(err.Error())
	}
	host.Tell(event)
}

func (*signins) Happenings() []monitoring.Happening {
	return []monitoring.Happening{{Name: called, About: "A call to a sign-in an extension brings", Severity: monitoring.Info,
		Labels: []monitoring.Label{{Name: "call", Values: calls}, {Name: "outcome", Values: []string{"ok", "failed"}}},
		Values: []string{"duration"}}}
}

func (*signins) Metrics() []monitoring.Metric {
	labels := []monitoring.Label{{Name: "call", Values: calls}, {Name: "outcome", Values: []string{"ok", "failed"}}}
	return []monitoring.Metric{{Name: "icebath.extensions.signin.calls", About: "Calls to the sign-ins extensions bring", Unit: "{call}",
		Kind: monitoring.Counter, Labels: labels, From: called}}
}
