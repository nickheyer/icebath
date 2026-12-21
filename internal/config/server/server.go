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
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/internal/server"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// masked is the placeholder displayed for configured secrets.
const masked = config.Hidden

// kindOf returns the wire kind of a setting kind, or the unspecified kind for a kind without a wire form.
func kindOf(kind config.Kind) configv1.Kind {
	switch kind {
	case config.Text:
		return configv1.Kind_KIND_TEXT
	case config.Number:
		return configv1.Kind_KIND_NUMBER
	case config.Toggle:
		return configv1.Kind_KIND_TOGGLE
	case config.Choice:
		return configv1.Kind_KIND_CHOICE
	case config.List:
		return configv1.Kind_KIND_LIST
	case config.Table:
		return configv1.Kind_KIND_TABLE
	case config.Duration:
		// Duration represents a time span stored with its unit.
		return configv1.Kind_KIND_DURATION
	}
	return configv1.Kind_KIND_UNSPECIFIED
}

// applyOf returns the wire form of when a setting change applies, or the unspecified value for a value without a wire form.
func applyOf(apply config.Apply) configv1.Apply {
	switch apply {
	case config.NextMessage:
		return configv1.Apply_APPLY_NEXT_MESSAGE
	case config.NewSessions:
		return configv1.Apply_APPLY_NEW_SESSIONS
	case config.Restart:
		return configv1.Apply_APPLY_RESTART
	}
	return configv1.Apply_APPLY_UNSPECIFIED
}

// sourceOf returns the wire form of where a setting value comes from, or the unspecified value for a source without a wire form.
func sourceOf(source config.Source) configv1.Source {
	switch source {
	case config.FromDefault:
		return configv1.Source_SOURCE_DEFAULT
	case config.FromFile:
		return configv1.Source_SOURCE_FILE
	case config.FromEnvironment:
		return configv1.Source_SOURCE_ENVIRONMENT
	case config.FromManaged:
		return configv1.Source_SOURCE_MANAGED
	}
	return configv1.Source_SOURCE_UNSPECIFIED
}

// scopeOf returns the wire form of a configuration scope.
func scopeOf(scope config.Scope) configv1.Scope {
	switch scope {
	case config.ScopeProfile:
		return configv1.Scope_SCOPE_PROFILE
	case config.ScopeGlobal:
		return configv1.Scope_SCOPE_GLOBAL
	case config.ScopeClient:
		return configv1.Scope_SCOPE_CLIENT
	}
	return configv1.Scope_SCOPE_UNSPECIFIED
}

// domainOf returns the wire form of domain, nil when there is none. Direct reports whether ConfigService.Set is the way to edit what
// the domain is attached to, which is so for everything that is not custom.
func domainOf(domain *config.Domain, direct bool) *configv1.Domain {
	if domain == nil {
		return nil
	}
	return &configv1.Domain{
		Domain:      domain.Domain,
		Service:     domain.Service,
		Rpcs:        slices.Clone(domain.RPCs),
		Resource:    domain.Resource,
		Label:       domain.Label,
		ConfigWrite: direct,
	}
}

// pickerOf describes how a client presents the picker setting names, nil when it names none. The owner of a registered kind decides
// whether typed values, a search box and local lookup apply, and any other kind takes typed values unless the setting declares options.
func (s *service) pickerOf(setting config.Setting) *configv1.Picker {
	kind, param := config.SplitPicks(setting.Picks)
	if kind == "" {
		return nil
	}
	described := &configv1.Picker{
		Kind:        kind,
		Param:       param,
		AllowCustom: setting.Options == nil && setting.OptionsOf == nil && setting.Kind() != config.Toggle,
		Multi:       setting.Kind() == config.List,
		Searchable:  true,
		Locality:    configv1.PickerLocality_PICKER_LOCALITY_SERVER,
	}
	if picker, ok := s.picker(kind); ok {
		described.AllowCustom, described.Searchable = picker.Custom, picker.Search
		if picker.Local {
			described.Locality = configv1.PickerLocality_PICKER_LOCALITY_CLIENT_PREFERRED
		}
	}
	return described
}

// picker finds the registered picker for kind.
func (s *service) picker(kind string) (config.Picker, bool) {
	s.indexing.Do(s.index)
	picker, ok := s.kinds[kind]
	return picker, ok
}

// managed returns setting with the domain of the service that manages it, when the setting declares none and another feature does.
func (s *service) managed(setting config.Setting) config.Setting {
	s.indexing.Do(s.index)
	if setting.Domain == nil {
		setting.Domain = s.domains[setting.Key]
	}
	return setting
}

// index reads what the registered features own: the first picker of each kind and the domain of each setting one of them manages for
// another. It runs on the first question, after every feature has registered.
func (s *service) index() {
	s.kinds = map[string]config.Picker{}
	if s.host == nil {
		return
	}
	for _, picker := range s.host.Pickers() {
		if _, taken := s.kinds[picker.Kind]; !taken && picker.Kind != "" && picker.Choices != nil {
			s.kinds[picker.Kind] = picker
		}
	}
	s.domains = s.host.Managed()
}

// entrySection returns section as the fields of table see it, with the clients, scope and domain the table resolves to.
func entrySection(section config.Section, table config.Setting) config.Section {
	parent := section
	parent.Clients = config.EffectiveClients(section, table)
	if table.Scope != config.ScopeUnset {
		parent.Scope = table.Scope
	}
	parent.Domain = config.EffectiveDomain(section, table)
	return parent
}

type service struct {
	config *config.Config
	// providers supplies declared key variables for config check and config show.
	providers *provider.Registry
	// credentials propagates .env credential updates and removals to dependent settings.
	credentials Credentials
	// apps lists chat platforms and configured-but-disabled platforms.
	apps Apps
	// places reports problems with place tool configuration.
	places Places
	// host lists the registrants whose features own picker kinds or manage settings of other features, nil when none are registered.
	host *server.Registry
	// kinds indexes the registered pickers by kind and domains the managed settings by key, both built once by indexing.
	indexing sync.Once
	kinds    map[string]config.Picker
	domains  map[string]*config.Domain
	// shapes caches invariant setting metadata across List and Get calls.
	shapes shapes
}

// Apps enumerates configured chat platforms for a profile.
type Apps interface {
	// Apps invokes each with the display title and enabled-and-configured status of each chat platform.
	Apps(cfg *config.Config, each func(title string, set bool))
}

// Idle optionally reports chat platforms that have valid credentials but are disabled.
type Idle interface {
	// Idle invokes each with the display title of every disabled but ready chat platform.
	Idle(cfg *config.Config, each func(title string))
}

// Places reports configuration issues for place tools.
type Places interface {
	// Problems returns user-facing problem descriptions and fixes.
	Problems(cfg *config.Config) []string
}

// Credentials synchronizes .env credential changes with dependent settings and provider state.
type Credentials interface {
	// Saved updates API key settings and clears account holdbacks when a .env variable changes.
	Saved(cfg *config.Config, name, old, value string) error
	// Removed clears dependent API key settings and provider state when a .env variable is unset.
	Removed(cfg *config.Config, name, old string) (bool, error)
}

func Register(host *server.Server, cfg *config.Config, providers *provider.Registry, credentials Credentials, apps Apps, places Places) {
	host.Register(&service{config: cfg, providers: providers, credentials: credentials, apps: apps, places: places, host: &host.Registry})
}

func (s *service) Mount(services *connect.Server) {
	configv1connect.RegisterConfigServiceHandler(services, s)
}

// Guards restricts all config write RPCs to user-authorized callers since settings control security policies.
// Agent processes are blocked from modifying settings, and unverified callers require user confirmation.
func (s *service) Guards() map[string]string {
	return map[string]string{
		configv1connect.ConfigServiceSetProcedure:   server.CanLower,
		configv1connect.ConfigServicePutProcedure:   server.CanLower,
		configv1connect.ConfigServiceUnsetProcedure: server.CanLower,
		configv1connect.ConfigServiceWriteProcedure: server.CanLower,
		configv1connect.ConfigServiceSeedProcedure:  server.CanLower,
	}
}

// List returns configuration groups, sections, and settings for the requested profile, optionally filtered by client kind.
func (s *service) List(ctx context.Context, request *configv1.ListRequest) (*configv1.ListResponse, error) {
	client := request.GetClient()
	if client != "" && !config.KnownClient(client) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("Unknown client %q. Valid clients are %s.",
			client, strs.And(config.ClientKinds())))
	}
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	// Snapshot dynamic sections once for the entire listing.
	cfg = cfg.Reading()
	var listing uint64
	if client == "" {
		listing = s.shapes.begin()
	}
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
	var byKey map[string]config.Section
	var keep map[string]bool
	if client != "" {
		byKey = make(map[string]config.Section, len(sections))
		keep = make(map[string]bool, len(sections))
		for _, section := range sections {
			byKey[section.Key] = section
		}
	}
	for _, section := range sections {
		for _, setting := range section.Settings {
			if client != "" && !config.AppliesToClient(config.EffectiveClients(section, setting), client) {
				continue
			}
			// A section stays for a client when any setting it declares is for that client, shown at the moment or not.
			if client != "" {
				keep[section.Key] = true
			}
			if !cfg.Shown(setting) {
				continue
			}
			shaped, value, err := s.describe(cfg, section, setting, setting.Key, options)
			if err != nil {
				return nil, err
			}
			response.Settings = append(response.Settings, shaped.message)
			if request.GetEntries() && setting.Kind() == config.Table && setting.Things() {
				fields, err := s.entryFields(cfg, section, setting, shaped, value, options, client)
				if err != nil {
					return nil, err
				}
				response.Settings = append(response.Settings, fields...)
			}
			if client != "" {
				forClient(shaped.message, client)
			}
		}
	}
	if client != "" {
		// Retain transitive parent and Into targets needed to display kept sections.
		queue := make([]string, 0, len(keep))
		for _, section := range sections {
			if keep[section.Key] {
				queue = append(queue, section.Key)
			}
		}
		for len(queue) > 0 {
			key := queue[0]
			queue = queue[1:]
			child, ok := byKey[key]
			if !ok {
				continue
			}
			if child.Into != "" {
				if _, exists := byKey[child.Into]; exists && !keep[child.Into] {
					keep[child.Into] = true
					queue = append(queue, child.Into)
				}
			}
			if child.Parent != "" && !child.Area && child.Into == "" {
				if _, exists := byKey[child.Parent]; exists && !keep[child.Parent] {
					keep[child.Parent] = true
					queue = append(queue, child.Parent)
				}
			}
		}
	}
	for _, section := range sections {
		if client != "" && !keep[section.Key] {
			continue
		}
		response.Sections = append(response.Sections, &configv1.Section{
			Key:         section.Key,
			Parent:      section.Parent,
			Title:       section.Title,
			Description: section.About,
			Global:      cfg.Global(section.Key),
			Group:       string(section.Group),
			Area:        section.Menu(),
			Into:        section.Into,
			Clients:     slices.Clone(section.Clients),
			Scope:       scopeOf(cfg.EffectiveSectionScope(section)),
			Domain: domainOf(section.Domain, slices.ContainsFunc(section.Settings, func(setting config.Setting) bool {
				return !setting.Custom
			})),
		})
	}
	if client == "" {
		// Evict cached shapes that did not appear in this full listing.
		s.shapes.sweep(listing)
	}
	spoken(lang.Of(ctx), response)
	return response, nil
}

// entryFields expands declared fields for each named entry in table into standalone Setting messages.
func (s *service) entryFields(values *config.Config, section config.Section, table config.Setting, shaped *form, whole any,
	options bool, client string) ([]*configv1.Setting, error) {
	held, _ := whole.(map[string]any)
	declared := table.Entry.Fields
	parent := entrySection(section, s.managed(table))
	// Map each field to the index of the first field sharing its key, matching EntryField lookup semantics.
	first := make([]int, len(declared))
	for i, field := range declared {
		first[i] = slices.IndexFunc(declared, func(other config.Setting) bool { return other.Key == field.Key })
	}
	// Lazily build the fallback empty-setting form when an entry key contains dots.
	var odd *form
	var out []*configv1.Setting
	for _, name := range slices.Sorted(maps.Keys(held)) {
		// Entries with blank names cannot be addressed by dotted keys; manage them via the parent table.
		if strings.TrimSpace(name) == "" {
			continue
		}
		// Entries with their own dedicated section are listed by that section.
		if _, own := values.Section(table.Key + "." + config.Escape(name)); own {
			continue
		}
		for i, field := range declared {
			if field.Key == "" {
				continue
			}
			entry, ok := table.EntryField(config.Escape(name) + "." + field.Key)
			if client != "" && !config.AppliesToClient(config.EffectiveClients(parent, entry), client) {
				continue
			}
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
			value, err := s.valued(values, parent, entry, drawn, message)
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
	// Resolve dynamic sections once per request for non-fixed keys.
	if !cfg.Fixed(key) {
		cfg = cfg.Reading()
	}
	section, setting, ok := cfg.Setting(key)
	place, entryOf, table := setting.Key, "", config.Setting{}
	if !ok {
		// Fall back to declared fields inside a table setting.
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
	targetSection := section
	if entryOf != "" {
		targetSection = entrySection(section, s.managed(table))
	}
	shaped, value, err := s.describe(cfg, targetSection, setting, place, true)
	if err != nil {
		return nil, err
	}
	if entryOf != "" {
		entryMessage(table, shaped.message, value, shaped.secrets)
	}
	settingSaid(lang.Of(ctx), shaped.message, entryOf)
	return &configv1.GetResponse{Setting: shaped.message}, nil
}

// entryPlace returns the cache key for the declared field inside table matching field.
func entryPlace(table config.Setting, path string, field config.Setting) string {
	name, _, _ := config.Cut(path)
	key := strings.TrimPrefix(field.Key, table.Key+"."+config.Escape(name)+".")
	if at := slices.IndexFunc(table.Entry.Fields, func(declared config.Setting) bool { return declared.Key == key }); at >= 0 {
		return table.Key + "\x00" + strconv.Itoa(at)
	}
	return ""
}

// entryMessage tags a table-entry field message with EntryOf and treats file values matching DefaultValue as Source_SOURCE_DEFAULT.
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

// same compares two YAML scalar strings, treating numerically equal floats (such as 1 and 1.0) as equivalent.
func same(x, y string) bool {
	if x == y {
		return true
	}
	numberX, errX := strconv.ParseFloat(x, 64)
	numberY, errY := strconv.ParseFloat(y, 64)
	return errX == nil && errY == nil && numberX == numberY
}

// Set updates a .env variable, setting, table entry, or section from YAML input while preserving secret masks and unchanged structure.
func (s *service) Set(ctx context.Context, request *configv1.SetRequest) (*configv1.SetResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetKey()
	// Save .env variables directly as scalar text.
	if s.envKey(cfg, key) {
		if locked := cfg.Lock(key); locked != nil {
			return nil, refusal(locked, connect.CodePermissionDenied)
		}
		text, scalar, err := scalarText(request.GetValue())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		if !scalar {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%s is a keys file variable and only accepts a single line of "+
				"text, not a list or map. Nothing was changed.", strings.ToUpper(key)))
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
	// Collect owner notes emitted during writeAll, appending them after .env extraction notes.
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

// Machine-readable error detail codes attached to rejected configuration RPCs.
const (
	// LockedRefusal indicates a key is locked by managed config, declarative config, Remote Config, or a package manager.
	LockedRefusal = "config_key_locked"
	// IgnoredRefusal indicates user config files are ignored for this run.
	IgnoredRefusal = "config_ignored"
	// MaskRefusal indicates a write attempted to store a masked copy of a secret.
	MaskRefusal = "config_masked"
	// PhantomRefusal indicates a key conflicts with a dotted sibling key.
	PhantomRefusal = "config_phantom"
	// UnreadableRefusal indicates a config file failed to read or parse.
	UnreadableRefusal = "config_unreadable"
	// GoneRefusal indicates the target profile directory no longer exists.
	GoneRefusal = "config_profile_gone"
)

// refusal converts config errors into Connect errors with structured ErrorDetail metadata.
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

// refusedAs reports whether err or any wrapped error matches type E.
func refusedAs[E error](err error) bool {
	_, ok := errors.AsType[E](err)
	return ok
}

// describe builds the form metadata and populates the current value for setting under place.
func (s *service) describe(values *config.Config, section config.Section, setting config.Setting, place string, options bool) (*form, any, error) {
	shaped, err := s.shapes.shape(setting, place, options)
	if err != nil {
		return nil, nil, err
	}
	value, err := s.valued(values, section, setting, shaped, shaped.message)
	if err != nil {
		return nil, nil, err
	}
	return shaped, value, nil
}

// valued populates source, lock, metadata, missing-variable hints, display text, and masked YAML value on message.
func (s *service) valued(values *config.Config, section config.Section, setting config.Setting, shaped *form,
	message *configv1.Setting) (any, error) {
	source, variable := values.Source(setting)
	message.Section, message.Source, message.Variable = section.Key, sourceOf(source), variable
	s.placed(values, section, setting, message)
	if locked := values.Lock(setting.Key); locked != nil {
		message.Locked = locked.Reason()
	}
	value := values.Written(setting.Key)
	// Environment and managed overrides are not expanded by variable reference lookup.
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
	// The text shown is said as /settings says it: an address without its credentials or fragment, its query but for the value of a
	// parameter that names a credential, and nothing a key or a password redact recognizes. Value keeps the written text a client edits.
	shown, tag := values.Showing(setting, value)
	if config.Equal(value, setting.DefaultValue()) {
		message.Shown = shaped.said.Say(shown)
	} else {
		message.Shown = security.Said(shaped.said, shown)
	}
	message.From, message.Invalid = tag, values.Invalid(setting)
	// DefaultShown is the absolute path for an InProfile or InSettings default, the program's own text, as Say says it.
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
			message.Entry.Fields[i].Shown, message.Entry.Fields[i].From = security.Said(field, resolved), tag
		}
	}
	if setting.Secret {
		// Mask non-empty secret containers as strings while preserving standalone variable references.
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

// placed fills in what a setting takes from where it sits: the clients it is for, its scope, the domain that manages it and how a
// client presents its picker. The declared fields of a table take the same from the table, at every depth.
func (s *service) placed(values *config.Config, section config.Section, setting config.Setting, message *configv1.Setting) {
	setting = s.managed(setting)
	message.Domain = domainOf(config.EffectiveDomain(section, setting), !setting.Custom)
	message.Clients = config.EffectiveClients(section, setting)
	message.Scope = scopeOf(values.EffectiveScope(section, setting))
	message.Picker = s.pickerOf(setting)
	if setting.Entry == nil || message.Entry == nil {
		return
	}
	parent := entrySection(section, setting)
	for i, field := range setting.Entry.Fields {
		if i < len(message.Entry.Fields) {
			s.placed(values, parent, field, message.Entry.Fields[i])
		}
	}
}

// forClient drops the declared entry fields of message, at every depth, that are for other clients.
func forClient(message *configv1.Setting, client string) {
	entry := message.GetEntry()
	if entry == nil {
		return
	}
	entry.Fields = slices.DeleteFunc(entry.Fields, func(field *configv1.Setting) bool {
		return !config.AppliesToClient(field.GetClients(), client)
	})
	for _, field := range entry.Fields {
		forClient(field, client)
	}
}

// form holds a setting's protobuf template, cached schema metadata, and nested entry field forms.
type form struct {
	message *configv1.Setting
	said    config.Setting
	kept    *kept
	fields  []*form
	secrets bool
}

// written encodes value as single-line YAML, reusing the cached default string when equal.
func (f *form) written(value any) (string, error) {
	if alike(value, f.said.DefaultValue()) {
		return f.kept.defaultValue, nil
	}
	return encode(value)
}

// shape constructs a form for setting using cached metadata from place when available.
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
		Apply:        applyOf(setting.Apply),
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
	// Empty settings with non-zero defaults display those defaults; Unlimited zero values display as Unlimited. A default is the
	// program's own text, said as Say says it (security.Said says a default so too).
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

// readOnce memoizes list so it is evaluated at most once per response.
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

// listed converts config.Option values to protobuf Option messages.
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

// copyOf creates a shallow copy of template suitable for populating entry-specific values while sharing immutable nested slices.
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

// keptPlaces bounds the shape cache size when sweep is not called.
const keptPlaces = 1 << 14

// shapes caches profile-independent setting metadata keyed by setting path or table-field index.
// Cache entries are invalidated when traits or defaults change and swept at the end of each full List.
type shapes struct {
	mu   sync.Mutex
	kept map[string]*kept
	// listings tracks the active List generation counter for sweep eviction.
	listings uint64
}

// kept stores cached schema traits, YAML default strings, and bounds for a setting.
type kept struct {
	traits traits
	// held stores a deep copy of setting.Default for equality checks.
	held any
	kind configv1.Kind
	// Cached YAML-formatted bounds, default, and duration unit strings.
	defaultValue, least, most, bounds, unit string
	// defaultShown caches the human-readable default when independent of dynamic Option/Name lookups.
	defaultShown string
	shown        bool
	// found records the latest listing generation that referenced this entry.
	found uint64
}

// traits lists the fields besides Default that shape a kept entry.
type traits struct {
	counts, noun, starts               string
	unit                               time.Duration
	least, most, min, max              limit
	path                               config.Path
	pathed                             bool
	empty, nullable                    bool
	unlimited                          bool
	secret, entry                      bool
	options, optionsOf, names, namesOf bool
	fields                             int
}

// limit encodes an optional numeric or duration bound as a comparable bit pattern.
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
		secret: setting.Secret, options: setting.Options != nil, optionsOf: setting.OptionsOf != nil, names: setting.Names != nil,
		namesOf: setting.NamesOf != nil}
	if setting.Path != nil {
		t.path, t.pathed = *setting.Path, true
	}
	if entry := setting.Entry; entry != nil {
		t.entry, t.noun, t.fields = true, entry.Noun, len(entry.Fields)
	}
	return t
}

// begin increments and returns the listing generation counter.
func (m *shapes) begin() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listings++
	return m.listings
}

// sweep evicts entries not visited since listing began.
func (m *shapes) sweep(listing uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for place, k := range m.kept {
		if k.found < listing {
			delete(m.kept, place)
		}
	}
}

// find looks up place in the cache and marks it as seen in the current listing.
func (m *shapes) find(place string) *kept {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := m.kept[place]
	if k != nil {
		k.found = m.listings
	}
	return k
}

// keep caches k at place unless the cache is full and place is new.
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

// made returns a cached kept entry for setting at place if traits and Default match, otherwise building and caching a new one.
func (m *shapes) made(setting config.Setting, place string) (*kept, error) {
	t := traitsOf(setting)
	if place == "" {
		return newKept(setting, t)
	}
	if k := m.find(place); k != nil && k.traits == t && alike(k.held, setting.Default) {
		return k, nil
	}
	held, keep := copied(setting.Default)
	// Build from the cloned Default so external mutations do not diverge from the cached value.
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

// newKept computes YAML defaults, bounds, and display metadata for setting.
func newKept(setting config.Setting, t traits) (*kept, error) {
	k := &kept{traits: t, kind: kindOf(setting.Kind()), bounds: setting.Takes()}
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
	// Cache defaultShown only when it does not depend on dynamic Options or Names callbacks.
	if !setting.Secret && setting.Options == nil && setting.Names == nil {
		k.defaultShown, k.shown = setting.Say(setting.DefaultValue()), true
	}
	return k, nil
}

// copied deep-copies supported default value types (primitives, durations, slices, and maps), returning false for unsupported or NaN values.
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

// alike compares two cached values with exact type matching, bitwise float64 equality, and nil-preserving slice/map equality.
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

// encode formats value as a single-line YAML string with flow style for non-empty containers.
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
		// Quote empty strings so they do not parse back as YAML null.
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

// marshal encodes value using the YAML library with flow style for containers.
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

// plain reports whether text can be emitted unquoted as a single-line plain YAML scalar without ambiguity.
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
