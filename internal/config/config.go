package config

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config/credential"
	"github.com/nickheyer/icebath/v2/internal/config/remote"
	"github.com/nickheyer/icebath/v2/internal/surface"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type Kind int

const (
	Text Kind = iota
	Number
	Toggle
	Choice
	List
	Table
	// Duration value, stored in config.yaml as a count of Unit or a duration string such as 30s or 5m.
	Duration
)

type Source int

const (
	FromDefault Source = iota
	FromFile
	FromEnvironment
	// Set by an administrator pin.
	FromManaged
)

// Subdirectory under the config root storing per-profile directories.
const profiles = "profiles"

// Environment variable selecting the config backend ("file" or "remote").
const BackendEnv = "ICEBATH_CONFIG_BACKEND"

// Key segment format for named entries (profiles, providers, accounts): lowercase letters, digits, dashes, and underscores (no dots).
// Because no two valid names differ only by case, matching is effectively case-insensitive (see keys.go).
var named = lazyRegexp(`^[a-z0-9][a-z0-9_-]*$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Named reports whether name is a valid key segment for a profile, provider, or account.
func Named(name string) bool {
	return named().MatchString(name)
}

// Canonical client kinds matching icebath.server.v1.Client.kind. Each is the surface of the same name (internal/surface).
const (
	ClientDesktop = surface.Desktop
	ClientWebapp  = surface.Webapp
	ClientTUI     = surface.TUI
	ClientMobile  = surface.Mobile
	ClientCLI     = surface.CLI
)

// ClientKinds returns all canonical client kinds in declaration order.
func ClientKinds() []string {
	return surface.Kinds()
}

// KnownClient reports whether kind is a canonical client kind.
func KnownClient(kind string) bool {
	return surface.IsKind(kind)
}

// Scope specifies whether a section or setting applies to a profile, the host, or a client.
type Scope int

const (
	// ScopeUnset inherits the default scope from the enclosing section, client list, or storage level.
	ScopeUnset Scope = iota
	// ScopeProfile applies to server behavior for one profile.
	ScopeProfile
	// ScopeGlobal applies to server behavior shared across all profiles.
	ScopeGlobal
	// ScopeClient applies to client presentation, input, or local integration preferences.
	ScopeClient
)

// valid reports whether s is a defined Scope value.
func (s Scope) valid() bool {
	switch s {
	case ScopeUnset, ScopeProfile, ScopeGlobal, ScopeClient:
		return true
	}
	return false
}

// String returns the canonical lowercase name for s, or empty for ScopeUnset.
func (s Scope) String() string {
	switch s {
	case ScopeProfile:
		return "profile"
	case ScopeGlobal:
		return "global"
	case ScopeClient:
		return "client"
	}
	return ""
}

// Domain describes the dedicated subsystem and ConnectRPC service managing a section or setting.
type Domain struct {
	Domain   string
	Service  string
	RPCs     []string
	Resource string
	Label    string
}

// Clone returns a deep copy of d, or nil when d is nil.
func (d *Domain) Clone() *Domain {
	if d == nil {
		return nil
	}
	out := *d
	out.RPCs = slices.Clone(d.RPCs)
	return &out
}

type Option struct {
	Value string
	Title string
	About string
}

type Setting struct {
	Key   string
	Title string
	// Concise one-sentence summary of the setting.
	About string
	// Optional extra help (up to two sentences): examples, source details, or consequences.
	Help    string
	Default any
	// Environment variables that override the file value (first non-empty entry wins).
	Env []string
	// Dynamic allowed choices evaluated on each display.
	Options func() []Option
	// Profile-scoped allowed choices (such as AWS profiles referenced by profile environment variables).
	OptionsOf func(values *Config) []Option
	// Named entities with human-readable titles for display while still allowing arbitrary input.
	Names func() []Option
	// Profile-scoped named entities with human-readable titles for display.
	NamesOf func(values *Config) []Option
	// Respells writes a value, or an item of a list, that matches one of Names but for letter case and surrounding space as that name,
	// the way Options respell it, while any other value is still taken as written. Readers that compare the value with the names exactly
	// then find what was meant.
	Respells bool
	// Marks values that must remain masked in UI/listing output once stored.
	Secret bool
	// Restricts referenced environment variables to icebath itself, excluding them from agent command environments and passthrough lists.
	Private bool
	// Confirmation prompt shown before enabling a toggle with external risks (must end with '?'), or empty to toggle immediately.
	Consent string
	// Internal marks settings managed automatically and hidden from interactive settings menus.
	Internal bool
	// Advanced moves the setting into the Advanced section of the settings UI.
	Advanced bool
	// Describes when a change takes effect if not immediate.
	Apply Apply
	// Optional slash command name (without leading '/') that also modifies this setting.
	Slash string
	// Treats the type's zero value as cleared/empty so the UI displays nothing and blank input stores zero.
	Empty bool
	// Nullable lets a number or duration be unset (distinct from 0). Defaults to unset, and empty input unsets it.
	// Least, Most, Min, and Max bound a set value, and Present reports whether a value is set.
	Nullable bool
	// Unlimited treats zero, negative numbers, and limit keywords ("none", "null", "unlimited", "infinite", "infinity", "inf", "∞")
	// on an Empty number or duration as unlimited.
	Unlimited bool
	// Target setting key or computer fact (FollowsCores, FollowsHost, FollowsHome, FollowsTemp) to inherit when unset.
	// Empty settings inherit when at their zero value, whereas others inherit while unset and only when the target is explicitly set.
	Follows string
	// Plural unit label for numeric values (such as "tokens", "MB", Bytes, Share, or Plain).
	Counts string
	// Skill that declares this option, shown in the setting's description.
	Skill string
	// Marks a table entry field as required before the entry form can save.
	Need bool
	// Allowed string prefixes (such as "https://"), or any string when empty.
	Starts []string
	// Inclusive numeric bounds (ignored for the zero value of an Empty setting).
	Least, Most *float64
	// Clamps out-of-range numbers to the nearest bound (and marks invalid) instead of falling back to the default, though out-of-range writes still fail.
	Clamp bool
	// Schema for table entries or list records, or nil to allow free-form values.
	Entry *Entry
	// Edited through a custom area view rather than generic settings lists or search (still accessible via CLI).
	Custom bool
	// Picker kind that lists this setting's choices, with an optional parameter after ":", or empty for a plain editor.
	Picks string
	// Canonical client kinds for this setting, or empty to inherit the enclosing section or apply to all clients.
	Clients []string
	// Explicit scope for this setting, or ScopeUnset to inherit from the enclosing section.
	Scope Scope
	// Optional owning domain and ConnectRPC metadata for this setting.
	Domain *Domain
	// Filesystem path validation and resolution metadata (or per-item path metadata for lists).
	Path *Path
	// Marks list items as order-sensitive so the UI exposes move up/down controls.
	Ordered bool
	// Delimiter mode when parsing a string into a non-JSON list (SplitWords default, SplitCommas, SplitLines, or SplitArgs).
	Split Split
	// Duration unit represented by plain numeric config values (defaults to seconds).
	Unit time.Duration
	// Inclusive duration bounds.
	Min, Max *time.Duration
	// Legacy compatibility flag: out-of-range durations always fall back to the default.
	DefaultBelow bool
	// Additional ${NAME} variable source beyond profile environment variables.
	Supplies *Supply
	// Optional condition showing this row only when another setting equals one of the listed values (rows stay hidden in lists/search otherwise).
	ShownWhen *When
}

// When specifies a top-level setting key and allowed values for conditional display.
type When struct {
	Key string
	Is  []string
}

// Shown reports whether this setting's row is visible under ShownWhen.
func (c *Config) Shown(setting Setting) bool {
	if setting.ShownWhen == nil {
		return true
	}
	return slices.Contains(setting.ShownWhen.Is, fmt.Sprint(c.Get(setting.ShownWhen.Key)))
}

// Apply specifies when a setting change takes effect.
type Apply int

const (
	// Immediate or unspecified effect timing.
	ApplyUnsaid Apply = iota
	// Takes effect on the next sent message.
	NextMessage
	// Takes effect in newly started sessions.
	NewSessions
	// Takes effect after restarting icebath.
	Restart
)

// Provenance tag displayed for values derived from computer facts.
const followsComputer = "computer"

// Formatting modes for numeric Counts settings.
const (
	// Format byte count in the largest fitting unit.
	Bytes = "bytes"
	// Format fraction between 0 and 1 as a percentage.
	Share = "share"
	// Format raw digits without grouping or unit suffix (ports, seeds, IDs).
	Plain = "plain"
)

// Num returns a pointer to a float64 bound value.
func Num(n float64) *float64 {
	return &n
}

// Entry describes the schema for a Table entry or List record in structured UI editing.
type Entry struct {
	// Singular lowercase noun describing one entry (such as "shortcut" or "server").
	Noun string
	// Prompt label for a new entry's key name (defaults to "Name").
	Name string
	// IgnoreCase merges entry keys that differ only in casing, keeping the last written spelling.
	// When false, differently cased keys remain distinct entries.
	IgnoreCase bool
	// Fields declared for each entry (a single unnamed field with Key "" represents a scalar value).
	Fields []Setting
	// Predefined allowed entry keys with display titles (such as hook event names), or nil to allow arbitrary names.
	Names func() []Option
	// Away reports whether an entry key Names does not list now may be listed again once something that is not running runs, such as a
	// chat app an extension that is stopped registers: such an entry is no mistake, so /doctor keeps it. Nil when Names is always whole.
	Away func(values *Config, name string) bool
}

// Group categorizes top-level sections on the main settings screen.
type Group string

const (
	GroupModels    Group = "models"
	GroupSafety    Group = "safety"
	GroupAbilities Group = "abilities"
	GroupMedia     Group = "media"
	GroupVoice     Group = "voice"
	GroupSessions  Group = "sessions"
	GroupSecrets   Group = "secrets"
	GroupApp       Group = "app"
	// Fallback group for ungrouped sections (such as plugins).
	GroupMore Group = ""
)

// GroupInfo pairs a Group ID with its display title.
type GroupInfo struct {
	ID    Group
	Title string
}

// Groups returns top-level settings groups in display order.
func Groups() []GroupInfo {
	return []GroupInfo{
		{GroupApp, "General"},
		{GroupModels, "Models"},
		{GroupSafety, "Safety"},
		{GroupAbilities, "Abilities"},
		{GroupMedia, "Images and video"},
		{GroupVoice, "Voice"},
		{GroupSessions, "Sessions"},
		{GroupSecrets, "Keys and passwords"},
		{GroupMore, "More"},
	}
}

// place returns the display sort index for g (defaulting to the last slot for unknown groups).
func (g Group) place() int {
	groups := Groups()
	for i, group := range groups {
		if group.ID == g {
			return i
		}
	}
	return len(groups) - 1
}

type Section struct {
	// Hierarchical section key ("<parent>.<name>" or a single top-level segment).
	Key string
	// Parent section key, or "" for top-level sections.
	Parent string
	Title  string
	// Short description without a trailing period.
	About string
	// Settings menu group for top-level sections (defaults to GroupMore).
	Group Group
	// Sort order among sibling sections (ascending, ties broken alphabetically by title).
	Order int
	// Promotes a nested subsection to its own top-level settings area (excluded from its parent's list).
	Area bool
	// Target area key rendering this section's settings directly without creating its own row.
	Into string
	// Stores top-level fixed section values in the shared root config.yaml rather than per-profile files.
	// Nested sections inherit their parent's scope, and dynamic sections are always per-profile.
	Global bool
	// Canonical client kinds for direct settings in this section, or empty for all clients.
	Clients []string
	// Explicit scope for this section and its direct settings, or ScopeUnset to infer from clients or storage.
	Scope Scope
	// Optional owning domain and ConnectRPC metadata for this section.
	Domain   *Domain
	Settings []Setting
}

// EffectiveClients returns the resolved client list for setting within section, or nil when the setting applies to all clients.
// Section.Clients applies only to direct settings in section and never cascades across parent to child section boundaries.
func EffectiveClients(section Section, setting Setting) []string {
	if len(setting.Clients) > 0 {
		return slices.Clone(setting.Clients)
	}
	if len(section.Clients) > 0 {
		return slices.Clone(section.Clients)
	}
	return nil
}

// AppliesToClient reports whether a setting with effective clients applies to client.
// An empty clients slice applies to every client, and an empty client filter matches every setting.
func AppliesToClient(clients []string, client string) bool {
	if len(clients) == 0 || client == "" {
		return true
	}
	return slices.Contains(clients, client)
}

// EffectiveScope returns the resolved Scope for setting within section.
func (c *Config) EffectiveScope(section Section, setting Setting) Scope {
	if setting.Scope != ScopeUnset {
		return setting.Scope
	}
	if section.Scope != ScopeUnset {
		return section.Scope
	}
	if len(EffectiveClients(section, setting)) > 0 {
		return ScopeClient
	}
	if section.Global || c != nil && c.Global(section.Key) {
		return ScopeGlobal
	}
	return ScopeProfile
}

// EffectiveSectionScope returns the resolved Scope for section.
func (c *Config) EffectiveSectionScope(section Section) Scope {
	if section.Scope != ScopeUnset {
		return section.Scope
	}
	if len(section.Clients) > 0 {
		return ScopeClient
	}
	if section.Global || c != nil && c.Global(section.Key) {
		return ScopeGlobal
	}
	return ScopeProfile
}

// EffectiveDomain returns the resolved Domain for setting within section, cloning the result and returning nil when neither defines a domain.
// Setting fields override section fields, and missing fields inherit from section.Domain when both share the same domain name.
func EffectiveDomain(section Section, setting Setting) *Domain {
	if setting.Domain == nil {
		return section.Domain.Clone()
	}
	if section.Domain == nil {
		return setting.Domain.Clone()
	}
	if setting.Domain.Domain != "" && section.Domain.Domain != "" && setting.Domain.Domain != section.Domain.Domain {
		return setting.Domain.Clone()
	}
	out := setting.Domain.Clone()
	if out.Domain == "" {
		out.Domain = section.Domain.Domain
	}
	if out.Service == "" {
		out.Service = section.Domain.Service
	}
	if len(out.RPCs) == 0 {
		out.RPCs = slices.Clone(section.Domain.RPCs)
	}
	if out.Resource == "" {
		out.Resource = section.Domain.Resource
	}
	if out.Label == "" {
		out.Label = section.Domain.Label
	}
	return out
}

// Menu reports whether s appears as a standalone area in the settings menu.
func (s Section) Menu() bool {
	return s.Into == "" && (s.Parent == "" || s.Area)
}

// Listed returns sections sorted for the settings menu (menu areas by group/order/title, then nested sections by parent/order/title).
func Listed(sections []Section) []Section {
	listed := slices.Clone(sections)
	slices.SortStableFunc(listed, func(a, b Section) int {
		if a.Menu() && b.Menu() {
			return cmp.Or(cmp.Compare(a.Group.place(), b.Group.place()), cmp.Compare(a.Order, b.Order),
				strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title)))
		}
		if a.Menu() != b.Menu() {
			if a.Menu() {
				return -1
			}
			return 1
		}
		return cmp.Or(strings.Compare(a.Parent, b.Parent), cmp.Compare(a.Order, b.Order),
			strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title)))
	})
	return listed
}

func Options(options ...Option) func() []Option {
	return func() []Option { return options }
}

func (s Setting) Kind() Kind {
	switch s.Default.(type) {
	case bool:
		return Toggle
	case int, int64, float64:
		return Number
	case []string, []any:
		return List
	case map[string]any:
		return Table
	case time.Duration:
		return Duration
	}
	if s.Options != nil || s.OptionsOf != nil {
		return Choice
	}
	return Text
}

// of binds OptionsOf/NamesOf callbacks to values for this setting and its entry fields.
func (s Setting) of(values *Config) Setting {
	if values == nil || !s.profiled() {
		return s
	}
	if s.OptionsOf != nil {
		of := s.OptionsOf
		s.Options = func() []Option { return of(values) }
	}
	if s.NamesOf != nil {
		of := s.NamesOf
		s.Names = func() []Option { return of(values) }
	}
	if s.Entry != nil {
		entry := *s.Entry
		entry.Fields = make([]Setting, len(s.Entry.Fields))
		for i, field := range s.Entry.Fields {
			entry.Fields[i] = field.of(values)
		}
		s.Entry = &entry
	}
	return s
}

// profiled reports whether the setting or any entry field depends on profile-specific callbacks.
func (s Setting) profiled() bool {
	return s.OptionsOf != nil || s.NamesOf != nil || s.Entry != nil && slices.ContainsFunc(s.Entry.Fields, Setting.profiled)
}

// of binds profile-specific OptionsOf/NamesOf callbacks on s's settings.
func (s Section) of(values *Config) Section {
	cloned := false
	for i, setting := range s.Settings {
		if values == nil || !setting.profiled() {
			continue
		}
		if !cloned {
			s.Settings, cloned = slices.Clone(s.Settings), true
		}
		s.Settings[i] = setting.of(values)
	}
	return s
}

func (s Setting) option(value string) bool {
	return s.Options == nil || slices.ContainsFunc(s.Options(), func(option Option) bool { return option.Value == value })
}

// blankUnset reports whether a blank text counts as not set for the setting.
// This applies to a text, path, or choice setting that is not Empty and has a non-blank default.
func (s Setting) blankUnset(text string) bool {
	if s.Empty || strings.TrimSpace(text) != "" || Referencing(text) {
		return false
	}
	if kind := s.Kind(); kind != Text && kind != Choice {
		return false
	}
	def, _ := s.Default.(string)
	return strings.TrimSpace(def) != ""
}

// dangling reports whether the text refers to an unset or blank variable, or to a secret store, and nothing supplies it.
// Such a reference never reaches a reader, because the value counts as not set.
// A global setting shared across every profile reads its variables from SharedEnv.
func (c *Config) dangling(setting Setting, text string) bool {
	return c.danglingIn(c.envFor(setting.Key), setting, text)
}

// danglingIn checks whether any variable reference in text is unset or backed only by an external secret store
// using the supplied lookup function.
func (c *Config) danglingIn(lookup func(name string) (string, bool), setting Setting, text string) bool {
	if !Referencing(text) {
		return false
	}
	for _, raw := range reference().FindAllString(text, -1) {
		name := referenced(strings.TrimSpace(raw[2 : len(raw)-1]))
		switch {
		case name == "":
			return true
		case setting.Supplies != nil && setting.Supplies.Has != nil && setting.Supplies.Has(c, name):
		default:
			if value, ok := lookup(name); !ok || strings.TrimSpace(value) == "" {
				return true
			}
		}
	}
	return false
}

// danglingFields copies the records and reads each dangling field text as not set.
func (c *Config) danglingFields(setting Setting, value any) any {
	if setting.Entry == nil || len(setting.Entry.Fields) == 0 {
		return value
	}
	lookup := c.envFor(setting.Key)
	record := func(item any) any {
		fields, ok := item.(map[string]any)
		if !ok {
			return item
		}
		var out map[string]any
		for _, field := range setting.Entry.Fields {
			text, isText := fields[field.Key].(string)
			if field.Supplies == nil {
				field.Supplies = setting.Supplies
			}
			if !isText || !c.danglingIn(lookup, field, text) {
				continue
			}
			if out == nil {
				out = maps.Clone(fields)
			}
			out[field.Key] = field.DefaultValue()
		}
		if out == nil {
			return item
		}
		return out
	}
	switch records := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(records))
		for name, item := range records {
			out[name] = record(item)
		}
		return out
	case []any:
		out := make([]any, len(records))
		for i, item := range records {
			out[i] = record(item)
		}
		return out
	}
	return value
}

// danglingDropped returns the list without its dangling texts.
func (c *Config) danglingDropped(setting Setting, items []any) []any {
	kept := make([]any, 0, len(items))
	for _, item := range items {
		if text, ok := item.(string); ok && c.dangling(setting, text) {
			continue
		}
		kept = append(kept, item)
	}
	return kept
}

// zeroHeld reports whether the setting accepts its zero value without Empty.
// Toggles, lists, and tables accept their zero value, whereas numbers and lengths accept it unless their lower bound exceeds 0.
func (s Setting) zeroHeld() bool {
	switch s.Kind() {
	case Toggle, List, Table:
		return true
	case Number:
		return s.Least == nil || *s.Least <= 0
	case Duration:
		return s.Min == nil || *s.Min <= 0
	}
	return false
}

// allowedShown caps how many allowed option values appear inline in validation errors.
const allowedShown = 12

func (s Setting) allowed() string {
	var values []string
	for _, option := range s.Options() {
		values = append(values, cmp.Or(option.Value, `""`))
	}
	if len(values) > allowedShown {
		return strings.Join(values[:allowedShown], ", ") + " and " + strconv.Itoa(len(values)-allowedShown) + " more"
	}
	return strings.Join(values, ", ")
}

// Check validates and normalizes value for s, preserving variable references such as ${MAX_TURNS} verbatim.
// Nil inputs reset to the setting's default.
func (s Setting) Check(value any) (any, error) {
	return s.checked(value, true)
}

// checked validates value against s, preserving variable references verbatim only when written is true.
func (s Setting) checked(value any, written bool) (any, error) {
	if value == nil {
		return nil, nil
	}
	if text, ok := value.(string); ok && written && Referencing(text) {
		switch s.Kind() {
		case Text, Choice, Toggle, Number, Duration:
			return text, nil
		}
	}
	// Coerce unlimited keywords ("none", "unlimited", etc.) and negative values to zero.
	if s.limitless(value) {
		return s.Zeroed(), nil
	}
	switch kind := s.Kind(); kind {
	case Toggle:
		// Accept booleans, case-insensitive toggle strings, and 0/1 numbers.
		switch on := value.(type) {
		case bool:
			return on, nil
		case string:
			if word, ok := toggleWord(strings.ToLower(strings.TrimFunc(on, strs.Space))); ok {
				return word, nil
			}
		default:
			if n, ok := numeric(value); ok && (n == 0 || n == 1) {
				return n == 1, nil
			}
		}
		return nil, fmt.Errorf("%s must be on or off.", s.Title)
	case Number:
		// Empty string stores the zero value on Empty settings.
		if text, ok := value.(string); ok && strings.TrimSpace(text) == "" && s.Empty {
			return s.Zeroed(), nil
		}
		var number any
		switch n := value.(type) {
		case int:
			number = n
		case int64:
			number = int(n)
		case float64:
			_, fraction := s.Default.(float64)
			switch {
			case math.IsNaN(n) || math.IsInf(n, 0):
				// YAML's .nan and .inf count nothing, and no text parses to them, so neither is taken, with or without a fraction. An
				// Unlimited setting never gets here with infinity, which limitless above took as no limit.
			case fraction:
				number = n
			case n == math.Trunc(n) && math.Abs(n) < math.MaxInt:
				// Reject floats outside int range to avoid overflow wraparound.
				number = int(n)
			case s.Unlimited && math.Abs(n) < math.MaxInt:
				// Truncate fractional numbers on Unlimited integer counts.
				number = int(math.Trunc(n))
			}
		}
		if number == nil {
			if _, fraction := s.Default.(float64); fraction {
				return nil, fmt.Errorf("%s must be a number.", s.Title)
			}
			return nil, fmt.Errorf("%s must be a whole number.", s.Title)
		}
		if err := s.within(number); err != nil {
			return nil, err
		}
		return number, nil
	case Text, Choice:
		var text string
		switch scalar := value.(type) {
		case string:
			text = scalar
		case int, int64, float64, bool:
			text = fmt.Sprint(scalar)
		default:
			return nil, fmt.Errorf("%s must be text.", s.Title)
		}
		// Normalize choice text case-insensitively with trimmed whitespace.
		if option, ok := s.optionSpelled(text); ok {
			text = option
		}
		if !s.option(text) && !(s.Empty && strings.TrimSpace(text) == "") {
			if options := s.allowed(); options != "" {
				return nil, fmt.Errorf("%s must be one of: %s.", s.Title, options)
			}
			if s.Secret {
				return nil, fmt.Errorf("%s has no available choices.", s.Title)
			}
			return nil, fmt.Errorf("%s has no available choices for %q.", s.Title, text)
		}
		if err := s.started(text); err != nil {
			return nil, err
		}
		return text, nil
	case List:
		items, ok := value.([]any)
		if !ok {
			return nil, fmt.Errorf("%s must be a list.", s.Title)
		}
		// Record lists store map entries directly.
		if _, records := s.Default.([]any); records {
			for _, item := range items {
				if _, ok := item.(map[string]any); !ok && s.Entry != nil && len(s.Entry.Fields) > 0 {
					return nil, fmt.Errorf("Each entry in %s must be a set of named values.", strings.ToLower(s.Title))
				}
			}
			return items, nil
		}
		list := make([]string, 0, len(items))
		for _, item := range items {
			text, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%s must be a list of text.", s.Title)
			}
			if option, ok := s.optionSpelled(text); ok {
				text = option
			}
			if !s.option(text) && !(written && Referencing(text)) {
				problem := fmt.Sprintf("%s contains unknown item %q.", s.Title, text)
				if s.Secret {
					problem = fmt.Sprintf("%s contains an invalid item.", s.Title)
				}
				if options := s.allowed(); options != "" {
					return nil, fmt.Errorf("%s Valid items are: %s.", problem, options)
				}
				return nil, errors.New(problem)
			}
			if !slices.Contains(list, text) {
				list = append(list, text)
			}
		}
		return list, nil
	case Duration:
		return s.checkLength(value)
	}
	if _, ok := value.(map[string]any); !ok {
		return nil, fmt.Errorf("%s must be a set of named values.", s.Title)
	}
	return value, nil
}

// Registrant provides either static sections (Sections) or dynamic sections generated per profile.
type Registrant interface {
	Sections(values *Config) []Section
}

// Scoped is a Registrant with sections placed under one of the keys returned by Prefixes.
// Single-key lookups for keys outside those prefixes skip calling Sections.
type Scoped interface {
	Registrant
	Prefixes() []string
}

// Sections is a static list of sections registered once.
type Sections []Section

func (s Sections) Sections(*Config) []Section {
	return s
}

type Registry struct {
	registrants []Registrant
	// Indexed static sections, or nil to scan registrants sequentially.
	fixed *index
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
	r.fixed = nil
}

// Sections returns all static and dynamic sections evaluated for values.
func (r *Registry) Sections(values *Config) []Section {
	var sections []Section
	for _, registrant := range r.registrants {
		for _, section := range registrant.Sections(values.makingSections()) {
			sections = append(sections, section.of(values))
		}
	}
	return sections
}

// Section looks up a section by key (preferring fixed sections before dynamic registrants).
func (r *Registry) Section(values *Config, key string) (Section, bool) {
	return r.finder(values).section(key)
}

// Setting looks up a setting and its section by key (preferring fixed sections before dynamic registrants).
func (r *Registry) Setting(values *Config, key string) (Section, Setting, bool) {
	return r.finder(values).setting(key)
}

// finder constructs a section/setting lookup helper over r.
func (r *Registry) finder(values *Config) *finder {
	fixed := r.fixed
	if fixed == nil {
		fixed = &index{sections: fixedSections(r.registrants)}
	}
	return &finder{values: values, registrants: r.registrants, fixed: fixed}
}

// fixedSections collects all statically registered Sections in registration order.
func fixedSections(registrants []Registrant) []Section {
	var fixed []Section
	for _, registrant := range registrants {
		if batch, ok := registrant.(Sections); ok {
			fixed = append(fixed, batch...)
		}
	}
	return fixed
}

// find returns the matching section and setting from sections according to match mode how.
func find(sections []Section, key string, how match) (Section, Setting, bool) {
	for _, section := range sections {
		if !below(key, section.Key, how) {
			continue
		}
		for _, setting := range section.Settings {
			if same(setting.Key, key, how) {
				return section, setting, true
			}
		}
	}
	return Section{}, Setting{}, false
}

// core stores shared state across profiles for a single config directory.
type core struct {
	registry Registry
	// Cached registry snapshot with indexed fixed sections, populated lazily on first read after registration.
	indexed *Registry
	// Incremented on each registration so follow watchers detect schema changes.
	registered int
	dir        string
	mu         sync.RWMutex
	// Top-level section keys stored in the global config.yaml.
	global map[string]bool
	// Shared root config.yaml layer.
	shared layer
	// Active profile name used when no explicit profile is selected via In.
	active string
	// Per-profile backing layers (local config.yaml or remote plane).
	profiles map[string]layer
	// Optional external variable provider beyond .env and process env.
	environment Environment
	// Cached .env files, per-profile env layers, and loaded administrator .env overrides.
	envMu    sync.Mutex
	dotenvs  map[string]envFile
	layers   map[string]envLayers
	adminEnv map[string]string
	// Selected storage backend ("file" or "remote"), fixed for the process lifetime.
	backend string
	// Cached administrator config files keyed by path.
	adminMu sync.Mutex
	admin   map[string]adminFile
	// Client and state manager for Remote Config.
	plane *remote.Backend
	// Deduplicates one-time warnings and routes user-facing notices (UI callback or NoticeOut).
	toldMu sync.Mutex
	told   map[string]bool
	teller func(text string)
	// Returns protected icebath binary launch variable names rejected by .env writers.
	launching func() []string
	// Finds the profiles a plugin runs elsewhere (see away.go).
	away awayState
	// Registered write guards keyed by section/setting prefix.
	guardMu sync.RWMutex
	guards  map[string]Guard
	// Shared follow watcher state (see follow.go).
	follows follows
	// Returns external file-mode manager name if icebath should preserve file mode bits as-is (see KeepModes).
	modes func() string
	// Optional startup watchdog progress lease callback (see Leasing).
	leasing func(expected time.Duration, phase string)
	// Set by Peeking, after which reading a settings file never saves a backup copy
	peeking atomic.Bool
}

// once records parts and returns true only on the first call for that key.
func (c *core) once(parts ...string) bool {
	id := strings.Join(parts, "\x00")
	c.toldMu.Lock()
	defer c.toldMu.Unlock()
	if c.told[id] {
		return false
	}
	c.told[id] = true
	return true
}

// Config provides profile-scoped read and write access to settings (resolved in order: pins, env, file, defaults).
type Config struct {
	*core
	// Explicit profile override, or "" to use the active profile.
	profile string
	// Restricts environment lookup to .env and process environment (skipping external stores).
	plain bool
	// Optional session overlay layer.
	session *Layer
	// Restricts key planning to fixed sections while dynamic sections are being constructed.
	making bool
	// Cached finder and read state for Reading() snapshots.
	look *finder
	// held caches the reads of one call that reads many settings or variables while no Reading() snapshot is active (calling).
	held *keeps
	// Shared dynamic-section finder passed to dynamic registrants during construction.
	handed *handed
	// Active cross-file write batch (see batch.go).
	batch *batch
	// Optional callback receiving user-facing guard notices (see Noting).
	noting func(text string)
}

// Reading returns a snapshot view of c that builds dynamic sections once and caches file, pin, env, and table reads
// until a write occurs on the snapshot. Intended for single-pass bulk reads such as rendering the settings screen.
func (c *Config) Reading() *Config {
	var look *finder
	switch made := c.madeLook(); {
	case made != nil && c.standing() != nil && c.unwritten():
		adopted := *made
		adopted.values, adopted.fixedOnly, adopted.of, adopted.stood, adopted.later = c, false, &keeps{}, c.standing(), nil
		look = &adopted
	case made != nil && c.look == nil:
		adopted := *made
		adopted.values, adopted.of, adopted.stood = c, &keeps{}, &keeps{}
		look = &adopted
	default:
		look = c.indexedSnapshot().finder(c)
		look.of, look.stood = &keeps{}, &keeps{}
		// A Reading() taken during a call that holds a cache (calling) reads through that cache, as a nested Reading() does.
		if c.look == nil && c.held != nil && c.unwritten() {
			look.stood = c.held
		}
		if c.making {
			look.later = &handed{}
		} else {
			look.movingSections()
		}
	}
	reading := *c
	reading.profile = c.Profile()
	reading.look = look
	return &reading
}

// keeps caches read results within a single Reading snapshot.
type keeps struct {
	mu   sync.Mutex
	held map[any]any
	// Invalidations counter used to discard stale fills computed concurrently with drop.
	drops uint64
}

// topic identifies a cached read category and key inside keeps.
type topic struct {
	kind, name string
}

// drop clears all cached entries and increments the invalidation counter.
func (k *keeps) drop() {
	k.mu.Lock()
	defer k.mu.Unlock()
	clear(k.held)
	k.drops++
}

// dropped reports whether k has ever been invalidated.
func (k *keeps) dropped() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.drops > 0
}

// keep returns the cached value for key, or computes and caches fill if k is active and not invalidated mid-flight.
func keep[T any](k *keeps, key any, fill func() T) T {
	if k == nil {
		return fill()
	}
	k.mu.Lock()
	held, ok := k.held[key]
	drops := k.drops
	k.mu.Unlock()
	if ok {
		answer, _ := held.(T)
		return answer
	}
	answer := fill()
	k.mu.Lock()
	defer k.mu.Unlock()
	if held, ok := k.held[key]; ok {
		kept, _ := held.(T)
		return kept
	}
	if k.drops == drops {
		if k.held == nil {
			k.held = map[any]any{}
		}
		k.held[key] = answer
	}
	return answer
}

// standing returns the active snapshot cache for c: the one of its Reading(), else the one of the call in progress (calling), or nil.
func (c *Config) standing() *keeps {
	if c.look == nil {
		return c.held
	}
	return c.look.stood
}

// calling returns c with one cache shared by every read it makes, so a call that reads many settings or variables checks each layer
// file, pin file and away marker once, as a Reading() does, without building the sections a Reading() builds. A call already inside a
// Reading() or another call keeps that cache. The profile is fixed for the call, and a write through the returned view drops the cache
// (readAgain), as it drops a Reading()'s. The view lives as long as the call: what the call returns holds no reference to it.
func (c *Config) calling() *Config {
	if c.standing() != nil {
		return c
	}
	held := *c
	held.profile = c.Profile()
	held.held = &keeps{}
	return &held
}

// readAgain invalidates the active Reading() cache so subsequent reads observe updated state.
func (c *Config) readAgain() {
	if kept := c.standing(); kept != nil {
		kept.drop()
	}
}

// unwritten reports whether no writes have invalidated c's snapshot since it began.
func (c *Config) unwritten() bool {
	kept := c.standing()
	return kept == nil || !kept.dropped()
}

// makingSections returns a Config restricted to fixed sections while dynamic registrants run.
func (c *Config) makingSections() *Config {
	return &Config{core: c.core, profile: c.profile, plain: c.plain, session: c.session, making: true, batch: c.batch}
}

func New(dir string) *Config {
	c := &Config{core: &core{dir: dir, global: map[string]bool{}, profiles: map[string]layer{}, dotenvs: map[string]envFile{},
		layers: map[string]envLayers{}, admin: map[string]adminFile{}, plane: remote.New(), told: map[string]bool{}}}
	c.shared = newFile(c.core, filepath.Join(dir, "config.yaml"))
	c.general()
	return c
}

// Close stops background Remote Config polling.
func (c *Config) Close() error {
	c.plane.Close()
	return nil
}

// Backend returns the process-wide settings storage backend ("file" or "remote") from deployment env or shared config.yaml.
func (c *Config) Backend() (string, error) {
	c.mu.RLock()
	name := c.backend
	c.mu.RUnlock()
	if name == "" {
		name = strings.ToLower(cmp.Or(c.Deployment(BackendEnv), strings.TrimSpace(cast.ToString(c.shared.get(registered(BackendKey))))))
		name = cmp.Or(name, "file")
		c.mu.Lock()
		c.backend = name
		c.mu.Unlock()
	}
	switch name {
	case "file", "remote":
		return name, nil
	default:
		return "", fmt.Errorf("%s is set to %q. Valid values are \"file\" and \"remote\".", BackendEnv, name)
	}
}

// ProtectedEnv returns the environment variables that must not come from secret stores while using Remote Config.
func (c *Config) ProtectedEnv() []string {
	if !c.remote() {
		return nil
	}
	return append([]string{BackendEnv}, remote.CredentialEnv...)
}

// remote reports whether the active settings backend is Remote Config.
func (c *Config) remote() bool {
	name, err := c.Backend()
	return err == nil && name == "remote"
}

// IgnoreEnv disables reading and writing user config files when truthy in the process environment.
const IgnoreEnv = "ICEBATH_IGNORE_USER_CONFIG"

// Ignored reports whether user config files are disabled for this run via IgnoreEnv.
func (c *Config) Ignored() bool {
	return keep(c.standing(), topic{kind: "ignored"}, func() bool { return Yes(os.Getenv(IgnoreEnv)) })
}

// IgnoredError indicates a config file write was rejected because IgnoreEnv is enabled.
type IgnoredError struct{}

func (e *IgnoredError) Error() string {
	return "User config files are disabled in this run. Start icebath without " + IgnoreEnv + " to change settings."
}

// Null stores an explicit YAML/remote null value that masks higher-priority layers (unlike nil, which removes the key).
var Null = null{}

// null serializes as YAML/JSON null.
type null struct{}

func (null) MarshalYAML() (any, error) {
	return nil, nil
}

func (null) MarshalJSON() ([]byte, error) {
	return []byte("null"), nil
}

// isNull reports whether value is the Null sentinel.
func isNull(value any) bool {
	_, ok := value.(null)
	return ok
}

// KeepModes registers a callback returning the external file-mode manager name (or "" if icebath manages 0600 permissions itself).
// Registering asks nothing: the callback runs only when a write or a new backup needs the answer, never while a file is only read.
func (c *Config) KeepModes(kept func() string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.modes = kept
}

// othersKept reports whether an external manager controls config and .env file permissions. Writers ask it at the moment they write,
// and backups pass it uncalled so it runs only when a copy is written.
func (c *core) othersKept() bool {
	c.mu.RLock()
	kept := c.modes
	c.mu.RUnlock()
	return kept != nil && kept() != ""
}

// Peeking makes every later settings file read save nothing: neither a good copy of a file that parses nor a copy of a broken one. A
// process that only looks at settings, such as one answering shell completion, sets it before its first load. Every other process
// keeps saving good copies, since the newest good copy decides what a later broken edit falls back to.
func (c *Config) Peeking() {
	c.peeking.Store(true)
}

// Leasing registers a startup watchdog lease callback used during long remote/image-default operations.
func (c *Config) Leasing(lease func(expected time.Duration, phase string)) {
	c.mu.Lock()
	c.leasing = lease
	c.mu.Unlock()
	c.plane.Leasing(lease)
}

// lease renews the startup watchdog progress lease if registered.
func (c *Config) lease(expected time.Duration, phase string) {
	c.mu.RLock()
	lease := c.leasing
	c.mu.RUnlock()
	if lease != nil {
		lease(expected, phase)
	}
}

// Deployment returns a trimmed deployment-level variable from admin .env, process env, or program-adjacent .env (never profile .env or secret stores).
func (c *Config) Deployment(name string) string {
	if value := strings.TrimSpace(c.loadedAdminEnv()[name]); value != "" {
		return value
	}
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return strings.TrimSpace(c.besideProgram()[name])
}

// SharedEnv looks up a shared variable across admin .env, process env, and program-adjacent .env (never profile .env or secret stores).
func (c *Config) SharedEnv(name string) (string, bool) {
	found := keep(c.standing(), topic{kind: "shared variable", name: name}, func() lookedUp {
		if value, ok := c.loadedAdminEnv()[name]; ok {
			return lookedUp{value: value, ok: true}
		}
		if value, ok := c.LookupProcess(name); ok {
			return lookedUp{value: value, ok: true}
		}
		value, ok := c.besideProgram()[name]
		return lookedUp{value: value, ok: ok}
	})
	return found.value, found.ok
}

// besideProgram loads variables from the .env file beside the icebath executable, caching by file stamp.
func (c *Config) besideProgram() map[string]string {
	path := ProjectEnvPath()
	if path == "" {
		return nil
	}
	return keep(c.standing(), topic{kind: "program env"}, func() map[string]string {
		stamp, settled := fsx.Settled(path)
		c.envMu.Lock()
		defer c.envMu.Unlock()
		if read, ok := c.dotenvs[path]; ok && read.settled && read.stamp == stamp {
			return read.values
		}
		read, err := ReadDotenv(path)
		if err != nil && c.once("dotenv", path, version(path)) {
			log.Warn().Str("path", path).Err(err).Msg("The .env file beside icebath could not be read, skipping its variables")
		}
		c.dotenvs[path] = envFile{stamp: stamp, settled: settled, values: read}
		return read
	})
}

// envFor returns the variable lookup function appropriate for key's scope (shared vs. per-profile).
func (c *Config) envFor(key string) func(name string) (string, bool) {
	if c.Global(key) {
		return c.SharedEnv
	}
	return c.LookupEnv
}

// placesFor returns a human-readable description of where variables for key are resolved.
func (c *Config) placesFor(key string) func() string {
	if c.Global(key) {
		return func() string {
			return "the administrator's .env, the launch environment, or the .env beside icebath"
		}
	}
	return func() string { return filepath.Clean(c.EnvPath()) }
}

// expandedAt expands variable references in value using key's variable scope.
func (c *Config) expandedAt(key string, value any) any {
	return c.expand(value, c.envFor(key), c.placesFor(key))
}

// Available verifies that the active profile's settings layer can be loaded.
func (c *Config) Available() error {
	_, err := c.own()
	return err
}

// Serving returns a Config scoped to profile after confirming its settings layer is available.
func (c *Config) Serving(profile string) (*Config, error) {
	cfg, err := c.Of(profile)
	if err != nil {
		return nil, err
	}
	if err := cfg.Available(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// FileTooling returns an error if the active backend does not store profile settings in local config.yaml files.
func (c *Config) FileTooling(what string) error {
	backend, err := c.Backend()
	if err != nil {
		return err
	}
	if backend == "file" {
		return nil
	}
	return fmt.Errorf("%s copies config.yaml files, which cannot be used while %s is remote because settings are stored on the remote "+
		"settings server.", what, BackendEnv)
}

// Parseable verifies that shared and active profile config.yaml files read and parse cleanly (no-op when Ignored).
func (c *Config) Parseable() error {
	if c.Ignored() {
		return nil
	}
	paths := []string{filepath.Join(c.dir, "config.yaml")}
	if name := c.Profile(); name != "" && !c.remote() {
		paths = append([]string{filepath.Join(c.ProfileDir(name), "config.yaml")}, paths...)
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err == nil {
			if _, _, err = parse(data); err == nil {
				continue
			}
		}
		return c.unparseable(path, data, err)
	}
	return nil
}

// unparseable builds a fatal startup error for an unreadable or corrupt config.yaml and saves data, the bytes that failed to parse, as a
// corrupt backup when possible (brokenCopy).
func (c *core) unparseable(path string, data []byte, err error) error {
	instead := "or start once with " + IgnoreEnv + "=1 to use the default settings."
	if osError(err) {
		return fmt.Errorf("icebath stopped because settings file %s could not be read. Fix the file permissions, %s Error: %s.",
			path, instead, details(err))
	}
	var message string
	if shape, ok := errors.AsType[*shapeError](err); ok {
		message = fmt.Sprintf("icebath stopped because settings file %s must be a YAML mapping of named settings, not %s. Fix it under Settings "+
			"files in /settings, %s", path, shape.kind, instead)
	} else {
		at := ""
		if where := location(err); where != "" {
			at = " at " + where
		}
		message = fmt.Sprintf("icebath stopped because settings file %s has a formatting error%s. Fix it under Settings files in /settings, %s",
			path, at, instead)
	}
	if copied := c.brokenCopy(path, data); copied != "" {
		message += " A backup of the broken file is at " + copied + "."
	}
	return errors.New(message + " Error: " + details(err) + ".")
}

// brokenCopy saves data, the broken bytes of path, to a new corrupt backup and returns that backup, or returns the existing corrupt
// backup that already holds data (heldCopy). While peeking it saves nothing and only returns that existing backup. The file-mode manager
// (othersKept) is asked only when a copy is written.
func (c *core) brokenCopy(path string, data []byte) string {
	if c.peeking.Load() {
		return heldCopy(path, Corrupt, data)
	}
	made, had := backup(path, Corrupt, BackupKeep, data, c.othersKept)
	return cmp.Or(made, had)
}

// SecretAt returns a predicate reporting whether a path of unescaped key segments and list indices points to a declared Secret or
// credential-named field.
func (c *Config) SecretAt() func(path []string) bool {
	if c == nil {
		return credentialNamed
	}
	return c.secretAt(c.lookup())
}

// DeclaredSecretAt returns a predicate reporting whether a path of unescaped key segments and list indices is marked Secret by the schema.
func (c *Config) DeclaredSecretAt() func(path []string) bool {
	if c == nil {
		return func([]string) bool { return false }
	}
	look := c.lookup()
	var tree *declared
	return func(path []string) bool {
		if tree == nil {
			tree = look.schema()
		}
		_, above := declaredAt(tree, path)
		return above
	}
}

// secretAt returns a predicate checking whether a config path points to a declared Secret or credential-named field.
func (c *Config) secretAt(look *finder) func(path []string) bool {
	var tree *declared
	return func(path []string) bool {
		if tree == nil {
			tree = look.schema()
		}
		at, above := declaredAt(tree, path)
		return above || at != nil && at.Secret || credentialNamed(path)
	}
}

// declaredAt returns the declared setting/field at path and whether it or any ancestor is marked Secret.
// Digit segments under a List setting descend into the list record schema.
func declaredAt(tree *declared, path []string) (*Setting, bool) {
	node := tree
	for _, part := range path {
		if node == nil {
			return nil, false
		}
		if node.setting != nil && node.setting.Secret {
			return node.setting, true
		}
		if node.setting != nil && node.setting.Kind() == List && listPlace(part) {
			node = node.record()
			continue
		}
		node = node.step(part)
	}
	if node == nil || node.setting == nil {
		return nil, false
	}
	return node.setting, node.setting.Secret
}

// credentialNamed reports whether the terminal non-index key segment matches a credential naming heuristic.
func credentialNamed(path []string) bool {
	for i := len(path) - 1; i >= 0; i-- {
		if !listPlace(path[i]) {
			return credential.Secret(strings.ReplaceAll(path[i], ".", "_"))
		}
	}
	return false
}

// listPlace reports whether part consists solely of decimal digits representing a list index.
func listPlace(part string) bool {
	if part == "" {
		return false
	}
	for _, r := range part {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// In returns a Config view targeting the named profile while sharing underlying registries and caches.
func (c *Config) In(profile string) *Config {
	return &Config{core: c.core, profile: profile, plain: c.plain, making: c.making, batch: c.batch, noting: c.noting}
}

// Returns a Config scoped to profile (or c if empty), failing if the profile directory does not exist.
func (c *Config) Of(profile string) (*Config, error) {
	if profile == "" {
		return c, nil
	}
	if !c.Exists(profile) {
		return nil, fmt.Errorf("Profile %q does not exist. Manage profiles in /profiles.", profile)
	}
	return c.In(profile), nil
}

// Dir returns the root config directory.
func (c *Config) Dir() string {
	return c.dir
}

// ProfileDir returns the directory for the named profile.
func (c *Config) ProfileDir(name string) string {
	return filepath.Join(c.dir, profiles, name)
}

// Exists reports whether name is a valid profile name with an existing directory.
func (c *Config) Exists(profile string) bool {
	return Named(profile) && fsx.IsDir(c.ProfileDir(profile))
}

// Profile returns the target profile name for c (explicit override or active default).
func (c *Config) Profile() string {
	if c.profile != "" {
		return c.profile
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.active
}

// Load reloads the shared config and all loaded profile layers.
func (c *Config) Load() error {
	defer c.readAgain()
	c.mu.RLock()
	layers := append([]layer{c.shared}, slices.Collect(maps.Values(c.profiles))...)
	c.mu.RUnlock()
	var errs []error
	for _, l := range layers {
		errs = append(errs, l.load())
	}
	c.forgetDotenv("")
	return errors.Join(errs...)
}

// Usable verifies that profile name is valid and its settings layer and .env file can be opened.
func (c *Config) Usable(name string) error {
	if !Named(name) {
		return fmt.Errorf("%q is not a valid profile name. Use lowercase letters, digits, dashes, and underscores.", name)
	}
	if _, err := c.In(name).own(); err != nil {
		return err
	}
	return c.In(name).readableEnv()
}

// Use switches the active profile to name after verifying it is usable.
func (c *Config) Use(name string) error {
	if err := c.Usable(name); err != nil {
		return err
	}
	defer c.readAgain()
	// Notify follow watchers because the active profile changed.
	defer c.core.follows.poke()
	c.mu.Lock()
	c.active = name
	c.mu.Unlock()
	// Warn once when Remote Config is active alongside a local managed config.yaml.
	if path := c.IgnoredPins(); path != "" && c.once("ignored", path) {
		message := path + " is ignored. While ICEBATH_CONFIG_BACKEND is remote, settings and locks come only from the remote settings server. " +
			"Remove the file."
		c.tell("⚠ "+message, message, path)
	}
	return nil
}

// Forget removes cached layers, .env files, and Remote Config state for a deleted or renamed profile.
func (c *Config) Forget(name string) {
	defer c.readAgain()
	defer c.core.follows.poke()
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.profiles, name)
	c.forgetDotenv(name)
	c.plane.Forget(name)
}

// own returns (creating on demand) the settings layer for c's profile, failing closed if Remote Config is unreachable.
func (c *Config) own() (layer, error) {
	name := c.Profile()
	if name == "" {
		return nil, errors.New("config: no active profile")
	}
	c.mu.RLock()
	own, ok := c.profiles[name]
	c.mu.RUnlock()
	if ok {
		return own, nil
	}
	backend, err := c.Backend()
	if err != nil {
		return nil, err
	}
	if backend == "remote" {
		// Deployment variables (plane URL, host ID) are global, while auth credentials come from the profile's own env.
		// Retains a non-snapshot Config handle while the remote profile layer is active.
		held := &Config{core: c.core, profile: name}
		plain := held.Plain()
		env := func(variable string) string {
			if slices.Contains(remote.DeploymentEnv, variable) {
				return held.Deployment(variable)
			}
			return plain.Getenv(variable)
		}
		profile, err := c.plane.Profile(context.Background(), name, env)
		if err != nil {
			return nil, err
		}
		// Detect secret fields via registry schema plus credential naming fallback.
		profile.Judge(held.planeSecret)
		own = &remoteLayer{profile: profile}
	} else {
		f := newFile(c.core, filepath.Join(c.ProfileDir(name), "config.yaml"))
		f.load()
		own = f
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if have, ok := c.profiles[name]; ok {
		return have, nil
	}
	c.profiles[name] = own
	return own, nil
}

// Destination returns the writable store description for key (file path or Remote Config level).
func (c *Config) Destination(key string) (string, error) {
	store, err := c.store(key)
	if err != nil {
		return "", err
	}
	return store.where(), nil
}

// RemoteState returns a summary of the active profile's Remote Config state, or "" if using files.
func (c *Config) RemoteState() string {
	store, err := c.own()
	if err != nil {
		return ""
	}
	if r, ok := store.(*remoteLayer); ok {
		return r.profile.Describe()
	}
	return ""
}

// Files returns the shared config.yaml path and active profile config.yaml path ("" for remote profiles).
func (c *Config) Files() (shared, own string) {
	shared = filepath.Join(c.dir, "config.yaml")
	if !c.remote() {
		own = filepath.Join(c.ProfileDir(c.Profile()), "config.yaml")
	}
	return shared, own
}

// Register adds a static or dynamic section registrant, panicking if a static section violates tree or uniqueness rules.
func (c *Config) Register(registrant Registrant) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Notify follow watchers that the registry generation updated.
	defer c.core.follows.poke()
	c.indexed = nil
	c.registered++
	fixed, ok := registrant.(Sections)
	if !ok {
		c.registry.Register(registrant)
		return
	}
	// Register sequentially so child sections can reference parent sections earlier in the same batch.
	for _, section := range fixed {
		c.registry.Register(Sections{c.check(section)})
	}
}

func (c *Config) check(section Section) Section {
	key := section.Key
	switch name, _ := strings.CutPrefix(key, section.Parent+"."); {
	case section.Parent == "" && strings.Contains(key, "."):
		panic("config: top-level section " + key + " must use a single-segment key")
	case section.Parent != "" && (name == key || strings.Contains(name, ".")):
		panic("config: child section " + key + " under " + section.Parent + " must have key " + section.Parent + ".<name>")
	case section.Parent != "" && section.Global:
		panic("config: child section " + key + " inherits scope from " + section.Parent + " and cannot set Global")
	}
	if section.Parent != "" {
		if _, ok := c.fixed(section.Parent); !ok {
			panic("config: section " + key + " references unregistered parent " + section.Parent)
		}
	}
	if _, taken := c.fixed(key); taken {
		panic("config: duplicate section " + key)
	}
	if problem := checkClients(section.Clients, nil); problem != "" {
		panic("config: section " + key + " " + problem)
	}
	isGlobal := section.Global || c.globalLocked(key)
	if problem := checkScope(section.Scope, isGlobal); problem != "" {
		panic("config: section " + key + " " + problem)
	}
	for i, setting := range section.Settings {
		if !strings.HasPrefix(setting.Key, key+".") {
			panic("config: setting " + setting.Key + " must start with section prefix " + key + ".")
		}
		if problem := checkClients(setting.Clients, section.Clients); problem != "" {
			panic("config: setting " + setting.Key + " " + problem)
		}
		if problem := checkScope(setting.Scope, isGlobal); problem != "" {
			panic("config: setting " + setting.Key + " " + problem)
		}
		// Reject duplicate keys case-insensitively across registered settings.
		if _, _, taken := find(Sections{{Key: key, Settings: section.Settings[:i]}}, setting.Key, spelled); taken {
			panic("config: duplicate setting " + setting.Key)
		}
		for _, registrant := range c.registry.registrants {
			if fixed, ok := registrant.(Sections); ok {
				if _, _, taken := find(fixed, setting.Key, spelled); taken {
					panic("config: duplicate setting " + setting.Key)
				}
			}
		}
		if problem := c.followsCheck(setting, section.Settings); problem != "" {
			panic("config: setting " + setting.Key + " " + problem)
		}
		if setting.Nullable && (setting.Empty || setting.Kind() != Number && setting.Kind() != Duration) {
			panic("config: setting " + setting.Key + " is Nullable, which requires Number or Duration without Empty")
		}
		if problem := unlimitedCheck(setting); problem != "" {
			panic("config: setting " + setting.Key + " " + problem)
		}
		if when := setting.ShownWhen; when != nil && (when.Key == "" || len(when.Is) == 0) {
			panic("config: setting " + setting.Key + " has ShownWhen missing Key or Is values")
		}
		if setting.Entry != nil {
			parentClients := EffectiveClients(section, setting)
			for _, field := range setting.Entry.Fields {
				if problem := checkClients(field.Clients, parentClients); problem != "" {
					panic("config: field " + field.Key + " of " + setting.Key + " " + problem)
				}
				if problem := checkScope(field.Scope, isGlobal); problem != "" {
					panic("config: field " + field.Key + " of " + setting.Key + " " + problem)
				}
				if problem := c.followsCheck(field, nil); problem != "" {
					panic("config: field " + field.Key + " of " + setting.Key + " " + problem)
				}
				if problem := unlimitedCheck(field); problem != "" {
					panic("config: field " + field.Key + " of " + setting.Key + " " + problem)
				}
			}
		}
	}
	if section.Global {
		c.global[key] = true
	}
	return section
}

// checkClients validates canonical client kinds, duplicate entries, and optional enclosing section membership.
func checkClients(clients, allowed []string) string {
	for i, client := range clients {
		if !KnownClient(client) {
			return "references unknown client " + strconv.Quote(client)
		}
		if slices.Contains(clients[:i], client) {
			return "lists duplicate client " + strconv.Quote(client)
		}
		if len(allowed) > 0 && !slices.Contains(allowed, client) {
			return "lists client " + strconv.Quote(client) + " outside section clients"
		}
	}
	return ""
}

// checkScope validates that scope is defined and compatible with global storage.
func checkScope(scope Scope, global bool) string {
	if !scope.valid() {
		return fmt.Sprintf("has invalid scope %d", scope)
	}
	if scope == ScopeGlobal && !global {
		return "uses ScopeGlobal in a profile section"
	}
	if scope == ScopeProfile && global {
		return "uses ScopeProfile in a global section"
	}
	return ""
}

// clientsCover reports whether every client matched by subset is also matched by superset.
func clientsCover(superset, subset []string) bool {
	if len(superset) == 0 {
		return true
	}
	if len(subset) == 0 {
		subset = ClientKinds()
	}
	for _, client := range subset {
		if !slices.Contains(superset, client) {
			return false
		}
	}
	return true
}

// unlimitedCheck validates that Unlimited is only set on Empty numbers or durations.
func unlimitedCheck(setting Setting) string {
	if setting.Unlimited && (!setting.Empty || setting.Kind() != Number && setting.Kind() != Duration) {
		return "is Unlimited, which requires Number or Duration with Empty"
	}
	return ""
}

// followsCheck validates Follows configuration against currently registered settings (deferring @fact checks to CheckFollows).
func (c *Config) followsCheck(setting Setting, batch []Setting) string {
	follows := setting.Follows
	switch {
	case follows == "":
		return ""
	case !setting.Empty && setting.IsZero(setting.DefaultValue()) && !setting.zeroHeld():
		return "follows " + follows + " with an unaccepted zero default, so it requires Empty"
	case strings.HasPrefix(follows, "@") && !setting.Empty:
		return "follows " + follows + " without Empty"
	case strings.HasPrefix(follows, "@"):
		// Defer host fact registration check to CheckFollows at startup.
		return ""
	case strings.EqualFold(follows, setting.Key):
		return "follows itself"
	}
	for range len(batch) + 64 {
		var next Setting
		ok := false
		for _, in := range batch {
			if same(in.Key, follows, spelled) {
				next, ok = in, true
				break
			}
		}
		for _, registrant := range c.registry.registrants {
			if fixed, isFixed := registrant.(Sections); isFixed && !ok {
				_, next, ok = find(fixed, follows, spelled)
			}
		}
		switch {
		case !ok || next.Follows == "" || strings.HasPrefix(next.Follows, "@"):
			return ""
		case strings.EqualFold(next.Follows, setting.Key):
			return "follows " + setting.Follows + ", forming a cycle via " + next.Key
		}
		follows = next.Follows
	}
	return "follows " + setting.Follows + " in an unbounded chain"
}

// CheckFollows validates all Follows and ShownWhen references across registered sections after startup registration completes.
func (c *Config) CheckFollows() error {
	var errs []error
	check := func(owner, follows string) {
		seen := map[string]bool{owner: true}
		for key := follows; key != ""; {
			if strings.HasPrefix(key, "@") {
				if _, known := facts.Load(key); !known && hostFact(key) == nil {
					errs = append(errs, fmt.Errorf("config: %s references unknown fact %s", owner, key))
				}
				return
			}
			next, ok := c.lookup().settingOnly(key)
			switch {
			case !ok:
				errs = append(errs, fmt.Errorf("config: %s follows unknown setting %s", owner, key))
				return
			case seen[next.Key]:
				errs = append(errs, fmt.Errorf("config: %s follows %s in a cycle via %s", owner, follows, next.Key))
				return
			}
			seen[next.Key] = true
			key = next.Follows
		}
	}
	for _, section := range c.Sections() {
		if problem := checkClients(section.Clients, nil); problem != "" {
			errs = append(errs, fmt.Errorf("config: section %s %s", section.Key, problem))
		}
		isGlobal := section.Global || c.Global(section.Key)
		if problem := checkScope(section.Scope, isGlobal); problem != "" {
			errs = append(errs, fmt.Errorf("config: section %s %s", section.Key, problem))
		}
		for _, setting := range section.Settings {
			if problem := checkClients(setting.Clients, section.Clients); problem != "" {
				errs = append(errs, fmt.Errorf("config: setting %s %s", setting.Key, problem))
			}
			if problem := checkScope(setting.Scope, isGlobal); problem != "" {
				errs = append(errs, fmt.Errorf("config: setting %s %s", setting.Key, problem))
			}
			check(setting.Key, setting.Follows)
			if when := setting.ShownWhen; when != nil {
				targetSection, shows, ok := c.Setting(when.Key)
				switch {
				case !ok:
					errs = append(errs, fmt.Errorf("config: %s ShownWhen references unknown setting %s", setting.Key, when.Key))
				case shows.ShownWhen != nil:
					errs = append(errs, fmt.Errorf("config: %s ShownWhen references conditional setting %s", setting.Key, when.Key))
				case !clientsCover(EffectiveClients(targetSection, shows), EffectiveClients(section, setting)):
					need := EffectiveClients(section, setting)
					if len(need) == 0 {
						errs = append(errs, fmt.Errorf("config: %s ShownWhen target %s does not cover all clients", setting.Key, when.Key))
					} else {
						errs = append(errs, fmt.Errorf("config: %s ShownWhen target %s does not cover clients %v", setting.Key, when.Key, need))
					}
				}
			}
			if setting.Entry == nil {
				continue
			}
			for _, field := range setting.Entry.Fields {
				check(setting.Key+"."+field.Key, field.Follows)
			}
		}
	}
	return errors.Join(errs...)
}

// fixed looks up a registered static section by key.
func (c *Config) fixed(key string) (Section, bool) {
	for _, registrant := range c.registry.registrants {
		if fixed, ok := registrant.(Sections); ok {
			if section, ok := findSection(fixed, key, spelled); ok {
				return section, true
			}
		}
	}
	return Section{}, false
}

// Sections returns all registered sections evaluated for c's profile, using the snapshot cache when unmodified.
func (c *Config) Sections() []Section {
	if look := c.madeLook(); look != nil && c.unwritten() {
		return look.sections(c)
	}
	return c.snapshot().Sections(c)
}

// Section looks up a registered section by key.
func (c *Config) Section(key string) (Section, bool) {
	return c.lookup().section(key)
}

// Setting looks up a registered setting and its section by key.
func (c *Config) Setting(key string) (Section, Setting, bool) {
	return c.lookup().setting(key)
}

// Fixed reports whether key matches a statically registered section or setting, ignoring dynamic sections.
func (c *Config) Fixed(key string) bool {
	look := c.lookup()
	look.fixedOnly = true
	if _, ok := look.section(key); ok {
		return true
	}
	_, ok := look.settingOnly(key)
	return ok
}

// Under resolves the enclosing table setting and relative sub-path for key, or returns false if none matches.
func (c *Config) Under(key string) (Setting, string, bool) {
	return c.lookup().under(key)
}

// Key normalizes declared segments in key to canonical casing while preserving user entry names as given.
func (c *Config) Key(key string) string {
	return c.planner().path(key).String()
}

// Dig extracts the nested value at dotted path (exact matching, "\." for literal dots, 0-based list indices), returning nil if absent.
func Dig(value any, path string) any {
	var at keyPath
	for _, part := range splitKey(path) {
		at.push(part, exact, asName(part))
	}
	r := walked(value, at)
	if !r.found {
		return nil
	}
	return r.node
}

// snapshot returns a lock-free copy of the registry (indexed if available since the last registration).
func (c *Config) snapshot() *Registry {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.indexed != nil {
		return &Registry{registrants: c.indexed.registrants, fixed: c.indexed.fixed}
	}
	return &Registry{registrants: slices.Clone(c.registry.registrants)}
}

// indexedSnapshot lazily builds and caches an indexed Registry snapshot after registrations complete.
func (c *Config) indexedSnapshot() *Registry {
	r := c.snapshot()
	if r.fixed != nil {
		return r
	}
	r.registrants = slices.Clip(r.registrants)
	r.fixed = indexOf(fixedSections(r.registrants))
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.indexed == nil && len(c.registry.registrants) == len(r.registrants) {
		c.indexed = &Registry{registrants: r.registrants, fixed: r.fixed}
	}
	return r
}

// Global reports whether key belongs to a shared global top-level section.
func (c *Config) Global(key string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.globalLocked(key)
}

// globalLocked reports whether key belongs to a shared global top-level section while c.mu is held.
func (c *Config) globalLocked(key string) bool {
	root, _, _ := strings.Cut(strings.TrimSpace(key), ".")
	for section := range c.global {
		if same(section, root, spelled) {
			return true
		}
	}
	return false
}

// store returns the backing layer (shared or profile-owned) for key.
func (c *Config) store(key string) (layer, error) {
	if c.Global(key) {
		return c.shared, nil
	}
	return c.own()
}

// reader returns the snapshot-aware backing layer for key.
func (c *Config) reader(key string) (layer, error) {
	return c.scope(c.Global(key))
}

// scope returns the shared or profile-owned layer, wrapped in a snapshot when Reading() is active.
func (c *Config) scope(global bool) (layer, error) {
	kept := c.standing()
	store := layer(c.shared)
	if !global {
		own := keep(kept, topic{kind: "own"}, func() owned {
			store, err := c.own()
			return owned{store: store, err: err}
		})
		if own.err != nil {
			return nil, own.err
		}
		store = own.store
	}
	if kept == nil {
		return store, nil
	}
	return keep(kept, store, store.stand), nil
}

// owned caches the result of resolving a profile's own layer inside a Reading().
type owned struct {
	store layer
	err   error
}

// Source returns the winning source (managed pin, env var, file, or default) for setting and the matching env var name if applicable.
// The variables it tries are read through one cache for the call (calling).
func (c *Config) Source(setting Setting) (Source, string) {
	c = c.calling()
	path := registered(setting.Key)
	if _, pinned := c.pinnedAt(path); pinned {
		return FromManaged, ""
	}
	// First non-blank env var takes precedence even if its value fails type validation.
	for _, variable := range setting.Env {
		if value := c.Getenv(variable); strings.TrimSpace(value) != "" {
			return FromEnvironment, variable
		}
	}
	if value, ok := c.layered(setting.Key); ok {
		if value != nil {
			return FromFile, ""
		}
		return FromDefault, ""
	}
	store, err := c.reader(setting.Key)
	if err != nil {
		return FromDefault, ""
	}
	if store.holds(path) {
		return FromFile, ""
	}
	return FromDefault, ""
}

// Configured reports whether the key's value comes from an administrator pin, an environment variable, or the settings file rather than
// its default.
func (c *Config) Configured(key string) bool {
	c = c.calling()
	if setting, known := c.lookup().settingOnly(key); known {
		source, _ := c.Source(setting)
		if source == FromFile {
			if text, ok := c.stored(registered(setting.Key)).(string); ok && c.dangling(setting, text) {
				return false
			}
		}
		return source != FromDefault
	}
	return c.Stored(key) != nil
}

// Stored returns the unexpanded value stored under key in its scope (with managed pins merged), normalized to declared spellings.
func (c *Config) Stored(key string) any {
	look := c.planner()
	read := reading{look: look, path: look.path(key)}
	value := c.stored(read.path)
	if pin, pinned := c.pinnedAt(read.path); pinned {
		return read.overlay(value, pin)
	}
	return read.canon(value)
}

// Order returns the keys stored under key in file order, followed by extra managed-pin keys in sorted order.
// On IgnoreCase tables, managed pin casing takes precedence.
func (c *Config) Order(key string) []string {
	look := c.planner()
	read := reading{look: look, path: look.path(key)}
	var held []string
	if value, ok := c.layered(read.path.String()); ok {
		m, _ := value.(map[string]any)
		held = ordered(m, nil)
	} else if store, err := c.reader(read.path.String()); err == nil {
		held = store.order(read.path)
	}
	pin, _ := c.pinnedAt(read.path)
	pins, _ := pin.(map[string]any)
	place := read.at()
	how := exact
	if place.caseless() {
		how = spelled
	}
	var names []string
	add := func(name string, pinned bool) {
		if place != nil && place.setting == nil {
			name, _ = place.child(name)
		}
		at, ok := pick(names, name, how)
		switch {
		case !ok:
			names = append(names, name)
		case pinned:
			names[slices.Index(names, at)] = name
		}
	}
	for _, name := range held {
		add(name, false)
	}
	for _, name := range slices.Sorted(maps.Keys(pins)) {
		add(name, true)
	}
	return names
}

// stored returns the raw unexpanded value from the session layer or scope backing store.
func (c *Config) stored(path keyPath) any {
	if value, ok := c.layered(path.String()); ok {
		return value
	}
	store, err := c.reader(path.String())
	if err != nil {
		return nil
	}
	return store.get(path)
}

// reading resolves declared key spellings lazily for reads under a single keyPath.
type reading struct {
	look   *finder
	path   keyPath
	place  *declared
	placed bool
}

// at returns the declared schema node at r.path.
func (r *reading) at() *declared {
	if !r.placed {
		r.place, r.placed = r.look.place(r.path), true
	}
	return r.place
}

// canon normalizes declared key spellings within value when value is a map or slice.
func (r *reading) canon(value any) any {
	switch value.(type) {
	case map[string]any, []any:
		return r.at().canon(value)
	}
	return value
}

// overlay merges canonicalized managed pins over value.
func (r *reading) overlay(value, pin any) any {
	return overlay(r.canon(value), r.canon(pin), r.at())
}

// Expanded expands ${NAME} and ${env:NAME} variable references throughout value using the profile environment,
// matching Get behavior without modifying stored unexpanded references.
func (c *Config) Expanded(value any) any {
	c = c.calling()
	return c.expand(value, c.LookupEnv, func() string { return filepath.Clean(c.EnvPath()) })
}

// Get returns the key's effective value with Follows resolved. All typed getters delegate here. The variables, layer files and
// followed settings it reads are read once for the call (calling).
func (c *Config) Get(key string) any {
	kept := c.standing()
	c = c.calling()
	value, setting, known, look := c.getWith(key, kept, true)
	return c.inForceWith(key, value, setting, known, look)
}

// Present reports whether the key's effective value is non-nil (for example, unset Nullable settings return false).
func (c *Config) Present(key string) bool {
	return c.Get(key) != nil
}

// Raw returns the key's own effective value without resolving Follows.
// Precedence: managed pin, env var, file/session layer, then default. Durations are returned in Unit counts, and table sub-keys merge pins.
func (c *Config) Raw(key string) any {
	kept := c.standing()
	value, _, _, _ := c.calling().getWith(key, kept, true)
	return value
}

// inForceWith resolves Follows on the value and on table record fields using the setting already found for key.
func (c *Config) inForceWith(key string, value any, setting Setting, known bool, look *finder) any {
	if !known {
		// Look up nested paths inside tables using the resolved table's effective values.
		if table, rest, under := look.under(key); under && followsInFields(table) {
			return table.dig(c.Get(table.Key), rest)
		}
		return value
	}
	if setting.Follows != "" {
		value, _ = c.Followed(setting, value)
	}
	if followsInFields(setting) {
		value = c.followFields(setting, value)
	}
	return value
}

// followsInFields reports whether any entry field has Follows, blank/bound fallback rules, or delimited string-list parsing.
func followsInFields(setting Setting) bool {
	// Text fields are included so dangling references (for example from managed pins) fall back to defaults.
	return setting.Entry != nil && slices.ContainsFunc(setting.Entry.Fields, func(field Setting) bool {
		_, records := field.Default.([]any)
		return field.Follows != "" || field.Kind() == Text || field.Kind() == Choice ||
			field.Kind() == Number && (field.Least != nil || field.Counts == Share) || field.Kind() == List && !records
	})
}

// followFields evaluates field defaults, dangling variable references, string-list splitting, path validation, numeric bounds,
// and Follows rules across every record in value. Non-Empty fields follow when omitted, whereas Empty fields follow at their zero value.
func (c *Config) followFields(setting Setting, value any) any {
	lookup := c.envFor(setting.Key)
	fill := func(record any) {
		fields, ok := record.(map[string]any)
		if !ok {
			return
		}
		for _, field := range setting.Entry.Fields {
			if field.Key == "" {
				continue
			}
			if text, isText := fields[field.Key].(string); isText && field.blankUnset(text) {
				fields[field.Key] = field.DefaultValue()
			}
			// Treat dangling variable references (including from pins) as unset.
			if text, isText := fields[field.Key].(string); isText && Referencing(text) {
				if field.Supplies == nil {
					field.Supplies = setting.Supplies
				}
				if c.danglingIn(lookup, field, text) {
					fields[field.Key] = field.DefaultValue()
				}
			}
			// Parse delimited string lists using field.Split; malformed "[..." JSON lists fall back to the default.
			if text, isText := fields[field.Key].(string); isText && field.Kind() == List && strings.TrimSpace(text) != "" {
				if _, records := field.Default.([]any); !records {
					if items, ok := field.Listed(text); ok {
						fields[field.Key] = items
					} else {
						fields[field.Key] = field.DefaultValue()
					}
				}
			}
			// Fall back to default for unusable path shapes.
			if text, isText := fields[field.Key].(string); isText && field.pathsUnusable(text) {
				fields[field.Key] = field.DefaultValue()
			}
			// Apply judge rules to numeric fields, falling back to default if out of range.
			if held, present := fields[field.Key]; present && held != nil && field.Kind() == Number {
				if taken, ok := field.taken(held, false); ok {
					fields[field.Key] = taken
				} else {
					fields[field.Key] = field.DefaultValue()
				}
			}
			if field.Follows == "" {
				continue
			}
			held, present := fields[field.Key]
			if field.Empty && present && !field.IsZero(held) || !field.Empty && present {
				continue
			}
			if fact, isFact := computerFact(field.Follows); isFact {
				fields[field.Key] = fact
				continue
			}
			if followed, ok := c.lookup().settingOnly(field.Follows); ok && (field.Empty || c.sourceOf(followed) != FromDefault) {
				fields[field.Key] = c.Get(followed.Key)
			}
		}
	}
	switch records := value.(type) {
	case map[string]any:
		for _, record := range records {
			fill(record)
		}
	case []any:
		for _, record := range records {
			fill(record)
		}
	}
	return value
}

// sourceOf returns where the setting's own value comes from.
func (c *Config) sourceOf(setting Setting) Source {
	source, _ := c.Source(setting)
	return source
}

// Written returns the stored value as authored without expanding ${NAME} or ${env:NAME} variable references.
// Used for UI display and write-planning comparisons. Callers consuming effective values should use Get.
func (c *Config) Written(key string) any {
	kept := c.standing()
	value, _, _, _ := c.calling().getWith(key, kept, false)
	return value
}

// getWith returns the key's value the way Get reads it, with references in its text replaced by their variables when expand is set, and left
// unexpanded otherwise, along with the resolved Setting and finder so Get avoids repeating the lookup.
func (c *Config) getWith(key string, kept *keeps, expand bool) (any, Setting, bool, *finder) {
	look := c.lookup()
	setting, known := look.settingOnly(key)
	if !known {
		if table, rest, under := look.under(key); under {
			if kept == nil {
				val, _, _, _ := c.getWith(table.Key, nil, expand)
				return table.dig(val, rest), Setting{}, false, look
			}
			return copied(table.dig(c.table(kept, table.Key, expand), rest)), Setting{}, false, look
		}
	}
	if known && kept != nil && setting.Kind() == Table {
		return copied(c.table(kept, key, expand)), setting, true, look
	}
	read := reading{look: look, path: registered(setting.Key)}
	if !known {
		read.path = look.path(key)
	}
	// Restricts schema resolution to fixed sections while dynamic sections are still constructing.
	prevFixedOnly := look.fixedOnly
	look.fixedOnly = c.making
	defer func() { look.fixedOnly = prevFixedOnly }()
	pin, pinned := c.pinnedAt(read.path)
	_, partial := pin.(map[string]any)
	partial = partial && (!known || setting.Kind() == Table)
	if pinned && !partial {
		// For unexpanded reads, return the original authored pin text when its evaluated value is accepted.
		if !expand {
			if _, ok := setting.taken(read.canon(pin), false); !known || ok {
				written, _ := c.writtenPinAt(read.path)
				return read.canon(written), setting, known, look
			}
		}
		return pinValue(setting, known, read.canon(pin)), setting, known, look
	}
	value := func() any {
		if known {
			// Uses the first non-blank environment variable without expanding nested references.
			for _, variable := range setting.Env {
				if text := c.Getenv(variable); strings.TrimSpace(text) != "" {
					if typed, ok := c.fromEnv(setting, variable, text); ok {
						return typed
					}
					return setting.DefaultValue()
				}
			}
		}
		if value := c.stored(read.path); value != nil {
			// Global settings expand variables against shared environment sources across all profiles.
			if !known {
				if expand {
					value = c.expandedAt(read.path.String(), value)
				}
				return value
			}
			written := value
			if expand {
				// Treat references to unset or blank variables as unset so the default applies.
				if text, isText := value.(string); isText && c.dangling(setting, text) {
					return setting.DefaultValue()
				}
				switch {
				case setting.Entry != nil:
					value = c.danglingFields(setting, value)
				case setting.Kind() == List:
					if items, isList := value.([]any); isList {
						value = c.danglingDropped(setting, items)
					}
				}
				value = c.expandedAt(setting.Key, value)
			}
			// Validate and coerce via judge, preserving variable references verbatim during unexpanded reads.
			taken, ok, whole := setting.judge(value, !expand)
			if expand && known && !whole {
				c.tellMisfit(setting, read.path, written, value, ok)
			}
			if ok {
				return taken
			}
		}
		if known {
			return setting.DefaultValue()
		}
		return nil
	}()
	if pinned && !expand {
		written, _ := c.writtenPinAt(read.path)
		return read.overlay(value, written), setting, known, look
	}
	if pinned {
		return read.overlay(value, pin), setting, known, look
	}
	return read.canon(value), setting, known, look
}

// table caches an entire table setting's effective or written value within a single Reading snapshot.
func (c *Config) table(kept *keeps, key string, expand bool) any {
	kind := "table"
	if !expand {
		kind = "written table"
	}
	return keep(kept, topic{kind: kind, name: key}, func() any {
		value, _, _, _ := c.getWith(key, nil, expand)
		return value
	})
}

// toggleWord reads a lower-case boolean word accepted from environment variables and reports whether word is one.
func toggleWord(word string) (on, ok bool) {
	switch word {
	case "1", "on", "true", "yes", "y", "enable", "enabled":
		return true, true
	case "0", "off", "false", "no", "n", "disable", "disabled":
		return false, true
	}
	return false, false
}

// fromEnv parses an environment variable string for setting according to judge rules without expanding nested references.
// Invalid values are logged once and fall back to the setting's default.
func (c *Config) fromEnv(setting Setting, variable, text string) (any, bool) {
	if !Referencing(text) {
		if taken, ok := setting.taken(text, false); ok {
			return taken, true
		}
	}
	if c.once("env", variable, text) {
		log.Warn().Msgf("Environment variable %s is set to %q, which is invalid for %s, using default.", variable, text, setting.Key)
	}
	return nil, false
}

// tellMisfit warns the user once per invalid on-disk setting value (for hand edits caught at startup or by /doctor).
// Skips blank strings, variable references, and session-layer values (already validated on write).
func (c *Config) tellMisfit(setting Setting, path keyPath, written, value any, taken bool) {
	if text, isText := value.(string); isText && (strings.TrimSpace(text) == "" || Referencing(text)) {
		return
	}
	if _, layered := c.layered(path.String()); layered {
		return
	}
	_, err := setting.checked(value, false)
	if err == nil {
		return
	}
	store, serr := c.reader(path.String())
	if serr != nil {
		return
	}
	where := store.where()
	if !c.once("misfit file", where, setting.Key, fmt.Sprint(written)) {
		return
	}
	reason := strings.TrimSpace(err.Error())
	if !strings.HasSuffix(reason, ".") {
		reason += "."
	}
	var message string
	_, isList := written.([]any)
	_, isTable := written.(map[string]any)
	if setting.Kind() == List && isList || setting.Kind() == Table && isTable {
		message = fmt.Sprintf("%s has an invalid value for %s: %s", where, setting.Key, reason)
	} else {
		message = fmt.Sprintf("%s sets %s to %s, which is invalid: %s", where, setting.Key, misfitSaid(setting, written), reason)
	}
	if !taken {
		message += " Until it is fixed, " + setting.Key + " uses its default."
	}
	message += " The Settings check in /doctor can repair it."
	c.core.tell("⚠ "+message, message, where)
}

// misfitSaid formats an invalid stored value safely for warnings (redacting secrets and summarizing collections).
func misfitSaid(setting Setting, written any) string {
	switch v := written.(type) {
	case string:
		if setting.Secret && !Referencing(v) {
			return "a secret"
		}
		return strconv.Quote(v)
	case []any:
		return "a list"
	case map[string]any:
		return "a set of named values"
	}
	if setting.Secret {
		return "a secret"
	}
	return fmt.Sprint(written)
}

func (c *Config) GetString(key string) string {
	return cast.ToString(c.Get(key))
}

func (c *Config) GetInt(key string) int {
	return cast.ToInt(c.Get(key))
}

func (c *Config) GetBool(key string) bool {
	return cast.ToBool(c.Get(key))
}

func (c *Config) GetStringSlice(key string) []string {
	return cast.ToStringSlice(c.Get(key))
}

// GetDuration returns the key's duration value (counting Unit or seconds if Unit is 0), or 0 if unset/invalid.
func (c *Config) GetDuration(key string) time.Duration {
	kept := c.standing()
	c = c.calling()
	value, setting, known, look := c.getWith(key, kept, true)
	value = c.inForceWith(key, value, setting, known, look)
	length, _ := Length(value, setting.unit())
	return length
}

// GetPath returns the key's value as an absolute path, or "" for empty text.
func (c *Config) GetPath(key string) string {
	kept := c.standing()
	c = c.calling()
	value, setting, known, look := c.getWith(key, kept, true)
	value = c.inForceWith(key, value, setting, known, look)
	return c.PathOf(setting, cast.ToString(value))
}

// PathOf returns the text of a path setting or an entry's path field as an absolute path using GetPath's rule.
// Callers reading a path field in a record pass that field.
func (c *Config) PathOf(setting Setting, text string) string {
	path, _ := c.inProfile(setting, text).(string)
	return path
}

// inProfile expands ~ and joins a relative InProfile or InSettings path below its base folder.
func (c *Config) inProfile(setting Setting, value any) any {
	text, ok := value.(string)
	if !ok || setting.Path == nil {
		return value
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	path := fsx.ExpandHome(text)
	switch {
	case filepath.IsAbs(path):
		return filepath.Clean(path)
	case Referencing(text), setting.Path.Kind == PathProgram && !strings.ContainsAny(text, `/\~`):
		// Preserve variable references or bare program names to resolve on PATH later.
		return text
	case setting.Path.InProfile && filepath.IsLocal(path):
		return filepath.Join(c.ProfileDir(c.Profile()), path)
	case setting.Path.InSettings && filepath.IsLocal(path):
		return filepath.Join(c.Dir(), path)
	}
	// Reject unanchored relative paths that would depend on process working directory.
	return ""
}

// Truthy reports whether a decoded YAML/JSON value is non-empty and non-zero.
func Truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	}
	value := reflect.ValueOf(v)
	switch value.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return value.Int() != 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return value.Uint() != 0
	case reflect.Float32, reflect.Float64:
		return value.Float() != 0
	case reflect.Slice, reflect.Map, reflect.Array, reflect.String:
		return value.Len() > 0
	}
	return true
}

// Yes reports whether text represents an affirmative toggle keyword (1, true, yes, on).
func Yes(text string) bool {
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// Set saves value at key in its owning scope (nil removes the key). Fails with *LockedError if locked or shadowed by managed pins,
// or refuses to overwrite broken config files.
func (c *Config) Set(key string, value any) error {
	return c.write("", key, value)
}

// SetNamed writes value under key followed by literal unsplit path segments in names (preserving dots in names such as model IDs).
func (c *Config) SetNamed(key string, value any, names ...string) error {
	return c.write("", key, value, names...)
}

// SetAll atomically validates and writes multiple key/value pairs under cross-process file locks and batched remote writes,
// rolling back completed file writes on failure.
func (c *Config) SetAll(values map[string]any) error {
	c.readAgain()
	defer c.readAgain()
	if c.Ignored() {
		return &IgnoredError{}
	}
	keys := slices.Sorted(maps.Keys(values))
	for _, key := range keys {
		if err := c.refusal(key, values[key]); err != nil {
			return err
		}
	}
	joined, end := c.together()
	defer end()
	// Lock target files in sorted path order to avoid cross-process deadlocks.
	if err := joined.holdAll(keys); err != nil {
		return err
	}
	look := joined.planner()
	// Pending file write paired with its pre-write value for rollback (Null for explicit null, nil if absent).
	type filed struct {
		store       layer
		path        keyPath
		value, held any
	}
	var plane *remoteLayer
	var writes []planeWrite
	var files []filed
	for _, key := range keys {
		path := look.path(key)
		store, err := joined.store(path.String())
		if err != nil {
			return err
		}
		value, changed := joined.rebased(look, store, path, values[key])
		if !changed {
			continue
		}
		if r, ok := store.(*remoteLayer); ok {
			plane = r
			writes = append(writes, planeWrite{key: path, value: value})
			continue
		}
		held, there := lookup(store.stand().tree, path)
		if there && held == nil {
			held = Null
		}
		files = append(files, filed{store: store, path: path, value: value, held: copied(held)})
	}
	// Roll back completed file writes in reverse order.
	undo := func(err error, done []filed) error {
		for i := len(done) - 1; i >= 0; i-- {
			err = errors.Join(err, lay(done[i].store, look, keyPath{}, done[i].path, done[i].held))
		}
		return err
	}
	for i, each := range files {
		if err := lay(each.store, look, keyPath{}, each.path, each.value); err != nil {
			return undo(err, files[:i])
		}
	}
	// Applying to Remote Config is atomic, so failure triggers full local file rollback.
	if plane != nil {
		if err := plane.apply(writes); err != nil {
			return undo(err, files)
		}
	}
	return nil
}

// refusal validates whether setting key to value would be permitted without writing anything.
func (c *Config) refusal(key string, value any) error {
	look := c.planner()
	path := look.path(key)
	if err := c.writeRefusal(look, path, value); err != nil {
		return err
	}
	store, err := c.store(path.String())
	if err != nil {
		return err
	}
	if err := c.maskRefusal(look, path, value, func() any { return store.get(path) }); err != nil {
		return err
	}
	return store.writable()
}

// writeRefusal validates key syntax, IgnoreEnv, locks, and managed pin overrides for a pending write.
func (c *Config) writeRefusal(look *finder, path keyPath, value any) error {
	if c.Ignored() {
		return &IgnoredError{}
	}
	if err := writableKey(path); err != nil {
		return err
	}
	if locked := c.lock(look, path); locked != nil {
		return locked
	}
	if _, below := c.pinnedAt(path); below && value != nil {
		if _, mapping := value.(map[string]any); !mapping {
			return c.pinLock(path.String(), false)
		}
	}
	return nil
}

// maskRefusal rejects writes that would overwrite a credential with a masked placeholder (*credential.MaskError).
func (c *Config) maskRefusal(look *finder, path keyPath, value any, held func() any) error {
	if value == nil || isNull(value) {
		return nil
	}
	return credential.Refuse(value, held, path.parts, c.secretAt(look))
}

// withinPath resolves the enclosing table constraint unless within is empty or managed-pinned.
func (c *Config) withinPath(look *finder, within string) keyPath {
	if within == "" {
		return keyPath{}
	}
	kept := look.path(within)
	if _, pinned := c.pinnedAt(kept); pinned {
		return keyPath{}
	}
	return kept
}

// lay writes path=value to store, applying canonical spellings and optional within-table presence checks.
func lay(store layer, look *finder, within, path keyPath, value any) error {
	if amend, ok := store.(amender); ok {
		return amend.amend(within, path, value, look.schema())
	}
	if len(within.parts) > 0 && !store.holds(within) {
		return nil
	}
	return store.set(path, value)
}

// putBack restores a pre-write value (or Null/nil) during rollback without rebasing through session layers or re-running guards.
func (c *Config) putBack(key string, held any) error {
	look := c.planner()
	path := look.path(key)
	store, err := c.store(path.String())
	if err != nil {
		return err
	}
	release, err := c.holding(store)
	if err != nil {
		return err
	}
	defer release()
	return lay(store, look, keyPath{}, path, held)
}

// amender supports conditional writes keyed on parent table existence plus schema key-spelling normalization.
type amender interface {
	amend(within, key keyPath, value any, declares *declared) error
}

// write validates, locks, rebases against session layers, and writes key=value (optionally conditional on enclosing table within).
func (c *Config) write(within, key string, value any, names ...string) error {
	c.readAgain()
	defer c.readAgain()
	look := c.planner()
	path := look.path(key)
	for _, name := range names {
		path.add(name, exact)
	}
	if err := c.writeRefusal(look, path, value); err != nil {
		return err
	}
	store, err := c.store(path.String())
	if err != nil {
		return err
	}
	release, err := c.holding(store)
	if err != nil {
		return err
	}
	defer release()
	if err := c.maskRefusal(look, path, value, func() any { return store.get(path) }); err != nil {
		return err
	}
	value, changed := c.rebased(look, store, path, value)
	if !changed {
		return nil
	}
	return lay(store, look, c.withinPath(look, within), path, value)
}

// Edit atomically reads, transforms, and writes the raw unpinned stored value at key under write locks,
// skipping writes when edit returns an error or an unchanged value. For Remote Config, layers are reloaded first.
func (c *Config) Edit(key string, edit func(held any) (any, error)) error {
	return c.editAt("", key, edit)
}

// editAt performs an atomic read-modify-write under write locks, optionally requiring enclosing table within to exist.
func (c *Config) editAt(within, key string, edit func(held any) (any, error)) error {
	c.readAgain()
	defer c.readAgain()
	look := c.planner()
	path := look.path(key)
	if err := c.writeRefusal(look, path, nil); err != nil {
		return err
	}
	store, err := c.store(path.String())
	if err != nil {
		return err
	}
	release, err := c.holding(store)
	if err != nil {
		return err
	}
	defer release()
	// Reject broken files before returning last-known-good snapshot values to the edit callback.
	if err := store.writable(); err != nil {
		return err
	}
	if _, plane := store.(*remoteLayer); plane {
		if err := store.load(); err != nil {
			return err
		}
	}
	held := (&reading{look: look, path: path}).canon(store.get(path))
	value, err := edit(copied(held))
	if err != nil || Equal(value, held) {
		return err
	}
	if err := c.writeRefusal(look, path, value); err != nil {
		return err
	}
	if err := c.maskRefusal(look, path, value, func() any { return held }); err != nil {
		return err
	}
	return lay(store, look, c.withinPath(look, within), path, value)
}

// Writable returns nil if key's backing store currently accepts writes, or the store error (such as unreadable/corrupt YAML).
func (c *Config) Writable(key string) error {
	store, err := c.store(key)
	if err != nil {
		return err
	}
	return store.writable()
}

// Drop removes key and everything beneath it from the shared or profile-owned store directly (useful for removing stray keys).
func (c *Config) Drop(global bool, key string) error {
	c.readAgain()
	defer c.readAgain()
	if c.Ignored() {
		return &IgnoredError{}
	}
	store := layer(c.shared)
	if !global {
		own, err := c.own()
		if err != nil {
			return err
		}
		store = own
	}
	release, err := c.holding(store)
	if err != nil {
		return err
	}
	defer release()
	return store.set(c.planner().path(key), nil)
}

// Holds reports whether key has an explicit stored entry in its backing store.
func (c *Config) Holds(key string) bool {
	store, err := c.reader(key)
	return err == nil && store.holds(c.planner().path(key))
}

// Held returns all stored entries from the shared or active profile store with declared keys normalized.
func (c *Config) Held(global bool) map[string]any {
	store, err := c.scope(global)
	if err != nil {
		return nil
	}
	held, _ := c.planner().schema().canon(store.all()).(map[string]any)
	return held
}

// View scopes reads and writes under a single dotted config key prefix (such as a provider section).
type View struct {
	config *Config
	prefix string
	// Disables config storage access so only environment lookups succeed.
	bare bool
	// Optional enclosing table key required to still exist for writes to succeed.
	within string
}

// Config returns the profile settings that the view reads, or nil when unbound.
func (v View) Config() *Config {
	return v.config
}

// Within returns a View where writes silently become no-ops if its prefix table has been removed.
func (v View) Within() View {
	v.within = v.prefix
	return v
}

// Bare returns a View that does not store config values and only reads environment variables.
func (v View) Bare() View {
	return View{config: v.config, bare: true}
}

// LookupEnv looks up name in the view's profile environment (or process environment if unbound).
func (v View) LookupEnv(name string) (string, bool) {
	if v.config == nil {
		return os.LookupEnv(name)
	}
	return v.config.LookupEnv(name)
}

// Getenv returns the value of name in the view's profile environment, or "" if unset.
func (v View) Getenv(name string) string {
	value, _ := v.LookupEnv(name)
	return value
}

// Environ returns all environment variables visible in the view's profile.
func (v View) Environ() map[string]string {
	if v.config == nil {
		return Process()
	}
	return v.config.Environ()
}

// Profile returns the profile name associated with v, or "" if unbound.
func (v View) Profile() string {
	if v.config == nil {
		return ""
	}
	return v.config.Profile()
}

// EnvOrigin returns the secret store name backing variable name in v's profile, or "" if local/unbound.
func (v View) EnvOrigin(name string) string {
	if v.config == nil {
		return ""
	}
	return v.config.EnvOrigin(name)
}

func (c *Config) View(prefix string) View {
	return View{config: c, prefix: strings.TrimSpace(prefix)}
}

func (v View) Prefix() string {
	return v.prefix
}

// Key joins name under the view's prefix verbatim.
func (v View) Key(name string) string {
	return v.prefix + "." + name
}

func (v View) View(name string) View {
	return View{config: v.config, prefix: v.Key(name), within: v.within}
}

// Names returns sorted map entry keys stored directly under the view's prefix.
func (v View) Names() []string {
	table, _ := v.Stored("").(map[string]any)
	var names []string
	for _, name := range slices.Sorted(maps.Keys(table)) {
		if _, ok := table[name].(map[string]any); ok {
			names = append(names, name)
		}
	}
	return names
}

// Exists reports whether any value is stored under v's prefix.
func (v View) Exists() bool {
	return v.Stored("") != nil
}

// Stored returns the raw unexpanded stored value under name (or the prefix itself if name is "").
func (v View) Stored(name string) any {
	if v.config == nil || v.bare {
		return nil
	}
	if name == "" {
		return v.config.Stored(v.prefix)
	}
	return v.config.Stored(v.Key(name))
}

func (v View) Get(name string) any {
	if v.config == nil || v.bare {
		return nil
	}
	return v.config.Get(v.Key(name))
}

// Present reports whether the name's value in force is set.
func (v View) Present(name string) bool {
	return v.Get(name) != nil
}

// Configured reports whether the name's value is set by a pin, an environment variable, or the settings file rather than its default.
func (v View) Configured(name string) bool {
	if v.config == nil || v.bare {
		return false
	}
	return v.config.Configured(v.Key(name))
}

// Raw returns the name's own value, with no Follows resolved.
func (v View) Raw(name string) any {
	if v.config == nil || v.bare {
		return nil
	}
	return v.config.Raw(v.Key(name))
}

// Written returns the stored value under name without expanding variable references.
func (v View) Written(name string) any {
	if v.config == nil || v.bare {
		return nil
	}
	if name == "" {
		return v.config.Written(v.prefix)
	}
	return v.config.Written(v.Key(name))
}

// WrittenString returns Written(name) coerced to a string.
func (v View) WrittenString(name string) string { return cast.ToString(v.Written(name)) }

// Move renames an entry under v in place without invoking write guards.
func (v View) Move(name, to string) error {
	if v.config == nil || v.bare {
		return errors.New("config: cannot rename " + name + " on an empty or bare view")
	}
	return v.config.Move(v.Key(name), to)
}

func (v View) GetString(name string) string        { return cast.ToString(v.Get(name)) }
func (v View) GetInt(name string) int              { return cast.ToInt(v.Get(name)) }
func (v View) GetBool(name string) bool            { return cast.ToBool(v.Get(name)) }
func (v View) GetStringSlice(name string) []string { return cast.ToStringSlice(v.Get(name)) }

// GetDuration returns the duration value under name, or 0 for empty/bare views.
func (v View) GetDuration(name string) time.Duration {
	if v.config == nil || v.bare {
		return 0
	}
	return v.config.GetDuration(v.Key(name))
}

// GetPath returns the resolved path value under name, or "" for empty/bare views.
func (v View) GetPath(name string) string {
	if v.config == nil || v.bare {
		return ""
	}
	return v.config.GetPath(v.Key(name))
}

func (v View) Set(name string, value any) error {
	if v.config == nil || v.bare {
		return errors.New("config: cannot write " + name + " on an empty or bare view")
	}
	return v.config.write(v.within, v.Key(name), value)
}

// Remove deletes everything under v's prefix.
func (v View) Remove() error {
	if v.config == nil || v.bare {
		return nil
	}
	return v.config.Set(v.prefix, nil)
}

// Whole converts an integer, integer-valued float, json.Number, or numeric string to an int.
func Whole(value any) (int, bool) {
	switch v := value.(type) {
	case float64:
		return int(v), v == float64(int(v))
	case int:
		return v, true
	case int64:
		return int(v), true
	case json.Number:
		n, err := v.Int64()
		return int(n), err == nil
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(v))
		return n, err == nil
	}
	return 0, false
}
