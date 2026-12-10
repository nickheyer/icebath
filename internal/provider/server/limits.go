package server

import (
	"cmp"
	"context"
	"maps"
	"reflect"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
)

// Limits and abilities set for the models of the profile's providers, those turned off among them, by provider and model, the entry for
// every model of a provider first, each as the user wrote it
func (s *service) Limits(ctx context.Context, request *providerv1.LimitsRequest) (*providerv1.LimitsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &providerv1.LimitsResponse{}
	overrides, _ := cfg.Written(modelsconfig.Overrides).(map[string]any)
	for _, instance := range s.providers.Every(cfg) {
		models, _ := overrides[instance.ID].(map[string]any)
		for _, model := range slices.SortedFunc(maps.Keys(models), func(a, b string) int {
			return strings.Compare(strings.TrimPrefix(a, modelsconfig.EveryModel), strings.TrimPrefix(b, modelsconfig.EveryModel))
		}) {
			entry, ok := models[model].(map[string]any)
			if !ok {
				continue
			}
			limit := limitOf(entry)
			limit.Provider, limit.ProviderTitle = instance.ID, instance.Label()
			if model != modelsconfig.EveryModel {
				limit.Model = model
			}
			response.Limits = append(response.Limits, limit)
		}
	}
	return response, nil
}

// Limit an entry of the overrides sets, each field as the models host reads it
func limitOf(entry map[string]any) *providerv1.Limit {
	limit := &providerv1.Limit{}
	if n, ok := config.Whole(entry[modelsconfig.OverrideContext]); ok && n > 0 {
		limit.ContextWindow = int64(n)
	}
	for field, into := range map[string]**bool{modelsconfig.OverrideTools: &limit.Tools, modelsconfig.OverrideVision: &limit.Vision,
		modelsconfig.OverrideReasoning: &limit.Reasoning} {
		if on, ok := models.Flag(entry[field]); ok {
			*into = &on
		}
	}
	for field, into := range switchFields(limit) {
		if on, ok := entry[field].(bool); ok {
			*into = &on
		}
	}
	if field, _ := entry[modelsconfig.OverrideCapField].(string); field == modelsconfig.CapTokens || field == modelsconfig.CapCompletion {
		limit.MaxTokensParam = field
	}
	if role, _ := entry[modelsconfig.OverrideSystemRole].(string); role == modelsconfig.RoleSystem || role == modelsconfig.RoleDeveloper {
		limit.SystemRole = role
	}
	if names, ok := models.Params(entry[modelsconfig.OverrideUnsupported]); ok {
		limit.UnsupportedParams = names
	}
	return limit
}

// Fields of a limit that only true or false sets, each by the field of the overrides it sets
func switchFields(limit *providerv1.Limit) map[string]**bool {
	return map[string]**bool{modelsconfig.OverrideCaching: &limit.PromptCaching, modelsconfig.OverrideAnswer: &limit.AnswerInReasoning,
		modelsconfig.OverrideDeveloper: &limit.DeveloperInstructions, modelsconfig.OverrideStopCut: &limit.ReportsCutAsStop,
		modelsconfig.OverrideCacheKey: &limit.PromptCacheKey, modelsconfig.OverrideStreamUsage: &limit.StreamUsage}
}

// Entry of the overrides a limit sets, nil when it sets nothing
func entryOf(limit *providerv1.Limit) map[string]any {
	entry := map[string]any{}
	if n := limit.GetContextWindow(); n > 0 {
		entry[modelsconfig.OverrideContext] = int(n)
	}
	switches := switchFields(limit)
	switches[modelsconfig.OverrideTools], switches[modelsconfig.OverrideVision] = &limit.Tools, &limit.Vision
	switches[modelsconfig.OverrideReasoning] = &limit.Reasoning
	for field, value := range switches {
		if *value != nil {
			entry[field] = **value
		}
	}
	if field := limit.GetMaxTokensParam(); field != "" {
		entry[modelsconfig.OverrideCapField] = field
	}
	if role := limit.GetSystemRole(); role != "" {
		entry[modelsconfig.OverrideSystemRole] = role
	}
	if names := limit.GetUnsupportedParams(); len(names) > 0 {
		entry[modelsconfig.OverrideUnsupported] = slices.Clone(names)
	}
	if len(entry) == 0 {
		return nil
	}
	return entry
}

// Sets the limits and abilities of a model of a provider, or of every model of it, each typed field checked on the way in. A limit that
// sets nothing removes the entry
func (s *service) SetLimit(ctx context.Context, request *providerv1.SetLimitRequest) (*providerv1.SetLimitResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	limit := request.GetLimit()
	instance, err := s.instance(ctx, request.GetProfile(), limit.GetProvider())
	if err != nil {
		return nil, err
	}
	model := strings.TrimSpace(limit.GetModel())
	if model != "" {
		if err := s.checkModel(ctx, cfg, instance, model); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
	}
	if limit.GetContextWindow() < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "The context window can't be less than 0.")
	}
	entry := entryOf(limit)
	for _, field := range slices.Sorted(maps.Keys(entry)) {
		if err := checkField(field, entry[field]); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
	}
	if err := keepLimit(cfg, instance.ID, model, entry); err != nil {
		return nil, refusal(err)
	}
	shown := limitOf(entryOf(limit))
	shown.Provider, shown.Model, shown.ProviderTitle = instance.ID, model, instance.Label()
	return &providerv1.SetLimitResponse{Limit: shown}, nil
}

func (s *service) RemoveLimit(ctx context.Context, request *providerv1.RemoveLimitRequest) (*providerv1.RemoveLimitResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	instance, err := s.instance(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	if err := keepLimit(cfg, instance.ID, strings.TrimSpace(request.GetModel()), nil); err != nil {
		return nil, refusal(err)
	}
	return &providerv1.RemoveLimitResponse{}, nil
}

// Keeps the entry of the overrides of a model of a provider, the one for every model of it for no model, nil taking it away, after which
// a provider with no entry left keeps none. The model is one name whatever it holds, as many models are named with a dot. A field the
// entry sets as a limit shows it, which the limit leaves as it is, is kept as the user wrote it, references among them, as is a field
// no limit sets
func keepLimit(cfg *config.Config, provider, model string, entry map[string]any) error {
	name := cmp.Or(model, modelsconfig.EveryModel)
	if entry != nil {
		held, _ := cfg.Written(modelsconfig.Overrides + "." + provider).(map[string]any)
		if before, _ := held[name].(map[string]any); before != nil {
			shown := entryOf(limitOf(before))
			for field, value := range before {
				if !slices.Contains(overrideFields, field) || reflect.DeepEqual(shown[field], entry[field]) {
					entry[field] = value
				}
			}
		}
		return cfg.SetNamed(modelsconfig.Overrides, entry, provider, name)
	}
	if err := cfg.SetNamed(modelsconfig.Overrides, nil, provider, name); err != nil {
		return err
	}
	if left, _ := cfg.Stored(modelsconfig.Overrides + "." + provider).(map[string]any); len(left) == 0 {
		return cfg.Set(modelsconfig.Overrides+"."+provider, nil)
	}
	return nil
}

// Whether the overrides keep an entry of the model of the provider
func limited(cfg *config.Config, provider, model string) bool {
	kept, _ := cfg.Stored(modelsconfig.Overrides + "." + provider).(map[string]any)
	return kept[model] != nil
}
