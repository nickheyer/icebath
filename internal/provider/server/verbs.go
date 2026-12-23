package server

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/lotekrelay/icebath/v2/internal/models"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Verbs are the provider actions the /providers slash command takes. Each runs through the ProviderService handler, so a slash command
// does exactly what the RPC does, with the same checks and the same rollback.
type Verbs struct {
	service providerv1connect.ProviderServiceHandler
}

// NewVerbs returns the verbs that act through service, the handler Register returns.
func NewVerbs(service providerv1connect.ProviderServiceHandler) *Verbs {
	return &Verbs{service: service}
}

// plain returns err with the message of a Connect error alone, as a person reads it.
func plain(err error) error {
	if refused, ok := errors.AsType[*connect.Error](err); ok {
		return errors.New(refused.Message())
	}
	return err
}

// Add adds a provider of kind to profile, at address when the kind needs one, and says how to connect it when it is not ready.
func (v *Verbs) Add(ctx context.Context, profile, kind, address string) (string, error) {
	added, err := v.service.Add(ctx, &providerv1.AddRequest{Profile: profile, Spec: kind, BaseUrl: address})
	if err != nil {
		return "", plain(err)
	}
	made := added.GetProvider()
	said := "Added " + made.GetDisplayName() + " as " + made.GetName() + "."
	switch {
	case made.GetReady():
		return said + " It is ready to use.", nil
	case made.GetKeyed():
		return said + " Connect it with /providers connect " + made.GetName() + " key <key>, or sign in to it from your icebath client.", nil
	}
	return strings.TrimSpace(said + " " + made.GetWhy()), nil
}

// Connect connects an account to the provider named target, or to a new provider of the kind target names, with a key (way "key") or
// with the environment variable that holds it (way "env"). The key is checked with the provider, and nothing is kept when the provider
// refuses it.
func (v *Verbs) Connect(ctx context.Context, profile, target, way, value string) (string, error) {
	field := providerconfig.APIKeyField
	switch strings.ToLower(way) {
	case "key":
	case "env", "variable":
		field = providerconfig.KeyEnv
	default:
		return "", fmt.Errorf("Connect with key <key> or env <variable>, not %s.", strs.Typed(way))
	}
	encoded, err := yaml.Marshal(strings.TrimSpace(value))
	if err != nil {
		return "", plain(err)
	}
	request := &providerv1.ConnectRequest{Profile: profile, Fields: map[string]string{field: strings.TrimSpace(string(encoded))}}
	listed, err := v.service.List(ctx, &providerv1.ListRequest{Profile: profile})
	if err != nil {
		return "", plain(err)
	}
	if slices.ContainsFunc(listed.GetProviders(), func(entry *providerv1.Provider) bool { return entry.GetName() == target }) {
		request.Provider = target
	} else {
		request.Spec = target
	}
	connected, err := v.service.Connect(ctx, request)
	if err != nil {
		return "", plain(err)
	}
	title, label := connected.GetAccount().GetTitle(), connected.GetProvider().GetDisplayName()
	if connected.GetAdded() {
		return "Added " + label + " as " + connected.GetProvider().GetName() + " and connected account " + title + ".", nil
	}
	return "Connected account " + title + " to " + label + ".", nil
}

// Address moves the provider named name to address, with key as the API key for the new address when one is given.
func (v *Verbs) Address(ctx context.Context, profile, name, address string, key *string) (string, error) {
	set, err := v.service.SetAddress(ctx, &providerv1.SetAddressRequest{Profile: profile, Provider: name, Address: address, Key: key})
	if err != nil {
		return "", plain(err)
	}
	if set.GetNeedsKey() {
		return "Moving " + name + " from " + set.GetFrom() + " to " + set.GetTo() + " needs the API key for the new address. Send /providers " +
			"address " + name + " " + address + " <key>.", nil
	}
	return set.GetSaid(), nil
}

// Enable turns the provider named name on for requests and model discovery, or off when on is false.
func (v *Verbs) Enable(ctx context.Context, profile, name string, on bool) (string, error) {
	set, err := v.service.SetEnabled(ctx, &providerv1.SetEnabledRequest{Profile: profile, Provider: name, On: on})
	if err != nil {
		return "", plain(err)
	}
	return set.GetSaid(), nil
}

// Timeouts sets how long a request to model of the provider named name may take, and how long its stream may stay silent, in seconds.
// Zero idle seconds keep the provider's idle timeout.
func (v *Verbs) Timeouts(ctx context.Context, profile, name, model string, seconds, idle float64) (string, error) {
	if _, err := v.service.SetModelTimeouts(ctx, &providerv1.SetModelTimeoutsRequest{Profile: profile, Provider: name, Model: model,
		Timeout: &providerv1.ModelTimeout{TimeoutSeconds: seconds, StaleTimeoutSeconds: idle}}); err != nil {
		return "", plain(err)
	}
	said := "Requests to " + model + " on " + name + " may take " + secondsOf(seconds) + "."
	if idle > 0 {
		said = strings.TrimSuffix(said, ".") + ", and their streams may stay silent for " + secondsOf(idle) + "."
	}
	return said, nil
}

// ClearTimeouts removes the timeouts of model on the provider named name, so the provider's own apply again.
func (v *Verbs) ClearTimeouts(ctx context.Context, profile, name, model string) (string, error) {
	if _, err := v.service.RemoveModelTimeouts(ctx, &providerv1.RemoveModelTimeoutsRequest{Profile: profile, Provider: name,
		Model: model}); err != nil {
		return "", plain(err)
	}
	return "Requests to " + model + " on " + name + " use the provider's timeouts again.", nil
}

// secondsOf writes a number of seconds for a sentence.
func secondsOf(n float64) string {
	if n == math.Trunc(n) {
		return strs.Count(int(n), "second")
	}
	return strconv.FormatFloat(n, 'f', -1, 64) + " seconds"
}

// Limits changes the limit and ability overrides of model on the provider named name, or of the whole provider when model is empty,
// field by field. A field takes "auto" to read it from the provider again. Fields not named keep what they hold.
func (v *Verbs) Limits(ctx context.Context, profile, name, model string, changes map[string]string) (string, error) {
	listed, err := v.service.Limits(ctx, &providerv1.LimitsRequest{Profile: profile})
	if err != nil {
		return "", plain(err)
	}
	limit := &providerv1.Limit{Provider: name, Model: model}
	for _, have := range listed.GetLimits() {
		if have.GetProvider() == name && have.GetModel() == model {
			limit = have
			break
		}
	}
	if len(changes) == 0 {
		return "", fmt.Errorf("Name a field to change, such as tools=on. Fields: %s.", strings.Join(limitNames(), ", "))
	}
	for asked := range changes {
		if !slices.ContainsFunc(models.OverrideFields(), func(field models.OverrideField) bool { return field.Name == asked || field.Key == asked }) {
			return "", fmt.Errorf("%s is not a limit field. Fields: %s.", strs.Typed(asked), strings.Join(limitNames(), ", "))
		}
	}
	var named []string
	for _, field := range models.OverrideFields() {
		value, ok := changes[field.Name]
		if !ok {
			value, ok = changes[field.Key]
		}
		if !ok {
			continue
		}
		if err := setLimitField(limit, field, value); err != nil {
			return "", plain(err)
		}
		named = append(named, field.Title)
	}
	if _, err := v.service.SetLimit(ctx, &providerv1.SetLimitRequest{Profile: profile, Limit: limit}); err != nil {
		return "", plain(err)
	}
	of := name
	if model != "" {
		of = model + " on " + name
	}
	return "Changed " + strs.And(named) + " for " + of + ".", nil
}

// ClearLimits removes every override of model on the provider named name, or of the whole provider when model is empty.
func (v *Verbs) ClearLimits(ctx context.Context, profile, name, model string) (string, error) {
	if _, err := v.service.RemoveLimit(ctx, &providerv1.RemoveLimitRequest{Profile: profile, Provider: name, Model: model}); err != nil {
		return "", plain(err)
	}
	if model == "" {
		return "Every model of " + name + " reads its limits and abilities from the provider again.", nil
	}
	return model + " on " + name + " reads its limits and abilities from the provider again.", nil
}

// limitNames lists the names of the override fields.
func limitNames() []string {
	var names []string
	for _, field := range models.OverrideFields() {
		names = append(names, field.Name)
	}
	return names
}

// setLimitField sets the field of limit to the typed value: "auto" clears it, so the provider decides again.
func setLimitField(limit *providerv1.Limit, field models.OverrideField, value string) error {
	message := limit.ProtoReflect()
	described := message.Descriptor().Fields().ByName(protoreflect.Name(field.Name))
	if described == nil {
		return fmt.Errorf("%s is not a limit field.", field.Name)
	}
	value = strings.TrimSpace(value)
	if strings.EqualFold(value, "auto") {
		message.Clear(described)
		return nil
	}
	switch field.Kind {
	case models.OverrideToggle:
		on, ok := toggle(value)
		if !ok {
			return fmt.Errorf("%s takes on, off or auto, not %s.", field.Name, strs.Typed(value))
		}
		message.Set(described, protoreflect.ValueOfBool(on))
	case models.OverrideTokens:
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil || n < 0 {
			return fmt.Errorf("%s takes a number of tokens or auto, not %s.", field.Name, strs.Typed(value))
		}
		message.Set(described, protoreflect.ValueOfInt64(n))
	case models.OverrideText:
		if !slices.Contains(field.Choices, value) {
			return fmt.Errorf("%s takes %s or auto, not %s.", field.Name, strings.Join(field.Choices, ", "), strs.Typed(value))
		}
		message.Set(described, protoreflect.ValueOfString(value))
	case models.OverrideList:
		list := message.NewField(described).List()
		for _, name := range strings.Split(value, ",") {
			if name = strings.TrimSpace(name); name != "" && !strings.EqualFold(name, "none") {
				list.Append(protoreflect.ValueOfString(name))
			}
		}
		message.Set(described, protoreflect.ValueOfList(list))
	}
	return nil
}

// toggle reads on or off.
func toggle(value string) (bool, bool) {
	switch strings.ToLower(value) {
	case "on", "true", "yes":
		return true, true
	case "off", "false", "no":
		return false, true
	}
	return false, false
}
