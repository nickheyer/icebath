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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/models"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	providertarget "github.com/nickheyer/icebath/v2/internal/provider/target"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Takes every write a user asks for of a provider's settings and of the model list's settings that name providers, so that the page,
// the command line and the settings service end in the same function and none stores what another would refuse
func (s *service) guard() {
	s.config.Guard(providerconfig.Key, config.Guard{Check: s.checkProvider, Noted: s.writeProvider, Rename: s.renameProvider})
	s.config.Guard(modelsconfig.Overrides, config.Guard{Check: s.checkLimits, Write: s.writeLimits, Rename: s.renameLimits})
}

// Parts of a key below providers: the provider, the setting, and for a field of an account the account and the field
type place struct {
	provider, setting, account, field string
	// Parts past the setting or the field, such as the model of a table of models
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

// Makes a write of a provider's settings through the one function of what it changes: removing or renaming the provider or an account,
// its address, its models, the account it uses, an account's key or variable, taking turns, its place, the places its credential is left
// out of, and turning it on or off. What no function owns is checked, then left to the generic write. Turning a provider off says which
// settings still pick it
func (s *service) writeProvider(cfg *config.Config, key string, value any) (string, bool, error) {
	ctx := context.Background()
	at := placed(key)
	if at.provider == "" {
		if value != nil {
			return "", false, errors.New("Providers are added one at a time, in /providers.")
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
		return "", false, fmt.Errorf("The profile has no provider named %s.", at.provider)
	}
	text, _ := value.(string)
	switch {
	case at.setting == "":
		if value != nil {
			return "", false, errors.New("Add providers in /providers. A provider can't be written as one value.")
		}
		_, err := s.remove(ctx, cfg, instance.ID)
		return "", true, err
	case at.setting == providerconfig.Accounts && at.account == "":
		if value != nil {
			return "", false, errors.New("An account is added in /providers, once the provider is connected.")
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
		// A key names a model and then at most one of the limits it takes, so more parts are the pieces of a name with dots in it
		if len(at.rest) > 2 || len(at.rest) == 2 && !slices.Contains(timeoutFields, at.rest[1]) {
			return "", false, fmt.Errorf("%s Set that model's timeouts in /providers, on the %s page under Advanced › Model timeouts.", dottedModel,
				instance.Label())
		}
		if value != nil && !timed(cfg, instance, at.rest[0]) {
			return "", false, s.checkModel(ctx, cfg, instance, at.rest[0])
		}
		return "", false, nil
	}
	switch at.setting {
	case providerconfig.Type:
		return "", false, fmt.Errorf("The kind for %s can't change. Add a provider with the other kind instead.", instance.Label())
	case providerconfig.Title:
		_, err := s.providers.Rename(ctx, cfg, instance.ID, text)
		return "", true, err
	case providerconfig.BaseURL:
		_, err := s.providers.SetAddress(ctx, cfg, instance.ID, text, nil)
		if moved, ok := errors.AsType[*provider.Moved](err); ok {
			return "", true, errors.New(strings.TrimSuffix(moved.Error(), " Enter the API key for the new address to save this change.") +
				" Change the address in /providers, which asks for the key for the new address.")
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

// Whether a write of a toggle under the key turns it on, nil putting its default back, and whether the write says it at all: false for a
// reference to a variable, kept as written by the generic write, and for a value the toggle can't take, which that write refuses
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

// Makes a rename a user asks for under providers through the one function of what it renames: a provider or one of its accounts kept
// under the key given in place, with every setting and everything else that named it carried over. An entry of a table of a provider or
// of an account, such as the time limits of a model, checked under its new name as a write of it is and left to the generic rename. The
// settings of a provider and the fields of an account keep the names icebath gives them
func (s *service) renameProvider(cfg *config.Config, key, to string) (bool, error) {
	ctx := context.Background()
	at := placed(key)
	if at.provider == "" {
		return false, nil
	}
	instance, ok := s.providers.Instance(cfg, at.provider)
	if !ok || instance.ID != at.provider {
		return false, fmt.Errorf("The profile has no provider named %s.", at.provider)
	}
	fixed := fmt.Errorf("%s has a fixed name. Rename the provider, an account or a list entry instead.", key)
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
		// A model's time limits under the new name are checked as a write of them is
		if !timed(cfg, instance, to) {
			if err := s.checkModel(ctx, cfg, instance, to); err != nil {
				return false, err
			}
		}
		return false, nil
	case at.setting == providerconfig.ModelTimeouts && len(at.rest) > 1 && (len(at.rest) > 2 || !slices.Contains(timeoutFields, at.rest[1])):
		return false, fmt.Errorf("%s Rename that model's timeouts in /providers, on the %s page under Advanced › Model timeouts.", dottedModel,
			instance.Label())
	case len(at.rest) == 1:
		return false, nil
	}
	return false, fixed
}

// Limits a model of a provider takes for itself, as its entry of the limits by model names them
var timeoutFields = []string{providerconfig.ModelRequestTimeout, providerconfig.ModelStaleTimeout}

// Refusal of a key that names a model with a dot in its name, which a key split on its dots can't say
const dottedModel = "A model name with a dot can't be used in a key because keys are split on dots."

// Whether the provider keeps time limits of its own for the model, the model one name whatever it holds
func timed(cfg *config.Config, instance provider.Instance, model string) bool {
	kept, _ := cfg.Stored(providerconfig.Key + "." + instance.ID + "." + providerconfig.ModelTimeouts).(map[string]any)
	return kept[model] != nil
}

// Makes a write of a field of an account through the one function of what it changes: its name, its key or variable, taking turns and its
// place. Removing it when the whole account is cleared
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
		return false, errors.New("An account is changed one field at a time, or connected again in Providers.")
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
				return false, fmt.Errorf("The account %s has no other sign-in, so it was not changed. Remove the account instead.",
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

// Turns the places the provider leaves its credential out of on and off one at a time, the one control of each, to the list given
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
		return errors.New("The places a provider leaves out are a list of variables and programs.")
	}
	// What the list holds is compared as written with what it is to hold, as a user writes the list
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

// Why a value kept under a provider's settings can't be used, without asking the provider anything: an account it uses that it does not
// have or taking turns with none that does, an address that is no address, a variable name that is none. A path is checked by the one rule
// of paths its setting declares, as it is saved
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
			return fmt.Errorf("%s is not a valid variable name. A variable name has only letters, digits and underscores, and starts with a letter.", text)
		}
		return nil
	}
	switch {
	case at.setting == providerconfig.Account && text == providerconfig.Rotation:
		if !slices.ContainsFunc(instance.Accounts, func(name string) bool { return instance.AccountFields(name).GetBool(providerconfig.InRotation) }) {
			return fmt.Errorf("No %s account is in rotation yet. Turn on Takes turns for the accounts to rotate.", instance.Label())
		}
	case at.setting == providerconfig.Account && text != "" && !slices.Contains([]string{providerconfig.Sequential, providerconfig.RoundRobin,
		providerconfig.Random}, text) && !slices.Contains(instance.Accounts, text):
		return fmt.Errorf("%s has no account named %s.", instance.Label(), text)
	case at.setting == providerconfig.BaseURL && text != "":
		return provider.WrittenAddress(cfg, text)
	}
	return nil
}

// Checks a model a setting of the provider names by the one check /model makes: refused when the provider's own list lacks it, taken when
// the list can't be read or the provider can't be asked yet, as a name typed on purpose. A model written with a reference is checked as it
// reads, and a refusal names it as it is written
func (s *service) checkModel(ctx context.Context, cfg *config.Config, instance provider.Instance, model string) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return errors.New("Give a model.")
	}
	read, _ := cfg.Expanded(model).(string)
	if read = strings.TrimSpace(read); read == "" {
		return fmt.Errorf("The model %s reads as nothing, as what it names is empty.", model)
	}
	if _, err := s.credentials.View(instance, "", "", s.transports.Factories()); err != nil {
		return nil
	}
	// Reading the provider's list asks it, so the check goes out as a request does
	route, err := s.credentials.Route(ctx, instance, read, nil)
	if err != nil {
		return nil
	}
	if verdict := s.models.Validate(ctx, cfg, route); !verdict.Accepted {
		message := verdict.Message
		if read != model {
			message = strings.ReplaceAll(message, "`"+strings.TrimSpace(route.Model)+"`", "`"+model+"`")
		}
		if unset := cfg.Unset(config.Setting{}, model); unset != "" {
			message += " " + unset
		}
		return errors.New(message)
	}
	return nil
}

// Default model of the provider, checked as /model checks one. Empty clears it, and the models host then takes one from the provider's
// list
func (s *service) setDefaultModel(ctx context.Context, cfg *config.Config, instance provider.Instance, model string) error {
	if model = strings.TrimSpace(model); model == "" {
		return instance.Settings.Set(providerconfig.DefaultModel, nil)
	}
	if err := s.checkModel(ctx, cfg, instance, model); err != nil {
		return err
	}
	return instance.Settings.Set(providerconfig.DefaultModel, model)
}

// Models of the provider the model list offers, each checked as /model checks one. None offers every model it lists. A list holding
// NoModels offers none and keeps the models after it for when the provider is listed again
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
		if err := s.checkModel(ctx, cfg, instance, model); err != nil {
			return err
		}
		models = append(models, model)
	}
	if none {
		models = append([]string{providerconfig.NoModels}, models...)
	}
	if len(models) == 0 {
		return instance.Settings.Set(providerconfig.Models, nil)
	}
	return instance.Settings.Set(providerconfig.Models, models)
}

// Checks a rename of limits and abilities as a write of the entry under its new name is checked, a model named that the provider lacks
// refused as /model refuses it, then makes it in place: the table itself keeps its name
func (s *service) renameLimits(cfg *config.Config, key, to string) (bool, error) {
	if len(strings.Split(key, ".")) < 3 {
		return false, fmt.Errorf("%s has a fixed name. Rename a provider or one of its models instead.", key)
	}
	if _, err := s.writeLimits(cfg, key[:strings.LastIndex(key, ".")+1]+to, cfg.Get(key)); err != nil {
		return false, err
	}
	return true, cfg.Move(key, to)
}

// Checks a write of the limits and abilities of models, then leaves it to the generic write: a model named that the provider lacks is
// refused as /model refuses it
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

// Why limits and abilities kept for models can't be used: a name that is no provider of the profile, an entry that is no table of the
// fields a limit sets, a field of the wrong kind
func (s *service) checkLimits(cfg *config.Config, key string, value any) error {
	parts := strings.Split(key, ".")[2:]
	switch len(parts) {
	case 0:
		if value == nil {
			return nil
		}
		table, ok := value.(map[string]any)
		if !ok {
			return errors.New("Limits and abilities are set for each provider and each of its models.")
		}
		for _, name := range slices.Sorted(maps.Keys(table)) {
			if err := s.checkLimits(cfg, modelsconfig.Overrides+"."+name, table[name]); err != nil {
				return err
			}
		}
		return nil
	case 1:
		if instance, ok := s.providers.Instance(cfg, parts[0]); !ok || instance.ID != parts[0] {
			return fmt.Errorf("The profile has no provider named %s, so no limits are kept for it.", parts[0])
		}
		if value == nil {
			return nil
		}
		table, ok := value.(map[string]any)
		if !ok {
			return fmt.Errorf("%s limits and abilities are set per model.", parts[0])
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
	// A key names a provider, a model and then at most one field of its limits, so more parts, or a part that is no field, are the pieces
	// of a name with dots in it
	whole := fmt.Sprintf("%s Set the limits of such a model in /settings under Model list › Limits and abilities.", dottedModel)
	switch {
	case len(parts) > 3:
		return errors.New(whole)
	case !slices.Contains(overrideFields, parts[2]):
		return fmt.Errorf("%s is not something a limit sets. A limit sets %s. %s", parts[2], strings.Join(overrideFields, ", "), whole)
	}
	return checkField(parts[2], value)
}

// Why an entry of limits and abilities can't be used
func checkEntry(model string, value any) error {
	entry, ok := value.(map[string]any)
	if !ok {
		return fmt.Errorf("%s limits are a set of named values: %s.", model, strings.Join(overrideFields, ", "))
	}
	for _, field := range slices.Sorted(maps.Keys(entry)) {
		if err := checkField(field, entry[field]); err != nil {
			return err
		}
	}
	return nil
}

// Fields an entry of limits and abilities sets
var overrideFields = []string{modelsconfig.OverrideContext, modelsconfig.OverrideTools, modelsconfig.OverrideVision, modelsconfig.OverrideReasoning,
	modelsconfig.OverrideCaching, modelsconfig.OverrideAnswer, modelsconfig.OverrideDeveloper, modelsconfig.OverrideStopCut,
	modelsconfig.OverrideCapField, modelsconfig.OverrideSystemRole, modelsconfig.OverrideCacheKey, modelsconfig.OverrideStreamUsage,
	modelsconfig.OverrideUnsupported}

// Why a field of an entry of limits and abilities can't take the value
func checkField(field string, value any) error {
	if value == nil {
		return nil
	}
	switch field {
	case modelsconfig.OverrideContext:
		if n, ok := config.Whole(value); !ok || n < 0 {
			return errors.New("The context window is a whole number of tokens.")
		}
	case modelsconfig.OverrideTools, modelsconfig.OverrideVision, modelsconfig.OverrideReasoning:
		if _, ok := models.Flag(value); !ok {
			return fmt.Errorf("%s takes true or false.", field)
		}
	case modelsconfig.OverrideCaching, modelsconfig.OverrideAnswer, modelsconfig.OverrideDeveloper, modelsconfig.OverrideStopCut,
		modelsconfig.OverrideCacheKey, modelsconfig.OverrideStreamUsage:
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("%s takes true or false.", field)
		}
	case modelsconfig.OverrideCapField:
		if text, _ := value.(string); text != modelsconfig.CapTokens && text != modelsconfig.CapCompletion {
			return fmt.Errorf("%s takes %s or %s.", field, modelsconfig.CapTokens, modelsconfig.CapCompletion)
		}
	case modelsconfig.OverrideSystemRole:
		if text, _ := value.(string); text != modelsconfig.RoleSystem && text != modelsconfig.RoleDeveloper {
			return fmt.Errorf("%s takes %s or %s.", field, modelsconfig.RoleSystem, modelsconfig.RoleDeveloper)
		}
	case modelsconfig.OverrideUnsupported:
		if _, ok := models.Params(value); !ok {
			return fmt.Errorf("%s takes a list of request parameter names, none of them empty.", field)
		}
	default:
		return fmt.Errorf("%s is not something a limit sets. A limit sets %s.", field, strings.Join(overrideFields, ", "))
	}
	return nil
}

// Error of a write as a caller reads it: a locked key refused as denied
func refusal(err error) error {
	if locked, ok := errors.AsType[*config.LockedError](err); ok {
		return connect.NewError(connect.CodePermissionDenied, locked.Refusal())
	}
	return connect.NewError(connect.CodeFailedPrecondition, err.Error())
}

// Fields of a model shortcut that hold or name the key of the route it runs on
var shortcutKeys = []string{providertarget.ShortcutKey, providertarget.ShortcutKeyEnv}

// Rerouted is a write of the model shortcuts kept under the table as it is to be made: the keys to write in one batch with their values,
// and a note saying what the write took out. A key a shortcut keeps belongs to the route it was given for, its provider and its address,
// so a write that moves a shortcut to another route leaves the old route's key and address behind. A provider given alone takes out an
// address the new provider does not own and then, with no address left, the key; an address nothing can tell the owner of stays, and the
// note says requests go there. An address given alone, or taken out, takes out the key unless the route stays the same or the shortcut
// runs on a provider whose address is the user's to give and stays on the origin. A whole shortcut, or the whole table, takes out a
// carried address the new provider does not own and every key field carried over unchanged from the old route, while a key the write
// changed is its own. Values are said masked. The one guard of the table calls it, as a key has one guard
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

// What the route guard of the model shortcuts reads: the settings of the profile and its providers
type rerouting struct {
	cfg       *config.Config
	providers *provider.Registry
}

// Text of a value of a shortcut with every reference in it read, trimmed
func (r rerouting) text(value any) string {
	return strings.TrimSpace(cast.ToString(r.cfg.Expanded(value)))
}

// Provider a shortcut names as two routes are told apart: its id lowercased with its references read, auto read as none
func (r rerouting) id(value any) string {
	if id := strings.ToLower(r.text(value)); id != "auto" {
		return id
	}
	return ""
}

// Route a shortcut runs on as two routes are told apart: the provider it names, and its address as provider.RouteAddress reads it with
// its references read
func (r rerouting) route(entry map[string]any) (string, string) {
	return r.id(entry[providertarget.ShortcutProvider]), provider.RouteAddress(r.text(entry[providertarget.ShortcutBase]))
}

// Whether the provider a shortcut names has an address that is the user's to give, as a server of their own's has, whose key binds to the
// origin of the address rather than to the address. With no provider named, the first provider of that sort, which a shortcut with an
// address of its own runs on
func (r rerouting) own(id string) bool {
	if id != "" {
		instance, ok := r.providers.Instance(r.cfg, id)
		return ok && instance.Own
	}
	return slices.ContainsFunc(r.providers.Instances(r.cfg), func(instance provider.Instance) bool { return instance.Own && instance.Known })
}

// Takes each of the fields of the shortcut that holds something out with the write, and says it by its key with its value masked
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

// Provider a shortcut names as a note says it, as written, the provider in effect for none
func whose(entry any) string {
	return cmp.Or(strings.TrimSpace(cast.ToString(entry)), "the provider in effect")
}

// What a write of the provider alone takes out of the shortcut, as a note: an address the new provider does not own, and with no address
// left the key, which belonged to the old route. An address nothing can tell the owner of stays, which the note says. From no provider and
// no address, a key written in the shortcut itself was given for the provider named now and stays
func (r rerouting) reprovided(writes map[string]any, entry string, old map[string]any, value any) string {
	was, now := r.id(old[providertarget.ShortcutProvider]), r.id(value)
	if was == now {
		return ""
	}
	before, after := whose(old[providertarget.ShortcutProvider]), whose(value)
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
		return "Cleared " + strs.And(cleared) + ": that route belonged to " + before + ", not " + after + ". The shortcut runs at the address of " +
			after + " now. Give it an address again if you meant a server of your own."
	case unknown:
		return "The address " + masked(providertarget.ShortcutBase, old[providertarget.ShortcutBase]) + " of " + entry + " was set under " + before +
			" and still applies to " + after + ", so its requests go there. If it is not an address of " + after + ", clear " + entry + "." +
			providertarget.ShortcutBase + "."
	}
	return ""
}

// What a write of the address alone takes out of the shortcut, as a note: its key, which was given for the old address, unless the route
// stays the same or the shortcut runs on a provider whose address is the user's to give and stays on the origin, whose key binds to the
// origin. Taking the address out moves the shortcut to its provider's own address, which takes the key out the same way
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
		return "the address of " + whose(old[providertarget.ShortcutProvider])
	}
	return "Cleared " + strs.And(cleared) + ": the key was given for " + place(old[providertarget.ShortcutBase]) + ", not " + place(value) +
		". Give the shortcut the key for its new address."
}

// The shortcut a write of it whole keeps, and what that took out as a note. When the write moves it to another route, an address carried
// over from the old route that the new provider does not own goes, and so does each key field the write carries over unchanged from the
// old route, as written there or as it reads, unless the address carried stays or the shortcut runs on a provider whose address is the
// user's to give and stays on the origin. A key the write changed is its own. From no provider and no address, a key written in the
// shortcut itself was given for the route named now and stays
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
	return kept, "Cleared " + strs.And(cleared) + ", kept for the route the shortcut ran on before."
}

// Whether a value of a shortcut holds something: text other than spaces, or any other value but none
func filled(value any) bool {
	if text, ok := value.(string); ok {
		return strings.TrimSpace(text) != ""
	}
	return value != nil
}

// Value of a field of a shortcut as a note says it: an address with the user info and the credential parameters it carries masked, a key
// by its first and last characters unless it is a reference to the variable that holds it, and the name of a variable as it is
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
