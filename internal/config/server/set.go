package server

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// Set updates a .env variable, setting, table entry, or section from YAML input while preserving secret masks and unchanged structure.
// It answers with every setting it wrote read back and a note saying where an extracted secret went, what overrides a saved value and
// when the change applies.
func (s *service) Set(ctx context.Context, request *configv1.SetRequest) (*configv1.SetResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetKey()
	// Save .env variables directly as scalar text.
	if s.envKey(cfg, key) {
		change, err := s.envStaged(cfg, key, request.GetValue())
		if err != nil {
			return nil, err
		}
		if err := cfg.SaveEnv(change.name, change.value); err != nil {
			return nil, refusal(err, connect.CodeInvalidArgument)
		}
		if err := s.settled(cfg, change); err != nil {
			return nil, err
		}
		return &configv1.SetResponse{Note: strings.Join(strings.Fields(change.warning), " ")}, nil
	}
	g := s.writes(ctx, cfg, request.GetTag(), request.GetConsented())
	writes, err := g.staged(key, request.GetValue())
	if err != nil {
		return nil, err
	}
	// Collect owner notes emitted during writeAll, appending them after .env extraction notes.
	var notes []string
	noted := cfg.Noting(func(note string) { notes = append(notes, note) })
	held, err := writeAll(noted, writes)
	if err != nil {
		return nil, err
	}
	settings, saved := s.readBack(g.l, cfg, writes)
	return &configv1.SetResponse{Note: joined(append(append(held, notes...), effect(g.l, saved))), Settings: settings}, nil
}

// SetAll saves several keys in one write: each value passes every rule Set applies, and nothing is saved when one is refused. Keys
// are written in the order the request gives them, through the guards of the features that own them, once every guard's check passed.
func (s *service) SetAll(ctx context.Context, request *configv1.SetAllRequest) (*configv1.SetAllResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if len(request.GetValues()) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "SetAll needs at least one key and value. Nothing was changed.")
	}
	l := lang.Of(ctx)
	var writes []*write
	var changes []envChange
	given := map[string]string{}
	twice := func(key, as string) error {
		folded := strings.ToLower(key)
		if earlier, seen := given[folded]; seen {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%s and %s name the same key. Nothing was changed. Give each key once.",
				earlier, as))
		}
		given[folded] = as
		return nil
	}
	for _, each := range request.GetValues() {
		key := each.GetKey()
		if s.envKey(cfg, key) {
			change, err := s.envStaged(cfg, key, each.GetValue())
			if err != nil {
				return nil, err
			}
			if err := twice(change.name, key); err != nil {
				return nil, err
			}
			changes = append(changes, change)
			continue
		}
		g := s.writes(ctx, cfg, each.GetTag(), request.GetConsented())
		staged, err := g.staged(key, each.GetValue())
		if err != nil {
			return nil, err
		}
		for _, w := range staged {
			if err := twice(w.setting.Key, key); err != nil {
				return nil, err
			}
		}
		writes = append(writes, staged...)
	}
	if err := nested(writes); err != nil {
		return nil, err
	}
	writes, err = joinedTables(cfg, writes)
	if err != nil {
		return nil, err
	}
	// The variables are saved first, so a refused settings write puts every one back as it was.
	for i, change := range changes {
		if err := cfg.SaveEnv(change.name, change.value); err != nil {
			return nil, restoreEnv(cfg, changes[:i], refusal(err, connect.CodeInvalidArgument))
		}
	}
	var notes []string
	noted := cfg.Noting(func(note string) { notes = append(notes, note) })
	held, err := writeAll(noted, writes)
	if err != nil {
		return nil, restoreEnv(cfg, changes, err)
	}
	for _, change := range changes {
		if err := s.settled(cfg, change); err != nil {
			return nil, err
		}
		if change.warning != "" {
			held = append(held, strings.Join(strings.Fields(change.warning), " "))
		}
	}
	settings, saved := s.readBack(l, cfg, writes)
	return &configv1.SetAllResponse{Note: joined(append(append(held, notes...), effect(l, saved))), Settings: settings}, nil
}

// staged resolves key and value, single-line YAML, to the writes that save it, each checked and normalized but nothing written: one
// for a setting, an entry or a field of one, and one for each setting a section's mapping names.
func (g *writing) staged(key, value string) ([]*write, error) {
	w, _, ok := target(g.cfg, key)
	section, isSection := config.Section{}, false
	if !ok {
		if section, isSection = g.cfg.Section(key); !isSection {
			return nil, g.s.unknown(g.cfg, key, true)
		}
	}
	var parsed any
	if err := yaml.Unmarshal([]byte(value), &parsed); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("The value for %s is not valid single-line YAML: %s. Nothing was "+
			"changed.", key, strings.TrimPrefix(err.Error(), "yaml: ")))
	}
	if isSection {
		sent, mapping := parsed.(map[string]any)
		if !mapping {
			return nil, sectionRefusal(g.cfg, section, key)
		}
		return g.sectionWrites(section.Key, sent)
	}
	if err := g.prepare(&w, parsed); err != nil {
		return nil, err
	}
	return []*write{&w}, nil
}

// envStaged checks value, single-line YAML, as the new text of the .env variable key, writing nothing.
func (s *service) envStaged(cfg *config.Config, key, value string) (envChange, error) {
	if locked := cfg.Lock(key); locked != nil {
		return envChange{}, refusal(locked, connect.CodePermissionDenied)
	}
	text, scalar, err := scalarText(value)
	if err != nil {
		return envChange{}, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("The value for %s is not valid single-line YAML: %s. "+
			"Nothing was changed.", strings.ToUpper(key), strings.TrimPrefix(err.Error(), "yaml: ")))
	}
	if !scalar {
		return envChange{}, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%s is a keys file variable and only accepts a single "+
			"line of text, not a list or map. Nothing was changed.", strings.ToUpper(key)))
	}
	return s.envChecked(cfg, key, text)
}

// restoreEnv puts the .env variables changes saved back as they were after refused, a Connect error, stopped the write they belong to,
// and returns refused, saying as well any variable it could not put back.
func restoreEnv(cfg *config.Config, changes []envChange, refused error) error {
	var failed []string
	for i := len(changes) - 1; i >= 0; i-- {
		if back := cfg.RestoreEnv(changes[i].name, changes[i].old, changes[i].had); back != nil {
			failed = append(failed, sentence(back.Error()))
		}
	}
	return unrestored(refused, failed)
}

// unrestored returns refused, the Connect error that stopped a write, with failed, the sentences of the .env variables the write could
// not put back, said after its own sentence. It keeps the code and the details of refused, and returns refused itself when every
// variable went back.
func unrestored(refused error, failed []string) error {
	if len(failed) == 0 {
		return refused
	}
	message := refused.Error()
	failure, ok := refused.(*connect.Error)
	if ok {
		message = failure.Message()
	}
	out := connect.NewError(connect.CodeOf(refused), sentence(message)+" Putting the keys file back failed as well: "+strings.Join(failed, " "))
	if !ok {
		return out.WithCause(refused)
	}
	for _, detail := range failure.Details() {
		out = out.WithDetail(detail)
	}
	return out.WithCause(failure.Unwrap())
}

// nested refuses writes when one of them writes inside the value another writes whole, which one write cannot save both of.
func nested(writes []*write) error {
	for _, outer := range writes {
		for _, inner := range writes {
			if outer == inner {
				continue
			}
			if strings.HasPrefix(strings.ToLower(inner.setting.Key), strings.ToLower(outer.setting.Key)+".") {
				return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%s is inside %s, so one call cannot save both. Nothing was "+
					"changed. Put the change to %s in the value of %s, or save them in two calls.", inner.setting.Key, outer.setting.Key,
					inner.setting.Key, outer.setting.Key))
			}
		}
	}
	return nil
}

// joinedTables returns writes with the writes inside one table that holds default entries and is not in the settings file yet merged
// into one write of the whole table: each of them alone would write the default entries with its own change only.
func joinedTables(cfg *config.Config, writes []*write) ([]*write, error) {
	inside := map[string][]*write{}
	for _, w := range writes {
		if w.inside != "" && filled(w.whole.DefaultValue()) && !cfg.Holds(w.whole.Key) {
			inside[w.whole.Key] = append(inside[w.whole.Key], w)
		}
	}
	var out []*write
	done := map[string]bool{}
	for _, w := range writes {
		group := inside[w.whole.Key]
		if w.inside == "" || len(group) < 2 {
			out = append(out, w)
			continue
		}
		if done[w.whole.Key] {
			continue
		}
		done[w.whole.Key] = true
		whole := cfg.Written(w.whole.Key)
		for _, each := range group {
			if each.changes {
				whole = placed(each.whole, each.inside, whole, each.value)
			}
		}
		joined := &write{setting: w.whole, whole: w.whole, section: w.section, known: true, sent: whole, value: whole, changes: true}
		if err := joined.check(); err != nil {
			return nil, err
		}
		out = append(out, joined)
	}
	return out, nil
}

// readBack returns the settings writes saved, read back as Get builds them, each once: the setting or field each write ends at when Get
// reads one there, then the table setting holding an entry or a field a write saved. It also returns the settings the note about the
// save speaks of: those the writes end at, or the table for a write of an entry or a field Get does not read on its own. A setting the
// save made disappear, such as the settings of a removed entry, is left out.
func (s *service) readBack(l *lang.Language, cfg *config.Config, writes []*write) ([]*configv1.Setting, []*configv1.Setting) {
	var out, saved []*configv1.Setting
	read := map[string]*configv1.Setting{}
	readOnce := func(key string) *configv1.Setting {
		folded := strings.ToLower(key)
		if setting, done := read[folded]; done {
			return setting
		}
		setting, err := s.read(l, cfg, key)
		if err != nil {
			setting = nil
		}
		read[folded] = setting
		if setting != nil {
			out = append(out, setting)
		}
		return setting
	}
	spoken := map[*configv1.Setting]bool{}
	speak := func(setting *configv1.Setting) {
		if setting != nil && !spoken[setting] {
			spoken[setting] = true
			saved = append(saved, setting)
		}
	}
	for _, w := range writes {
		if w.inside == "" {
			speak(readOnce(w.setting.Key))
			continue
		}
		if field, ok := w.whole.EntryField(w.inside); ok {
			speak(readOnce(field.Key))
		}
	}
	for _, w := range writes {
		if w.inside == "" {
			continue
		}
		table := readOnce(w.whole.Key)
		if _, ok := w.whole.EntryField(w.inside); !ok {
			speak(table)
		}
	}
	return out, saved
}

// effect says what a person is told once the settings saved are saved, in language l: the value of each one an environment variable
// overrides, the values an administrator overrides, and when the others take effect.
func effect(l *lang.Language, saved []*configv1.Setting) string {
	type said struct {
		kind     string
		variable string
		titles   []string
	}
	var groups []*said
	group := func(kind, variable, title string) {
		for _, each := range groups {
			if each.kind == kind && each.variable == variable {
				each.titles = append(each.titles, title)
				return
			}
		}
		groups = append(groups, &said{kind: kind, variable: variable, titles: []string{title}})
	}
	for _, setting := range saved {
		title := cmp.Or(setting.GetTitle(), setting.GetKey())
		switch setting.GetSource() {
		case configv1.Source_SOURCE_ENVIRONMENT:
			group("environment", setting.GetVariable(), title)
		case configv1.Source_SOURCE_MANAGED:
			group("managed", "", title)
		default:
			group(setting.GetApply().String(), "", title)
		}
	}
	var out []string
	for _, each := range groups {
		titles := l.List(each.titles...)
		switch each.kind {
		case "environment":
			out = append(out, fmt.Sprintf(l.Copy("note:saved:environment", "Saved %s, but the environment variable %s overrides it."), titles,
				each.variable))
		case "managed":
			if len(each.titles) == 1 {
				out = append(out, fmt.Sprintf(l.Copy("note:saved:managed", "Saved %s, but your administrator's value overrides it."), titles))
				continue
			}
			out = append(out, fmt.Sprintf(l.Copy("note:saved:managed_many", "Saved %s, but your administrator's values override them."),
				titles))
		case configv1.Apply_APPLY_NEXT_MESSAGE.String():
			out = append(out, fmt.Sprintf(l.Copy("note:saved:next_message", "Saved %s, effective from your next message."), titles))
		case configv1.Apply_APPLY_NEW_SESSIONS.String():
			out = append(out, fmt.Sprintf(l.Copy("note:saved:new_sessions", "Saved %s, effective in new sessions."), titles))
		case configv1.Apply_APPLY_RESTART.String():
			out = append(out, fmt.Sprintf(l.Copy("note:saved:restart", "Saved %s, effective after icebath restarts."), titles))
		default:
			out = append(out, fmt.Sprintf(l.Copy("note:saved:now", "Saved %s."), titles))
		}
	}
	return strings.Join(out, " ")
}

// joined returns the notes that are not empty, each with its spaces folded, one after another.
func joined(notes []string) string {
	var out []string
	for _, note := range notes {
		if note = strings.Join(strings.Fields(note), " "); note != "" {
			out = append(out, note)
		}
	}
	return strings.Join(out, " ")
}

// scalarText extracts the unquoted scalar string from YAML input, returning false for lists or maps.
func scalarText(written string) (string, bool, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(written), &doc); err != nil {
		return "", false, err
	}
	node := &doc
	if node.Kind == yaml.DocumentNode {
		if len(node.Content) == 0 {
			return "", true, nil
		}
		node = node.Content[0]
	}
	switch {
	case node.Kind == 0:
		return "", true, nil
	case node.Kind != yaml.ScalarNode:
		return "", false, nil
	case node.ShortTag() == "!!null":
		return "", true, nil
	}
	return node.Value, true, nil
}
