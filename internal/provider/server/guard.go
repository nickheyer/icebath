package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/models"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	providertarget "github.com/lotekrelay/icebath/v2/internal/provider/target"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// guard registers config guards for provider settings and model override settings.
func (s *service) guard() {
	s.config.Guard(providerconfig.Key, config.Guard{Check: s.checkProvider, Noted: s.writeProvider, Rename: s.renameProvider})
	s.config.Guard(modelsconfig.Overrides, config.Guard{Check: s.checkLimits, Write: s.writeLimits, Rename: s.renameLimits})
}

// place splits a providers.* config key into its structural components.
type place struct {
	provider, setting, account, field string
	// Remaining key segments after the setting or account field (e.g., model IDs).
	rest []string
}

func placed(key string) place {
	parts := strings.Split(key, ".")[1:]
	var at place
	if len(parts) > 0 {
		at.provider = parts[0]
	}
	if len(parts) > 1 {
		at.setting = parts[1]
	}
	if at.setting == providerconfig.Accounts && len(parts) > 2 {
		at.account = parts[2]
		if len(parts) > 3 {
			at.field, at.rest = parts[3], parts[4:]
		}
		return at
	}
	if len(parts) > 2 {
		at.rest = parts[2:]
	}
	return at
}

// writeProvider routes provider config writes through provider service validation and side-effect handlers.
func (s *service) writeProvider(cfg *config.Config, key string, value any) (string, bool, error) {
	ctx := context.Background()
	at := placed(key)
	if at.provider == "" {
		if value != nil {
			return "", false, errors.New("Add providers one at a time with /providers add <kind> [address].")
		}
		for _, instance := range s.providers.Every(cfg) {
			if _, err := s.remove(ctx, cfg, instance.ID); err != nil {
				return "", true, err
			}
		}
		return "", true, nil
	}
	instance, ok := s.providers.Instance(cfg, at.provider)
	if !ok || instance.ID != at.provider {
		return "", false, fmt.Errorf("Profile has no provider named %s.", at.provider)
	}
	text, _ := value.(string)
	switch {
	case at.setting == "":
		if value != nil {
			return "", false, errors.New("A provider cannot be written as a single value. Add it with /providers add <kind> [address].")
		}
		_, err := s.remove(ctx, cfg, instance.ID)
		return "", true, err
	case at.setting == providerconfig.Accounts && at.account == "":
		if value != nil {
			return "", false, fmt.Errorf("Add accounts with /providers connect %s key <key>, or sign in from your icebath client.", instance.ID)
		}
		for _, name := range instance.Accounts {
			if _, err := s.providers.RemoveAccount(ctx, cfg, instance.ID, name); err != nil {
				return "", true, err
			}
		}
		return "", true, nil
	case at.account != "":
		done, err := s.writeAccount(ctx, cfg, instance, at, value)
		return "", done, err
	case len(at.rest) > 0:
		if at.setting != providerconfig.ModelTimeouts {
			return "", false, nil
		}
		// A key contains a model and optionally one timeout field; extra segments indicate a dotted model name.
		if len(at.rest) > 2 || len(at.rest) == 2 && !slices.Contains(timeoutFields, at.rest[1]) {
			return "", false, fmt.Errorf("%s Set that model's timeouts with /providers timeouts %s <model> <seconds> [<idle seconds>].",
				dottedModel, instance.ID)
		}
		if value != nil && !timed(cfg, instance, at.rest[0]) {
			return "", false, s.checkModel(ctx, cfg, instance, at.rest[0])
		}
		return "", false, nil
	}
	switch at.setting {
	case providerconfig.Type:
		return "", false, fmt.Errorf("The kind for %s cannot change. Add a new provider with the desired kind instead.", instance.Label())
	case providerconfig.Title:
		_, err := s.providers.Rename(ctx, cfg, instance.ID, text)
		return "", true, err
	case providerconfig.BaseURL:
		_, err := s.providers.SetAddress(ctx, cfg, instance.ID, text, nil)
		if moved, ok := errors.AsType[*provider.Moved](err); ok {
			return "", true, errors.New(strings.TrimSuffix(moved.Error(), " Enter the API key for the new address to save this change.") +
				" Change it with /providers address " + instance.ID + " " + text + " <key> to give the key for the new address.")
		}
		return "", true, err
	case providerconfig.DefaultModel:
		return "", true, s.setDefaultModel(ctx, cfg, instance, text)
	case providerconfig.Models:
		return "", true, s.setModels(ctx, cfg, instance, value)
	case providerconfig.Account:
		return "", true, s.providers.UseAccount(cfg, instance.ID, text)
	case providerconfig.Ignored:
		return "", true, s.setIgnored(cfg, instance, value)
	case providerconfig.Enabled:
		on, switched := toggled(cfg, key, value)
		if !switched {
			break
		}
		if err := s.providers.SetEnabled(cfg, instance.ID, on); err != nil || on {
			return "", true, err
		}
		return s.offNote(cfg, instance), true, nil
	case providerconfig.ModelTimeouts:
		table, _ := value.(map[string]any)
		for _, model := range slices.Sorted(maps.Keys(table)) {
			if !timed(cfg, instance, model) {
				if err := s.checkModel(ctx, cfg, instance, model); err != nil {
					return "", false, err
				}
			}
		}
	}
	return "", false, s.checkProvider(cfg, key, value)
}

// toggled returns the boolean state and whether value is a literal boolean or nil default.
// Variable references return false so the generic config writer preserves them verbatim.
func toggled(cfg *config.Config, key string, value any) (bool, bool) {
	_, setting, known := cfg.Setting(key)
	if value == nil {
		on, _ := setting.Default.(bool)
		return on, known
	}
	if text, ok := value.(string); ok && config.Referencing(text) {
		return false, false
	}
	taken, set, _ := setting.Taken(value)
	on, ok := taken.(bool)
	return on, known && set && ok
}

// renameProvider handles key renames under providers.*, propagating provider and account renames across settings.
func (s *service) renameProvider(cfg *config.Config, key, to string) (bool, error) {
	ctx := context.Background()
	at := placed(key)
	if at.provider == "" {
		return false, nil
	}
	instance, ok := s.providers.Instance(cfg, at.provider)
	if !ok || instance.ID != at.provider {
		return false, fmt.Errorf("Profile has no provider named %s.", at.provider)
	}
	fixed := fmt.Errorf("%s has a fixed name. Rename a provider, account, or list entry instead.", key)
	switch {
	case at.setting == "":
		return true, s.providers.Rekey(ctx, cfg, instance.ID, to)
	case at.setting == providerconfig.Accounts && at.account == "":
		return false, fixed
	case at.setting == providerconfig.Accounts && at.field == "":
		return true, s.providers.RekeyAccount(ctx, cfg, instance.ID, at.account, to)
	case at.account != "" && len(at.rest) == 1:
		return false, nil
	case at.account != "":
		return false, fixed
	case at.setting == providerconfig.ModelTimeouts && len(at.rest) == 1:
		// Validate model timeouts under the new model name.
		if !timed(cfg, instance, to) {
			if err := s.checkModel(ctx, cfg, instance, to); err != nil {
				return false, err
			}
		}
		return false, nil
	case at.setting == providerconfig.ModelTimeouts && len(at.rest) > 1 && (len(at.rest) > 2 || !slices.Contains(timeoutFields, at.rest[1])):
		return false, fmt.Errorf("%s Set the timeouts under the new name with /providers timeouts %s <model> <seconds> [<idle seconds>], "+
			"then clear the old ones with /providers timeouts %s <old model> off.", dottedModel, instance.ID, instance.ID)
	case len(at.rest) == 1:
		return false, nil
	}
	return false, fixed
}

// Allowed fields under per-model timeout entries.
var timeoutFields = []string{providerconfig.ModelRequestTimeout, providerconfig.ModelStaleTimeout}

// Error shown when a dotted model name cannot be addressed as a flat config path.
const dottedModel = "A model name containing dots cannot be used in a config key because keys are split on dots."

// timed reports whether instance already has a model_timeouts entry for model.
func timed(cfg *config.Config, instance provider.Instance, model string) bool {
	kept, _ := cfg.Stored(providerconfig.Key + "." + instance.ID + "." + providerconfig.ModelTimeouts).(map[string]any)
	return kept[model] != nil
}

// writeAccount handles writes to an account's settings or removes the account when cleared.
func (s *service) writeAccount(ctx context.Context, cfg *config.Config, instance provider.Instance, at place, value any) (bool, error) {
	if !slices.Contains(instance.Accounts, at.account) {
		return false, fmt.Errorf("%s has no account named %s.", instance.Label(), at.account)
	}
	text, _ := value.(string)
	switch {
	case at.field == "" && value == nil:
		_, err := s.providers.RemoveAccount(ctx, cfg, instance.ID, at.account)
		return true, err
	case at.field == "":
		return false, fmt.Errorf("Update accounts one field at a time, or connect them again with /providers connect %s.", instance.ID)
	case len(at.rest) > 0:
		return false, nil
	}
	switch at.field {
	case providerconfig.Title:
		_, err := s.providers.RenameAccount(ctx, cfg, instance.ID, at.account, text)
		return true, err
	case providerconfig.APIKeyField, providerconfig.KeyEnv, providerconfig.KeyCmd:
		if strings.TrimSpace(text) == "" {
			if !credentials.Of(instance, at.account).Holds(at.field) {
				return false, fmt.Errorf("Account %s has no other credential, so it was not cleared. Remove the account instead.",
					instance.AccountTitle(at.account))
			}
			return false, nil
		}
		_, err := s.providers.Connect(cfg, instance.ID, at.account, "", "", map[string]any{at.field: text})
		return true, err
	case providerconfig.InRotation:
		on, _ := value.(bool)
		return true, s.providers.SetTurns(cfg, instance.ID, at.account, on)
	case providerconfig.Priority:
		n, _ := config.Whole(value)
		_, err := s.providers.MoveAccount(cfg, instance.ID, at.account, n)
		return true, err
	}
	return false, s.checkProvider(cfg, providerconfig.Key+"."+instance.ID+"."+providerconfig.Accounts+"."+at.account+"."+at.field, value)
}

// setIgnored syncs the provider's excluded external sources to match the given list.
func (s *service) setIgnored(cfg *config.Config, instance provider.Instance, value any) error {
	var wanted []string
	switch typed := value.(type) {
	case nil:
	case []string:
		wanted = typed
	case []any:
		for _, item := range typed {
			if text, ok := item.(string); ok {
				wanted = append(wanted, text)
			}
		}
	default:
		return errors.New("Excluded credential sources must be a list of environment variable and program names.")
	}
	// Compare against written values so variable references remain intact.
	have := cast.ToStringSlice(instance.Settings.Written(providerconfig.Ignored))
	for _, source := range have {
		if !slices.Contains(wanted, source) {
			if _, err := s.providers.SetOutside(cfg, instance.ID, source, true); err != nil {
				return err
			}
		}
	}
	for _, source := range wanted {
		if !slices.Contains(have, source) {
			if _, err := s.providers.SetOutside(cfg, instance.ID, source, false); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkProvider validates provider and account setting values without querying the provider.
func (s *service) checkProvider(cfg *config.Config, key string, value any) error {
	at := placed(key)
	instance, ok := s.providers.Instance(cfg, at.provider)
	if at.provider == "" || at.setting == "" || !ok || instance.ID != at.provider || len(at.rest) > 0 {
		return nil
	}
	text, _ := value.(string)
	text = strings.TrimSpace(text)
	if at.account != "" {
		if at.field == providerconfig.KeyEnv && text != "" && !config.EnvName(text) {
			return fmt.Errorf("%s is not a valid environment variable name (must start with a letter and contain only letters, digits, and underscores).", text)
		}
		return nil
	}
	switch {
	case at.setting == providerconfig.Account && text == providerconfig.Rotation:
		if !slices.ContainsFunc(instance.Accounts, func(name string) bool { return instance.AccountFields(name).GetBool(providerconfig.InRotation) }) {
			return fmt.Errorf("No %s account is in rotation yet. Enable rotation on an account first.", instance.Label())
		}
	case at.setting == providerconfig.Account && text != "" && !slices.Contains([]string{providerconfig.Sequential, providerconfig.RoundRobin,
		providerconfig.Random}, text) && !slices.Contains(instance.Accounts, text):
		return fmt.Errorf("%s has no account named %s.", instance.Label(), text)
	case at.setting == providerconfig.BaseURL && text != "":
		return provider.WrittenAddress(cfg, text)
	}
	return nil
}

// checkModel validates a model against the provider's model list, preserving ${VAR} references in errors.
func (s *service) checkModel(ctx context.Context, cfg *config.Config, instance provider.Instance, model string) error {
	_, err := s.listedModel(ctx, cfg, instance, model)
	return err
}

// listedModel validates a model against the provider's model list and returns the ID to store: the provider's listed ID when the model
// matched it only by case, a leading provider name, or a single vendor prefix, and the model as written otherwise, so ${VAR} references
// are kept.
func (s *service) listedModel(ctx context.Context, cfg *config.Config, instance provider.Instance, model string) (string, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		return "", errors.New("Specify a model.")
	}
	read, _ := cfg.Expanded(model).(string)
	if read = strings.TrimSpace(read); read == "" {
		return "", fmt.Errorf("Model %s expands to an empty string because the referenced variable is empty.", model)
	}
	if _, err := s.credentials.View(instance, "", "", s.transports.Factories()); err != nil {
		return model, nil
	}
	// Querying the catalog sends a request, so build a full route.
	route, err := s.credentials.Route(ctx, instance, read, nil)
	if err != nil {
		return model, nil
	}
	verdict := s.models.Validate(ctx, cfg, route)
	if verdict.Accepted {
		if read == model && verdict.Model != "" {
			return verdict.Model, nil
		}
		return model, nil
	}
	message := verdict.Message
	if read != model {
		message = strings.ReplaceAll(message, "`"+strings.TrimSpace(route.Model)+"`", "`"+model+"`")
	}
	if unset := cfg.Unset(config.Setting{}, model); unset != "" {
		message += " " + unset
	}
	return "", errors.New(message)
}

// setDefaultModel validates and updates the provider's default model.
func (s *service) setDefaultModel(ctx context.Context, cfg *config.Config, instance provider.Instance, model string) error {
	if model = strings.TrimSpace(model); model == "" {
		return instance.Settings.Set(providerconfig.DefaultModel, nil)
	}
	listed, err := s.listedModel(ctx, cfg, instance, model)
	if err != nil {
		return err
	}
	return instance.Settings.Set(providerconfig.DefaultModel, listed)
}

// setModels validates and updates the provider's curated model list, keeping NoModels first if present.
func (s *service) setModels(ctx context.Context, cfg *config.Config, instance provider.Instance, value any) error {
	var models []string
	items, _ := value.([]any)
	if list, ok := value.([]string); ok {
		for _, item := range list {
			items = append(items, item)
		}
	}
	none := false
	for _, item := range items {
		model, _ := item.(string)
		if model = strings.TrimSpace(model); model == "" || slices.Contains(models, model) {
			continue
		}
		if model == providerconfig.NoModels {
			none = true
			continue
		}
		listed, err := s.listedModel(ctx, cfg, instance, model)
		if err != nil {
			return err
		}
		if !slices.Contains(models, listed) {
			models = append(models, listed)
		}
	}
	if none {
		models = append([]string{providerconfig.NoModels}, models...)
	}
	if len(models) == 0 {
		return instance.Settings.Set(providerconfig.Models, nil)
	}
	return instance.Settings.Set(providerconfig.Models, models)
}

// renameLimits validates and renames a model override entry in place.
func (s *service) renameLimits(cfg *config.Config, key, to string) (bool, error) {
	if len(strings.Split(key, ".")) < 3 {
		return false, fmt.Errorf("%s has a fixed name. Rename a provider or one of its models instead.", key)
	}
	if _, err := s.writeLimits(cfg, key[:strings.LastIndex(key, ".")+1]+to, cfg.Get(key)); err != nil {
		return false, err
	}
	return true, cfg.Move(key, to)
}

// writeLimits validates model override writes and verifies newly added models against the provider.
func (s *service) writeLimits(cfg *config.Config, key string, value any) (bool, error) {
	if err := s.checkLimits(cfg, key, value); err != nil {
		return false, err
	}
	parts := strings.Split(key, ".")[2:]
	models := map[string]any{}
	switch len(parts) {
	case 0:
		table, _ := value.(map[string]any)
		for name, inner := range table {
			for model := range asTable(inner) {
				models[name+"\x00"+model] = true
			}
		}
	case 1:
		for model := range asTable(value) {
			models[parts[0]+"\x00"+model] = true
		}
	case 2:
		if value != nil {
			models[parts[0]+"\x00"+parts[1]] = true
		}
	}
	for _, both := range slices.Sorted(maps.Keys(models)) {
		name, model, _ := strings.Cut(both, "\x00")
		if model == modelsconfig.EveryModel || limited(cfg, name, model) {
			continue
		}
		instance, _ := s.providers.Instance(cfg, name)
		if err := s.checkModel(context.Background(), cfg, instance, model); err != nil {
			return false, err
		}
	}
	return false, nil
}

func asTable(value any) map[string]any {
	table, _ := value.(map[string]any)
	return table
}

// checkLimits validates the structure and field values of models.overrides entries.
func (s *service) checkLimits(cfg *config.Config, key string, value any) error {
	parts := strings.Split(key, ".")[2:]
	switch len(parts) {
	case 0:
		if value == nil {
			return nil
		}
		table, ok := value.(map[string]any)
		if !ok {
			return errors.New("Limits and abilities must be configured per provider and model.")
		}
		for _, name := range slices.Sorted(maps.Keys(table)) {
			if err := s.checkLimits(cfg, modelsconfig.Overrides+"."+name, table[name]); err != nil {
				return err
			}
		}
		return nil
	case 1:
		if instance, ok := s.providers.Instance(cfg, parts[0]); !ok || instance.ID != parts[0] {
			return fmt.Errorf("Profile has no provider named %s, so no limits can be set for it.", parts[0])
		}
		if value == nil {
			return nil
		}
		table, ok := value.(map[string]any)
		if !ok {
			return fmt.Errorf("Limits and abilities for %s must be configured per model.", parts[0])
		}
		for _, model := range slices.Sorted(maps.Keys(table)) {
			if err := checkEntry(model, table[model]); err != nil {
				return err
			}
		}
		return nil
	case 2:
		if err := s.checkLimits(cfg, modelsconfig.Overrides+"."+parts[0], nil); err != nil {
			return err
		}
		if value == nil {
			return nil
		}
		return checkEntry(parts[1], value)
	}
	if err := s.checkLimits(cfg, modelsconfig.Overrides+"."+parts[0], nil); err != nil {
		return err
	}
	// More than 3 segments or an unknown field name indicates a dotted model name.
	whole := fmt.Sprintf("%s Set limits for this model with /providers limits %s <model> <field>=<value>.", dottedModel, parts[0])
	switch {
	case len(parts) > 3:
		return errors.New(whole)
	case !slices.Contains(overrideFields, parts[2]):
		return fmt.Errorf("%s is not a valid limit field. Valid fields: %s. %s", parts[2], strings.Join(overrideFields, ", "), whole)
	}
	return checkField(parts[2], value)
}

// checkEntry validates all fields of a model override entry.
func checkEntry(model string, value any) error {
	entry, ok := value.(map[string]any)
	if !ok {
		return fmt.Errorf("Limits for %s must be a map of fields: %s.", model, strings.Join(overrideFields, ", "))
	}
	for _, field := range slices.Sorted(maps.Keys(entry)) {
		if err := checkField(field, entry[field]); err != nil {
			return err
		}
	}
	return nil
}

// Valid fields in a model override entry.
var overrideFields = []string{modelsconfig.OverrideContext, modelsconfig.OverrideTools, modelsconfig.OverrideVision, modelsconfig.OverrideReasoning,
	modelsconfig.OverrideCaching, modelsconfig.OverrideAnswer, modelsconfig.OverrideDeveloper, modelsconfig.OverrideStopCut,
	modelsconfig.OverrideCapField, modelsconfig.OverrideSystemRole, modelsconfig.OverrideCacheKey, modelsconfig.OverrideStreamUsage,
	modelsconfig.OverrideUnsupported}

// checkField validates a single field value in a model override entry.
func checkField(field string, value any) error {
	if value == nil {
		return nil
	}
	switch field {
	case modelsconfig.OverrideContext:
		if n, ok := config.Whole(value); !ok || n < 0 {
			return errors.New("Context window must be a non-negative integer.")
		}
	case modelsconfig.OverrideTools, modelsconfig.OverrideVision, modelsconfig.OverrideReasoning:
		if _, ok := models.Flag(value); !ok {
			return fmt.Errorf("%s must be true or false.", field)
		}
	case modelsconfig.OverrideCaching, modelsconfig.OverrideAnswer, modelsconfig.OverrideDeveloper, modelsconfig.OverrideStopCut,
		modelsconfig.OverrideCacheKey, modelsconfig.OverrideStreamUsage:
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("%s must be true or false.", field)
		}
	case modelsconfig.OverrideCapField:
		if text, _ := value.(string); text != modelsconfig.CapTokens && text != modelsconfig.CapCompletion {
			return fmt.Errorf("%s must be %s or %s.", field, modelsconfig.CapTokens, modelsconfig.CapCompletion)
		}
	case modelsconfig.OverrideSystemRole:
		if text, _ := value.(string); text != modelsconfig.RoleSystem && text != modelsconfig.RoleDeveloper {
			return fmt.Errorf("%s must be %s or %s.", field, modelsconfig.RoleSystem, modelsconfig.RoleDeveloper)
		}
	case modelsconfig.OverrideUnsupported:
		if _, ok := models.Params(value); !ok {
			return fmt.Errorf("%s must be a list of non-empty parameter names.", field)
		}
	default:
		return fmt.Errorf("%s is not a valid limit field. Valid fields: %s.", field, strings.Join(overrideFields, ", "))
	}
	return nil
}

// refusal maps config write errors (including locked keys) to Connect RPC errors.
func refusal(err error) error {
	if locked, ok := errors.AsType[*config.LockedError](err); ok {
		return connect.NewError(connect.CodePermissionDenied, locked.Refusal())
	}
	return connect.NewError(connect.CodeFailedPrecondition, err.Error())
}

// Shortcut fields holding or referencing the route API key.
var shortcutKeys = []string{providertarget.ShortcutKey, providertarget.ShortcutKeyEnv}

// Rerouted computes the config writes and a masked notice when a model shortcut changes provider or base URL.
// Credentials and addresses bound to the previous route are cleared unless they still apply to the new route.
func Rerouted(cfg *config.Config, providers *provider.Registry, table, key string, value any) (map[string]any, string) {
	writes := map[string]any{key: value}
	r := rerouting{cfg: cfg, providers: providers}
	rest := strings.TrimPrefix(strings.TrimPrefix(key, table), ".")
	name, field, single := strings.Cut(rest, ".")
	switch {
	case rest == "":
		entries, ok := value.(map[string]any)
		if !ok {
			return writes, ""
		}
		held, _ := cfg.Stored(table).(map[string]any)
		out := maps.Clone(entries)
		var notes []string
		for _, entry := range slices.Sorted(maps.Keys(entries)) {
			old, had := held[entry].(map[string]any)
			next, ok := entries[entry].(map[string]any)
			if !had || !ok {
				continue
			}
			kept, note := r.carried(table+"."+entry, old, next)
			out[entry] = kept
			if note != "" {
				notes = append(notes, note)
			}
		}
		writes[key] = out
		return writes, strings.Join(notes, " ")
	case !single:
		old, had := cfg.Stored(key).(map[string]any)
		next, ok := value.(map[string]any)
		if !had || !ok {
			return writes, ""
		}
		kept, note := r.carried(key, old, next)
		writes[key] = kept
		return writes, note
	}
	entry := table + "." + name
	old, _ := cfg.Stored(entry).(map[string]any)
	switch field {
	case providertarget.ShortcutProvider:
		return writes, r.reprovided(writes, entry, old, value)
	case providertarget.ShortcutBase:
		return writes, r.moved(writes, entry, old, value)
	}
	return writes, ""
}

// rerouting stores config and provider state for shortcut route-change checks.
type rerouting struct {
	cfg       *config.Config
	providers *provider.Registry
}

// text expands variable references and trims a shortcut field value.
func (r rerouting) text(value any) string {
	return strings.TrimSpace(cast.ToString(r.cfg.Expanded(value)))
}

// id normalizes a shortcut's provider ID, treating "auto" as empty.
func (r rerouting) id(value any) string {
	if id := strings.ToLower(r.text(value)); id != "auto" {
		return id
	}
	return ""
}

// route returns the normalized provider ID and base address for a shortcut entry.
func (r rerouting) route(entry map[string]any) (string, string) {
	return r.id(entry[providertarget.ShortcutProvider]), provider.RouteAddress(r.text(entry[providertarget.ShortcutBase]))
}

// own reports whether id (or the default custom provider when id is empty) accepts custom user addresses.
func (r rerouting) own(id string) bool {
	if id != "" {
		instance, ok := r.providers.Instance(r.cfg, id)
		return ok && instance.Own
	}
	return slices.ContainsFunc(r.providers.Instances(r.cfg), func(instance provider.Instance) bool { return instance.Own && instance.Known })
}

// drop clears non-empty fields from writes and returns masked descriptions for the notice.
func (r rerouting) drop(writes map[string]any, entry string, old map[string]any, fields ...string) []string {
	var said []string
	for _, field := range fields {
		if !filled(old[field]) {
			continue
		}
		writes[entry+"."+field] = nil
		said = append(said, entry+"."+field+" ("+masked(field, old[field])+")")
	}
	return said
}

// providerLabel returns the shortcut's provider label or a fallback for the active default provider.
func providerLabel(entry any) string {
	return cmp.Or(strings.TrimSpace(cast.ToString(entry)), "the default provider")
}

// reprovided clears stale address and key fields when a shortcut switches providers.
func (r rerouting) reprovided(writes map[string]any, entry string, old map[string]any, value any) string {
	was, now := r.id(old[providertarget.ShortcutProvider]), r.id(value)
	if was == now {
		return ""
	}
	before, after := providerLabel(old[providertarget.ShortcutProvider]), providerLabel(value)
	address := r.text(old[providertarget.ShortcutBase])
	var cleared []string
	unknown, left := false, address != ""
	if address != "" {
		switch owned, known := r.providers.Owns(r.cfg, now, address); {
		case owned:
		case !known:
			unknown = true
		default:
			cleared, left = r.drop(writes, entry, old, providertarget.ShortcutBase), false
		}
	}
	if !unknown && !left {
		fields := shortcutKeys
		if len(cleared) == 0 && was == "" {
			fields = []string{providertarget.ShortcutKeyEnv}
		}
		cleared = append(cleared, r.drop(writes, entry, old, fields...)...)
	}
	switch {
	case len(cleared) > 0:
		return "Cleared " + strs.And(cleared) + ": that route belonged to " + before + ", not " + after + ". The shortcut now uses the default address of " +
			after + ". Set an address again if you intended a custom server."
	case unknown:
		return "The address " + masked(providertarget.ShortcutBase, old[providertarget.ShortcutBase]) + " on " + entry + " was configured under " + before +
			" and still applies to " + after + ". If it is not a valid address for " + after + ", clear " + entry + "." +
			providertarget.ShortcutBase + "."
	}
	return ""
}

// moved clears shortcut key fields when changing base_url moves to a different origin.
func (r rerouting) moved(writes map[string]any, entry string, old map[string]any, value any) string {
	id, was := r.route(old)
	now := provider.RouteAddress(r.text(value))
	if was == now || r.own(id) && was != "" && now != "" && httpx.SameBaseOrigin(was, now) {
		return ""
	}
	cleared := r.drop(writes, entry, old, shortcutKeys...)
	if len(cleared) == 0 {
		return ""
	}
	place := func(address any) string {
		if filled(address) {
			return masked(providertarget.ShortcutBase, address)
		}
		return "the default address of " + providerLabel(old[providertarget.ShortcutProvider])
	}
	return "Cleared " + strs.And(cleared) + ": the key was configured for " + place(old[providertarget.ShortcutBase]) + ", not " + place(value) +
		". Set a key for the new address."
}

// carried strips stale addresses and unchanged key fields when a full shortcut entry moves to a new route.
func (r rerouting) carried(entry string, old, next map[string]any) (map[string]any, string) {
	wasID, was := r.route(old)
	nowID, now := r.route(next)
	if wasID == nowID && was == now {
		return next, ""
	}
	kept := maps.Clone(next)
	address := strings.TrimRight(r.text(next[providertarget.ShortcutBase]), "/")
	carried := address != "" && provider.RouteAddress(address) == was
	var cleared []string
	if carried && nowID != wasID {
		if owned, _ := r.providers.Owns(r.cfg, nowID, address); !owned {
			shown := masked(providertarget.ShortcutBase, next[providertarget.ShortcutBase])
			cleared = append(cleared, entry+"."+providertarget.ShortcutBase+" ("+shown+")")
			delete(kept, providertarget.ShortcutBase)
			carried = false
		}
	}
	if !carried && !(r.own(nowID) && httpx.SameBaseOrigin(was, address)) {
		fields := shortcutKeys
		if wasID == "" && was == "" {
			fields = []string{providertarget.ShortcutKeyEnv}
		}
		for _, field := range fields {
			value, there := kept[field]
			if !there || !reflect.DeepEqual(value, old[field]) && !reflect.DeepEqual(value, r.cfg.Expanded(old[field])) {
				continue
			}
			delete(kept, field)
			if filled(value) {
				cleared = append(cleared, entry+"."+field+" ("+masked(field, value)+")")
			}
		}
	}
	if len(cleared) == 0 {
		return kept, ""
	}
	return kept, "Cleared " + strs.And(cleared) + " from the previous route."
}

// filled reports whether a shortcut field contains a non-empty value.
func filled(value any) bool {
	if text, ok := value.(string); ok {
		return strings.TrimSpace(text) != ""
	}
	return value != nil
}

// masked redacts credentials and URL userinfo/query parameters for notice messages while keeping variable references readable.
func masked(field string, value any) string {
	text := strings.TrimSpace(cast.ToString(value))
	switch {
	case field == providertarget.ShortcutBase:
		return redact.LogURLs(text, false)
	case field == providertarget.ShortcutKey && !config.Reference(text):
		return redact.Short(text)
	}
	return text
}
