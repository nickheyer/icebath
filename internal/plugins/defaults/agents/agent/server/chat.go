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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/reach"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What a session keeps for itself is kept as its own settings over its profile's, under the keys of the settings of new sessions: the
// model with its provider, the reasoning effort, what enter does while the agent works, its speed, the mixture its replies go through, and
// the account of a provider it is held to. Every way to change one of them, a row of This session, a command or the question of an account
// that ran out, ends in one of the functions below

// Settings the session keeps of its own now, by key
func (r *run) own() map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.overrides == nil {
		return map[string]any{}
	}
	return maps.Clone(r.overrides.Values)
}

// Keeps the values as the session's own settings, a nil value letting go of the key: merged key by key in the store, the run taking up
// what the store keeps after, and the windows told. A key of the session's own let go of takes what new sessions of its profile take now,
// kept for good as the session's base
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

// Puts values chosen for the session in place as they were held before, a nil value letting go of the key with nothing taken again from
// the profile: for a pick a reply took up for itself alone, which leaves the session as it was before it once the reply ends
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

// Writes the values as the session's own settings, a nil value letting go of the key, a key of the session's own let go of taking what new
// sessions of its profile take now as its base. What the store keeps after, which the caller has the run take up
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
		a.tell(r, "✓ "+said)
	}
	return stored, nil
}

// The model in effect for the session itself as a row says it, what a run asks of the turn running aside: the model and the provider that
// runs it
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

// Holds the session to a model: one of the provider named, a model shortcut, which says where it runs, or with no provider one of the
// provider in effect. None takes the provider's default model. With clear the session takes the model of new sessions again. The note the
// control gives
func (a *Agent) SetModel(ctx context.Context, id, name, model string, clear bool) (string, error) {
	if !clear {
		// The guards of the models host have their say before anything changes, the pick waiting for the user's answer
		return a.SwitchModel(ctx, id, name, model, "", reach.Session)
	}
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	// A pick for the next reply alone waiting goes with the session's own model
	if err := a.keepOwn(ctx, r, map[string]any{agentconfig.Provider: nil, agentconfig.Model: nil, agentconfig.ModelOnce: nil}); err != nil {
		return "", err
	}
	return "Model is back to " + a.modelWords(r), nil
}

// Settings that hold the session to the model, of the provider named or of the one in effect for the session itself, a shortcut running
// where it says. With what a check of the model has to say of it
func (a *Agent) modelValues(ctx context.Context, r *run, name, model string) (map[string]any, string, error) {
	settings := a.ownSettings(r)
	model = strings.TrimSpace(model)
	// A model typed as <provider>:<model>, the part before the colon the id of a provider of the profile, names that provider as
	// --provider does. A shortcut's name, and any other colon, stays the model's own
	if _, shortcut := lookupAlias(settings, model); !shortcut && strings.TrimSpace(name) == "" {
		if named, rest := providerconfig.Split(model, func(id string) bool {
			_, ok := a.providers.Instance(settings, id)
			return ok
		}); named != "" && rest != "" {
			name, model = named, rest
		}
	}
	if name = strings.TrimSpace(name); name != "" {
		// The provider as a user typed it: its id, otherwise the first provider of the kind it names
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
		// The shortcut runs where it says, whatever provider the session had, otherwise on the provider in effect. The session keeps the
		// model and provider it names now, so a later change of the shortcut reaches later picks alone
		if found.provider == "" {
			if current, _, _ := a.routeIn(r, settings); current.ID != "" {
				found.provider = current.ID
			}
		}
		// A shortcut with an address or key of its own is kept by its name, the one place a session keeps them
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
		// The model is of the provider in effect, held with it so a change of the provider of new sessions leaves the session as it is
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
			note = verdict.Message
		}
	}
	return values, note, nil
}

// The speed as the settings keep it, refused when it is none a single request can ask for
func speedValue(speed string) (string, error) {
	tier, err := provider.Tier(speed)
	if err != nil || tier != "" && !provider.StaticTier(tier) && !provider.BoundedTier(tier) {
		return "", errors.New("Speed must be normal, fast, ultrafast, auto, cold or slow.")
	}
	return provider.TierWord(tier), nil
}

// The effort as the settings keep it, refused when it is none a user may choose
func effortValue(effort string) (string, error) {
	effort = strings.ToLower(strings.TrimSpace(effort))
	if !slices.Contains(provider.Efforts, effort) {
		return "", fmt.Errorf("Reasoning effort must be %s.", efforts())
	}
	return effort, nil
}

// Efforts a user may choose, as a list said in words
func efforts() string {
	return strs.Or(provider.Efforts)
}

// Reasoning effort in words, as the settings name it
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

// Effort the session is set to in words, as ownEffort reads it: a subagent's own or the title of the level the settings set, otherwise the
// text the settings write when that names a variable, which is said as it is written rather than as the level the variable gives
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

// What enter does while the agent works in the session, in words: the title of the choice the settings make, otherwise the text they write
// when that names a variable, said as it is written
func (a *Agent) shownBusy(r *run) string {
	settings := a.settings(r)
	if shown := strings.TrimSpace(cast.ToString(settings.Written(agentconfig.BusyInputMode))); config.Referencing(shown) {
		return shown
	}
	return agentconfig.BusyTitle(settings.GetString(agentconfig.BusyInputMode))
}

// Sets how hard the session's model thinks, or with clear lets it take the effort of new sessions again. The note the control gives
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
		return "Reasoning effort is back to " + now + " in this session, as in new sessions.", nil
	}
	return "Reasoning effort is now " + now + " in this session.", nil
}

// Sets what a message sent while the session's agent works does, or with clear lets it take the choice of new sessions again. The note the
// control gives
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
			return "", errors.New("Enter while busy must be queue, steer or interrupt.")
		}
	}
	if err := a.keepOwn(ctx, r, map[string]any{agentconfig.BusyInputMode: value}); err != nil {
		return "", err
	}
	now := a.shownBusy(r)
	if clear {
		return "Enter while busy is back to " + now + " in this session, as in new sessions.", nil
	}
	return "Enter while busy is now " + now + " in this session.", nil
}

// Sets how fast the session's model is asked to answer, normal, fast or ultrafast, or with clear lets it take the speed of new sessions again.
// The note the control gives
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
	// A window of automatic speed the new speed has no use for closes
	a.respeed(r)
	now, tier := a.speedOf(r)
	if clear {
		return "Speed is back to " + now + " in this session, as in new sessions.", nil
	}
	said := "Speed is now " + now + " in this session."
	switch length := strs.Span(a.settings(r).GetDuration(agentconfig.FastWindow)); now {
	case provider.SpeedAuto:
		said += " Requests go fast for " + length + " after each message you send, then at normal speed."
	case provider.SpeedCold:
		said += " Requests are fast for " + length + ", only on the session's first reply."
	}
	if _, route, err := a.current(r); err == nil && now != provider.SpeedNormal && tier == "" {
		said += " Its model " + route.Model + " does not have it, so requests go at normal speed until you switch to one that does."
	}
	return said, nil
}

// Sends the session's replies through the mixture of the name, or with none through no mixture, or with clear lets the session take the
// mixture of new sessions again. The note the control gives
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
				return "", fmt.Errorf("There is no mixture named %s. /moa lists them.", name)
			case !m.enabled:
				return "", fmt.Errorf("The mixture %s is off. Turn it on in /settings mixtures.", m.name)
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
	// The setting as it stands now, whatever mixture the reply running goes through
	now := mixtureSet(a.settings(r))
	switch {
	case clear && now == "":
		return "Replies in this session come from its own model again, as in new sessions.", nil
	case clear:
		return "Replies in this session go through the mixture " + now + " again, as in new sessions.", nil
	case now == "":
		return "Replies in this session come from its own model.", nil
	}
	return "Replies in this session now go through the mixture " + now + ". /moa off answers with the session's own model again.", nil
}

// What the session keeps for itself, with what is in effect for it. A session of another profile than the one asked about, the asking
// window's for none, is not found. A look that never takes the session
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
	// The route the settings give is worked out once, for the speed too unless the session runs on another one now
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
	// With no choice of its own the session names the account it is on, which is no setting of its own: the seat of a session another
	// process runs is made from its record, so that account is the one the record keeps
	if on := r.seat.AccountOn(instance.ID); on != "" {
		out.AccountTitle = accountTitle(instance, on)
	}
	return out, nil
}

// newChat returns what a window without a session shows about the session that its first message makes: the profile's settings in the
// form a new session fixes them, the provider, model and account that the session uses, the reasoning effort, the reply speed and the
// mixture. Nothing is taken or renewed for it. A provider that the search for the first provider with credentials adds to the profile in
// the meantime is announced in the profile's next new session.
func (a *Agent) newChat(ctx context.Context, profile string) (*agentv1.ChatResponse, error) {
	settings, err := server.Profile(ctx, a.config, profile)
	if err != nil {
		return nil, err
	}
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
	if instance.ID == "" {
		return out, nil
	}
	out.Accounts = int32(len(instance.Accounts))
	if route.Account != "" {
		out.AccountTitle = accountTitle(instance, route.Account)
	}
	return out, nil
}

// Name a user knows the provider of the profile by, its name there when it has none or is gone
func (a *Agent) providerTitle(settings *config.Config, name string) string {
	if instance, ok := a.providers.Instance(settings, name); ok {
		return instance.Label()
	}
	return name
}

// Error of a refusal as the app shows it, the words of the refusal alone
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
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	ctx = pickedBy(ctx, request.GetConfirm(), request.GetUnattended())
	var said string
	var err error
	if request.GetClear() {
		said, err = s.agent.SetModel(ctx, request.GetSessionId(), "", "", true)
	} else {
		said, err = s.agent.SwitchModel(ctx, request.GetSessionId(), request.GetProvider(), request.GetModel(), request.GetEffort(),
			cmp.Or(request.GetReach(), reach.Session))
	}
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.SetModelResponse{Said: said}, nil
}

func (s *service) SetEffort(ctx context.Context, request *agentv1.SetEffortRequest) (*agentv1.SetEffortResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	set := s.agent.SetEffort
	if request.GetForModel() {
		set = s.agent.SetModelEffort
	}
	said, err := set(ctx, request.GetSessionId(), request.GetEffort(), request.GetClear())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.SetEffortResponse{Said: said}, nil
}

func (s *service) SetBusy(ctx context.Context, request *agentv1.SetBusyRequest) (*agentv1.SetBusyResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	said, err := s.agent.SetBusy(ctx, request.GetSessionId(), request.GetMode(), request.GetClear())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.SetBusyResponse{Said: said}, nil
}

func (s *service) SetSpeed(ctx context.Context, request *agentv1.SetSpeedRequest) (*agentv1.SetSpeedResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	set := s.agent.SetSpeed
	if request.GetGlobal() {
		set = s.agent.SetProfileSpeed
	}
	said, err := set(ctx, request.GetSessionId(), request.GetSpeed(), request.GetClear())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.SetSpeedResponse{Said: said}, nil
}

func (s *service) SetMixture(ctx context.Context, request *agentv1.SetMixtureRequest) (*agentv1.SetMixtureResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	said, err := s.agent.SetMixture(ctx, request.GetSessionId(), request.GetMixture(), request.GetClear())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.SetMixtureResponse{Said: said}, nil
}
