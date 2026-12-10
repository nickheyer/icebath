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

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providertarget "github.com/nickheyer/icebath/v2/internal/provider/target"
	"github.com/nickheyer/icebath/v2/internal/server"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most one-shot calls of a profile that run at once, and most it admits in all, those that wait for a place to run included. A call past
// them is refused rather than queued without end
const (
	oneShotsRunning  = 4
	oneShotsAdmitted = 16
)

// One-shot calls this process admitted, by profile
type oneShots struct {
	mu       sync.Mutex
	profiles map[string]*oneShotGate
}

// The places one profile's one-shot calls run in, each held while a call runs, and the calls the profile admitted, running or waiting
type oneShotGate struct {
	running  chan struct{}
	admitted int
}

// Refusal of a one-shot past the calls its profile admits
var errOneShotsBusy = errors.New("Too many one-shot requests are running for this profile. Try again when one finishes.")

// admit admits a call of the profile and waits until a place to run it frees up, in the order the calls came, or until ctx ends. The
// function it returns gives the place and the admission up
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

// OneShot runs one model call outside any session's history for a client, such as the commit message of staged changes: from a prompt
// template and its variables, otherwise from instructions and input. A call that names a session runs on the route the session keeps as
// its own, a fallback it stands on included, and moves to none of its fallback models; any other call runs on the profile's helper models
// for its task. The answer comes back without a code fence that wraps it whole. A profile runs a few calls at once and admits a few more to
// wait for their place, and refuses a call past those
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
	// The call ends with the request, and with icebath as it shuts down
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
		// The call is no work of the session's, so its waits for a provider are not shown as the session's activity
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

// The one-shot the request asks for, its template and task names without the blank space around them, or why it can't run: a template
// nothing registered, nothing to ask, a temperature that is no number of 0 or more, or a cap on the answer below 0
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
		return asked, errors.New("The temperature of a one-shot must be a number of 0 or more.")
	}
	if asked.MaxTokens < 0 {
		return asked, errors.New("The most tokens of a one-shot answer can't be below 0. Leave it at 0 for the usual cap.")
	}
	return asked, nil
}

// The route a one-shot of the session runs on: the route the session keeps as its own, as ownBy gives it, a fallback it stands on included,
// resolved for a request about to go out. The error says why that route can't be had, and the one-shot then fails rather than move along
// the session's fallback chain
func (a *Agent) lent(ctx context.Context, r *run) (provider.Route, error) {
	r.mu.Lock()
	v, mix, w, set := r.voice, r.mix, r.wants, r.failover
	r.mu.Unlock()
	// A turn that the voice mode model, a mixture or a run's own route runs sets the session's fallback state aside until it ends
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

// The profile's helper models for a one-shot that no session lends its route: those of the task, with the model new sessions of the profile
// take as the main model, where the Automatic choice starts and the profile's fallback models follow. A main model that can't be had
// leaves the task's own models and the fallbacks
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
				Msg("The profile has no provider for new sessions, so a one-shot runs on its helper models alone")
			return client
		}
		// The search for a provider added one found on this computer to the profile, which the profile's next new session tells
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
			Msg("The model of new sessions can't be had, so a one-shot runs on its helper models alone")
		return client
	}
	client.Main = main
	return client
}

// The refusal of a one-shot that did not answer: a request it can't run, the end of icebath or of the caller's request, and otherwise what
// kept a model from answering, with the code a client tells them apart by: setup the profile lacks, a provider out of credit or limited,
// one that wants a new sign-in, and any other failure of the model call
func (a *Agent) oneShotRefusal(caller context.Context, settings *config.Config, err error) error {
	_, unknown := errors.AsType[*auxiliary.UnknownTemplate](err)
	switch {
	case unknown || errors.Is(err, auxiliary.ErrNoPrompt):
		return server.Refuse(connect.CodeInvalidArgument, err)
	case a.ctx.Err() != nil:
		return connect.NewError(connect.CodeUnavailable, "icebath is shutting down.")
	case errors.Is(caller.Err(), context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, "The one-shot ran past the time its request allowed.")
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
