package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/reach"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Session-level setting overrides (model, reasoning effort, busy input mode, service tier, mixture, and provider account)
// take precedence over profile defaults and are updated through the helpers below.

// own returns a clone of the session's current setting overrides.
func (r *run) own() map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.overrides == nil {
		return map[string]any{}
	}
	return maps.Clone(r.overrides.Values)
}

// keepOwn persists setting overrides (nil deletes a key, reverting to the profile's current default), updates r.overrides, and notifies watchers.
func (a *Agent) keepOwn(ctx context.Context, r *run, values map[string]any) error {
	stored, err := a.storeOwn(ctx, r, values)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.overrides = stored
	r.mu.Unlock()
	a.changed(r)
	return nil
}

// restoreOwn restores temporary setting overrides (such as a single-reply model selection) without re-adopting profile defaults for cleared keys.
func (a *Agent) restoreOwn(ctx context.Context, r *run, values map[string]any) error {
	store, err := a.store()
	if err != nil {
		return err
	}
	stored, err := store.Configure(ctx, r.sessionID(), values, nil, false)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.overrides = stored
	r.mu.Unlock()
	a.changed(r)
	return nil
}

// storeOwn persists setting overrides in the store and re-pins any cleared keys to the profile's current defaults once settled.
func (a *Agent) storeOwn(ctx context.Context, r *run, values map[string]any) (*sessions.Overrides, error) {
	store, err := a.store()
	if err != nil {
		return nil, err
	}
	stored, err := store.Configure(ctx, r.sessionID(), values, nil, false)
	if err != nil {
		return nil, err
	}
	var dropped []string
	for key, value := range values {
		if value == nil {
			dropped = append(dropped, key)
		}
	}
	if !stored.Settled() {
		return stored, nil
	}
	base, said := a.refixed(r.profileName(), stored, dropped)
	if len(base) == 0 {
		return stored, nil
	}
	if stored, err = store.Configure(ctx, r.sessionID(), base, nil, true); err != nil {
		return nil, err
	}
	if said != "" {
		a.tell(r, said)
	}
	return stored, nil
}

// modelWords formats the active session model and provider for display.
func (a *Agent) modelWords(r *run) string {
	instance, route, err := a.routeIn(r, a.ownSettings(r))
	switch {
	case err != nil && instance.ID == "":
		return "no model"
	case route.Model == "":
		return instance.Label() + "'s default model"
	}
	return route.Model + " · " + instance.Label()
}

// SetModel sets the session model (or clears overrides back to new-session defaults when clear is true) and returns a status note.
func (a *Agent) SetModel(ctx context.Context, id, name, model string, clear bool) (string, error) {
	if !clear {
		// Validate with the models host and wait for confirmation before applying changes.
		return a.SwitchModel(ctx, id, name, model, "", reach.Session)
	}
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	// Clear any pending single-reply model override along with the session model.
	if err := a.keepOwn(ctx, r, map[string]any{agentconfig.Provider: nil, agentconfig.Model: nil, agentconfig.ModelOnce: nil}); err != nil {
		return "", err
	}
	return "Model reset to " + a.modelWords(r), nil
}

// modelValues resolves provider, model, and alias settings for a session and validates the target model.
func (a *Agent) modelValues(ctx context.Context, r *run, name, model string) (map[string]any, string, error) {
	settings := a.ownSettings(r)
	model = strings.TrimSpace(model)
	// Split <provider>:<model> when the prefix matches a configured provider ID and is not a model alias.
	if _, shortcut := lookupAlias(settings, model); !shortcut && strings.TrimSpace(name) == "" {
		if named, rest := providerconfig.Split(model, func(id string) bool {
			_, ok := a.providers.Instance(settings, id)
			return ok
		}); named != "" && rest != "" {
			name, model = named, rest
		}
	}
	if name = strings.TrimSpace(name); name != "" {
		// Match by provider instance ID first, then by provider kind.
		instance, ok := a.providers.Named(settings, name)
		if !ok {
			return nil, "", noProvider(settings.Profile(), name)
		}
		name = instance.ID
	}
	note := ""
	values := map[string]any{agentconfig.Model: model}
	found, shortcut := lookupAlias(settings, model)
	if !shortcut && name == "" && model != "" {
		current, _, _ := a.routeIn(r, settings)
		found, shortcut = a.switchAlias(settings, current, model)
	}
	switch {
	case shortcut && name == "":
		// Apply alias target provider (or keep the current provider) and resolve to explicit values so later alias edits do not affect this session.
		if found.provider == "" {
			if current, _, _ := a.routeIn(r, settings); current.ID != "" {
				found.provider = current.ID
			}
		}
		// Preserve alias name for direct-endpoint aliases.
		values[agentconfig.Model] = cmp.Or(found.writtenModel, found.model)
		if found.direct {
			values[agentconfig.Model] = found.name
		}
		values[agentconfig.Provider] = found.provider
		if found.provider == "" {
			values[agentconfig.Provider] = nil
		}
	case shortcut:
		values[agentconfig.Model], values[agentconfig.Provider] = cmp.Or(found.writtenModel, found.model), name
		if found.direct && (found.provider == "" || found.provider == name) {
			values[agentconfig.Model] = found.name
		}
	default:
		// This pins the current provider so later changes to the profile default do not alter this session.
		if current, _, _ := a.routeIn(r, settings); name == "" && current.ID != "" {
			if instance, ok := a.providers.Instance(settings, current.ID); ok {
				name = instance.ID
			}
		}
		if name != "" {
			values[agentconfig.Provider] = name
		}
		if model != "" {
			verdict := a.checkModel(ctx, r, name, model)
			if !verdict.Accepted {
				return nil, "", errors.New(verdict.Message)
			}
			// Store the provider's listed ID, keeping a ${VAR} reference as written.
			if verdict.Model != "" && !strings.Contains(model, "${") {
				values[agentconfig.Model] = verdict.Model
			}
			note = verdict.Message
		}
	}
	return values, note, nil
}

// speedValue validates and normalizes a service tier string.
func speedValue(speed string) (string, error) {
	tier, err := provider.Tier(speed)
	if err != nil || tier != "" && !provider.StaticTier(tier) && !provider.BoundedTier(tier) {
		return "", errors.New("Speed must be normal, fast, ultrafast, auto, cold or slow.")
	}
	return provider.TierWord(tier), nil
}

// effortValue validates and normalizes a reasoning effort string.
func effortValue(effort string) (string, error) {
	effort = strings.ToLower(strings.TrimSpace(effort))
	if !slices.Contains(provider.Efforts, effort) {
		return "", fmt.Errorf("Reasoning effort must be %s.", efforts())
	}
	return effort, nil
}

// efforts formats the valid reasoning effort options into a list.
func efforts() string {
	return strs.Or(provider.Efforts)
}

// effortWords returns the display title for a reasoning effort value.
func effortWords(effort string) string {
	if effort == "" {
		return "default"
	}
	for _, option := range provider.LadderOptions() {
		if option.Value == effort {
			return option.Title
		}
	}
	return effort
}

// shownEffort returns the session's display reasoning effort, preserving unexpanded config variable references.
func (a *Agent) shownEffort(r *run) string {
	r.mu.Lock()
	own := r.effort
	r.mu.Unlock()
	if shown := strings.TrimSpace(cast.ToString(a.ownSettings(r).Written(agentconfig.ReasoningEffort))); own == "" &&
		config.Referencing(shown) {
		return shown
	}
	return effortWords(a.ownEffort(r))
}

// shownBusy returns the session's display busy-input mode, preserving unexpanded config variable references.
func (a *Agent) shownBusy(r *run) string {
	settings := a.settings(r)
	if shown := strings.TrimSpace(cast.ToString(settings.Written(agentconfig.BusyInputMode))); config.Referencing(shown) {
		return shown
	}
	return agentconfig.BusyTitle(settings.GetString(agentconfig.BusyInputMode))
}

// SetEffort updates or clears the session's reasoning effort override.
func (a *Agent) SetEffort(ctx context.Context, id, effort string, clear bool) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	var value any
	if !clear {
		if value, err = effortValue(effort); err != nil {
			return "", err
		}
	}
	if err := a.keepOwn(ctx, r, map[string]any{agentconfig.ReasoningEffort: value}); err != nil {
		return "", err
	}
	now := a.shownEffort(r)
	if clear {
		return "Reasoning effort reset to " + now + " in this session (same as new sessions).", nil
	}
	return "Reasoning effort is now " + now + " in this session.", nil
}

// SetBusy updates or clears the session's busy-input mode override.
func (a *Agent) SetBusy(ctx context.Context, id, mode string, clear bool) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	var value any
	if !clear {
		switch mode = strings.ToLower(strings.TrimSpace(mode)); mode {
		case agentconfig.BusyQueue, agentconfig.BusySteer, agentconfig.BusyInterrupt:
			value = mode
		default:
			return "", errors.New("Messages while busy must be queue, steer or interrupt.")
		}
	}
	if err := a.keepOwn(ctx, r, map[string]any{agentconfig.BusyInputMode: value}); err != nil {
		return "", err
	}
	now := a.shownBusy(r)
	if clear {
		return "Messages while busy reset to " + now + " in this session (same as new sessions).", nil
	}
	return "Messages while busy is now " + now + " in this session.", nil
}

// SetSpeed updates or clears the session's service tier override.
func (a *Agent) SetSpeed(ctx context.Context, id, speed string, clear bool) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	var value any
	if !clear {
		if value, err = speedValue(speed); err != nil {
			return "", err
		}
	}
	if err := a.keepOwn(ctx, r, map[string]any{agentconfig.ServiceTier: value}); err != nil {
		return "", err
	}
	// Clear any automatic fast-mode window that no longer applies.
	a.respeed(r)
	now, tier := a.speedOf(r)
	if clear {
		return "Speed reset to " + now + " in this session (same as new sessions).", nil
	}
	said := "Speed is now " + now + " in this session."
	switch length := strs.Span(a.settings(r).GetDuration(agentconfig.FastWindow)); now {
	case provider.SpeedAuto:
		said += " Requests use fast mode for " + length + " after each message, then return to normal speed."
	case provider.SpeedCold:
		said += " Requests use fast mode for " + length + " on the session's first reply only."
	}
	if _, route, err := a.current(r); err == nil && now != provider.SpeedNormal && tier == "" {
		said += " Model " + route.Model + " does not support it, so requests will run at normal speed until you switch to a supported model."
	}
	return said, nil
}

// SetMixture enables, disables, or clears the active mixture-of-agents setting for the session.
func (a *Agent) SetMixture(ctx context.Context, id, name string, clear bool) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	var value any
	if !clear {
		value = ""
		if name = strings.TrimSpace(name); name != "" {
			m, ok := mixtureNamed(a.settings(r), name)
			switch {
			case !ok:
				return "", fmt.Errorf("No mixture named %s. Run /moa to list available mixtures.", name)
			case !m.enabled:
				return "", fmt.Errorf("Mixture %s is disabled. Enable it in /settings mixtures.", m.name)
			}
			value = m.name
		}
	}
	if m, ok := value.(string); ok && m != "" {
		if err := a.retakeMixtures(ctx, r); err != nil {
			return "", err
		}
	}
	if err := a.keepOwn(ctx, r, map[string]any{agentconfig.MixtureActive: value}); err != nil {
		return "", err
	}
	// Read the active mixture setting regardless of any in-flight reply.
	now := mixtureSet(a.settings(r))
	switch {
	case clear && now == "":
		return "Replies in this session reset to the session model (same as new sessions).", nil
	case clear:
		return "Replies in this session reset to mixture " + now + " (same as new sessions).", nil
	case now == "":
		return "Replies in this session now use the session model.", nil
	}
	return "Replies in this session now use mixture " + now + ". Run /moa off to return to the session model.", nil
}

// Chat returns the current settings and route metadata for an existing session (without claiming ownership) or a new-session preview.
func (a *Agent) Chat(ctx context.Context, id, profile string) (*agentv1.ChatResponse, error) {
	if id == "" {
		return a.newChat(ctx, profile)
	}
	r, err := a.look(ctx, profile, id)
	if err != nil {
		return nil, err
	}
	own := r.own()
	settings := a.settings(r)
	out := &agentv1.ChatResponse{Profile: r.profileName(), Effort: a.ownEffort(r), Busy: settings.GetString(agentconfig.BusyInputMode)}
	_, out.OwnModel = own[agentconfig.Model]
	_, out.OwnEffort = own[agentconfig.ReasoningEffort]
	_, out.EffortFrom = a.effortOf(r, false)
	out.ModelEffort = a.modelEffort(r)
	_, out.OwnBusy = own[agentconfig.BusyInputMode]
	// This resolves the session route once, overriding with any active failover route for speed lookup.
	instance, route, routeErr := a.route(r)
	speedRoute, speedErr := route, routeErr
	if _, on, ok := r.standing(); ok {
		speedRoute, speedErr = on, nil
	}
	out.Speed, out.Tier = a.speedOn(a.ctx, settings, speedRoute, speedErr)
	_, out.OwnSpeed = own[agentconfig.ServiceTier]
	out.SpeedFrom = a.speedFrom(r)
	_, out.FastUntil = a.speedState(r)
	_, out.ModelOnce = a.modelReach(r)
	out.Mixture = mixtureSet(settings)
	_, out.OwnMixture = own[agentconfig.MixtureActive]
	if held, _, _, _ := a.dial(r); held > 0 {
		out.Held = int64(held)
	}
	out.Provider, out.ProviderTitle, out.Model = instance.ID, instance.Label(), route.Model
	out.Ready, out.Unready, out.UnreadyProvider = a.readiness(settings, instance, route, routeErr)
	out.Efforts, out.NoneAllowed = a.efforts(ctx, settings, route)
	if instance.ID == "" {
		return out, nil
	}
	out.Accounts = int32(len(instance.Accounts))
	if held, ok := own[accountKey(instance.ID)].(string); ok {
		out.Account = held
		out.AccountTitle = accountTitle(instance, held)
		if held == providerconfig.Rotation {
			out.AccountTitle = "Rotation"
		}
		return out, nil
	}
	// Without an explicit account override, report the account resolved by the session's credential seat.
	if on := r.seat.AccountOn(instance.ID); on != "" {
		out.AccountTitle = accountTitle(instance, on)
	}
	return out, nil
}

// newChat previews the settings and route a new session would start with in the profile without claiming credentials.
func (a *Agent) newChat(ctx context.Context, profile string) (*agentv1.ChatResponse, error) {
	settings, err := server.Profile(ctx, a.config, profile)
	if err != nil {
		return nil, err
	}
	return a.chatFor(ctx, settings), nil
}

// chatFor previews the settings and route a new session of the profile of settings would start with, and whether it can be answered,
// which it records for the readiness change signal (readiness.go).
func (a *Agent) chatFor(ctx context.Context, settings *config.Config) *agentv1.ChatResponse {
	values, said := a.sessionValues(settings)
	if said != "" {
		a.mu.Lock()
		a.life.adopted[settings.Profile()] = said
		a.mu.Unlock()
	}
	r := &run{profile: settings.Profile(), watchers: map[chan *agentv1.WatchResponse]*backlog{},
		overrides: &sessions.Overrides{Base: values, Fixed: true}, seat: credentials.NewSeat("", nil, nil), reading: true}
	r.mu.Named("run")
	settings = a.settings(r)
	out := &agentv1.ChatResponse{Profile: r.profile, Effort: a.ownEffort(r), Busy: settings.GetString(agentconfig.BusyInputMode),
		Mixture: mixtureSet(settings), SpeedFrom: a.speedFrom(r), ModelEffort: a.modelEffort(r)}
	_, out.EffortFrom = a.effortOf(r, false)
	instance, route, routeErr := a.routeBy(r, settings, a.looking())
	out.Speed, out.Tier = a.speedOn(a.ctx, settings, route, routeErr)
	_, out.FastUntil = a.speedState(r)
	out.Provider, out.ProviderTitle, out.Model = instance.ID, instance.Label(), route.Model
	out.Ready, out.Unready, out.UnreadyProvider = a.readiness(settings, instance, route, routeErr)
	out.Efforts, out.NoneAllowed = a.efforts(ctx, settings, route)
	a.readyFor(r.profile, out.Ready)
	if instance.ID == "" {
		return out
	}
	out.Accounts = int32(len(instance.Accounts))
	if route.Account != "" {
		out.AccountTitle = accountTitle(instance, route.Account)
	}
	return out
}

// providerTitle returns the display label for a provider ID, falling back to the raw ID.
func (a *Agent) providerTitle(settings *config.Config, name string) string {
	if instance, ok := a.providers.Instance(settings, name); ok {
		return instance.Label()
	}
	return name
}

// refusal wraps non-Connect errors as InvalidArgument Connect errors.
func refusal(err error) error {
	if _, ok := errors.AsType[*connect.Error](err); ok {
		return err
	}
	return connect.NewError(connect.CodeInvalidArgument, err.Error())
}

func (s *service) Chat(ctx context.Context, request *agentv1.ChatRequest) (*agentv1.ChatResponse, error) {
	return s.agent.Chat(ctx, request.GetSessionId(), request.GetProfile())
}

func (s *service) SetModel(ctx context.Context, request *agentv1.SetModelRequest) (*agentv1.SetModelResponse, error) {
	r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	id := r.sessionID()
	ctx = pickedBy(ctx, request.GetConfirm(), request.GetUnattended())
	var said string
	if request.GetClear() {
		said, err = s.agent.SetModel(ctx, id, "", "", true)
	} else {
		said, err = s.agent.SwitchModel(ctx, id, request.GetProvider(), request.GetModel(), request.GetEffort(),
			cmp.Or(request.GetReach(), reach.Session))
	}
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.SetModelResponse{Said: said}, nil
}

func (s *service) SetEffort(ctx context.Context, request *agentv1.SetEffortRequest) (*agentv1.SetEffortResponse, error) {
	r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	set := s.agent.SetEffort
	if request.GetForModel() {
		set = s.agent.SetModelEffort
	}
	said, err := set(ctx, r.sessionID(), request.GetEffort(), request.GetClear())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.SetEffortResponse{Said: said}, nil
}

func (s *service) SetBusy(ctx context.Context, request *agentv1.SetBusyRequest) (*agentv1.SetBusyResponse, error) {
	r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	said, err := s.agent.SetBusy(ctx, r.sessionID(), request.GetMode(), request.GetClear())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.SetBusyResponse{Said: said}, nil
}

func (s *service) SetSpeed(ctx context.Context, request *agentv1.SetSpeedRequest) (*agentv1.SetSpeedResponse, error) {
	r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	set := s.agent.SetSpeed
	if request.GetGlobal() {
		set = s.agent.SetProfileSpeed
	}
	said, err := set(ctx, r.sessionID(), request.GetSpeed(), request.GetClear())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.SetSpeedResponse{Said: said}, nil
}

func (s *service) SetMixture(ctx context.Context, request *agentv1.SetMixtureRequest) (*agentv1.SetMixtureResponse, error) {
	r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	said, err := s.agent.SetMixture(ctx, r.sessionID(), request.GetMixture(), request.GetClear())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.SetMixtureResponse{Said: said}, nil
}
