package migrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type landers struct {
	host *migrate.Migrate
	life credentials.Lifecycle
}

// Settings another agent's setup holds, through the guard and the check of each, and the variables of the profile's .env its keys and
// tokens go into, with what a key changes of the providers that read it
func Register(host *migrate.Migrate, life credentials.Lifecycle) {
	l := landers{host: host, life: life}
	host.Register(migrate.Landers{
		{Kind: migrate.Setting{}.Kind(), Plan: l.planSetting, Land: l.landSetting, Undo: l.undoSetting},
		{Kind: migrate.Variable{}.Kind(), Plan: l.planVariable, Land: l.landVariable, Undo: l.undoVariable},
	})
}

// A value as a person reads it, short
func shown(value any) string {
	if value == nil {
		return "unset"
	}
	return strs.Clip(fmt.Sprint(value), 60)
}

// Finds the setting of the key and checks the value against it; refused for a key icebath has no setting of, a value it does not take, a
// key that is a secret, which goes into the .env rather than a settings file, and a key the administrator decides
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
		return section, setting, nil, "It holds a secret, which comes into the profile's .env rather than a settings file."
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

// Title of a setting as a person finds it, its section first
func titled(section config.Section, setting config.Setting, key string) string {
	title := strs.Filled(setting.Title, key)
	if section.Title != "" {
		title = section.Title + " › " + title
	}
	return title
}

// Texts of a list value, each once, in its order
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

// The list a setting holds as written with the values of an addition it lacks after it, and those values; nothing new for an addition the
// setting holds whole
func (l landers) added(cfg *config.Config, v migrate.Setting) ([]any, []string) {
	written := items(cfg.Written(v.Key))
	held := items(cfg.Get(v.Key))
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
		fit := migrate.Fit{To: title + " (" + v.Key + ")", Digest: migrate.Digest(items(cfg.Get(v.Key)))}
		if len(fresh) == 0 {
			fit.State, fit.Does = migrate.Same, title+" holds "+strs.And(items(v.Value))+" already"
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
	held := cfg.Get(v.Key)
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
			return migrate.Landed{Did: migrate.Merged, Name: v.Key, Digest: migrate.Digest(items(cfg.Get(v.Key))),
				Said: title + " holds them already."}, nil
		}
		if err := cfg.Change(v.Key, checked); err != nil {
			return migrate.Landed{}, err
		}
		return migrate.Landed{Did: migrate.Merged, Name: v.Key, Parts: fresh, Digest: migrate.Digest(items(cfg.Get(v.Key))),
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
	landed.Digest = migrate.Digest(cfg.Get(v.Key))
	landed.Said = "Set " + titled(section, setting, v.Key) + " to " + shown(checked) + "."
	return landed, nil
}

// Puts a setting back as it was before the import, unless it changed since; an addition to a list takes out the values it added that are
// still there, whatever else changed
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
			return "What the import added to " + landed.Name + " was gone already.", nil
		}
		if kept == nil {
			kept = []any{}
		}
		if err := cfg.Change(landed.Name, kept); err != nil {
			return "", err
		}
		return "Took " + strs.And(removed) + " out of " + landed.Name + ".", nil
	}
	if migrate.Digest(cfg.Get(landed.Name)) != landed.Digest {
		return landed.Name + " changed since, so it stays as it is.", nil
	}
	if err := cfg.Change(landed.Name, landed.Before); err != nil {
		return "", err
	}
	if landed.Before == nil {
		return "Took " + landed.Name + " back to its default.", nil
	}
	return "Set " + landed.Name + " back to " + shown(landed.Before) + ".", nil
}

// What of icebath reads the variable: a setting it sets, the providers of a kind or of the profile that read their key from it, a feature
// that says it reads it, such as a voice; empty for nothing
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
			return "providers of " + strs.Filled(spec.DisplayName, spec.Name)
		}
	}
	return l.host.Reads(cfg, name)
}

// A value of a variable as a person reads it, a secret by its ends alone
func valued(v migrate.Variable, value string) string {
	if v.Secret || config.Credential(v.Name) || redact.SecretName(v.Name) {
		return redact.Short(value)
	}
	return strs.Clip(value, 60)
}

func (l landers) planVariable(_ context.Context, cfg *config.Config, thing migrate.Thing) migrate.Fit {
	v, _ := thing.Value.(migrate.Variable)
	if !config.EnvName(v.Name) {
		return migrate.Fit{State: migrate.Refused, Why: v.Name + " can't name a variable."}
	}
	reader := l.reader(cfg, v.Name)
	if reader == "" {
		return migrate.Fit{State: migrate.Refused, Why: "Nothing of icebath reads " + v.Name + ", so it would sit unused in the .env."}
	}
	held := cfg.Dotenv()[v.Name]
	fit := migrate.Fit{To: fsx.Tilde(cfg.EnvPath()) + ", read by " + reader, Digest: migrate.Digest(held),
		Does: "Puts " + v.Name + " into the profile's .env"}
	switch {
	case held == v.Value:
		fit.State, fit.Does = migrate.Same, v.Name+" holds it already"
	case held != "":
		fit.State, fit.Held, fit.Settles = migrate.Differs, v.Name+" is "+valued(v, held), []migrate.Settle{migrate.Replace}
	default:
		fit.State = migrate.Fresh
		if outside, ok := cfg.LookupEnv(v.Name); ok && outside != "" && outside != v.Value {
			fit.Note = "Your environment sets " + v.Name + " to another value, which stays as the shell gives it."
		}
	}
	return fit
}

func (l landers) landVariable(_ context.Context, cfg *config.Config, thing migrate.Thing, _ migrate.Settle) (migrate.Landed, error) {
	v, _ := thing.Value.(migrate.Variable)
	if l.reader(cfg, v.Name) == "" {
		return migrate.Landed{}, errors.New("Nothing of icebath reads " + v.Name + ".")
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
		Said: "Put " + v.Name + " into " + fsx.Tilde(cfg.EnvPath()) + "."}
	if old != "" {
		landed.Did = migrate.Replaced
		if !v.Secret && !config.Credential(v.Name) && !redact.SecretName(v.Name) {
			landed.Before = old
		}
	}
	return landed, nil
}

// Takes a variable out of the .env, or puts back the value it held before the import, which for a key the snapshot taken before the import
// holds; unless it changed since
func (l landers) undoVariable(_ context.Context, cfg *config.Config, landed migrate.Landed, earlier migrate.Earlier) (string, error) {
	current := cfg.Dotenv()[landed.Name]
	if migrate.Digest(current) != landed.Digest {
		return landed.Name + " changed since, so it stays as it is.", nil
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
		return "Took " + landed.Name + " out of the .env.", nil
	}
	before, _ := landed.Before.(string)
	if before == "" {
		data, ok := earlier(".env")
		if !ok {
			return "", errors.New("The value " + landed.Name + " held before is in no snapshot, so it stays as the import left it.")
		}
		held, err := config.ParseDotenv(data)
		if err != nil || held[landed.Name] == "" {
			return "", errors.New("The snapshot taken before the import holds no value of " + landed.Name + ", so it stays as the import left it.")
		}
		before = held[landed.Name]
	}
	if err := cfg.SaveEnv(landed.Name, before); err != nil {
		return "", err
	}
	if config.Credential(landed.Name) {
		if err := l.life.Saved(cfg, landed.Name, current, before); err != nil {
			return "", err
		}
	}
	return "Put back the value " + landed.Name + " held before.", nil
}
