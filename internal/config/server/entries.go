package server

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// writing is one request that writes settings: the profile it writes, the language its refusals are said in, the unit a bare number
// given for the setting it names counts in, and whether the person confirmed the consent text of every toggle it turns on.
type writing struct {
	s         *service
	cfg       *config.Config
	l         *lang.Language
	tag       string
	consented bool
}

// writes starts a request that writes cfg's settings, said in the language of ctx.
func (s *service) writes(ctx context.Context, cfg *config.Config, tag string, consented bool) *writing {
	return &writing{s: s, cfg: cfg, l: lang.Of(ctx), tag: strings.TrimSpace(tag), consented: consented}
}

// spot is a place a write reaches inside the setting it writes: the declared setting the value there belongs to, the key of that
// value, the name the setting's words are translated by, and the section its domain resolves against.
type spot struct {
	setting config.Setting
	key, id string
	section config.Section
	// label names the entry the value sits in for a refusal, such as "Servers prod", or is empty for a setting of its own
	label string
}

// refused turns err, the reason a rule of the setting at refuses a value, into an InvalidArgument error said as a whole sentence, after
// the entry the value sits in when it sits in one.
func (g *writing) refused(at spot, err error) error {
	if at.label == "" {
		return invalid(err)
	}
	return connect.NewError(connect.CodeInvalidArgument, sentence(at.label+": "+err.Error()))
}

// labelOf returns how a refusal names the entry name of the table at: the table's title and the name.
func (g *writing) labelOf(at spot, name string) string {
	return g.title(at) + " " + name
}

// end is where a write ends: a value of a declared setting or field (at, declared), a whole entry of the table at (entry, name), or a
// whole group of fields within an entry of the table at (group). A write that ends at a field the table does not declare is none of
// these.
type end struct {
	at       spot
	declared bool
	entry    bool
	name     string
	// group holds the fields of the group, groupKey its key and prefix the declared keys of the groups down to it, each with a dot after
	// it. name is then the name of the entry the group sits in.
	group    *config.Entry
	groupKey string
	prefix   string
	// parent is the section the fields of an entry or a group resolve their domains against
	parent config.Section
}

// prepare checks value, the new value w writes, by every rule the settings it reaches declare, and normalizes it: input in the unit
// the request names, the settings a feature manages through its own service, the fields, names and needed fields of the entries of a
// table or a record list, the consent a toggle asks for, the kind and bounds Check enforces, and the stored secrets a mask sent back
// keeps.
func (g *writing) prepare(w *write, value any) error {
	reached, err := g.reach(w)
	if err != nil {
		return err
	}
	switch {
	case reached.declared:
		// The target's own schema, which treats a blank text field of an entry as empty rather than as a reset.
		reached.at.setting = w.setting
		if !untouched(w.setting, value) {
			input, err := w.setting.InputIn(value, g.tag)
			if err != nil {
				return invalid(err)
			}
			if value, err = g.inner(reached.at, input); err != nil {
				return err
			}
		}
	case reached.entry:
		if value, err = g.entry(reached.at, reached.name, value); err != nil {
			return err
		}
	case reached.group != nil:
		group, ok := value.(map[string]any)
		if !ok && value != nil {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf(g.l.Copy("refusal:config_entries:group",
				"%s must be a set of named values, such as %s. Nothing was changed."), reached.groupKey, someOf(fieldKeys(reached.group))))
		}
		if ok {
			was, _ := g.cfg.Written(reached.groupKey).(map[string]any)
			label := g.labelOf(reached.at, reached.name)
			value, err = g.fields(reached.at, reached.parent, reached.group, reached.groupKey, reached.prefix, label, group, was)
			if err != nil {
				return err
			}
		}
	}
	w.sent = value
	w.value, w.changes = g.cfg.Restored(w.whole, w.inside, value)
	if !w.changes {
		return nil
	}
	if err := w.check(); err != nil {
		return err
	}
	if err := g.needs(w); err != nil {
		return err
	}
	if reached.declared {
		return g.consent(reached.at, w.checked, g.cfg.Get(reached.at.key))
	}
	return nil
}

// untouched reports whether value keeps what setting holds as it is: the mask of a secret sent back.
func untouched(setting config.Setting, value any) bool {
	text, ok := value.(string)
	return ok && text == config.Hidden && setting.Secret
}

// reach follows w from the setting it writes to the place it ends at, and refuses it on the way when it changes what a feature manages
// through its own service: a custom setting, a custom field of an entry or of a table nested in one, and an entry of a custom table,
// which the write would add, remove or replace whole.
func (g *writing) reach(w *write) (end, error) {
	top := spot{setting: w.whole, key: w.whole.Key, id: w.whole.Key, section: w.section}
	if w.inside == "" {
		if w.whole.Custom {
			return end{}, g.customRefusal(top)
		}
		return end{at: top, declared: true}, nil
	}
	return g.reachIn(top, w.inside)
}

// reachIn follows inside, a path within the table at, as reach does.
func (g *writing) reachIn(at spot, inside string) (end, error) {
	table := at.setting
	name, rest, more := config.Cut(inside)
	entryKey := at.key + "." + config.Escape(name)
	held, _ := g.cfg.Written(at.key).(map[string]any)
	_, there := entryNamed(held, name, table.Entry != nil && table.Entry.IgnoreCase)
	// A field of an entry a custom table holds is the table's plain setting, but adding the entry through it is the table's own change.
	if table.Custom && (!more || !there) {
		return end{}, g.customRefusal(at)
	}
	if table.Entry == nil {
		return end{}, nil
	}
	_, single := one(table)
	// A write inside an entry the table does not hold yet, or to the value of one, adds the entry, which takes a name the table allows.
	// A write of a whole entry has its name checked with the entry.
	if !there && (more || single) {
		if err := g.named(at, name); err != nil {
			return end{}, err
		}
	}
	parent := entrySection(at.section, g.s.managed(table))
	if field, single := one(table); single {
		field.Key, field.Secret = entryKey, field.Secret || table.Secret
		here := spot{setting: field, key: entryKey, id: at.id + "/", section: parent}
		switch {
		case field.Custom:
			return end{}, g.customRefusal(here)
		case !more:
			return end{at: here, declared: true}, nil
		case field.Kind() == config.Table:
			return g.reachIn(here, rest)
		}
		return end{}, nil
	}
	if !more {
		return end{at: at, entry: true, name: name, parent: parent}, nil
	}
	return g.reachField(at, parent, table.Entry, name, entryKey, "", rest)
}

// reachField follows inside, a path within the fields of entry, the declared fields of the entry name of the table at or of a group
// within one, as reach does. key is the key of the entry or group, and prefix the declared keys of the groups passed through, each with
// a dot after it.
func (g *writing) reachField(at spot, parent config.Section, entry *config.Entry, name, key, prefix, inside string) (end, error) {
	table := at.setting
	head, rest, more := config.Cut(inside)
	part, grouped, declared := entry.Declared(head)
	switch {
	case !declared:
		if table.Custom {
			return end{}, g.customRefusal(at)
		}
		return end{}, nil
	case grouped && !more:
		return end{at: at, group: part.Entry, groupKey: key + "." + config.Escape(part.Key), prefix: prefix + part.Key + ".",
			parent: parent, name: name}, nil
	case grouped:
		return g.reachField(at, parent, part.Entry, name, key+"."+config.Escape(part.Key), prefix+part.Key+".", rest)
	}
	fieldKey := key + "." + config.Escape(part.Key)
	here := spot{key: fieldKey, id: at.id + "/" + prefix + part.Key, section: parent}
	part.Key, part.Secret = fieldKey, part.Secret || table.Secret
	here.setting = part
	switch {
	case part.Custom:
		return end{}, g.customRefusal(here)
	case !more:
		return end{at: here, declared: true}, nil
	case part.Kind() == config.Table:
		return g.reachIn(here, rest)
	}
	return end{}, nil
}

// customRefusal refuses a write to the setting at, which the feature its domain names manages: a custom setting, or the custom table
// whose entries the write would add, remove or replace.
func (g *writing) customRefusal(at spot) error {
	setting := at.setting
	domain := config.EffectiveDomain(at.section, g.s.managed(setting))
	title := g.l.Copy("setting:"+at.id+":title", cmp.Or(setting.Title, setting.Key))
	var message string
	switch {
	case domain != nil && domain.Service != "":
		label := cmp.Or(g.l.Copy("domain:"+domain.Domain+":label", domain.Label), domain.Domain, domain.Service)
		message = fmt.Sprintf(g.l.Copy("refusal:config_custom:text", "%s is managed by %s. Change it with %s."), title, label,
			domain.Service)
		if setting.Slash != "" {
			message = fmt.Sprintf(g.l.Copy("refusal:config_custom:slash", "%s is managed by %s. Change it with %s or /%s."), title,
				label, domain.Service, setting.Slash)
		}
	case setting.Slash != "":
		message = fmt.Sprintf(g.l.Copy("refusal:config_custom:command", "%s is managed by the feature that owns it. Change it with /%s."),
			title, setting.Slash)
	default:
		message = fmt.Sprintf(g.l.Copy("refusal:config_custom:alone", "%s is managed by the feature that owns it, so settings cannot "+
			"change it."), title)
	}
	return connect.NewError(connect.CodeFailedPrecondition, message).WithDetail(&connect.ErrorDetail{Type: CustomRefusal})
}

// consent refuses value when it turns on the toggle at, which asks for consent before it turns on, while current, the value it holds
// now, leaves it off, unless the person confirmed the consent text. Turning a toggle off never needs it.
func (g *writing) consent(at spot, value, current any) error {
	setting := at.setting
	if g.consented || setting.Consent == "" || setting.Kind() != config.Toggle || !g.on(setting, value) || g.on(setting, current) {
		return nil
	}
	text := strings.TrimSpace(g.l.Copy("setting:"+at.id+":consent", setting.Consent))
	confirm := g.l.Copy("refusal:config_consent:confirm", "Confirm to enable it.")
	return connect.NewError(connect.CodeFailedPrecondition, text+" "+confirm).WithDetail(&connect.ErrorDetail{Type: ConsentRefusal})
}

// on reports whether value turns the toggle setting on, a reference read through the profile's variables and nothing standing for the
// default.
func (g *writing) on(setting config.Setting, value any) bool {
	if value == nil {
		value = setting.DefaultValue()
	}
	if text, ok := value.(string); ok && config.Referencing(text) {
		value = g.cfg.Expanded(text)
	}
	checked, err := setting.Check(value)
	on, _ := checked.(bool)
	return err == nil && on
}

// inner normalizes value, the new value of the setting at, by what the setting declares about the entries it holds when it is a table
// or a list of records, and hands any other value back as it is.
func (g *writing) inner(at spot, value any) (any, error) {
	setting := at.setting
	switch {
	case setting.Entry == nil:
		return value, nil
	case setting.Kind() == config.Table:
		return g.entries(at, value)
	case setting.Kind() == config.List && setting.Things():
		return g.records(at, value)
	}
	return value, nil
}

// entries normalizes value, the new entries of the table at, entry by entry. An entry that holds what it holds now is kept as it is.
func (g *writing) entries(at spot, value any) (any, error) {
	given, ok := value.(map[string]any)
	if !ok {
		return value, nil
	}
	table := at.setting
	held, _ := g.cfg.Written(at.key).(map[string]any)
	listed, _ := config.Masked(table, held).(map[string]any)
	out := make(map[string]any, len(given))
	seen := map[string]string{}
	for _, name := range sortedKeys(given) {
		item := given[name]
		if table.Entry.IgnoreCase {
			folded := strings.ToLower(name)
			if other, twice := seen[folded]; twice {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf(g.l.Copy("refusal:config_entries:twice",
					"%s holds entries named %s and %s, which name the same %s. Nothing was changed."), g.title(at), other, name,
					g.noun(at)))
			}
			seen[folded] = name
		}
		if was, there := entryNamed(held, name, table.Entry.IgnoreCase); there &&
			(config.Equal(item, held[was]) || config.Equal(item, listed[was]) || table.Secret && untouched(table, item)) {
			out[name] = item
			continue
		}
		normalized, err := g.entry(at, name, item)
		if err != nil {
			return nil, err
		}
		out[name] = normalized
	}
	return out, nil
}

// entry normalizes item, the new value of the entry name of the table at: a new entry takes a name the table allows, and each field
// it holds passes the rules its declaration sets.
func (g *writing) entry(at spot, name string, item any) (any, error) {
	if item == nil {
		return nil, nil
	}
	table := at.setting
	held, _ := g.cfg.Written(at.key).(map[string]any)
	was, there := entryNamed(held, name, table.Entry.IgnoreCase)
	if !there {
		if err := g.named(at, name); err != nil {
			return nil, err
		}
	}
	entryKey := at.key + "." + config.Escape(name)
	parent := entrySection(at.section, g.s.managed(table))
	label := g.labelOf(at, name)
	if field, single := one(table); single {
		field.Key, field.Secret = entryKey, field.Secret || table.Secret
		return g.field(spot{setting: field, key: entryKey, id: at.id + "/", section: parent, label: label}, item, held[was])
	}
	if table.Secret && untouched(table, item) {
		return item, nil
	}
	group, ok := item.(map[string]any)
	if !ok {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf(g.l.Copy("refusal:config_entries:shape",
			"%s %s must be a set of named values, such as %s. Nothing was changed."), g.title(at), name, someOf(fieldKeys(table.Entry))))
	}
	prior, _ := held[was].(map[string]any)
	return g.fields(at, parent, table.Entry, entryKey, "", label, group, prior)
}

// records normalizes value, the new records of the list at: a record that is one the list holds now is kept as it is.
func (g *writing) records(at spot, value any) (any, error) {
	given, ok := value.([]any)
	if !ok {
		return value, nil
	}
	held, _ := g.cfg.Written(at.key).([]any)
	listed, _ := config.Masked(at.setting, held).([]any)
	parent := entrySection(at.section, g.s.managed(at.setting))
	out := make([]any, len(given))
	for i, item := range given {
		same := func(other any) bool { return config.Equal(other, item) }
		group, isGroup := item.(map[string]any)
		if !isGroup || slices.ContainsFunc(held, same) || slices.ContainsFunc(listed, same) {
			out[i] = item
			continue
		}
		var prior map[string]any
		if i < len(held) {
			prior, _ = held[i].(map[string]any)
		}
		label := g.labelOf(at, recordName(g.noun(at), at.setting, i, item))
		normalized, err := g.fields(at, parent, at.setting.Entry, at.key+"."+strconv.Itoa(i), "", label, group, prior)
		if err != nil {
			return nil, err
		}
		out[i] = normalized
	}
	return out, nil
}

// fields normalizes group, the fields of an entry of the table at or of a group of fields within one, whose key is key: each declared
// field passes the rules of its declaration and is written in its declared spelling, and a field the entry does not declare is kept as
// written. prefix is the declared keys of the groups passed through, each with a dot after it, label how a refusal names the entry, and
// was the fields as written now.
func (g *writing) fields(at spot, parent config.Section, entry *config.Entry, key, prefix, label string, group,
	was map[string]any) (map[string]any, error) {
	out := make(map[string]any, len(group))
	seen := map[string]string{}
	for _, name := range sortedKeys(group) {
		item := group[name]
		part, grouped, declared := entry.Declared(name)
		if !declared {
			out[name] = item
			continue
		}
		spelled := part.Key
		if other, twice := seen[strings.ToLower(spelled)]; twice {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf(g.l.Copy("refusal:config_entries:field_twice",
				"%s holds %s and %s, which name the same field. Nothing was changed."), key, other, name))
		}
		seen[strings.ToLower(spelled)] = name
		fieldKey := key + "." + config.Escape(spelled)
		prior := fieldNamed(was, spelled)
		if grouped {
			inner, ok := item.(map[string]any)
			switch {
			case item == nil:
				out[spelled] = nil
				continue
			case !ok:
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf(g.l.Copy("refusal:config_entries:group",
					"%s must be a set of named values, such as %s. Nothing was changed."), fieldKey, someOf(fieldKeys(part.Entry))))
			}
			priorGroup, _ := prior.(map[string]any)
			normalized, err := g.fields(at, parent, part.Entry, fieldKey, prefix+spelled+".", label, inner, priorGroup)
			if err != nil {
				return nil, err
			}
			out[spelled] = normalized
			continue
		}
		id := at.id + "/" + prefix + spelled
		part.Key, part.Secret = fieldKey, part.Secret || at.setting.Secret
		normalized, err := g.field(spot{setting: part, key: fieldKey, id: id, section: parent, label: label}, item, prior)
		if err != nil {
			return nil, err
		}
		out[spelled] = normalized
	}
	return out, nil
}

// field normalizes item, the new value of the declared field at inside an entry value, by the field's rules: InputIn and Check, the
// path it names, the entries it holds when it is a table, and the consent it asks for when it is a toggle. was is the value the field
// holds as written now: a custom field keeps it, and a toggle that was off needs consent to turn on.
func (g *writing) field(at spot, item, was any) (any, error) {
	setting := at.setting
	if untouched(setting, item) {
		return item, nil
	}
	if setting.Custom && !config.Equal(item, was) && !config.Equal(item, config.Masked(setting, was)) {
		return nil, g.customRefusal(at)
	}
	if item == nil {
		return nil, nil
	}
	input, err := setting.InputIn(item, "")
	if err != nil {
		return nil, g.refused(at, err)
	}
	normalized, err := g.inner(at, input)
	if err != nil {
		return nil, err
	}
	checked, err := setting.Check(normalized)
	if err != nil {
		return nil, g.refused(at, err)
	}
	located, err := setting.Located(checked)
	if err != nil {
		return nil, g.refused(at, err)
	}
	if err := g.consent(at, checked, was); err != nil {
		return nil, err
	}
	return located, nil
}

// named refuses name, the name of an entry the table at does not hold yet, when it is blank, or when the table takes only the names it
// lists and does not list it. A name something that is not running now may list again is no mistake and is taken.
func (g *writing) named(at spot, name string) error {
	entry := at.setting.Entry
	if strings.TrimSpace(name) == "" {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf(g.l.Copy("refusal:config_entries:nameless",
			"Every %s in %s needs a name. Nothing was changed."), g.noun(at), g.title(at)))
	}
	if entry.Names == nil || entry.Away != nil && entry.Away(g.cfg, name) {
		return nil
	}
	names := entry.Names()
	if slices.ContainsFunc(names, func(option config.Option) bool {
		return option.Value == name || entry.IgnoreCase && strings.EqualFold(option.Value, name)
	}) {
		return nil
	}
	message := fmt.Sprintf(g.l.Copy("refusal:config_entries:unlisted", "%s takes no %s named %s. Nothing was changed."), g.title(at),
		g.noun(at), name)
	if len(names) > 0 {
		titles := make([]string, len(names))
		for i, option := range names {
			titles[i] = cmp.Or(option.Title, option.Value)
		}
		message += " " + fmt.Sprintf(g.l.Copy("refusal:config_entries:valid", "Valid %s: %s."), strs.Plural(g.noun(at)), someOf(titles))
	}
	return connect.NewError(connect.CodeInvalidArgument, message)
}

// title returns the title of the setting at in the request's language.
func (g *writing) title(at spot) string {
	return g.l.Copy("setting:"+at.id+":title", cmp.Or(at.setting.Title, at.setting.Key))
}

// noun returns the noun for one entry of the table at in the request's language.
func (g *writing) noun(at spot) string {
	noun := "entry"
	if at.setting.Entry != nil {
		noun = cmp.Or(at.setting.Entry.Noun, noun)
	}
	return g.l.Copy("setting:"+at.id+":noun", noun)
}

// needs refuses w when an entry it adds or changes leaves blank a field every entry needs, at any depth of the setting it writes.
func (g *writing) needs(w *write) error {
	if w.whole.Entry == nil {
		return nil
	}
	before := g.cfg.Written(w.whole.Key)
	after := w.value
	if w.inside != "" {
		after = placed(w.whole, w.inside, before, w.value)
	}
	return g.lacking(spot{setting: w.whole, key: w.whole.Key, id: w.whole.Key, section: w.section}, after, before)
}

// lacking refuses after, the entries of the table or the records of the list at once a write is made, when an entry the write adds or
// changes leaves blank a field every entry needs. before holds the entries as written now, and an entry equal to one of them is not
// looked at again.
func (g *writing) lacking(at spot, after, before any) error {
	table := at.setting
	if table.Entry == nil {
		return nil
	}
	switch table.Kind() {
	case config.Table:
		now, _ := after.(map[string]any)
		was, _ := before.(map[string]any)
		for _, name := range sortedKeys(now) {
			prior, there := entryNamed(was, name, table.Entry.IgnoreCase)
			if there && config.Equal(now[name], was[prior]) {
				continue
			}
			if err := g.lackingEntry(at, name, now[name], was[prior]); err != nil {
				return err
			}
		}
	case config.List:
		now, _ := after.([]any)
		was, _ := before.([]any)
		for i, record := range now {
			if slices.ContainsFunc(was, func(prior any) bool { return config.Equal(prior, record) }) {
				continue
			}
			if err := g.lackingEntry(at, recordName(g.noun(at), table, i, record), record, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// lackingEntry refuses item, the entry name of the table at once a write is made, when it leaves blank a field every entry needs, and
// looks the same way at the entries of each table its fields hold. prior is the entry as written now.
func (g *writing) lackingEntry(at spot, name string, item, prior any) error {
	if item == nil {
		return nil
	}
	table := at.setting
	if missing := table.Needed(item); len(missing) > 0 {
		field := missing[0]
		id := at.id + "/" + field.Key
		return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf(g.l.Copy("refusal:config_entries:needed", "%s %s: %s is required."),
			g.title(at), name, g.l.Copy("setting:"+id+":title", cmp.Or(field.Title, field.Key))))
	}
	entryKey := at.key + "." + config.Escape(name)
	if field, single := one(table); single {
		field.Key = entryKey
		return g.lacking(spot{setting: field, key: entryKey, id: at.id + "/", section: at.section}, item, prior)
	}
	fields, _ := item.(map[string]any)
	priors, _ := prior.(map[string]any)
	for _, field := range table.Entry.Fields {
		if field.Entry == nil || field.Key == "" {
			continue
		}
		declaredKey := field.Key
		field.Key = entryKey + "." + declaredKey
		inner := spot{setting: field, key: field.Key, id: at.id + "/" + declaredKey, section: at.section}
		if err := g.lacking(inner, fieldAt(fields, declaredKey), fieldAt(priors, declaredKey)); err != nil {
			return err
		}
	}
	return nil
}

// recordName returns how a message names record, the record at index i of the list table: by its first field when that holds text
// that is not secret, else by noun and its place in the list.
func recordName(noun string, table config.Setting, i int, record any) string {
	if fields, ok := record.(map[string]any); ok && len(table.Entry.Fields) > 0 && !table.Entry.Fields[0].Secret {
		if text, ok := fieldAt(fields, table.Entry.Fields[0].Key).(string); ok && strings.TrimSpace(text) != "" {
			return text
		}
	}
	return noun + " " + strconv.Itoa(i+1)
}

// fieldKeys returns the keys of the fields entry declares, a field of a group by its dotted key.
func fieldKeys(entry *config.Entry) []string {
	var out []string
	for _, field := range entry.Fields {
		if field.Key != "" {
			out = append(out, field.Key)
		}
	}
	return out
}

// entryNamed returns the name held uses for the entry name: name itself when held has it, else, when names ignore letter case, the
// first name in order that differs from it only in case.
func entryNamed(held map[string]any, name string, ignoreCase bool) (string, bool) {
	if _, ok := held[name]; ok {
		return name, true
	}
	if !ignoreCase {
		return "", false
	}
	for _, have := range sortedKeys(held) {
		if strings.EqualFold(have, name) {
			return have, true
		}
	}
	return "", false
}

// fieldNamed returns the value fields holds for the declared field name, matched without regard to letter case, or nil.
func fieldNamed(fields map[string]any, name string) any {
	if have, ok := entryNamed(fields, name, true); ok {
		return fields[have]
	}
	return nil
}

// fieldAt returns the value fields holds for the declared field key, dotted when the field sits in a group, each part matched without
// regard to letter case, or nil.
func fieldAt(fields map[string]any, key string) any {
	var value any = fields
	for _, part := range strings.Split(key, ".") {
		held, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value = fieldNamed(held, part)
	}
	return value
}

// placed returns entries, what table holds, with value put at inside, a path within the table: an entry name matched as the table
// matches names, a declared field or group without regard to letter case and in its declared spelling, and an undeclared field
// exactly. A path through a value that is not a set of named values leaves entries as they are.
func placed(table config.Setting, inside string, entries, value any) any {
	name, rest, more := config.Cut(inside)
	held, ok := entries.(map[string]any)
	if !ok && entries != nil {
		return entries
	}
	out := maps.Clone(held)
	if out == nil {
		out = map[string]any{}
	}
	at := name
	if table.Entry != nil {
		if have, there := entryNamed(held, name, table.Entry.IgnoreCase); there {
			at = have
		}
	}
	switch field, single := one(table); {
	case !more:
		out[at] = value
	case single && field.Kind() == config.Table:
		out[at] = placed(field, rest, held[at], value)
	case single || table.Entry == nil:
		return entries
	default:
		out[at] = placedField(table.Entry, rest, held[at], value)
	}
	return out
}

// placedField returns fields, the fields of an entry that entry declares, with value put at inside as placed puts it.
func placedField(entry *config.Entry, inside string, fields, value any) any {
	head, rest, more := config.Cut(inside)
	held, ok := fields.(map[string]any)
	if !ok && fields != nil {
		return fields
	}
	out := maps.Clone(held)
	if out == nil {
		out = map[string]any{}
	}
	part, grouped, declared := entry.Declared(head)
	at := head
	if declared {
		at = part.Key
		// The field as written in another spelling moves to the declared one, as the settings file reads it.
		if have, there := entryNamed(held, part.Key, true); there && have != at {
			delete(out, have)
			out[at] = held[have]
		}
	}
	switch {
	case !more:
		out[at] = value
	case grouped:
		out[at] = placedField(part.Entry, rest, out[at], value)
	case declared && part.Kind() == config.Table:
		out[at] = placed(part, rest, out[at], value)
	default:
		return fields
	}
	return out
}
