package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/config/credential"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/server"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

// Value a secret shows once it is set, the secret itself never leaving the server
const masked = config.Hidden

var kinds = map[config.Kind]configv1.Kind{
	config.Text:   configv1.Kind_KIND_TEXT,
	config.Number: configv1.Kind_KIND_NUMBER,
	config.Toggle: configv1.Kind_KIND_TOGGLE,
	config.Choice: configv1.Kind_KIND_CHOICE,
	config.List:   configv1.Kind_KIND_LIST,
	config.Table:  configv1.Kind_KIND_TABLE,
	// A length of time, its value the number of its unit
	config.Duration: configv1.Kind_KIND_DURATION,
}

var applies = map[config.Apply]configv1.Apply{
	config.NextMessage: configv1.Apply_APPLY_NEXT_MESSAGE,
	config.NewSessions: configv1.Apply_APPLY_NEW_SESSIONS,
	config.Restart:     configv1.Apply_APPLY_RESTART,
}

var sources = map[config.Source]configv1.Source{
	config.FromDefault:     configv1.Source_SOURCE_DEFAULT,
	config.FromFile:        configv1.Source_SOURCE_FILE,
	config.FromEnvironment: configv1.Source_SOURCE_ENVIRONMENT,
	config.FromManaged:     configv1.Source_SOURCE_MANAGED,
}

type service struct {
	config *config.Config
	// Kinds of provider, whose key variables config check and config show list
	providers *provider.Registry
	// What else changes when config set or unset writes a credential variable of the profile's .env
	credentials Credentials
	// The chat apps config show lists, and config check names when they could connect but are turned off
	apps Apps
	// What config check says of the tools of the places as the settings save them
	places Places
	// What each registered setting is whatever value a profile holds, kept from one answer to the next
	shapes shapes
}

// The chat apps of a profile: the host of the chat apps
type Apps interface {
	// Calls each for every chat app of the profile of the settings, with what a user calls the app and whether the profile has it
	// turned on with all it needs to connect
	Apps(cfg *config.Config, each func(title string, set bool))
}

// What the chat apps of a profile that could connect are doing while turned off: an ability of the host of the chat apps
type Idle interface {
	// Calls each for every chat app of the profile of the settings that has what it needs to connect while it is turned off, with what a
	// user calls the app
	Idle(cfg *config.Config, each func(title string))
}

// The problems of the tools of the places as the settings save them: the tools host
type Places interface {
	// Each problem as a sentence of what is wrong and one of what sets it right
	Problems(cfg *config.Config) []string
}

// What else changes when config set or unset writes a credential variable of the profile's .env: the credentials host
type Credentials interface {
	// After the variable was saved over the value it held: copies of the old value in api key settings take the new one, the providers that
	// read it take it again, and what held back the accounts it is the key of on the old value is cleared
	Saved(cfg *config.Config, name, old, value string) error
	// After the variable was removed: the providers that read it leave it out until it is set again, and copies of its old value in api key
	// settings are removed. Whether a setting held a copy
	Removed(cfg *config.Config, name, old string) (bool, error)
}

func Register(host *server.Server, cfg *config.Config, providers *provider.Registry, credentials Credentials, apps Apps, places Places) {
	host.Register(&service{config: cfg, providers: providers, credentials: credentials, apps: apps, places: places})
}

func (s *service) Mount(services *connect.Server) {
	configv1connect.RegisterConfigServiceHandler(services, s)
}

// Every section in the order the settings screen lists them, the settings of each in the order they were registered, and the groups the
// sections at the top are listed under
func (s *service) List(ctx context.Context, request *configv1.ListRequest) (*configv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	// Every setting is found in the sections as they stand now, made once for the listing
	cfg = cfg.Reading()
	listing := s.shapes.begin()
	response := &configv1.ListResponse{Profile: cfg.Profile()}
	for _, group := range config.Groups() {
		response.Groups = append(response.Groups, &configv1.Group{Id: string(group.ID), Title: group.Title})
	}
	sections := config.Listed(cfg.Sections())
	count := 0
	for _, section := range sections {
		count += len(section.Settings)
	}
	response.Sections, response.Settings = make([]*configv1.Section, 0, len(sections)), make([]*configv1.Setting, 0, count)
	options := !request.GetBare()
	for _, section := range sections {
		response.Sections = append(response.Sections, &configv1.Section{Key: section.Key, Parent: section.Parent, Title: section.Title,
			Description: section.About, Global: cfg.Global(section.Key), Group: string(section.Group), Area: section.Menu(), Into: section.Into})
		for _, setting := range section.Settings {
			if !cfg.Shown(setting) {
				continue
			}
			shaped, value, err := s.describe(cfg, section, setting, setting.Key, options)
			if err != nil {
				return nil, err
			}
			response.Settings = append(response.Settings, shaped.message)
			if request.GetEntries() && setting.Kind() == config.Table && setting.Things() {
				fields, err := s.entryFields(cfg, section, setting, shaped, value, options)
				if err != nil {
					return nil, err
				}
				response.Settings = append(response.Settings, fields...)
			}
		}
	}
	// What the listing found nowhere has left the registry
	s.shapes.sweep(listing)
	spoken(lang.Of(ctx), response)
	return response, nil
}

// The declared fields of every entry the table holds, each a setting keyed below its entry, the entries by name, a name with a dot written
// \. in the keys of its fields. The table's value is the one its own message was filled in with, and each field takes its form from the
// form of the table, drawn once for the answer: EntryField gives, for an entry of any name, the first field declared with the key under the
// entry's key
func (s *service) entryFields(values *config.Config, section config.Section, table config.Setting, shaped *form, whole any,
	options bool) ([]*configv1.Setting, error) {
	held, _ := whole.(map[string]any)
	declared := table.Entry.Fields
	// Index of the field EntryField gives for each declared field: the first declared with its key
	first := make([]int, len(declared))
	for i, field := range declared {
		first[i] = slices.IndexFunc(declared, func(other config.Setting) bool { return other.Key == field.Key })
	}
	// Form of the empty setting EntryField gives for a declared key that holds a dot, drawn once when a field has one
	var odd *form
	var out []*configv1.Setting
	for _, name := range slices.Sorted(maps.Keys(held)) {
		// An entry with a blank name has no field a key could name: it is listed by what it holds, and renamed or removed whole
		if strings.TrimSpace(name) == "" {
			continue
		}
		// An entry with a section of its own, such as a server whose page lists its fields, is listed by that section alone
		if _, own := values.Section(table.Key + "." + config.Escape(name)); own {
			continue
		}
		for i, field := range declared {
			if field.Key == "" {
				continue
			}
			entry, ok := table.EntryField(config.Escape(name) + "." + field.Key)
			drawn := shaped.fields[first[i]]
			if !ok {
				if odd == nil {
					made, err := s.shapes.shape(entry, "", options)
					if err != nil {
						return nil, err
					}
					odd = made
				}
				drawn = odd
			}
			message := copyOf(drawn.message)
			message.Key = entry.Key
			value, err := valued(values, section, entry, drawn, message)
			if err != nil {
				return nil, err
			}
			entryMessage(table, message, value, drawn.secrets)
			out = append(out, message)
		}
	}
	return out, nil
}

func (s *service) Get(ctx context.Context, request *configv1.GetRequest) (*configv1.GetResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetKey()
	// A key no fixed section declares is looked for among the sections that come and go, made once for every read below rather than once
	// for each of them
	if !cfg.Fixed(key) {
		cfg = cfg.Reading()
	}
	section, setting, ok := cfg.Setting(key)
	place, entryOf, table := setting.Key, "", config.Setting{}
	if !ok {
		// A declared field of one entry of a table is a setting of its own too
		if under, path, found := cfg.Under(key); found {
			table = under
			setting, ok = table.EntryField(path)
			section, _, _ = cfg.Setting(table.Key)
			entryOf = table.Key
			if ok {
				place = entryPlace(table, path, setting)
			}
		}
	}
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "There is no setting named "+key+".")
	}
	shaped, value, err := s.describe(cfg, section, setting, place, true)
	if err != nil {
		return nil, err
	}
	if entryOf != "" {
		entryMessage(table, shaped.message, value, shaped.secrets)
	}
	settingSaid(lang.Of(ctx), shaped.message, entryOf)
	return &configv1.GetResponse{Setting: shaped.message}, nil
}

// Place of the declared field of the table's entries that EntryField gave for the path inside the table: the first field declared with
// the key the field's own key ends in, under the place of the table
func entryPlace(table config.Setting, path string, field config.Setting) string {
	name, _, _ := strings.Cut(path, ".")
	key := strings.TrimPrefix(field.Key, table.Key+"."+name+".")
	if at := slices.IndexFunc(table.Entry.Fields, func(declared config.Setting) bool { return declared.Key == key }); at >= 0 {
		return table.Key + "\x00" + strconv.Itoa(at)
	}
	return ""
}

// Marks a declared field of one entry of a table as such. A field the file holds at its default reads as the default: the entry does the
// same without it, and the settings file keeps no empty entry, so a thing with nothing changed is kept by its fields' defaults. The value is
// the one the message was filled in with, written as the message writes it unless the field declares secrets, which the message masks
func entryMessage(table config.Setting, message *configv1.Setting, value any, secrets bool) {
	message.EntryOf = table.Key
	if message.Source != configv1.Source_SOURCE_FILE {
		return
	}
	text, err := message.Value, error(nil)
	if secrets {
		text, err = encode(value)
	}
	if err == nil && same(text, message.DefaultValue) {
		message.Source = configv1.Source_SOURCE_DEFAULT
	}
}

// Whether two values written in YAML are the same value, a whole number and the same number with a point being one
func same(x, y string) bool {
	if x == y {
		return true
	}
	numberX, errX := strconv.ParseFloat(x, 64)
	numberY, errY := strconv.ParseFloat(y, 64)
	return errX == nil && errY == nil && numberX == numberY
}

// Saves a value written in YAML, null putting the default back, once the setting it is for takes it. A part of a table setting, such as one
// entry, takes any value, and a section takes a mapping of its settings, written as one change. A secret sent back as the mask the listing
// answers it with stays as it is kept, and every part of a table or a list sent as the listing answers it stays as the settings file holds
// it, only what changed written. A new key for a secret is kept in the profile's .env and the setting refers to it. The owner of a key that
// guards it checks the write and may make it itself
func (s *service) Set(ctx context.Context, request *configv1.SetRequest) (*configv1.SetResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetKey()
	// A variable of the profile's .env is saved there as config set saves it, its one value the text of the YAML scalar as written
	if s.envKey(cfg, key) {
		if locked := cfg.Lock(key); locked != nil {
			return nil, refusal(locked, connect.CodePermissionDenied)
		}
		text, scalar, err := scalarText(request.GetValue())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		if !scalar {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%s is a variable of the keys file, which holds one line of "+
				"text, so it can't take a list or a set of named values. Nothing was changed.", strings.ToUpper(key)))
		}
		saved, err := s.putEnv(cfg, key, text)
		if err != nil {
			return nil, err
		}
		return &configv1.SetResponse{Note: strings.Join(strings.Fields(saved.GetWarning()), " ")}, nil
	}
	w, _, ok := target(cfg, key)
	section, isSection := config.Section{}, false
	if !ok {
		if section, isSection = cfg.Section(key); !isSection {
			return nil, s.unknown(cfg, key, true)
		}
	}
	var value any
	if err := yaml.Unmarshal([]byte(request.GetValue()), &value); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	// What the owners of the keys say of the writes they make, which the answer carries after what it says of the keys kept in a .env
	var notes []string
	noted := cfg.Noting(func(note string) { notes = append(notes, note) })
	writes := []*write{&w}
	if isSection {
		sent, mapping := value.(map[string]any)
		if !mapping {
			return nil, sectionRefusal(cfg, section, key)
		}
		if writes, err = s.sectionWrites(cfg, section.Key, sent); err != nil {
			return nil, err
		}
	} else if err := w.prepare(cfg, value); err != nil {
		return nil, err
	}
	held, err := writeAll(noted, writes)
	if err != nil {
		return nil, err
	}
	return &configv1.SetResponse{Note: strings.Join(append(held, notes...), " ")}, nil
}

// Text of a value written in YAML that is one scalar, as it is written without its quotes, empty for no value; false for a list or a set of
// named values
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

// Types of the details a refused write carries, so a client tells one refusal from another without reading its words
const (
	// Something above the person decides the key: the administrator, a system that declares the settings, Remote Config or a package manager
	LockedRefusal = "config_key_locked"
	// This run leaves the settings files out
	IgnoredRefusal = "config_ignored"
	// The value puts a masked copy of a key where a key is kept
	MaskRefusal = "config_masked"
	// The key would make a name beside one that holds it with a dot, which no read finds
	PhantomRefusal = "config_phantom"
	// A settings file that does not read or parse, which the write would replace
	UnreadableRefusal = "config_unreadable"
	// The folder of the profile is gone
	GoneRefusal = "config_profile_gone"
)

// Error of a write as the caller reads it: a refusal of the settings by its type, with the detail that names it, and any other error with
// the code given. A refusal already made is left as it is
func refusal(err error, otherwise connect.Code) error {
	if refused, ok := err.(*connect.Error); ok {
		return refused
	}
	code, kind := otherwise, ""
	switch {
	case refusedAs[*config.LockedError](err):
		code, kind = connect.CodePermissionDenied, LockedRefusal
	case refusedAs[*config.IgnoredError](err):
		code, kind = connect.CodeFailedPrecondition, IgnoredRefusal
	case refusedAs[*credential.MaskError](err):
		code, kind = connect.CodeInvalidArgument, MaskRefusal
	case refusedAs[*config.PhantomError](err):
		code, kind = connect.CodeInvalidArgument, PhantomRefusal
	case refusedAs[*config.ReadError](err), refusedAs[*config.RefusedError](err):
		code, kind = connect.CodeFailedPrecondition, UnreadableRefusal
	case refusedAs[*config.GoneError](err):
		code, kind = connect.CodeNotFound, GoneRefusal
	}
	refused := server.Refuse(code, err)
	if kind != "" {
		refused = refused.WithDetail(&connect.ErrorDetail{Type: kind})
	}
	return refused
}

// Whether the error is, or wraps, a refusal of the type
func refusedAs[E error](err error) bool {
	_, ok := errors.AsType[E](err)
	return ok
}

// Setting as the profile of the values has it, with the values it may take when options says so: its form, whose message is filled in
// with the value, and the value. What is kept of the setting is kept at the place, nothing for no place
func (s *service) describe(values *config.Config, section config.Section, setting config.Setting, place string, options bool) (*form, any, error) {
	shaped, err := s.shapes.shape(setting, place, options)
	if err != nil {
		return nil, nil, err
	}
	value, err := valued(values, section, setting, shaped, shaped.message)
	if err != nil {
		return nil, nil, err
	}
	return shaped, value, nil
}

// Fills in the message what the profile of the values holds for the setting, whose form is the one given: where its value comes from, why
// it can't be changed here, and the value in words and as YAML as it is written, every reference to a variable kept as it is and never the
// variable's value, a secret masked once it holds anything, as is every part of the value that the setting declares a secret. A value
// whose references name variables that are not set says so: the variables are named, and its help says where they are looked for. The
// value as it is written
func valued(values *config.Config, section config.Section, setting config.Setting, shaped *form, message *configv1.Setting) (any, error) {
	source, variable := values.Source(setting)
	message.Section, message.Source, message.Variable = section.Key, sources[source], variable
	if locked := values.Lock(setting.Key); locked != nil {
		message.Locked = locked.Reason()
	}
	value := values.Written(setting.Key)
	// What a variable or the administrator gives is no text whose references a read puts values in
	if source != config.FromEnvironment && source != config.FromManaged {
		var names []string
		missing := values.Unresolved(setting, value)
		for _, each := range missing {
			names = append(names, cmp.Or(each.Name, each.Reference))
		}
		if len(names) > 0 {
			message.Variable = strings.Join(names, ", ")
			message.Help = strings.TrimSpace(message.Help + " " + values.Note(setting, missing))
		}
	}
	shown, tag := values.Showing(setting, value)
	message.Shown, message.From, message.Invalid = shaped.said.Say(shown), tag, values.Invalid(setting)
	// DefaultShown is the absolute path for an InProfile or InSettings default.
	if setting.Path != nil && (setting.Path.InProfile || setting.Path.InSettings) && !setting.Empty && setting.Follows == "" && !setting.Secret {
		resolved, _ := values.Showing(setting, setting.DefaultValue())
		message.DefaultShown = shaped.said.Say(resolved)
	}
	// An entry field with Follows has its resolved value in shown.
	if entry := setting.Entry; entry != nil && message.Entry != nil {
		for i, field := range entry.Fields {
			if field.Follows == "" || field.Secret || i >= len(message.Entry.Fields) {
				continue
			}
			resolved, tag := values.Showing(field, field.DefaultValue())
			message.Entry.Fields[i].Shown, message.Entry.Fields[i].From = field.Say(resolved), tag
		}
	}
	if setting.Secret {
		// A secret that is a list or a table is the mask too, said as a secret of text is said. One held by reference is that reference
		if filled(value) {
			text, _ := config.Masked(setting, value).(string)
			written, err := encode(text)
			if err != nil {
				return nil, err
			}
			message.Value, message.Shown = written, text
		}
		return value, nil
	}
	listed := value
	if shaped.secrets {
		listed = config.Masked(setting, value)
	}
	text, err := shaped.written(listed)
	if err != nil {
		return nil, err
	}
	message.Value = text
	return value, nil
}

// A setting as one answer draws it, whatever value a profile holds for it: its message, the setting reading each of its lists at most once
// for the answer, what is kept of it, the form of each field of its entries in the order they are declared, and whether it declares a
// secret, itself or in a field of its entries at any depth
type form struct {
	message *configv1.Setting
	said    config.Setting
	kept    *kept
	fields  []*form
	secrets bool
}

// Value as one line of YAML, the default's YAML kept with the form standing for a value that is the default
func (f *form) written(value any) (string, error) {
	if alike(value, f.said.DefaultValue()) {
		return f.kept.defaultValue, nil
	}
	return encode(value)
}

// What a setting is, whatever value a profile holds for it: its words, its kind, its default, what its zero value means, its bounds and
// the fields of its entries, with the values it may take when options says so. What its own fields make of it comes from what is kept at
// the place, and the fields of its entries are kept at its place and their index
func (m *shapes) shape(setting config.Setting, place string, options bool) (*form, error) {
	k, err := m.made(setting, place)
	if err != nil {
		return nil, err
	}
	said := setting
	said.Options, said.Names = readOnce(setting.Options), readOnce(setting.Names)
	message := &configv1.Setting{
		Key:          setting.Key,
		Title:        setting.Title,
		Description:  setting.About,
		Help:         setting.Help,
		Kind:         k.kind,
		Secret:       setting.Secret,
		Consent:      setting.Consent,
		Internal:     setting.Internal,
		Advanced:     setting.Advanced,
		Apply:        applies[setting.Apply],
		Slash:        setting.Slash,
		Env:          setting.Env,
		Empty:        setting.Empty,
		Nullable:     setting.Nullable,
		Unlimited:    setting.Unlimited,
		Counts:       setting.Counts,
		Skill:        setting.Skill,
		Need:         setting.Need,
		Starts:       setting.Starts,
		Bounds:       k.bounds,
		Custom:       setting.Custom,
		Picks:        setting.Picks,
		Ordered:      setting.Ordered,
		Unit:         k.unit,
		Least:        k.least,
		Most:         k.most,
		DefaultValue: k.defaultValue,
	}
	if options && said.Options != nil {
		message.Options = listed(said.Options())
	}
	if path := setting.Path; path != nil {
		message.Path = &configv1.Path{Kind: configv1.PathKind(path.Kind), Exists: path.Exists}
	}
	if options && said.Names != nil {
		message.Names = listed(said.Names())
	}
	// An Empty setting whose default is a value shows that default, as only its empty text is a chosen nothing. The zero of a setting whose
	// zero means no limit is a value: Unlimited
	if !setting.Secret && !(setting.Empty && !setting.Unlimited && setting.IsZero(setting.DefaultValue())) && setting.Follows == "" {
		message.DefaultShown = k.defaultShown
		if !k.shown {
			message.DefaultShown = said.Say(said.DefaultValue())
		}
	}
	shaped := &form{message: message, said: said, kept: k}
	if entry := setting.Entry; entry != nil {
		message.Entry = &configv1.Entry{Noun: entry.Noun, Name: entry.Name, IgnoreCase: entry.IgnoreCase}
		if entry.Names != nil {
			message.Entry.Names = listed(entry.Names())
		}
		shaped.fields = make([]*form, len(entry.Fields))
		for i, field := range entry.Fields {
			at := ""
			if place != "" {
				at = place + "\x00" + strconv.Itoa(i)
			}
			described, err := m.shape(field, at, options)
			if err != nil {
				return nil, err
			}
			message.Entry.Fields = append(message.Entry.Fields, described.message)
			shaped.fields[i] = described
		}
	}
	shaped.secrets = setting.Secret || slices.ContainsFunc(shaped.fields, func(field *form) bool { return field.secrets })
	return shaped, nil
}

// List read at its first call, every call after it given the same list. nil for no list
func readOnce(list func() []config.Option) func() []config.Option {
	if list == nil {
		return nil
	}
	read := false
	var options []config.Option
	return func() []config.Option {
		if !read {
			options, read = list(), true
		}
		return options
	}
}

// Options as a message lists them, none for none
func listed(options []config.Option) []*configv1.Option {
	if len(options) == 0 {
		return nil
	}
	out := make([]*configv1.Option, len(options))
	for i, option := range options {
		out[i] = &configv1.Option{Value: option.Value, Title: option.Title, Description: option.About}
	}
	return out
}

// New message saying of its setting all the template says of its own whatever its value, for a setting of the same form: the parts it
// holds as messages and lists are the template's, which nothing changes once an answer is drawn
func copyOf(template *configv1.Setting) *configv1.Setting {
	return &configv1.Setting{
		Key:          template.Key,
		Title:        template.Title,
		Description:  template.Description,
		Kind:         template.Kind,
		Secret:       template.Secret,
		Consent:      template.Consent,
		Internal:     template.Internal,
		DefaultValue: template.DefaultValue,
		Env:          template.Env,
		Options:      template.Options,
		Unit:         template.Unit,
		Help:         template.Help,
		Advanced:     template.Advanced,
		Apply:        template.Apply,
		Slash:        template.Slash,
		Empty:        template.Empty,
		Nullable:     template.Nullable,
		Unlimited:    template.Unlimited,
		Counts:       template.Counts,
		Least:        template.Least,
		Most:         template.Most,
		Bounds:       template.Bounds,
		DefaultShown: template.DefaultShown,
		Entry:        template.Entry,
		Skill:        template.Skill,
		Need:         template.Need,
		Starts:       template.Starts,
		Custom:       template.Custom,
		Picks:        template.Picks,
		Names:        template.Names,
		Path:         template.Path,
		Ordered:      template.Ordered,
	}
}

// Most places the memo of the settings keeps, far more than a registry declares with the fields of its entries: its bound for when no
// listing comes to drop what left the registry
const keptPlaces = 1 << 14

// What each registered setting is whatever value a profile holds, by place: the key of a setting, and below it the index of each field of
// its entries. What is kept at a place is taken again only for a setting with the same fields it was made from, so a section made again
// with other fields, for another profile or after a change of the code that makes it, is drawn again. A listing of every setting drops at
// its end what it did not find and nothing found since it began, so what is kept follows the registry
type shapes struct {
	mu   sync.Mutex
	kept map[string]*kept
	// Listings of every setting begun
	listings uint64
}

// What a setting is whatever value a profile holds, as far as its own fields make it, with what of those fields it was made from
type kept struct {
	traits traits
	// Copy of the default, which what is kept was made from
	held any
	kind configv1.Kind
	// The default and the bounds as YAML, what an input may be in words, and the unit of a length of time
	defaultValue, least, most, bounds, unit string
	// The default in words, held when the setting is no secret and reads no list to say it
	defaultShown string
	shown        bool
	// Number of the latest listing begun when it was last found
	found uint64
}

// traits lists the fields besides Default that shape a kept entry.
type traits struct {
	counts, noun, starts      string
	unit                      time.Duration
	least, most, min, max     limit
	path                      config.Path
	pathed                    bool
	empty, nullable           bool
	unlimited                 bool
	secret, entry             bool
	options, optionsOf, names bool
	fields                    int
}

// Bound of a setting as traits hold it: whether there is one, and the bits of its value
type limit struct {
	set  bool
	bits uint64
}

func numberBound(bound *float64) limit {
	if bound == nil {
		return limit{}
	}
	return limit{set: true, bits: math.Float64bits(*bound)}
}

func lengthBound(bound *time.Duration) limit {
	if bound == nil {
		return limit{}
	}
	return limit{set: true, bits: uint64(*bound)}
}

func traitsOf(setting config.Setting) traits {
	t := traits{counts: setting.Counts, starts: strings.Join(setting.Starts, "\x00"), unit: setting.Unit, least: numberBound(setting.Least),
		most: numberBound(setting.Most), min: lengthBound(setting.Min), max: lengthBound(setting.Max), empty: setting.Empty,
		nullable: setting.Nullable, unlimited: setting.Unlimited,
		secret: setting.Secret, options: setting.Options != nil, optionsOf: setting.OptionsOf != nil, names: setting.Names != nil}
	if setting.Path != nil {
		t.path, t.pathed = *setting.Path, true
	}
	if entry := setting.Entry; entry != nil {
		t.entry, t.noun, t.fields = true, entry.Noun, len(entry.Fields)
	}
	return t
}

// Begins a listing of every setting, its number
func (m *shapes) begin() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listings++
	return m.listings
}

// Drops what was last found before the listing began, which it did not find either
func (m *shapes) sweep(listing uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for place, k := range m.kept {
		if k.found < listing {
			delete(m.kept, place)
		}
	}
}

// What is kept at the place, nil for nothing, found by the latest listing begun
func (m *shapes) find(place string) *kept {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := m.kept[place]
	if k != nil {
		k.found = m.listings
	}
	return k
}

// Keeps what was made at the place, found by the latest listing begun, unless the memo is full and holds nothing there yet
func (m *shapes) keep(place string, k *kept) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.kept == nil {
		m.kept = map[string]*kept{}
	}
	if _, there := m.kept[place]; !there && len(m.kept) >= keptPlaces {
		return
	}
	k.found = m.listings
	m.kept[place] = k
}

// What is kept of the setting at the place: what was kept there when the setting's fields are the ones it was made from, otherwise what its
// fields make now, kept when its default and zero value can be copied. Nothing is kept for no place
func (m *shapes) made(setting config.Setting, place string) (*kept, error) {
	t := traitsOf(setting)
	if place == "" {
		return newKept(setting, t)
	}
	if k := m.find(place); k != nil && k.traits == t && alike(k.held, setting.Default) {
		return k, nil
	}
	held, keep := copied(setting.Default)
	// What is kept is made from the copy it is compared by, so no later change of the values the setting holds reaches it
	if keep {
		setting.Default = held
	}
	k, err := newKept(setting, t)
	if err != nil {
		return nil, err
	}
	if keep {
		k.held = held
		m.keep(place, k)
	}
	return k, nil
}

// What the setting is whatever value a profile holds, as far as its own fields make it
func newKept(setting config.Setting, t traits) (*kept, error) {
	k := &kept{traits: t, kind: kinds[setting.Kind()], bounds: setting.Takes()}
	var err error
	switch setting.Kind() {
	case config.Duration:
		k.unit = setting.UnitName()
		if setting.Min != nil {
			k.least, _ = encode(setting.Kept(*setting.Min))
		}
		if setting.Max != nil {
			k.most, _ = encode(setting.Kept(*setting.Max))
		}
	case config.Number:
		if setting.Least != nil {
			k.least, _ = encode(*setting.Least)
		}
		if setting.Most != nil {
			k.most, _ = encode(*setting.Most)
		}
	}
	if k.defaultValue, err = encode(setting.DefaultValue()); err != nil {
		return nil, err
	}
	// The default in words is kept only where no list can give it a title, as the lists are read again for each answer
	if !setting.Secret && setting.Options == nil && setting.Names == nil {
		k.defaultShown, k.shown = setting.Say(setting.DefaultValue()), true
	}
	return k, nil
}

// Copy of a value made of what a registry declares and YAML reads, which no change of the value copied reaches: nothing, toggles, numbers
// other than NaN, text, lengths of time, and lists and tables of those. false for any other value
func copied(value any) (any, bool) {
	switch v := value.(type) {
	case nil, bool, int, int64, uint64, string, time.Duration:
		return v, true
	case float64:
		return v, !math.IsNaN(v)
	case []string:
		return slices.Clone(v), true
	case []any:
		if v == nil {
			return v, true
		}
		out := make([]any, len(v))
		for i, item := range v {
			one, ok := copied(item)
			if !ok {
				return nil, false
			}
			out[i] = one
		}
		return out, true
	case map[string]any:
		if v == nil {
			return v, true
		}
		out := make(map[string]any, len(v))
		for key, item := range v {
			one, ok := copied(item)
			if !ok {
				return nil, false
			}
			out[key] = one
		}
		return out, true
	}
	return nil, false
}

// Whether two values of the kinds copied copies are the same: of one type at every depth, text and whole numbers equal, numbers with a
// point bit for bit, and lists and tables nil or not alike. false for a value of any other kind
func alike(a, b any) bool {
	switch x := a.(type) {
	case nil:
		return b == nil
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	case int:
		y, ok := b.(int)
		return ok && x == y
	case int64:
		y, ok := b.(int64)
		return ok && x == y
	case uint64:
		y, ok := b.(uint64)
		return ok && x == y
	case string:
		y, ok := b.(string)
		return ok && x == y
	case time.Duration:
		y, ok := b.(time.Duration)
		return ok && x == y
	case float64:
		y, ok := b.(float64)
		return ok && math.Float64bits(x) == math.Float64bits(y)
	case []string:
		y, ok := b.([]string)
		return ok && (x == nil) == (y == nil) && slices.Equal(x, y)
	case []any:
		y, ok := b.([]any)
		if !ok || (x == nil) != (y == nil) || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !alike(x[i], y[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || (x == nil) != (y == nil) || len(x) != len(y) {
			return false
		}
		for key, item := range x {
			other, there := y[key]
			if !there || !alike(item, other) {
				return false
			}
		}
		return true
	}
	return false
}

// Value as one line of YAML, lists and tables written inline. Nothing, a toggle, a number, text YAML writes as it is, empty text and an
// empty list or table are written here as the YAML library writes them. Any other value is written by the library
func encode(value any) (string, error) {
	switch v := value.(type) {
	case nil:
		return "", nil
	case bool:
		return strconv.FormatBool(v), nil
	case int:
		return strconv.Itoa(v), nil
	case int64:
		return strconv.FormatInt(v, 10), nil
	case uint64:
		return strconv.FormatUint(v, 10), nil
	case float64:
		return yamlFloat(v), nil
	case string:
		// Empty text reads as nothing unquoted, so YAML quotes it
		if v == "" {
			return `""`, nil
		}
		if plain(v) {
			return strings.TrimSpace(v), nil
		}
	case []string:
		if len(v) == 0 {
			return "[]", nil
		}
	case []any:
		if len(v) == 0 {
			return "[]", nil
		}
	case map[string]any:
		if len(v) == 0 {
			return "{}", nil
		}
	}
	return marshal(value)
}

// Value as one line of YAML as the library writes it, lists and tables written inline
func marshal(value any) (string, error) {
	var node yaml.Node
	if err := node.Encode(value); err != nil {
		return "", err
	}
	if node.Kind != yaml.ScalarNode {
		node.Style = yaml.FlowStyle
	}
	text, err := yaml.Marshal(&node)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(text)), nil
}

// yamlFloat writes a decimal number in YAML form: the shortest digits that parse back to the same value, and .inf, -.inf and .nan
func yamlFloat(n float64) string {
	switch {
	case math.IsInf(n, 1):
		return ".inf"
	case math.IsInf(n, -1):
		return "-.inf"
	case math.IsNaN(n):
		return ".nan"
	}
	return strconv.FormatFloat(n, 'g', -1, 64)
}

// Whether YAML writes the text as it is, with no quotes, and reads it back as the same text: text YAML takes for text and not for a number,
// a date, a toggle or nothing, that starts with no character YAML gives a meaning there, holds no colon before a space or at its end and no
// # after a space, has no space at either end, and holds only characters YAML prints as they are on one line. Any other text is left to the
// library
func plain(text string) bool {
	if text == "" || text[len(text)-1] == ' ' || !utf8.ValidString(text) {
		return false
	}
	if strings.IndexByte("+-.0123456789#,[]{}&*!|>'\"%@`?: ", text[0]) >= 0 {
		return false
	}
	switch text {
	case "true", "True", "TRUE", "false", "False", "FALSE", "null", "Null", "NULL", "~", "<<",
		"y", "Y", "yes", "Yes", "YES", "n", "N", "no", "No", "NO", "on", "On", "ON", "off", "Off", "OFF":
		return false
	}
	for i, r := range text {
		switch {
		case r == ':' && (i+1 == len(text) || text[i+1] == ' '):
			return false
		case r == '#' && i > 0 && text[i-1] == ' ':
			return false
		case r >= 0x20 && r <= 0x7e, r >= 0xa0 && r <= 0xd7ff && r != 0x2028 && r != 0x2029, r >= 0xe000 && r <= 0xfffd && r != 0xfeff:
		default:
			return false
		}
	}
	return true
}
