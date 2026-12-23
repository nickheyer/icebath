package server

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providertarget "github.com/lotekrelay/icebath/v2/internal/provider/target"
	"github.com/lotekrelay/icebath/v2/internal/server"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Concurrency and admission caps for per-profile one-shot requests.
const (
	oneShotsRunning  = 4
	oneShotsAdmitted = 16
)

// oneShots tracks per-profile admission gates for one-shot requests.
type oneShots struct {
	mu       sync.Mutex
	profiles map[string]*oneShotGate
}

// oneShotGate bounds concurrent and queued one-shot requests for a profile.
type oneShotGate struct {
	running  chan struct{}
	admitted int
}

// errOneShotsBusy is returned when a profile's one-shot queue is full.
var errOneShotsBusy = errors.New("Too many one-shot requests are running for this profile. Try again when one finishes.")

// admit acquires a one-shot slot for profile, blocking until available or ctx cancels.
func (o *oneShots) admit(ctx context.Context, profile string) (func(), error) {
	o.mu.Lock()
	gate := o.profiles[profile]
	if gate == nil {
		if o.profiles == nil {
			o.profiles = map[string]*oneShotGate{}
		}
		gate = &oneShotGate{running: make(chan struct{}, oneShotsRunning)}
		o.profiles[profile] = gate
	}
	if gate.admitted >= oneShotsAdmitted {
		o.mu.Unlock()
		return nil, errOneShotsBusy
	}
	gate.admitted++
	o.mu.Unlock()
	leave := func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		if gate.admitted--; gate.admitted == 0 && o.profiles[profile] == gate {
			delete(o.profiles, profile)
		}
	}
	select {
	case gate.running <- struct{}{}:
		return func() {
			<-gate.running
			leave()
		}, nil
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	}
}

// OneShot runs a single model call outside any session transcript, using either a template or instructions/input.
// Session-scoped requests use the session's route without failover, whereas standalone requests use the profile's helper tasks.
func (a *Agent) OneShot(ctx context.Context, request *agentv1.OneShotRequest) (*agentv1.OneShotResponse, error) {
	asked, err := a.oneShotOf(request)
	if err != nil {
		return nil, server.Refuse(connect.CodeInvalidArgument, err)
	}
	a.mu.Lock()
	if a.ctx.Err() != nil {
		a.mu.Unlock()
		return nil, connect.NewError(connect.CodeUnavailable, "icebath is shutting down.")
	}
	a.working.Add(1)
	a.mu.Unlock()
	defer a.working.Done()
	caller := ctx
	// Cancel on either caller cancellation or server shutdown.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(a.ctx, cancel)()
	var (
		r        *run
		settings *config.Config
	)
	if id := request.GetSessionId(); id != "" {
		if r, err = a.look(ctx, request.GetProfile(), id); err != nil {
			return nil, err
		}
		settings = a.ownSettings(r)
	} else if settings, err = server.Profile(ctx, a.config, request.GetProfile()); err != nil {
		return nil, err
	}
	release, err := a.oneshots.admit(ctx, settings.Profile())
	if errors.Is(err, errOneShotsBusy) {
		return nil, server.Refuse(connect.CodeResourceExhausted, err)
	}
	if err != nil {
		return nil, a.oneShotRefusal(caller, settings, err)
	}
	defer release()
	var client *auxiliary.Client
	if r != nil {
		route, err := a.lent(ctx, r)
		if err != nil {
			return nil, a.oneShotRefusal(caller, settings, err)
		}
		asked.Route = &route
		client = a.helpers(r, settings, route)
		// Omit session activity updates for standalone one-shot requests.
		client.Waiting = nil
	} else {
		client = a.profileHelpers(ctx, settings)
	}
	text, err := client.OneShot(ctx, asked)
	if err != nil {
		return nil, a.oneShotRefusal(caller, settings, err)
	}
	return &agentv1.OneShotResponse{Text: text}, nil
}

// oneShotOf validates and normalizes a OneShotRequest.
func (a *Agent) oneShotOf(request *agentv1.OneShotRequest) (auxiliary.OneShot, error) {
	asked := auxiliary.OneShot{
		Instructions: request.GetInstructions(),
		Input:        request.GetInput(),
		Template:     strings.TrimFunc(request.GetTemplate(), strs.Space),
		Vars:         request.GetVariables(),
		Task:         strings.TrimFunc(request.GetTask(), strs.Space),
		MaxTokens:    int(request.GetMaxTokens()),
		Temperature:  request.Temperature,
	}
	switch {
	case asked.Template != "":
		if _, ok := (&auxiliary.Client{Tasks: a.auxiliary}).Template(asked.Template); !ok {
			return asked, &auxiliary.UnknownTemplate{Name: asked.Template}
		}
	case strings.TrimFunc(asked.Instructions, strs.Space) == "" && strings.TrimFunc(asked.Input, strs.Space) == "":
		return asked, auxiliary.ErrNoPrompt
	}
	if t := asked.Temperature; t != nil && (math.IsNaN(*t) || math.IsInf(*t, 0) || *t < 0) {
		return asked, errors.New("The temperature of a one-shot must be 0 or greater.")
	}
	if asked.MaxTokens < 0 {
		return asked, errors.New("The max tokens for a one-shot cannot be negative. Leave at 0 for the default cap.")
	}
	return asked, nil
}

// lent resolves the session's underlying route without failover for a one-shot call.
func (a *Agent) lent(ctx context.Context, r *run) (provider.Route, error) {
	r.mu.Lock()
	v, mix, w, set := r.voice, r.mix, r.wants, r.failover
	r.mu.Unlock()
	// Read the session's saved failover state when a turn override is active.
	bound := true
	switch {
	case w != nil && w.routed:
		set = w.prior
	case mix != nil:
		set = mix.prior
	case v != nil && v.bound:
		set = v.prior
	default:
		bound = false
	}
	if set != nil && set.active.Model != "" {
		return set.active, nil
	}
	settings := a.settings(r)
	if bound {
		settings = a.ownSettings(r)
	}
	_, route, err := a.routeBy(r, settings, a.requesting(ctx, r))
	return route, err
}

// profileHelpers builds an auxiliary client seeded with the profile's default model and fallback chain.
func (a *Agent) profileHelpers(ctx context.Context, settings *config.Config) *auxiliary.Client {
	client := &auxiliary.Client{Tasks: a.auxiliary, Config: settings, Providers: a.providers, Transports: a.transports,
		Credentials: a.credentials, Chosen: settings.GetString(agentconfig.Provider) != "",
		ImageInput: settings.GetString(agentconfig.ImageInput), Fallbacks: a.chain(settings)}
	target := a.resolver().Expand(settings, providertarget.Target{Provider: strings.TrimSpace(settings.GetString(agentconfig.Provider)),
		Model: strings.TrimSpace(settings.GetString(agentconfig.Model))})
	if target.Provider == "" {
		first, _, said, err := a.firstProvider(settings)
		if err != nil {
			log.Debug().Str("profile", settings.Profile()).Err(err).
				Msg("Profile has no default provider, so the one-shot runs on helper models only")
			return client
		}
		// Record auto-adopted provider details for the next new session.
		if said != "" {
			a.mu.Lock()
			a.life.adopted[settings.Profile()] = said
			a.mu.Unlock()
		}
		target.Provider = first
	}
	_, main, err := a.resolver().At(settings, target, a.resolver().Request(ctx))
	if err != nil {
		log.Debug().Str("profile", settings.Profile()).Err(err).
			Msg("Profile default model is unavailable, so the one-shot runs on helper models only")
		return client
	}
	client.Main = main
	return client
}

// oneShotRefusal maps one-shot errors to structured Connect error codes.
func (a *Agent) oneShotRefusal(caller context.Context, settings *config.Config, err error) error {
	_, unknown := errors.AsType[*auxiliary.UnknownTemplate](err)
	switch {
	case unknown || errors.Is(err, auxiliary.ErrNoPrompt):
		return server.Refuse(connect.CodeInvalidArgument, err)
	case a.ctx.Err() != nil:
		return connect.NewError(connect.CodeUnavailable, "icebath is shutting down.")
	case errors.Is(caller.Err(), context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, "The one-shot request timed out.")
	case caller.Err() != nil:
		return connect.NewError(connect.CodeCanceled, "The one-shot request was cancelled.")
	}
	log.Warn().Str("profile", settings.Profile()).Err(err).Msg("A one-shot request failed")
	code := connect.CodeUnavailable
	_, unset := errors.AsType[*credentials.NotConfigured](err)
	_, none := errors.AsType[*auxiliary.NoProvider](err)
	_, off := errors.AsType[*provider.Disabled](err)
	failure, failed := errors.AsType[*provider.APIError](err)
	if stopped, ok := errors.AsType[*credentials.Unready](err); ok {
		switch stopped.Stop {
		case credentials.StopBilling, credentials.StopWaiting:
			code = connect.CodeResourceExhausted
		case credentials.StopSignIn:
			code = connect.CodeUnauthenticated
		default:
			code = connect.CodeFailedPrecondition
		}
	} else if unset || none || off {
		code = connect.CodeFailedPrecondition
	} else if failed {
		switch failure.Kind {
		case provider.ErrQuota, provider.ErrRateLimit:
			code = connect.CodeResourceExhausted
		case provider.ErrAuth:
			code = connect.CodeUnauthenticated
		case provider.ErrModelNotFound:
			code = connect.CodeFailedPrecondition
		}
	}
	return server.Refuse(code, fmt.Errorf("The one-shot request failed. %s", strs.Full(maskedFailure(settings.Profile(), err.Error()))))
}
