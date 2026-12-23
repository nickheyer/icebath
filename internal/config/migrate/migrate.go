package migrate

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type landers struct {
	host *migrate.Migrate
	life credentials.Lifecycle
}

// Register registers config setting and .env variable importers.
func Register(host *migrate.Migrate, life credentials.Lifecycle) {
	l := landers{host: host, life: life}
	host.Register(migrate.Landers{
		{Kind: migrate.Setting{}.Kind(), Plan: l.planSetting, Land: l.landSetting, Undo: l.undoSetting},
		{Kind: migrate.Variable{}.Kind(), Plan: l.planVariable, Land: l.landVariable, Undo: l.undoVariable},
	})
}

// shown formats a config value as a string, returning "unset" for nil.
func shown(value any) string {
	if value == nil {
		return "unset"
	}
	return fmt.Sprint(value)
}

// setting resolves and validates a config key and value, rejecting unknown keys, secrets, and locked settings.
func (l landers) setting(cfg *config.Config, v migrate.Setting) (config.Section, config.Setting, any, string) {
	section, setting, ok := cfg.Setting(v.Key)
	if !ok {
		if table, path, under := cfg.Under(v.Key); under {
			part, declared := table.Part(path)
			if !declared {
				return config.Section{}, config.Setting{}, nil, "icebath has no setting " + v.Key + "."
			}
			setting, ok = part, true
			setting.Secret = setting.Secret || table.Secret
		}
	}
	if !ok {
		return config.Section{}, config.Setting{}, nil, "icebath has no setting " + v.Key + "."
	}
	if setting.Secret || config.Secretive(setting) {
		return section, setting, nil, "It is a secret and belongs in the profile's .env rather than a settings file."
	}
	if locked := cfg.Lock(v.Key); locked != nil {
		return section, setting, nil, locked.Refusal()
	}
	checked, err := setting.Check(v.Value)
	if err != nil {
		return section, setting, nil, strs.Sentence(err.Error())
	}
	return section, setting, checked, ""
}

// titled formats a setting's display title prefixed with its section title.
func titled(section config.Section, setting config.Setting, key string) string {
	title := strs.Filled(setting.Title, key)
	if section.Title != "" {
		title = section.Title + " › " + title
	}
	return title
}

// items extracts unique non-empty trimmed string items from a slice or string value.
func items(value any) []string {
	var out []string
	add := func(item any) {
		if text := strings.TrimSpace(fmt.Sprint(item)); item != nil && text != "" && !slices.Contains(out, text) {
			out = append(out, text)
		}
	}
	switch v := value.(type) {
	case []string:
		for _, item := range v {
			add(item)
		}
	case []any:
		for _, item := range v {
			add(item)
		}
	case string:
		add(v)
	}
	return out
}

// added merges new list entries onto the existing setting value and returns the merged slice and the newly added items.
func (l landers) added(cfg *config.Config, v migrate.Setting) ([]any, []string) {
	written := items(cfg.Written(v.Key))
	held := items(cfg.Raw(v.Key))
	var merged []any
	for _, item := range written {
		merged = append(merged, item)
	}
	var fresh []string
	for _, item := range items(v.Value) {
		if !slices.Contains(held, item) && !slices.Contains(written, item) {
			fresh = append(fresh, item)
			merged = append(merged, item)
		}
	}
	return merged, fresh
}

func (l landers) planSetting(_ context.Context, cfg *config.Config, thing migrate.Thing) migrate.Fit {
	v, _ := thing.Value.(migrate.Setting)
	if v.Add {
		merged, fresh := l.added(cfg, v)
		section, setting, _, why := l.setting(cfg, migrate.Setting{Key: v.Key, Value: merged})
		if why != "" {
			return migrate.Fit{State: migrate.Refused, Why: why}
		}
		title := titled(section, setting, v.Key)
		fit := migrate.Fit{To: title + " (" + v.Key + ")", Digest: migrate.Digest(items(cfg.Raw(v.Key)))}
		if len(fresh) == 0 {
			fit.State, fit.Does = migrate.Same, title+" already contains "+strs.And(items(v.Value))
			return fit
		}
		fit.State, fit.Does = migrate.Fresh, "Adds "+strs.And(fresh)+" to "+title
		return fit
	}
	section, setting, checked, why := l.setting(cfg, v)
	if why != "" {
		return migrate.Fit{State: migrate.Refused, Why: why}
	}
	title := titled(section, setting, v.Key)
	held := cfg.Raw(v.Key)
	fit := migrate.Fit{To: title + " (" + v.Key + ")", Digest: migrate.Digest(held)}
	switch {
	case config.Equal(held, checked):
		fit.State, fit.Does = migrate.Same, title+" is "+shown(held)+" already"
	case cfg.Holds(v.Key):
		fit.State, fit.Held, fit.Settles = migrate.Differs, title+" is "+shown(held), []migrate.Settle{migrate.Replace}
		fit.Does = "Sets " + title + " to " + shown(checked)
	default:
		fit.State, fit.Does = migrate.Fresh, "Sets "+title+" to "+shown(checked)
	}
	return fit
}

func (l landers) landSetting(_ context.Context, cfg *config.Config, thing migrate.Thing, _ migrate.Settle) (migrate.Landed, error) {
	v, _ := thing.Value.(migrate.Setting)
	if v.Add {
		merged, fresh := l.added(cfg, v)
		section, setting, checked, why := l.setting(cfg, migrate.Setting{Key: v.Key, Value: merged})
		if why != "" {
			return migrate.Landed{}, errors.New(why)
		}
		title := titled(section, setting, v.Key)
		if len(fresh) == 0 {
			return migrate.Landed{Did: migrate.Merged, Name: v.Key, Digest: migrate.Digest(items(cfg.Raw(v.Key))),
				Said: title + " already contains them."}, nil
		}
		if err := cfg.Change(v.Key, checked); err != nil {
			return migrate.Landed{}, err
		}
		return migrate.Landed{Did: migrate.Merged, Name: v.Key, Parts: fresh, Digest: migrate.Digest(items(cfg.Raw(v.Key))),
			Said: "Added " + strs.And(fresh) + " to " + title + "."}, nil
	}
	section, setting, checked, why := l.setting(cfg, v)
	if why != "" {
		return migrate.Landed{}, errors.New(why)
	}
	landed := migrate.Landed{Did: migrate.Added, Name: v.Key}
	if cfg.Holds(v.Key) {
		landed.Did, landed.Before = migrate.Replaced, cfg.Written(v.Key)
	}
	if err := cfg.Change(v.Key, checked); err != nil {
		return migrate.Landed{}, err
	}
	landed.Digest = migrate.Digest(cfg.Raw(v.Key))
	landed.Said = "Set " + titled(section, setting, v.Key) + " to " + shown(checked) + "."
	return landed, nil
}

// undoSetting reverts an imported setting unless it was modified after the import. A list merge removes only the items it added.
func (l landers) undoSetting(_ context.Context, cfg *config.Config, landed migrate.Landed, _ migrate.Earlier) (string, error) {
	if landed.Did == migrate.Merged {
		if len(landed.Parts) == 0 {
			return "The import added nothing to " + landed.Name + ".", nil
		}
		var kept []any
		var removed []string
		for _, item := range items(cfg.Written(landed.Name)) {
			if slices.Contains(landed.Parts, item) {
				removed = append(removed, item)
				continue
			}
			kept = append(kept, item)
		}
		if len(removed) == 0 {
			return "The imported additions to " + landed.Name + " were already removed.", nil
		}
		if kept == nil {
			kept = []any{}
		}
		if err := cfg.Change(landed.Name, kept); err != nil {
			return "", err
		}
		return "Removed " + strs.And(removed) + " from " + landed.Name + ".", nil
	}
	if migrate.Digest(cfg.Raw(landed.Name)) != landed.Digest {
		return landed.Name + " was modified after import and left unchanged.", nil
	}
	if err := cfg.Change(landed.Name, landed.Before); err != nil {
		return "", err
	}
	if landed.Before == nil {
		return "Reset " + landed.Name + " to its default.", nil
	}
	return "Restored " + landed.Name + " to " + shown(landed.Before) + ".", nil
}

// reader returns the setting, provider, or registered feature that consumes env variable name, or "".
func (l landers) reader(cfg *config.Config, name string) string {
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			if slices.Contains(setting.Env, name) {
				return titled(section, setting, setting.Key)
			}
		}
	}
	for _, instance := range l.life.Providers.Instances(cfg) {
		if slices.Contains(instance.Spec.KeyEnvNames(), name) {
			return "the provider " + instance.Label()
		}
	}
	for _, spec := range l.life.Providers.Specs() {
		if slices.Contains(spec.KeyEnvNames(), name) {
			return strs.Filled(spec.DisplayName, spec.Name) + " providers"
		}
	}
	return l.host.Reads(cfg, name)
}

// valued returns value for display, redacting secrets with redact.Short.
func valued(v migrate.Variable, value string) string {
	if v.Secret || config.Credential(v.Name) || redact.SecretName(v.Name) {
		return redact.Short(value)
	}
	return value
}

func (l landers) planVariable(_ context.Context, cfg *config.Config, thing migrate.Thing) migrate.Fit {
	v, _ := thing.Value.(migrate.Variable)
	if !config.EnvName(v.Name) {
		return migrate.Fit{State: migrate.Refused, Why: v.Name + " is not a valid variable name."}
	}
	reader := l.reader(cfg, v.Name)
	if reader == "" {
		return migrate.Fit{State: migrate.Refused, Why: "icebath does not use " + v.Name + ", so it would sit unused in .env."}
	}
	held := cfg.Dotenv()[v.Name]
	fit := migrate.Fit{To: filepath.Clean(cfg.EnvPath()) + ", read by " + reader, Digest: migrate.Digest(held),
		Does: "Adds " + v.Name + " to the profile's .env"}
	switch {
	case held == v.Value:
		fit.State, fit.Does = migrate.Same, v.Name+" already matches"
	case held != "":
		fit.State, fit.Held, fit.Settles = migrate.Differs, v.Name+" is "+valued(v, held), []migrate.Settle{migrate.Replace}
	default:
		fit.State = migrate.Fresh
		if outside, ok := cfg.LookupEnv(v.Name); ok && outside != "" && outside != v.Value {
			fit.Note = "Your environment sets " + v.Name + " to another value, which takes precedence over .env."
		}
	}
	return fit
}

func (l landers) landVariable(_ context.Context, cfg *config.Config, thing migrate.Thing, _ migrate.Settle) (migrate.Landed, error) {
	v, _ := thing.Value.(migrate.Variable)
	if l.reader(cfg, v.Name) == "" {
		return migrate.Landed{}, errors.New("icebath does not use " + v.Name + ".")
	}
	old := cfg.Dotenv()[v.Name]
	if err := cfg.SaveEnv(v.Name, v.Value); err != nil {
		return migrate.Landed{}, err
	}
	if config.Credential(v.Name) {
		if err := l.life.Saved(cfg, v.Name, old, v.Value); err != nil {
			return migrate.Landed{}, err
		}
	}
	landed := migrate.Landed{Did: migrate.Added, Name: v.Name, Digest: migrate.Digest(cfg.Dotenv()[v.Name]),
		Said: "Saved " + v.Name + " to " + filepath.Clean(cfg.EnvPath()) + "."}
	if old != "" {
		landed.Did = migrate.Replaced
		if !v.Secret && !config.Credential(v.Name) && !redact.SecretName(v.Name) {
			landed.Before = old
		}
	}
	return landed, nil
}

// undoVariable removes an added .env variable or restores its pre-import value from the snapshot unless modified since.
func (l landers) undoVariable(_ context.Context, cfg *config.Config, landed migrate.Landed, earlier migrate.Earlier) (string, error) {
	current := cfg.Dotenv()[landed.Name]
	if migrate.Digest(current) != landed.Digest {
		return landed.Name + " was modified after import and left unchanged.", nil
	}
	if landed.Did == migrate.Added {
		if _, err := cfg.RemoveEnv(landed.Name); err != nil {
			return "", err
		}
		if config.Credential(landed.Name) {
			if _, err := l.life.Removed(cfg, landed.Name, current); err != nil {
				return "", err
			}
		}
		return "Removed " + landed.Name + " from .env.", nil
	}
	before, _ := landed.Before.(string)
	if before == "" {
		data, ok := earlier(".env")
		if !ok {
			return "", errors.New("No pre-import snapshot has the previous value for " + landed.Name + ", so the imported value stays.")
		}
		held, err := config.ParseDotenv(data)
		if err != nil || held[landed.Name] == "" {
			return "", errors.New("The pre-import snapshot has no value for " + landed.Name + ", so the imported value stays.")
		}
		before = held[landed.Name]
	}
	if err := cfg.RestoreEnv(landed.Name, before, true); err != nil {
		return "", err
	}
	if config.Credential(landed.Name) {
		if err := l.life.Saved(cfg, landed.Name, current, before); err != nil {
			return "", err
		}
	}
	return "Restored the previous value of " + landed.Name + ".", nil
}
