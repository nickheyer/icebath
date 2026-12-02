// Ways to sign the accounts of model providers in that the code of the extensions of a profile brings, each offered among the ways to
// connect the accounts of the providers it names: its flow runs in the extension, in the server, one step at a time, each step relayed to
// the window that runs it, and what it grants is kept in the account, never in the extension's files. Its accounts are renewed through it
// before their key expires, checked through it when a person checks them, and signed out at the provider through it as they go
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
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	signinsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/signins/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/signins/v1/signinsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kind of the sign-ins of extensions, as a call names it
var kind = extensions.KindOf(&protocolv1.SignInMethod{})

const (
	// Longest one step of a sign-in may take in the extension, such as a poll of a device code that waits for the person
	stepLimit = 2 * time.Minute
	// Longest a browser may take to come back, and a renewal, a check or a sign-out
	browserWait = 10 * time.Minute
	quick       = 30 * time.Second
	// A key this close to expiring is renewed before it is used
	renewAhead = 5 * time.Minute
	// Code a sign-in fails with when the port of its redirect is taken
	busy = "signin_callback_busy"
)

// Folder of the profile the certificates of the https redirects of sign-ins are kept in, which no backup holds
const certs = "signins/certs"

// Event of each call of a sign-in of an extension
const called = "icebath.extensions.signin.call"

// Calls of a sign-in, as the measures name them
var calls = []string{"start", "renew", "check", "out"}

type signins struct {
	host     *extensions.Extensions
	config   *config.Config
	measures *monitoring.Registry
	mu       sync.Mutex
	// Sign-ins under way, by id
	flights map[string]*flight
	// What each account signed in by an extension held as it was last read, by profile, provider and account, so it can be signed out
	// at the provider once the account is gone
	seen map[string]held
}

func Register(srv *server.Registry, cfg *config.Config, ways *providerapp.Registry, accounts *credentials.Registry, providers *provider.Registry,
	kept *backup.Registry, kinds *extensions.Registry, measures *monitoring.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "sign-in method", Spec: &protocolv1.SignInMethod{}, Grant: "signin",
		Trust: "Signs you in to model providers: makes the sign-ins of their accounts, which it can renew and use to act as you there."}}})
	s := &signins{host: kinds.Host(), config: cfg, measures: measures, flights: map[string]*flight{}, seen: map[string]held{}}
	srv.Register(s)
	ways.Register(connectors{})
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

// Name of a method as an account names it, the extension then the method
func (m method) id() string {
	return m.extension.Name + "/" + cmp.Or(m.spec.GetName(), m.key)
}

// The method an account names, as the extensions of the profile bring it now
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
	// The extensions of a profile looked at first are started for it, so the ways they bring are there to list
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

// A sign-in under way: what the window answers it with, what stops it, the redirect the server waits at for its browser, and the number of
// the question asked last, the only one an answer is taken for
type flight struct {
	answers  chan string
	stop     context.CancelFunc
	mu       sync.Mutex
	back     *credentials.Callback
	question int32
}

// Numbers the question the step asks, as the one its answer must name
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

// Listens for the browser of a sign-in at the loopback address the extension named: any free port for one that names none or 0, else the
// port it names, over TLS for an https one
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
		return nil, "", fmt.Errorf("The extension %s brings no sign-in %s for %s. Turn it on in /extensions.", request.GetExtension(),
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
		// A flow left before it granted anything is told so in the extension, which lets go of what it holds of it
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
		// What the window answered a question no longer asked is let go of, so the next question waits for its own answer
		select {
		case <-f.answers:
		default:
		}
		if err := guest.Call(ctx, kind, m.key, answer, &step, stepLimit); err != nil {
			return nil, "", err
		}
	}
}

// What a wait for the browser came to
type waited struct {
	code string
	err  error
}

// Waits for the browser to come back with the code of the sign-in, asking the person meanwhile to say when the browser says they are
// signed in, or to paste the address it ended on when that page does not load as the browser can't reach this computer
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

// What the account keeps of a sign-in that granted it: its key, the sign-in it came from, what the extension keeps to renew it and when
// the key expires
func (s *signins) granted(m method, granted *protocolv1.SignInGranted) (*structpb.Struct, string, error) {
	if strings.TrimSpace(granted.GetApiKey()) == "" {
		return nil, "", errors.New("The sign-in gave no key, so nothing was kept.")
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
		return nil, connect.NewError(connect.CodeNotFound, "That sign-in is no longer under way.")
	}
	if pasted := strings.TrimSpace(request.GetPasted()); pasted != "" {
		f.mu.Lock()
		back := f.back
		f.mu.Unlock()
		if back == nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, "That sign-in waits for no browser now.")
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

// Stops a sign-in, which ends its stream as stopped; one no longer under way is left as it is
func (s *signins) Cancel(_ context.Context, request *signinsv1.CancelRequest) (*signinsv1.CancelResponse, error) {
	s.mu.Lock()
	f := s.flights[request.GetId()]
	s.mu.Unlock()
	if f != nil {
		f.stop()
	}
	return &signinsv1.CancelResponse{}, nil
}

// What an account signed in by an extension holds: the method by its name, its key, what the extension keeps and when the key expires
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

// What the account holds of a sign-in of an extension, false for one signed in some other way; kept for its sign-out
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

// Credential of an account a sign-in of an extension signed in: the key it keeps, until when, and how it signs in
func (s *signins) Credential(account credentials.Account) (credentials.Credential, bool) {
	h, ok := s.held(account)
	if !ok || h.key == "" {
		return credentials.Credential{}, false
	}
	return credentials.Credential{APIKey: h.key, Origin: credentials.Saved, Expires: h.expires, Auth: provider.AuthOAuth}, true
}

// Whether the key of an account a renewing sign-in gave expires soon enough to be renewed first
func (s *signins) Due(account credentials.Account) bool {
	h, ok := s.held(account)
	if !ok || h.expires.IsZero() || time.Until(h.expires) > renewAhead {
		return false
	}
	m, found := s.method(h.profile, h.method)
	return found && m.spec.GetRenews()
}

// Renews the account's sign-in through its extension, keeping what it gave in the account; a sign-in the extension says must be made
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
		return false, credentials.Failed(account.Spec(), "signin_refused", strs.Full(granted.GetRefused())+" Sign in again in /providers.", true,
			nil)
	case strings.TrimSpace(granted.GetApiKey()) == "":
		return false, credentials.Failed(account.Spec(), "signin_renew_empty", "The extension "+m.extension.Title()+" renewed the sign-in "+
			"with no key. Sign in again in /providers.", true, nil)
	}
	if err := account.Fields.Set(providerconfig.APIKeyField, granted.GetApiKey()); err != nil {
		return false, err
	}
	kept := ""
	if len(granted.GetKept()) > 0 {
		data, err := json.Marshal(granted.GetKept())
		if err != nil {
			return false, err
		}
		kept = string(data)
	}
	if err := account.Fields.Set(providerconfig.SignInKept, cmp.Or(kept, account.Fields.GetString(providerconfig.SignInKept))); err != nil {
		return false, err
	}
	return true, account.Fields.Set(providerconfig.SignInExpires, granted.GetExpires())
}

// What the account's sign-in is beyond its key: the way it signed in and until when, and, as a person checks it, who it is and whether it
// still holds as the extension says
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

// Signs out at the provider the accounts signed in by a sign-in of an extension that were removed, or whose provider was, as they were
// last read, through the extension that signed them in when it ends sign-ins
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
			out = append(out, "a sign-in of "+m.extension.Title()+" ended")
		}
	}
	return out, nil
}

// Asks a sign-in method of an extension of the profile one thing, its code started again when it stopped
func (s *signins) call(ctx context.Context, profile string, m method, request, result proto.Message) error {
	guest, err := s.host.Up(s.host.Config(profile), m.extension.Name)
	if err != nil {
		return err
	}
	return guest.Call(ctx, kind, m.key, request, result, quick)
}

// The certificates of the https redirects of sign-ins, which are of this computer and made again when missing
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
	return []monitoring.Happening{{Name: called, About: "A call of a sign-in an extension brings", Severity: monitoring.Info,
		Labels: []monitoring.Label{{Name: "call", Values: calls}, {Name: "outcome", Values: []string{"ok", "failed"}}},
		Values: []string{"duration"}}}
}

func (*signins) Metrics() []monitoring.Metric {
	labels := []monitoring.Label{{Name: "call", Values: calls}, {Name: "outcome", Values: []string{"ok", "failed"}}}
	return []monitoring.Metric{{Name: "icebath.extensions.signin.calls", About: "Calls of the sign-ins extensions bring", Unit: "{call}",
		Kind: monitoring.Counter, Labels: labels, From: called}}
}
