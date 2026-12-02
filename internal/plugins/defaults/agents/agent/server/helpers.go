package server

import (
	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// Helper models of the session for a step of its turn, following the main model the step runs on
func (a *Agent) helpers(r *run, settings *config.Config, main provider.Route) *auxiliary.Client {
	r.mu.Lock()
	chosen := r.provider != ""
	r.mu.Unlock()
	client := &auxiliary.Client{
		Tasks:       a.auxiliary,
		Config:      settings,
		Providers:   a.providers,
		Transports:  a.transports,
		Credentials: a.credentials,
		State:       a.learned,
		Main:        main,
		Chosen:      chosen || settings.GetString(agentconfig.Provider) != "",
		ImageInput:  settings.GetString(agentconfig.ImageInput),
		Fallbacks:   a.chain(settings),
		Scope:       a.cacheScope(a.ctx, r),
		Used: func(task string, route provider.Route, usage provider.Usage) {
			a.record(r, route, task, &usage, 0)
		},
		Waiting: r.helperWait(),
	}
	switch settings.GetString(agentconfig.SupportsVision) {
	case agentconfig.Sees:
		client.MainSees = new(true)
	case agentconfig.Blind:
		client.MainSees = new(false)
	}
	return client
}

// Shows the line of a helper call's wait as the session's activity, and once the call goes on takes it away only while it still shows,
// so a wait the turn or another helper showed meanwhile stays
func (r *run) helperWait() func(line string) {
	shown := ""
	return func(line string) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if line == "" && r.wait != shown {
			shown = ""
			return
		}
		shown = line
		if line == r.wait {
			return
		}
		r.wait = line
		r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Activity{Activity: line}})
	}
}
