// Package signins provides authentication flows registered by profile extensions for model provider accounts.
// Each flow runs inside the extension and streams interactive steps to the requesting window, storing granted credentials in the account rather than extension files.
// Extensions can also renew expiring keys, verify account status, and revoke sessions when accounts are removed.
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

// kind is the extension protocol identifier for sign-in methods.
var kind = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.SignInMethod{}) })

const (
	// Timeout for a single extension sign-in step (such as a device code poll).
	stepLimit = 2 * time.Minute
	// Timeouts for browser callback completion and short account operations (renew, check, sign-out).
	browserWait = 10 * time.Minute
	quick       = 30 * time.Second
	// Credentials expiring within this window are renewed before use.
	renewAhead = 5 * time.Minute
	// Error code when the sign-in callback port is already in use.
	busy = "signin_callback_busy"
)

// certs is the per-profile directory for HTTPS sign-in redirect certificates, excluded from backups.
const certs = "signins/certs"

// called is the monitoring event name for extension sign-in calls.
const called = "icebath.extensions.signin.call"

// calls lists the sign-in call operations tracked by metrics.
var calls = []string{"start", "renew", "check", "out"}

type signins struct {
	host     *extensions.Extensions
	config   *config.Config
	measures *monitoring.Registry
	mu       sync.Mutex
	// flights tracks active sign-in flows by ID.
	flights map[string]*flight
	// seen caches extension sign-in state per profile, provider, and account for sign-out on account removal.
	seen map[string]held
}

func Register(srv *server.Registry, cfg *config.Config, accounts *credentials.Registry, providers *provider.Registry, kept *backup.Registry,
	kinds *extensions.Registry, measures *monitoring.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "sign-in method", Spec: &protocolv1.SignInMethod{}, Grant: "signin",
		Trust:   "Authenticates model provider accounts and can create, refresh, and manage their credentials.",
		Private: true}}})
	s := &signins{host: kinds.Host(), config: cfg, measures: measures, flights: map[string]*flight{}, seen: map[string]held{}}
	// Extensions that list a provider under requires_auth send requests signed with the profile's account through it.
	kinds.Register(signer{accounts: accounts, providers: providers})
	srv.Register(s)
	accounts.Register(s)
	providers.Register(s)
	kept.Register(s)
	measures.Register(s)
}

func (s *signins) Mount(services *connect.Server) {
	signinsv1connect.RegisterSignInServiceHandler(services, s)
}

// method describes a sign-in method registered by an extension.
type method struct {
	extension *extensions.Extension
	key       string
	spec      *protocolv1.SignInMethod
}

// methods returns all sign-in methods registered by initialized extensions for a profile, sorted by extension name.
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

// id returns the account-stored identifier combining extension and method names.
func (m method) id() string {
	return m.extension.Name + "/" + cmp.Or(m.spec.GetName(), m.key)
}

// method finds a sign-in method by ID among a profile's extensions.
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
	// Initialize profile extensions on first listing so their sign-in methods are discovered.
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

// flight tracks an active sign-in flow, prompt sequence numbering, and browser callback state.
type flight struct {
	answers  chan string
	stop     context.CancelFunc
	mu       sync.Mutex
	back     *credentials.Callback
	question int32
}

// asks assigns a sequence number to a prompt step so answers can be matched to it.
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

// listen starts a loopback HTTP or HTTPS callback listener for the given redirect address.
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

// run drives a multi-step sign-in flow in the extension and returns the granted account fields and identity.
func (s *signins) run(ctx context.Context, cfg *config.Config, request *signinsv1.StartRequest,
	stream signinsv1connect.SignInServiceStartServerStream) (*structpb.Struct, string, error) {
	m, ok := s.method(cfg.Profile(), request.GetExtension()+"/"+request.GetMethod())
	if !ok || !slices.Contains(m.spec.GetProviders(), request.GetProvider()) {
		return nil, "", fmt.Errorf("Extension %s does not provide sign-in method %s for %s. Enable it in /extensions.", request.GetExtension(),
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
		// Cancel incomplete flows in the extension so it can clean up state.
		if !done && step.GetFlow() != "" {
			halt, cancel := context.WithTimeout(context.Background(), quick)
			defer cancel()
			guest.Ask(halt, kind(), m.key, &protocolv1.SignInCancel{Flow: step.GetFlow()}, nil, quick)
		}
	}()
	started := &protocolv1.SignInStart{Provider: request.GetProvider(), Settings: request.GetSettings(), Remote: request.GetRemote()}
	if err := guest.Call(ctx, kind(), m.key, started, &step, stepLimit); err != nil {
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
		// Drain any stale answer sent for an earlier question before waiting for the next prompt.
		select {
		case <-f.answers:
		default:
		}
		if err := guest.Call(ctx, kind(), m.key, answer, &step, stepLimit); err != nil {
			return nil, "", err
		}
	}
}

// waited represents the browser callback result.
type waited struct {
	code string
	err  error
}

// browser waits for the OAuth callback while prompting the user to press enter or paste the final URL if unreachable.
func (s *signins) browser(ctx context.Context, stream signinsv1connect.SignInServiceStartServerStream, f *flight, back *credentials.Callback,
	id, state, title string) (string, error) {
	codes := make(chan waited, 1)
	go func() {
		code, err := back.Wait(ctx, browserWait, state, title)
		codes <- waited{code: code, err: err}
	}()
	const question = "Press enter once your browser confirms sign-in, or paste the final URL if that page did not load"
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

// granted builds the account struct from a completed sign-in result.
func (s *signins) granted(m method, granted *protocolv1.SignInGranted) (*structpb.Struct, string, error) {
	if strings.TrimSpace(granted.GetApiKey()) == "" {
		return nil, "", errors.New("Sign-in succeeded without returning an API key.")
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
		return nil, connect.NewError(connect.CodeNotFound, "Sign-in flow is no longer active.")
	}
	if pasted := strings.TrimSpace(request.GetPasted()); pasted != "" {
		f.mu.Lock()
		back := f.back
		f.mu.Unlock()
		if back == nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, "Sign-in flow is not currently waiting for a browser callback.")
		}
		if err := back.Deliver(pasted); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		return &signinsv1.AnswerResponse{}, nil
	}
	// Ignore answers for outdated questions (for example, if the browser already completed).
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

// Cancel stops an active sign-in flow and ends its stream.
func (s *signins) Cancel(_ context.Context, request *signinsv1.CancelRequest) (*signinsv1.CancelResponse, error) {
	s.mu.Lock()
	f := s.flights[request.GetId()]
	s.mu.Unlock()
	if f != nil {
		f.stop()
	}
	return &signinsv1.CancelResponse{}, nil
}

// held stores parsed extension sign-in metadata from an account.
type held struct {
	method  string
	key     string
	kept    map[string]string
	expires time.Time
	// Provider spec and settings.
	provider string
	settings map[string]string
	profile  string
}

// held extracts extension sign-in metadata from an account and caches it for sign-out.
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

// Credential returns the API key, expiration, and auth type for an extension-authenticated account.
func (s *signins) Credential(account credentials.Account) (credentials.Credential, bool) {
	h, ok := s.held(account)
	if !ok || h.key == "" {
		return credentials.Credential{}, false
	}
	return credentials.Credential{APIKey: h.key, Origin: credentials.Saved, Expires: h.expires, Auth: provider.AuthOAuth}, true
}

// Due reports whether an account's credential is close to expiring and supports extension renewal.
func (s *signins) Due(account credentials.Account) bool {
	h, ok := s.held(account)
	if !ok || h.expires.IsZero() || time.Until(h.expires) > renewAhead {
		return false
	}
	m, found := s.method(h.profile, h.method)
	return found && m.spec.GetRenews()
}

// Renew refreshes an expiring account credential through its extension.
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
		return false, credentials.Failed(account.Spec(), "signin_renew_failed", "Extension "+m.extension.Title()+" failed to renew sign-in: "+
			strs.Lower(strs.Full(err.Error())), false, err)
	case granted.GetRefused() != "":
		return false, credentials.Failed(account.Spec(), "signin_refused", "Extension "+m.extension.Title()+" refused to renew sign-in: "+
			strs.Full(granted.GetRefused())+" Sign in again in /providers.", true, nil)
	case strings.TrimSpace(granted.GetApiKey()) == "":
		return false, credentials.Failed(account.Spec(), "signin_renew_empty", "Extension "+m.extension.Title()+" returned an empty key on "+
			"renewal. Sign in again in /providers.", true, nil)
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

// Report returns sign-in metadata and optionally checks live credential status via the extension.
func (s *signins) Report(ctx context.Context, account credentials.Account) ([]credentials.Detail, bool) {
	h, ok := s.held(account)
	if !ok {
		return nil, false
	}
	m, found := s.method(h.profile, h.method)
	details := []credentials.Detail{{Name: "Signed in with", Value: h.method}}
	if found {
		details[0].Value = cmp.Or(m.spec.GetTitle(), m.extension.Title()) + ", from extension " + m.extension.Title()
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

// Specs satisfies provider.Registrant without declaring provider kinds so signins receives change notifications.
func (*signins) Specs() []provider.Spec { return nil }

// Follow signs out removed accounts at the provider using cached sign-in metadata.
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
			out = append(out, "sign-in for "+m.extension.Title()+" ended")
		}
	}
	return out, nil
}

// call invokes an RPC on the extension providing a sign-in method, starting it if stopped.
func (s *signins) call(ctx context.Context, profile string, m method, request, result proto.Message) error {
	guest, err := s.host.Up(s.host.Config(profile), m.extension.Name)
	if err != nil {
		return err
	}
	return guest.Call(ctx, kind(), m.key, request, result, quick)
}

// Keeps excludes local HTTPS redirect certificates from backups.
func (*signins) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: certs, Kind: backup.Never}}
}

// told records sign-in RPC duration and outcome metrics.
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
	return []monitoring.Happening{{Name: called, About: "Extension sign-in call completed", Severity: monitoring.Info,
		Labels: []monitoring.Label{{Name: "call", Values: calls}, {Name: "outcome", Values: []string{"ok", "failed"}}},
		Values: []string{"duration"}}}
}

func (*signins) Metrics() []monitoring.Metric {
	labels := []monitoring.Label{{Name: "call", Values: calls}, {Name: "outcome", Values: []string{"ok", "failed"}}}
	return []monitoring.Metric{{Name: "icebath.extensions.signin.calls", About: "Total calls to extension sign-in methods", Unit: "{call}",
		Kind: monitoring.Counter, Labels: labels, From: called}}
}
