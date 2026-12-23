package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// Options lists the choices for a setting, for a picker kind, or for a setting presented with another picker kind. The values the
// setting holds that nothing lists come first, then the options or names the setting declares, then the choices of the registered picker.
// A picker that is the sole source of its kind leaves the declared options out.
func (s *service) Options(ctx context.Context, request *configv1.OptionsRequest) (*configv1.OptionsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key, picks := strings.TrimSpace(request.GetKey()), strings.TrimSpace(request.GetPicks())
	if key == "" && picks == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Give a setting key or a picker kind.")
	}
	var (
		setting config.Setting
		table   string
		now     held
	)
	if key != "" {
		if !cfg.Fixed(key) {
			cfg = cfg.Reading()
		}
		found := false
		if setting, table, found = declared(cfg, key); !found && picks == "" {
			return nil, connect.NewError(connect.CodeNotFound, "There is no setting named "+key+".")
		}
		if found {
			now = inForce(cfg, setting, table != "")
		}
	}
	if picks != "" {
		setting.Picks = picks
	}
	described := s.pickerOf(setting)
	options, restricted := setting.Declared(cfg)
	titled(lang.Of(ctx), options, translated(setting.Key, table))
	response := &configv1.OptionsResponse{
		Picks:       setting.Picks,
		Multi:       setting.Kind() == config.List,
		AllowCustom: !restricted && setting.Kind() != config.Toggle,
		Locality:    configv1.PickerLocality_PICKER_LOCALITY_SERVER,
	}
	if described != nil {
		response.AllowCustom, response.Locality = described.GetAllowCustom(), described.GetLocality()
		if picker, ok := s.picker(described.GetKind()); ok {
			result, err := picker.Choices(ctx, cfg, config.PickerQuery{Key: key, Setting: setting, Param: described.GetParam()})
			if err != nil {
				return nil, refused(err)
			}
			if picker.Sole {
				options = nil
			}
			options, response.Note = merged(options, result.Options), result.Note
		}
	}
	offered, err := choices(options)
	if err != nil {
		return nil, err
	}
	response.Options = matching(marked(offered, now), request.GetQuery())
	return response, nil
}

// declared finds the setting or the table entry field that key names, with the key of the table an entry field belongs to.
func declared(cfg *config.Config, key string) (setting config.Setting, table string, found bool) {
	if _, setting, found = cfg.Setting(key); found {
		return setting, "", true
	}
	under, path, ok := cfg.Under(key)
	if !ok {
		return config.Setting{Key: key}, "", false
	}
	if field, ok := under.EntryField(path); ok {
		return field, under.Key, true
	}
	if field, ok := under.Part(path); ok {
		return field, under.Key, true
	}
	return config.Setting{Key: key}, "", false
}

// merged lists the options a setting declares, each replaced in place by the picker's choice of the same value since the picker knows
// more about it, then the picker's other choices. The first of any value the picker lists twice is the one kept.
func merged(declared, picked []config.PickerOption) []config.PickerOption {
	at := make(map[string]int, len(declared))
	for i, option := range declared {
		if _, listed := at[option.Value]; !listed {
			at[option.Value] = i
		}
	}
	taken := make(map[string]bool, len(picked))
	for _, option := range picked {
		if taken[option.Value] {
			continue
		}
		taken[option.Value] = true
		if i, listed := at[option.Value]; listed {
			declared[i] = option
			continue
		}
		declared = append(declared, option)
	}
	return declared
}

// refused turns a picker failure into a Connect error, leaving Connect errors and an ended request as they are.
func refused(err error) error {
	if _, ok := errors.AsType[*connect.Error](err); ok || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return server.Refuse(connect.CodeInternal, err)
}

// translated returns the language catalog name of the setting at key, which for a field of a table entry is <table>/<field>.
func translated(key, table string) string {
	if table != "" && key != table {
		if _, field, _ := config.Cut(strings.TrimPrefix(key, table+".")); field != "" {
			return table + "/" + field
		}
	}
	return key
}

// titled translates the titles and descriptions of the options a setting declares into language l.
func titled(l *lang.Language, options []config.PickerOption, id string) {
	if l == lang.English() || id == "" {
		return
	}
	for i := range options {
		at := "option:" + id + "=" + options[i].Value
		options[i].Title = l.Copy(at+":title", options[i].Title)
		options[i].About = l.Copy(at+":about", options[i].About)
	}
}

// choices converts picker choices to messages, keeping the first of any value listed twice and titling an untitled choice by its value.
func choices(options []config.PickerOption) ([]*configv1.Option, error) {
	out := make([]*configv1.Option, 0, len(options))
	seen := make(map[string]bool, len(options))
	for _, option := range options {
		if seen[option.Value] {
			continue
		}
		seen[option.Value] = true
		sets, err := setsOf(option.Sets)
		if err != nil {
			return nil, server.Refuse(connect.CodeInternal, err)
		}
		out = append(out, &configv1.Option{
			Value:       option.Value,
			Title:       cmp.Or(option.Title, option.Value),
			Description: option.About,
			Group:       option.Group,
			Badge:       option.Badge,
			Unavailable: option.Unavailable,
			Sets:        sets,
		})
	}
	return out, nil
}

// held is what a setting holds at the moment a picker opens.
type held struct {
	// values are the written text values in order, variable references included
	values []string
	// blank reports that the setting holds an explicit empty text
	blank bool
}

// inForce reads the values setting holds as written, so variable references stay as typed. A secret reports nothing, and a value that
// failed validation is the one reported, since it is the one on disk.
func inForce(cfg *config.Config, setting config.Setting, entry bool) held {
	if setting.Key == "" || setting.Secret {
		return held{}
	}
	if !entry && cfg.Invalid(setting) {
		if found := texts(cfg.Deciding(setting)); len(found.values) > 0 || found.blank {
			return found
		}
	}
	return texts(cfg.Written(setting.Key))
}

// texts collects the text values in a written text or list, without repeats.
func texts(value any) held {
	var out held
	add := func(text string) {
		if strings.TrimSpace(text) != "" && !slices.Contains(out.values, text) {
			out.values = append(out.values, text)
		}
	}
	switch written := value.(type) {
	case string:
		out.blank = strings.TrimSpace(written) == ""
		add(written)
	case []string:
		for _, item := range written {
			add(item)
		}
	case []any:
		for _, item := range written {
			if text, ok := item.(string); ok {
				add(text)
			}
		}
	}
	return out
}

// marked flags the options the setting holds as current and lists the held values no option names first, under a group of their own,
// so a picker never drops a variable reference or a typed value.
func marked(options []*configv1.Option, now held) []*configv1.Option {
	named := make(map[string]bool, len(now.values))
	for _, option := range options {
		switch {
		case slices.Contains(now.values, option.GetValue()):
			option.Current, named[option.GetValue()] = true, true
		case now.blank && option.GetValue() == "":
			option.Current = true
		}
	}
	var kept []*configv1.Option
	for _, value := range now.values {
		if named[value] {
			continue
		}
		about, badge := "Current configured value", "Current"
		if config.Referencing(value) {
			about, badge = "Environment variable reference", "Env"
		}
		kept = append(kept, &configv1.Option{Value: value, Title: value, Description: about, Group: "Current", Badge: badge, Current: true})
	}
	return append(kept, options...)
}

// matching keeps the options that hold every word of query in their value, title, description, group or badge, without regard to case.
func matching(options []*configv1.Option, query string) []*configv1.Option {
	words := strings.Fields(strings.ToLower(query))
	if len(words) == 0 {
		return options
	}
	return slices.DeleteFunc(options, func(option *configv1.Option) bool {
		within := strings.ToLower(strings.Join([]string{option.GetValue(), option.GetTitle(), option.GetDescription(), option.GetGroup(),
			option.GetBadge()}, "\n"))
		return slices.ContainsFunc(words, func(word string) bool { return !strings.Contains(within, word) })
	})
}

// setsOf writes the values a choice sets beside its own setting as single-line YAML, the form Set and SetAll take, each as Setting.value
// writes a value.
func setsOf(values map[string]any) (map[string]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(values))
	for key, value := range values {
		if value == nil {
			out[key] = "null"
			continue
		}
		text, err := encode(value)
		if err != nil {
			return nil, fmt.Errorf("The value a choice sets for %s cannot be written as a setting value (%v), so the picker cannot list its "+
				"choices.", key, err)
		}
		out[key] = text
	}
	return out, nil
}
