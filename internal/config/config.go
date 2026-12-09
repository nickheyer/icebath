package config

import (
	"bytes"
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
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config/credential"
	"github.com/nickheyer/icebath/v2/internal/config/remote"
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
	// Length of time, kept in config.yaml as a number of its unit and written as one or as text such as 30s or 5m
	Duration
)

type Source int

const (
	FromDefault Source = iota
	FromFile
	FromEnvironment
	// The administrator pins it
	FromManaged
)

// Folder of the profiles under the config folder, one folder each
const profiles = "profiles"

// Variable naming where every profile's settings come from: file, the config.yaml of its folder, or remote, Remote Config's plane
const BackendEnv = "ICEBATH_CONFIG_BACKEND"

// Name of a thing that a key holds as one of its parts, such as a profile, a provider or an account: lower case letters, digits, dashes and
// underscores. A key is split on its dots, so a name holds none, and as no two names this rule makes differ only in case, a key answers to
// one of them in any case (see keys.go)
var named = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// Whether the name can be one part of a key
func Named(name string) bool {
	return named.MatchString(name)
}

type Option struct {
	Value string
	Title string
	About string
}

type Setting struct {
	Key   string
	Title string
	// One sentence saying what it sets
	About string
	// Up to two sentences more than About: an example, where its value is found, what follows from it
	Help    string
	Default any
	// Environment variables that set it, the first one set winning over the file
	Env []string
	// Values it may take, read each time they are shown: one of them for text, any of them for a list
	Options func() []Option
	// Values it may take as the profile whose settings are read has them, such as the AWS profiles of the files its environment names: a
	// setting read through the settings of a profile lists them as its Options
	OptionsOf func(values *Config) []Option
	// Things of the profile that its value names, such as its providers or the accounts of one, each by its name with the title a person
	// knows it by, read each time a value is shown: a value naming one is shown by that title. Unlike Options, it leaves the value free
	Names func() []Option
	// Things that its value names as the profile whose settings are read has them, such as its providers: a setting read through the
	// settings of a profile lists them as its Names
	NamesOf func(values *Config) []Option
	// Text that is never shown again once kept
	Secret bool
	// Its variables are icebath's alone: no command the agent runs gets them and no passthrough list gives them, as with a Secret setting.
	// For the address, the ids and the lists of a service that only icebath talks to
	Private bool
	// Question the settings screen asks before a switch is turned on, for one that does what the user should agree to first, such as
	// asking a service whose terms forbid it: what is at stake, ending in a question. Empty for a switch that flips at once
	Consent string
	// Kept by icebath itself, and left out of the settings a user goes through
	Internal bool
	// Changed by few people, and listed behind Advanced on the settings screen
	Advanced bool
	// When a change takes hold, said with the setting when it is not at once
	Apply Apply
	// Command that changes it as well, without its slash
	Slash string
	// Its zero value is the empty value: the field shows nothing and an empty input stores it
	Empty bool
	// Nullable lets a number or a length be unset, which differs from 0. Its default is unset, and an empty input unsets it.
	// Least, Most, Min and Max bound a set value. Present tells a reader whether it is set.
	Nullable bool
	// Unlimited says the zero of an Empty number or length means no limit: none, null, unlimited, infinite, infinity, inf and ∞ in any case,
	// and any number below zero, are taken as that zero from a write, a variable, a pin and a file alike
	Unlimited bool
	// Follows is the key an unset value comes from, or a fact's key such as FollowsCores, FollowsHost, FollowsHome and FollowsTemp.
	// Empty follows nothing. An Empty setting follows at its zero value. Any other follows while unset, and only a set value.
	Follows string
	// What a number counts, in the plural, shown after it: tokens, characters, MB. A count of bytes is shown in the largest unit that fits,
	// a share as a percentage and a number that names a thing digit for digit
	Counts string
	// Skill that asks for the value, for a setting a skill declares, said where the setting is explained
	Skill string
	// A field of an entry that the entry is nothing without: its form does not save while the field is empty
	Need bool
	// What text must start with, one of them, such as https:// for an address. Any text when empty
	Starts []string
	// Least and most a number may be, no bound when nil. The zero value of an Empty setting is taken whatever they are
	Least, Most *float64
	// A number written outside Least and Most reads as the bound it passes rather than the default, and the row shows invalid. A write
	// outside them is refused all the same
	Clamp bool
	// What one entry of a table holds, nil for a table whose entries are free. On a list whose default is a list of anything, what one
	// record of the list holds
	Entry *Entry
	// The page of its area changes it with a view made for it, such as the accounts of a provider: no list of settings and no search
	// shows it, the command line still does
	Custom bool
	// Kind of thing its value names, by the name a screen registers a picker under: the app asks that screen to show the value and to
	// change it. Text that is typed when empty, or when no screen registered one
	Picks string
	// What its text names on this computer, a file, a folder or a program, written out and checked when a user saves it. nil for text
	// that names no path. On a list, what each item names
	Path *Path
	// A list whose order matters, such as models tried one after another: its items move up and down where it is changed
	Ordered bool
	// How a list written as one text splits into its items when the text is no JSON list: SplitWords, the zero value, SplitCommas,
	// SplitLines or SplitArgs
	Split Split
	// Unit a length of time is kept in, as a number of it: a second when zero
	Unit time.Duration
	// Least and most a length of time may be, no bound when nil
	Min, Max *time.Duration
	// DefaultBelow changes nothing any more: every length outside its bounds reads the default, by the rule in judge
	DefaultBelow bool
	// Values its text may name as ${NAME} beyond the variables of the profile, nil for a setting read with those alone
	Supplies *Supply
	// ShownWhen shows the row only while another setting reads a listed value. A nil ShownWhen shows it always.
	// Lists, search and the status leave the row out at other times, and keep its value.
	ShownWhen *When
}

// When gives a top-level setting's key and the values that show a row.
type When struct {
	Key string
	Is  []string
}

// Shown reports whether the setting's row shows now, by its ShownWhen.
func (c *Config) Shown(setting Setting) bool {
	if setting.ShownWhen == nil {
		return true
	}
	return slices.Contains(setting.ShownWhen.Is, fmt.Sprint(c.Get(setting.ShownWhen.Key)))
}

// When a change of a setting takes hold
type Apply int

const (
	// Nothing is said of it: at once, or not looked into
	ApplyUnsaid Apply = iota
	// From the next message sent
	NextMessage
	// In the sessions started after it
	NewSessions
	// Once icebath is started again
	Restart
)

// Tag a value that follows a fact of this computer shows after it
const followsComputer = "computer"

// What a number counts that is not shown as it is counted
const (
	// Bytes, shown in the largest unit that fits
	Bytes = "bytes"
	// Part of a whole between 0 and 1, shown as a percentage
	Share = "share"
	// Nothing: the number names a thing, as a port or a seed does, and is shown digit for digit with no grouping
	Plain = "plain"
)

// Bound of a number
func Num(n float64) *float64 {
	return &n
}

// What one entry of a table setting holds, so the settings screen changes it in fields
type Entry struct {
	// What one entry is, singular and lower case, such as shortcut or server
	Noun string
	// What the name of an entry is called where one is asked for, Name when empty
	Name string
	// The names of the entries ignore case, as HTTP headers do: a name is found in any case, and two names that differ only in case are one
	// entry, kept as it was last written. Every other table keeps two such names as two entries, as variables are
	IgnoreCase bool
	// Fields of an entry, each keyed by its name inside the entry. An entry that is one value has a single field with an empty key
	Fields []Setting
	// The names an entry may have, each with what a user calls it, for a table whose entries are known things such as events: a new
	// entry is picked from them and every entry shows by its title. Any name when nil
	Names func() []Option
}

// Group of the first settings screen a section at the top is listed under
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
	// Sections that name no group, such as a plugin's
	GroupMore Group = ""
)

// Heading of a group
type GroupInfo struct {
	ID    Group
	Title string
}

// Groups in the order the first settings screen lists them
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

// Place of a group among the groups, the last place for one that is not known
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
	// Place of the section in the tree, and so in config.yaml: the key of its parent and one more name, or one name at the top
	Key string
	// Section it is listed under, the top when empty
	Parent string
	Title  string
	// Phrase saying what is set there, no period
	About string
	// Group of the first settings screen a section at the top is listed under, More when empty
	Group Group
	// Place among the sections beside it, lowest first, those of one place by title
	Order int
	// An area of the settings menu though its key sits under another section: it names Group and Order as a section at the top does, and
	// the section it sits under does not list it
	Area bool
	// Key of the area whose page lists the settings of this section among its own, for settings kept under another key that belong to
	// that area. The section is then no area and no row
	Into string
	// Kept once for every profile, in the config.yaml at the top of the config folder rather than in the profile's. Only a section at the
	// top says so, those under it following it, and only a fixed one: the scope of a key is that of its first name, settled as the section
	// is registered, so a section that comes and goes with a profile is kept by that profile whatever it says
	Global   bool
	Settings []Setting
}

// Whether the section is an area of the settings menu: one at the top, or one under another section that says so
func (s Section) Menu() bool {
	return s.Into == "" && (s.Parent == "" || s.Area)
}

// Sections in the order the settings menu lists them: the areas by group, place and title, then the sections inside them by the section
// they sit under, their place beside each other and their title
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

// The setting as the profile of the values reads it: the values it and each field of its entries may take for that profile as their
// Options, and the things of that profile they name as their Names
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

// Whether the setting, or a field of its entries, takes values of the profile its settings are read for
func (s Setting) profiled() bool {
	return s.OptionsOf != nil || s.NamesOf != nil || s.Entry != nil && slices.ContainsFunc(s.Entry.Fields, Setting.profiled)
}

// The section as the profile of the values reads it, each of its settings that takes values of the profile given them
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
// That holds for a text, a path or a choice that is not Empty and has a default that is not blank.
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
// A setting kept once for every profile reads its variables where every profile shares them (SharedEnv).
func (c *Config) dangling(setting Setting, text string) bool {
	return c.danglingIn(c.envFor(setting.Key), setting, text)
}

// danglingIn reports what dangling does, with the variables read through lookup: those of the scope of the setting, or of the table a
// field of an entry belongs to.
func (c *Config) danglingIn(lookup func(name string) (string, bool), setting Setting, text string) bool {
	if !Referencing(text) {
		return false
	}
	for _, raw := range reference.FindAllString(text, -1) {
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

// zeroHeld reports whether the setting can hold its zero as a value without Empty.
// Toggles, lists and tables hold their zero. Numbers and lengths hold it unless their least is above 0.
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

func (s Setting) allowed() string {
	var values []string
	for _, option := range s.Options() {
		values = append(values, cmp.Or(option.Value, `""`))
	}
	return strings.Join(values, ", ")
}

// Value as the setting keeps it, from one read out of text. Nil puts the default back. Text that holds a reference, such as ${MAX_TURNS},
// is kept as it is written for a setting of any one value, a toggle, a number and a length of time among them, and so is such an item of
// a list of text: what it stands for is read each time the setting is
func (s Setting) Check(value any) (any, error) {
	return s.checked(value, true)
}

// Value as the setting keeps it, as Check makes it, text that holds a reference taken as written when written says so and judged as the
// text it is else, as a value the administrator pins is, whose references nothing reads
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
	// A setting whose zero means no limit takes each word for no limit and any number under 0 as that zero
	if s.limitless(value) {
		return s.Zeroed(), nil
	}
	switch kind := s.Kind(); kind {
	case Toggle:
		// A switch takes true or false, a word for one in any case, spaces around it ignored, and the numbers 1 and 0
		switch on := value.(type) {
		case bool:
			return on, nil
		case string:
			if word, ok := toggleWords[strings.ToLower(strings.TrimFunc(on, strs.Space))]; ok {
				return word, nil
			}
		default:
			if n, ok := numeric(value); ok && (n == 0 || n == 1) {
				return n == 1, nil
			}
		}
		return nil, fmt.Errorf("%s takes on or off.", s.Title)
	case Number:
		// An empty input of an Empty setting stores its zero value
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
			// A whole number past what an int holds is no value of the setting, as converting it would wrap around
			if _, fraction := s.Default.(float64); fraction {
				number = n
			} else if n == math.Trunc(n) && math.Abs(n) < math.MaxInt {
				number = int(n)
			} else if s.Unlimited && math.Abs(n) < math.MaxInt {
				// A count whose zero means no limit takes a fraction as its whole part, as a count of steps is read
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
		// A choice written in another case or with spaces around it is the option it spells
		if option, ok := s.optionSpelled(text); ok {
			text = option
		}
		if !s.option(text) && !(s.Empty && strings.TrimSpace(text) == "") {
			return nil, fmt.Errorf("%s must be one of: %s.", s.Title, s.allowed())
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
		// A list of records holds groups of named values, kept as they are
		if _, records := s.Default.([]any); records {
			for _, item := range items {
				if _, ok := item.(map[string]any); !ok && s.Entry != nil && len(s.Entry.Fields) > 0 {
					return nil, fmt.Errorf("Each of the %s must be a set of named values.", strings.ToLower(s.Title))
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
				return nil, fmt.Errorf("%s must be one of: %s.", s.Title, s.allowed())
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

// What adds sections: a fixed list of them, or sections that come and go with what the settings of a profile hold, such as one for each
// provider it has. Those are made for the profile whose settings are read
type Registrant interface {
	Sections(values *Config) []Section
}

// Scoped is a Registrant whose sections all sit under one of the keys Prefixes returns.
// Single-key lookups for keys outside those prefixes skip calling Sections.
type Scoped interface {
	Registrant
	Prefixes() []string
}

// Sections fixed once they are registered
type Sections []Section

func (s Sections) Sections(*Config) []Section {
	return s
}

type Registry struct {
	registrants []Registrant
	// Fixed sections of the registrants indexed by their keys, nil for a registry whose finders go through them in order
	fixed *index
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
	r.fixed = nil
}

// Every section, those that come and go made for the profile of the values, as that profile reads them
func (r *Registry) Sections(values *Config) []Section {
	var sections []Section
	for _, registrant := range r.registrants {
		for _, section := range registrant.Sections(values.makingSections()) {
			sections = append(sections, section.of(values))
		}
	}
	return sections
}

// Section registered under the key, spelled as the key is or else in any case. Fixed sections are looked through first, so finding one of
// them never asks the sections that come and go
func (r *Registry) Section(values *Config, key string) (Section, bool) {
	return r.finder(values).section(key)
}

// Setting registered under the key with the section it belongs to, spelled as the key is or else in any case. Fixed sections are looked
// through first, so finding one of them never asks the sections that come and go
func (r *Registry) Setting(values *Config, key string) (Section, Setting, bool) {
	return r.finder(values).setting(key)
}

// Finder of the sections of the registry, those that come and go made for the profile of the values
func (r *Registry) finder(values *Config) *finder {
	fixed := r.fixed
	if fixed == nil {
		fixed = &index{sections: fixedSections(r.registrants)}
	}
	return &finder{values: values, registrants: r.registrants, fixed: fixed}
}

// Fixed sections of the registrants in the order they were registered
func fixedSections(registrants []Registrant) []Section {
	var fixed []Section
	for _, registrant := range registrants {
		if batch, ok := registrant.(Sections); ok {
			fixed = append(fixed, batch...)
		}
	}
	return fixed
}

// Setting of the sections registered under the key, as the key answers to a declared one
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

// Settings of every profile and those they share, read and written by any number of them at once
type core struct {
	registry Registry
	// Registry as it stood when a section was last registered, with its fixed sections indexed, made the first time a reading asks for it
	// after that
	indexed *Registry
	// Registrations so far, which a follower of the settings compares, as a section registered changes what keys are read as
	registered int
	dir        string
	mu         sync.RWMutex
	// Top keys of the sections every profile shares
	global map[string]bool
	// config.yaml at the top of the config folder
	shared layer
	// Profile in use, the one settings are read in unless another is named
	active string
	// Settings of each profile read so far, by name: its config.yaml, or what Remote Config holds for it
	profiles map[string]layer
	// Variables profiles read beyond their .env and this process's, nil reading those alone
	environment Environment
	// .env of each profile read so far, by path. What each has beside it, by name. The administrator's .env as loaded
	envMu    sync.Mutex
	dotenvs  map[string]envFile
	layers   map[string]envLayers
	adminEnv map[string]string
	// Backend the settings of this process come from once a profile is in use, chosen once as a deployment is
	backend string
	// The administrator's files as last read, by path
	adminMu sync.Mutex
	admin   map[string]adminFile
	// Remote Config of the profiles whose settings its plane holds
	plane *remote.Backend
	// Notices given, each told once, and what tells the user of a settings file that does not read, nil for the terminal
	toldMu sync.Mutex
	told   map[string]bool
	teller func(text string)
	// Names of the variables that start a program of icebath's, which the .env writer refuses, nil before the provider host tells them
	launching func() []string
	// Owners of the keys under each prefix, which take the writes a user asks for of them
	guardMu sync.RWMutex
	guards  map[string]Guard
	// What follows the settings, and the one look a second that serves them all (follow.go)
	follows follows
	// Who decides the modes of the settings files and the .env files in place of icebath, such as the package manager, the container or the
	// system, empty while icebath does; nil before the home is told (KeepModes)
	modes func() string
	// Progress lease of the startup watchdog, which a wait as the process starts takes, nil before Leasing
	leasing func(expected time.Duration, phase string)
}

// Whether the notice is given for the first time, which tells it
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

// Settings of one profile over those every profile shares: the profile in use, or the one named with In. Values come from the environment
// first, then the file of their scope, then their defaults
type Config struct {
	*core
	// Profile the settings are of, empty for the one in use
	profile string
	// Variables come from the .env and this process alone, not the environment profiles read through
	plain bool
	// What one session sets over the files, nil for none
	session *Layer
	// Handed to sections that come and go as they are made: the keys read through it are planned with the fixed sections alone, since
	// planning one with those that come and go would make them again
	making bool
	// Sections every key of one reading is found in, nil for settings that find them again for each key: see Reading
	look *finder
	// Sections of the reading these settings were handed to the makers of, which keys read through them are found in once all are made
	// rather than made again. nil for settings handed to no reading's makers
	handed *handed
	// Writes made as one with these settings, nil for writes made each on its own (batch.go)
	batch *batch
	// What hears each note a guard gives with a write it made through these settings, nil for none (Noting)
	noting func(text string)
}

// The same settings for one reading of many keys, such as a listing of every setting, which answers every key as the settings stood when
// it began. The sections that come and go are made once for the reading rather than once for each key it reads, and each is found by its
// key. The profile is the one the settings are of as it begins. The administrator's folder, pins and .env, the package manager's marker,
// the file of each scope, each .env, each variable and the whole value of each table setting are read the first time the reading reads
// through them, and kept for it. A write through the reading, or a check of one, is decided by the settings as they are and drops what the
// reading kept of them, so a read after it reads again. A reading of a reading nothing was written through reads as that one does, in the
// sections it made and from what it kept. Settings handed to the makers of a reading's sections are read in those sections once all are
// made. A reading made while sections are made makes those that come and go the first time one of its lookups needs them, as a lookup of
// these settings would, and its other lookups go through them. A reading is made for one pass over the settings and dropped after it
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

// What one reading keeps, each answer under what it answers, made the first time it is asked for
type keeps struct {
	mu   sync.Mutex
	held map[any]any
	// Times what was kept was dropped, so that an answer made before a drop is not kept after it
	drops uint64
}

// What one answer a reading keeps is of: the kind of read and what it reads, such as one variable or one table setting
type topic struct {
	kind, name string
}

// Drops everything kept
func (k *keeps) drop() {
	k.mu.Lock()
	defer k.mu.Unlock()
	clear(k.held)
	k.drops++
}

// Whether what was kept was ever dropped
func (k *keeps) dropped() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.drops > 0
}

// Answer kept under the key, made with fill the first time it is asked for and kept unless what is kept was dropped meanwhile. Made again
// each time where nothing keeps answers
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

// What the reading these settings are keeps of what it read of them, nil for settings of no reading
func (c *Config) standing() *keeps {
	if c.look == nil {
		return nil
	}
	return c.look.stood
}

// Drops what the reading these settings are keeps of what it read of them, so the reads after it read again. Nothing for settings of no
// reading
func (c *Config) readAgain() {
	if kept := c.standing(); kept != nil {
		kept.drop()
	}
}

// Whether nothing was written through the reading these settings are since it began, true for settings of no reading
func (c *Config) unwritten() bool {
	kept := c.standing()
	return kept == nil || !kept.dropped()
}

// Settings that the sections that come and go are made from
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

// Stops polling Remote Config
func (c *Config) Close() error {
	c.plane.Close()
	return nil
}

// Backend every profile's settings come from: file, or remote. An error naming the variable when it names neither. It is a property of the
// settings folder: the variable as the deployment reads it (Deployment), otherwise Kept in of the settings every profile shares, never a
// profile's own .env. Read once for the process, as a deployment is chosen once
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
		return "", fmt.Errorf("%s is set to %q, and settings can only be kept in \"file\" or \"remote\".", BackendEnv, name)
	}
}

// ProtectedEnv returns the variables that a secret store must not supply while the profile's settings come from Remote Config: the variable
// that chooses Remote Config, and the variables that decide which bearer goes to which plane.
func (c *Config) ProtectedEnv() []string {
	if !c.remote() {
		return nil
	}
	return append([]string{BackendEnv}, remote.CredentialEnv...)
}

// Whether the profile's settings come from Remote Config
func (c *Config) remote() bool {
	name, err := c.Backend()
	return err == nil && name == "remote"
}

// Variable that, set to yes, has a run leave the settings files out: every key reads as under a bare session layer, the administrator's
// pins and the variables still applying, and every change of the files is refused with an *IgnoredError
const IgnoreEnv = "ICEBATH_IGNORE_USER_CONFIG"

// Whether this run leaves the settings files out, as IgnoreEnv says: the variable this process was started with, never a profile's .env.
// Read once for a reading
func (c *Config) Ignored() bool {
	return keep(c.standing(), topic{kind: "ignored"}, func() bool { return Yes(os.Getenv(IgnoreEnv)) })
}

// Change of the settings files refused while this run leaves them out (Ignored), nothing written. Its code is config_ignored
type IgnoredError struct{}

func (e *IgnoredError) Error() string {
	return "This run leaves your settings files out, so it can't change them. Start icebath without " + IgnoreEnv + " set to change settings."
}

// Value a write stores as no value: null in a config.yaml, and at the profile's level of Remote Config a null that hides what a level above
// gives the key. A key that holds it reads its default. nil, unlike it, takes the key out
var Null = null{}

// What Null is, written as null in YAML and in JSON
type null struct{}

func (null) MarshalYAML() (any, error) {
	return nil, nil
}

func (null) MarshalJSON() ([]byte, error) {
	return []byte("null"), nil
}

// Whether the value is Null
func isNull(value any) bool {
	_, ok := value.(null)
	return ok
}

// Hands the settings who decides the modes of their files in place of icebath, asked at each write: the package manager, the container or
// the system that keeps its own modes, empty while icebath decides them. While one does, a write of a config.yaml or a .env keeps the mode
// the file has whole; while none does, it keeps the mode without the bits for others, and a new file is made 0600
func (c *Config) KeepModes(kept func() string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.modes = kept
}

// Whether a write of a config.yaml or a .env keeps the bits for others of the mode the file has, as it does while something other than
// icebath decides the modes (KeepModes)
func (c *core) othersKept() bool {
	c.mu.RLock()
	kept := c.modes
	c.mu.RUnlock()
	return kept != nil && kept() != ""
}

// Leasing hands over the progress lease of the startup watchdog, which the image defaults seed and every call to Remote Config's plane that
// holds up a caller take for as long as they may wait
func (c *Config) Leasing(lease func(expected time.Duration, phase string)) {
	c.mu.Lock()
	c.leasing = lease
	c.mu.Unlock()
	c.plane.Leasing(lease)
}

// Takes the progress lease of the startup watchdog for the phase, nothing before Leasing
func (c *Config) lease(expected time.Duration, phase string) {
	c.mu.RLock()
	lease := c.leasing
	c.mu.RUnlock()
	if lease != nil {
		lease(expected, phase)
	}
}

// Value of a variable of the deployment, the same for every profile of the settings folder, such as BackendEnv and where Remote Config is:
// the administrator's .env, otherwise the environment icebath started with, otherwise the .env beside the program, never a profile's own
// .env or a secret store. Trimmed, empty when none of them sets it
func (c *Config) Deployment(name string) string {
	if value := strings.TrimSpace(c.loadedAdminEnv()[name]); value != "" {
		return value
	}
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return strings.TrimSpace(c.besideProgram()[name])
}

// Value of the variable every profile shares: the administrator's .env, this process's environment as every profile may read it, and the
// .env beside the program, never a profile's own .env or a secret store. What the references of a setting kept once for every profile
// read, so the one value reads the same whatever profile reads it. A reading looks each variable up once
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

// Variables the .env beside the program assigns, read again whenever the version of the file changes, once for a reading. None when there
// is no such file
func (c *Config) besideProgram() map[string]string {
	path := programEnv()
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
			log.Warn().Str("path", path).Err(err).Msg("The .env beside icebath could not be read, so its variables are skipped")
		}
		c.dotenvs[path] = envFile{stamp: stamp, settled: settled, values: read}
		return read
	})
}

// Variables the references of the key read: those every profile shares for a key kept once for every profile (SharedEnv), the profile's
// otherwise
func (c *Config) envFor(key string) func(name string) (string, bool) {
	if c.Global(key) {
		return c.SharedEnv
	}
	return c.LookupEnv
}

// Where the variables the references of the key read are looked for, as a warning names it
func (c *Config) placesFor(key string) func() string {
	if c.Global(key) {
		return func() string {
			return "the administrator's .env, the environment icebath started in or the .env beside icebath"
		}
	}
	return func() string { return filepath.Clean(c.EnvPath()) }
}

// Value of the key with every reference in its text replaced by the variable it names, read through the variables of the key's scope
// (envFor), as Get reads it
func (c *Config) expandedAt(key string, value any) any {
	return c.expand(value, c.envFor(key), c.placesFor(key))
}

// Why the profile's settings can't be read now, nil when they can: Remote Config that can't serve them gives its *remote.UnavailableError,
// and a backend icebath does not keep settings in gives its refusal. Settings kept in files can always be read, a broken file from its last
// good copy. The settings fetched once are kept for the profile; a fetch that failed is tried again at the next ask
func (c *Config) Available() error {
	_, err := c.own()
	return err
}

// Settings of the profile with the name as Of gives them, refused when they can't be read now (Available), so nothing serves the profile
// on its defaults while Remote Config can't be reached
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

// Why what copies, edits or backs up the settings file config.yaml can't run, nil while the settings are kept in files: while
// ICEBATH_CONFIG_BACKEND is remote, the profiles keep their settings on the remote settings server, and no config.yaml holds them. What
// names the work as a sentence starts it, such as "Copying a profile"
func (c *Config) FileTooling(what string) error {
	backend, err := c.Backend()
	if err != nil {
		return err
	}
	if backend == "file" {
		return nil
	}
	return fmt.Errorf("%s copies the settings file config.yaml, and while %s is remote the settings are kept on the remote settings server, "+
		"which keeps no such file. It can't be used while the settings are kept remotely.", what, BackendEnv)
}

// Why a run that can't stop to repair its settings must not start: a config.yaml of the profile, or the one every profile shares, that
// does not read or parse, with a copy of the broken file kept. Defaults in its place could pick another provider than the one chosen and
// spend on its key. nil while both read, when they are missing or empty, and while this run leaves the files out (Ignored)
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
		return unparseable(path, data, err, c.othersKept())
	}
	return nil
}

// Refusal of a run on the settings file at the path that does not read or parse, a copy of a broken one kept beside it with the file's
// mode when kept (backup)
func unparseable(path string, data []byte, err error, kept bool) error {
	instead := "or start once with " + IgnoreEnv + "=1 to use the default settings."
	if osError(err) {
		return fmt.Errorf("icebath stopped because your settings file %s could not be read. Fix the file's permissions, %s The error: %s.",
			path, instead, details(err))
	}
	var message string
	if shape, ok := errors.AsType[*shapeError](err); ok {
		message = fmt.Sprintf("icebath stopped because your settings file %s must hold named settings, and it holds %s. Fix it in Settings "+
			"files in /settings, %s", path, shape.kind, instead)
	} else {
		at := ""
		if where := location(err); where != "" {
			at = " at " + where
		}
		message = fmt.Sprintf("icebath stopped because your settings file %s has a formatting error%s. Fix it in Settings files in /settings, %s",
			path, at, instead)
	}
	if copied := brokenCopy(path, data, kept); copied != "" {
		message += " A copy of the broken file is at " + copied + "."
	}
	return errors.New(message + " The error: " + details(err) + ".")
}

// Copy of the broken settings file kept beside it: a new one, or the newest kept already when it holds the same bytes. Empty when none could
// be kept
func brokenCopy(path string, data []byte, kept bool) string {
	if copied := backup(path, Corrupt, BackupKeep, kept); copied != "" {
		return copied
	}
	if kept := Backups(path, Corrupt); len(kept) > 0 {
		if held, err := os.ReadFile(kept[0]); err == nil && bytes.Equal(held, data) {
			return kept[0]
		}
	}
	return ""
}

// Test of the parts of a key from the root of the settings, a dot inside a part kept in it and an item of a list named by its place, for
// whether the part there holds a credential: a setting or a field of an entry declared Secret at it or above it, or a last name that names
// one (credential.Secret). What a write asks of each part of its value to refuse a masked copy of a key: refusing a mask never loses a
// working value, so a name that looks like a credential counts though its setting declares none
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

// Setting or field of an entry the tree declares at the parts, nil where none is declared, and whether one declared Secret holds the parts:
// at them or above them. A part of digits under a list of records is the place of a record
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

// Whether the last of the parts that is not the place of an item in a list names a credential (credential.Secret), a dot inside it read as
// a part of the one name
func credentialNamed(path []string) bool {
	for i := len(path) - 1; i >= 0; i-- {
		if !listPlace(path[i]) {
			return credential.Secret(strings.ReplaceAll(path[i], ".", "_"))
		}
	}
	return false
}

// Whether a part of a key is all digits, which names an item of a list by its place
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

// Settings of the profile with the name, the one in use for no name. They share everything with these but the profile
func (c *Config) In(profile string) *Config {
	return &Config{core: c.core, profile: profile, plain: c.plain, making: c.making, batch: c.batch, noting: c.noting}
}

// Settings of the profile with the name, the one in use for no name, an error saying so when there is no profile of the name
func (c *Config) Of(profile string) (*Config, error) {
	if profile == "" {
		return c, nil
	}
	if !c.Exists(profile) {
		return nil, fmt.Errorf("There is no profile named %s. Your profiles are in /profiles.", profile)
	}
	return c.In(profile), nil
}

// Folder of the settings every profile shares, and of the profiles
func (c *Config) Dir() string {
	return c.dir
}

// Folder of the profile with the name
func (c *Config) ProfileDir(name string) string {
	return filepath.Join(c.dir, profiles, name)
}

// Whether the profile with the name is there
func (c *Config) Exists(profile string) bool {
	return Named(profile) && fsx.IsDir(c.ProfileDir(profile))
}

// Profile the settings are of
func (c *Config) Profile() string {
	if c.profile != "" {
		return c.profile
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.active
}

// Reads the settings every profile shares, and again those of every profile read so far. A config.yaml that does not read or parse is told
// and served from its last good read, so only Remote Config failing can fail it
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

// Why the profile with the name can't be worked on, its settings or its keys file unreadable. nil when it can
func (c *Config) Usable(name string) error {
	if !Named(name) {
		return fmt.Errorf("%q can't be the name of a profile. Use lower case letters, digits, dashes and underscores.", name)
	}
	if _, err := c.In(name).own(); err != nil {
		return err
	}
	return c.In(name).readableEnv()
}

// Uses the settings of the profile with the name from now on, wherever no other profile is named. A profile whose .env does not read is
// refused, unless the administrator pins terminal.backend
func (c *Config) Use(name string) error {
	if err := c.Usable(name); err != nil {
		return err
	}
	defer c.readAgain()
	// The profile in use changed, so its followers read another profile now
	defer c.core.follows.poke()
	c.mu.Lock()
	c.active = name
	c.mu.Unlock()
	// Once, as Remote Config first serves the profile in use: an administrator's config.yaml it takes nothing from
	if path := c.IgnoredPins(); path != "" && c.once("ignored", path) {
		message := path + " has no effect. While ICEBATH_CONFIG_BACKEND is remote, settings and locks come only from the remote settings. Remove " +
			"the file."
		c.tell("⚠ "+message, message, path)
	}
	return nil
}

// Forgets the settings read of a profile, once it is deleted or renamed
func (c *Config) Forget(name string) {
	defer c.readAgain()
	defer c.core.follows.poke()
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.profiles, name)
	c.forgetDotenv(name)
	c.plane.Forget(name)
}

// Settings of the profile the settings are of, read the first time they are asked for: its config.yaml, or what Remote Config holds for
// it, which fails closed when the plane can't be reached
func (c *Config) own() (layer, error) {
	name := c.Profile()
	if name == "" {
		return nil, errors.New("config: no profile is in use")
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
		// Where the plane is and which icebath this is are the deployment's, the same for every profile; the sign-in to it is the profile's.
		// The plane keeps both for as long as it serves the profile, so they read the settings of the profile itself, never a reading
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
		// The plane's writes judge a secret by what the registry declares, a part nothing declares by its name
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

// Where writes of the key go, as a user reads them: a config.yaml, or the profile's level of Remote Config
func (c *Config) Destination(key string) (string, error) {
	store, err := c.store(key)
	if err != nil {
		return "", err
	}
	return store.where(), nil
}

// Remote Config of the profile as it stands, empty when its settings come from its config.yaml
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

// File of the settings every profile shares and of the profile's own, empty for one Remote Config holds
func (c *Config) Files() (shared, own string) {
	shared = filepath.Join(c.dir, "config.yaml")
	if !c.remote() {
		own = filepath.Join(c.ProfileDir(c.Profile()), "config.yaml")
	}
	return shared, own
}

// Adds sections. A fixed section is checked as it comes: its key must be its place in the tree under a parent registered before it, only a
// section at the top may say it is global, and a key registered twice is a mistake of the code. All of them panic
func (c *Config) Register(registrant Registrant) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// The followers count the settings registered, so they look again
	defer c.core.follows.poke()
	c.indexed = nil
	c.registered++
	fixed, ok := registrant.(Sections)
	if !ok {
		c.registry.Register(registrant)
		return
	}
	// One at a time, so a section's parent may be an earlier one of its own batch
	for _, section := range fixed {
		c.registry.Register(Sections{c.check(section)})
	}
}

func (c *Config) check(section Section) Section {
	key := section.Key
	switch name, _ := strings.CutPrefix(key, section.Parent+"."); {
	case section.Parent == "" && strings.Contains(key, "."):
		panic("config: section " + key + " is at the top, so its key is one name")
	case section.Parent != "" && (name == key || strings.Contains(name, ".")):
		panic("config: section " + key + " is under " + section.Parent + ", so its key is " + section.Parent + " and one more name")
	case section.Parent != "" && section.Global:
		panic("config: section " + key + " is under " + section.Parent + ", whose scope it follows")
	}
	if section.Parent != "" {
		if _, ok := c.fixed(section.Parent); !ok {
			panic("config: section " + key + " is under " + section.Parent + ", which isn't registered")
		}
	}
	if _, taken := c.fixed(key); taken {
		panic("config: section " + key + " is registered twice")
	}
	for i, setting := range section.Settings {
		if !strings.HasPrefix(setting.Key, key+".") {
			panic("config: setting " + setting.Key + " is in section " + key + ", so its key starts with it")
		}
		// Twice in any case, as a key answers to a declared one in any case
		if _, _, taken := find(Sections{{Key: key, Settings: section.Settings[:i]}}, setting.Key, spelled); taken {
			panic("config: setting " + setting.Key + " is registered twice")
		}
		for _, registrant := range c.registry.registrants {
			if fixed, ok := registrant.(Sections); ok {
				if _, _, taken := find(fixed, setting.Key, spelled); taken {
					panic("config: setting " + setting.Key + " is registered twice")
				}
			}
		}
		if problem := c.followsCheck(setting, section.Settings); problem != "" {
			panic("config: setting " + setting.Key + " " + problem)
		}
		if setting.Nullable && (setting.Empty || setting.Kind() != Number && setting.Kind() != Duration) {
			panic("config: setting " + setting.Key + " is Nullable, but only a number or a duration without Empty can be Nullable")
		}
		if problem := unlimitedCheck(setting); problem != "" {
			panic("config: setting " + setting.Key + " " + problem)
		}
		if when := setting.ShownWhen; when != nil && (when.Key == "" || len(when.Is) == 0) {
			panic("config: setting " + setting.Key + " has a ShownWhen without a key or without values")
		}
		if setting.Entry != nil {
			for _, field := range setting.Entry.Fields {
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

// Why a setting can't say it is Unlimited, said after its key, empty when it can: only the zero of an Empty number or length can mean no
// limit, as only that zero is a value the setting holds whatever its bounds
func unlimitedCheck(setting Setting) string {
	if setting.Unlimited && (!setting.Empty || setting.Kind() != Number && setting.Kind() != Duration) {
		return "is Unlimited, but only a number or a duration with Empty can be Unlimited"
	}
	return ""
}

// Why a setting that follows another can't be registered, said after its key: a fact of this computer icebath does not know, itself, or a
// chain through the settings registered so far and those of its own section that comes back to it, with the keys. Empty when it can. A
// key registered later is looked for as the setting is read
func (c *Config) followsCheck(setting Setting, batch []Setting) string {
	follows := setting.Follows
	switch {
	case follows == "":
		return ""
	case !setting.Empty && setting.IsZero(setting.DefaultValue()) && !setting.zeroHeld():
		return "follows " + follows + ", but its default is a zero value that it rejects, so it needs Empty"
	case strings.HasPrefix(follows, "@") && !setting.Empty:
		return "follows " + follows + " but is not Empty"
	case strings.HasPrefix(follows, "@"):
		// A fact may be registered after the setting, so CheckFollows looks for it at start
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
			return "follows " + setting.Follows + ", which follows it back through " + next.Key
		}
		follows = next.Follows
	}
	return "follows " + setting.Follows + " in a chain that does not end"
}

// CheckFollows returns an error naming both keys for each unknown or cyclic Follows.
// The start calls it once every registrant is in.
func (c *Config) CheckFollows() error {
	var errs []error
	check := func(owner, follows string) {
		seen := map[string]bool{owner: true}
		for key := follows; key != ""; {
			if strings.HasPrefix(key, "@") {
				if _, known := facts.Load(key); !known {
					errs = append(errs, fmt.Errorf("config: %s follows %s, which no Fact registered", owner, key))
				}
				return
			}
			next, ok := c.lookup().settingOnly(key)
			switch {
			case !ok:
				errs = append(errs, fmt.Errorf("config: %s follows %s, which no setting has", owner, key))
				return
			case seen[next.Key]:
				errs = append(errs, fmt.Errorf("config: %s follows %s, which leads back to %s", owner, follows, next.Key))
				return
			}
			seen[next.Key] = true
			key = next.Follows
		}
	}
	for _, section := range c.Sections() {
		for _, setting := range section.Settings {
			check(setting.Key, setting.Follows)
			if when := setting.ShownWhen; when != nil {
				_, shows, ok := c.Setting(when.Key)
				switch {
				case !ok:
					errs = append(errs, fmt.Errorf("config: %s shows when %s holds a value, and no setting has that key", setting.Key, when.Key))
				case shows.ShownWhen != nil:
					errs = append(errs, fmt.Errorf("config: %s shows when %s holds a value, and that row shows only at times itself",
						setting.Key, when.Key))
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

// Fixed section with the key in any case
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

// Every section, those that come and go as the profile has them now: for a reading nothing was written through, as they were made for it
func (c *Config) Sections() []Section {
	if look := c.madeLook(); look != nil && c.unwritten() {
		return look.sections(c)
	}
	return c.snapshot().Sections(c)
}

// Section registered under the key, spelled as the key is or else in any case
func (c *Config) Section(key string) (Section, bool) {
	return c.lookup().section(key)
}

// Setting registered under the key with its section, spelled as the key is or else in any case
func (c *Config) Setting(key string) (Section, Setting, bool) {
	return c.lookup().setting(key)
}

// Whether a fixed section or a setting of one is registered under the key in any case. Sections that come and go ask it of the keys they
// are made with, as it looks at no section that comes and goes, their own among them
func (c *Config) Fixed(key string) bool {
	look := c.lookup()
	look.fixedOnly = true
	if _, ok := look.section(key); ok {
		return true
	}
	_, ok := look.settingOnly(key)
	return ok
}

// Table setting a key below it names a part of, such as one entry or a field of one, with the dotted path of the part inside the table as
// the key spells it. false when no table setting is above the key
func (c *Config) Under(key string) (Setting, string, bool) {
	return c.lookup().under(key)
}

// Key as the settings keep it: the parts icebath declares spelled as declared, the names a user gives as the key spells them
func (c *Config) Key(key string) string {
	return c.planner().path(key).String()
}

// Part of a value of tables under the dotted path, each name spelled exactly as the path spells it, nil when it holds nothing there
// Part of a value of tables under the dotted path, each name spelled exactly as the path spells it, nil when it holds nothing there. A
// dot written \. is a dot of a name, a name the value holds with dots is found however the path writes them, and a part of a list is
// the number of one of its items, from 0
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

// Registry as it is now, read without holding the lock, since sections that come and go read settings to make themselves: its fixed
// sections indexed when a reading indexed them since a section was last registered, otherwise to be gone through in order
func (c *Config) snapshot() *Registry {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.indexed != nil {
		return &Registry{registrants: c.indexed.registrants, fixed: c.indexed.fixed}
	}
	return &Registry{registrants: slices.Clone(c.registry.registrants)}
}

// Registry as it is now with its fixed sections indexed, indexed once for every registry of the same registrants: what a reading finds its
// keys in. Indexed when a reading first asks after a section was registered, so that registering many sections while settings are read
// does not cost an index per section.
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

// Whether the key is kept once for every profile: its first part names a section kept so
func (c *Config) Global(key string) bool {
	root, _, _ := strings.Cut(strings.TrimSpace(key), ".")
	c.mu.RLock()
	defer c.mu.RUnlock()
	for section := range c.global {
		if same(section, root, spelled) {
			return true
		}
	}
	return false
}

// Settings of the scope the key is kept in
func (c *Config) store(key string) (layer, error) {
	if c.Global(key) {
		return c.shared, nil
	}
	return c.own()
}

// Settings of the scope the key is kept in as reads find them: for a reading, as the scope stood the first time the reading read through it
func (c *Config) reader(key string) (layer, error) {
	return c.scope(c.Global(key))
}

// Settings every profile shares, or the profile's own, as reads find them: for a reading, as they stood the first time the reading read
// through them, the profile's own found once for it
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

// Settings of a profile's own as they were found, or why they can't be
type owned struct {
	store layer
	err   error
}

// Where the value of a setting comes from, and the environment variable when it is one
func (c *Config) Source(setting Setting) (Source, string) {
	path := registered(setting.Key)
	if _, pinned := c.pinnedAt(path); pinned {
		return FromManaged, ""
	}
	// The first variable that is not blank decides the setting, also when the setting can't take its text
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

// Value kept under the key, nil when there is none, without looking at environment variables or defaults: what the file of its scope holds,
// the administrator's pins over it, the names icebath declares in it spelled as declared. Sections that come and go read what they are made
// of with it
func (c *Config) Stored(key string) any {
	look := c.planner()
	read := reading{look: look, path: look.path(key)}
	value := c.stored(read.path)
	if pin, pinned := c.pinnedAt(read.path); pinned {
		return read.overlay(value, pin)
	}
	return read.canon(value)
}

// Names kept under the key, as Stored gives them, in the order the settings of its scope write them. The names only the administrator pins
// there after them in order. A table whose names ignore case takes the spelling of a pinned name in the place of the name it pins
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

// Value the session's layer or the file of the key's scope holds, as written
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

// Values read under one key, the names icebath declares in them spelled as declared, from what is declared there as it is first needed
type reading struct {
	look   *finder
	path   keyPath
	place  *declared
	placed bool
}

// What is declared at the key
func (r *reading) at() *declared {
	if !r.placed {
		r.place, r.placed = r.look.place(r.path), true
	}
	return r.place
}

// Value with the names icebath declares in it spelled as declared
func (r *reading) canon(value any) any {
	switch value.(type) {
	case map[string]any, []any:
		return r.at().canon(value)
	}
	return value
}

// Value with the administrator's pin over it, both spelled as declared
func (r *reading) overlay(value, pin any) any {
	return overlay(r.canon(value), r.canon(pin), r.at())
}

// Expanded returns the value with every ${NAME} and ${env:NAME} reference in its text replaced by its variable, the way Get replaces
// them, in text, lists and tables alike. A value is saved with its references unexpanded, so code that checks a value before saving it
// judges the expanded value.
func (c *Config) Expanded(value any) any {
	return c.expand(value, c.LookupEnv, func() string { return filepath.Clean(c.EnvPath()) })
}

// Get returns the key's value in force, with Follows resolved by Followed.
// Every typed getter reads through it, on Config and on View.
func (c *Config) Get(key string) any {
	value, setting, known, look := c.getWith(key, c.standing(), true)
	return c.inForceWith(key, value, setting, known, look)
}

// Present reports whether the key's value in force is set. A Nullable setting can be unset.
func (c *Config) Present(key string) bool {
	return c.Get(key) != nil
}

// Raw returns the key's own value, with no Follows resolved.
// An administrator's pin wins, then a set variable, then the file, then the default. A length is a count of its unit.
// A key below a table returns that part of the table. A pin below a table setting adds its keys to the table.
func (c *Config) Raw(key string) any {
	value, _, _, _ := c.getWith(key, c.standing(), true)
	return value
}

// inForceWith resolves Follows on the value and on the fields of a table's records using the setting already found for key.
func (c *Config) inForceWith(key string, value any, setting Setting, known bool, look *finder) any {
	if !known {
		// A key below a table is the part of the table in force under it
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

// followsInFields reports whether any record field of the setting follows, has a blank or bounded value to read as unset, or is a list of
// text that may be written as one text.
func followsInFields(setting Setting) bool {
	// A text field may hold a reference a pin left, which counts as not set
	return setting.Entry != nil && slices.ContainsFunc(setting.Entry.Fields, func(field Setting) bool {
		_, records := field.Default.([]any)
		return field.Follows != "" || field.Kind() == Text || field.Kind() == Choice ||
			field.Kind() == Number && (field.Least != nil || field.Counts == Share) || field.Kind() == List && !records
	})
}

// followFields fills each record's fields with the values in force, by each field's own rules.
// A blank text that counts as unset takes the field's default. A record leaves a non-Empty field out to follow, and an Empty field follows
// at its zero value.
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
			// A reference left in a field, from a pin, refers to an unset variable, so the field counts as not set
			if text, isText := fields[field.Key].(string); isText && Referencing(text) {
				if field.Supplies == nil {
					field.Supplies = setting.Supplies
				}
				if c.danglingIn(lookup, field, text) {
					fields[field.Key] = field.DefaultValue()
				}
			}
			// A list of text written as one text holds the items it splits into by the field's Split, as a setting's list does, kept as the
			// items of a list the record writes are. A text that starts with [ and is no JSON list reads the field's default
			if text, isText := fields[field.Key].(string); isText && field.Kind() == List && strings.TrimSpace(text) != "" {
				if _, records := field.Default.([]any); !records {
					if items, ok := field.Listed(text); ok {
						fields[field.Key] = items
					} else {
						fields[field.Key] = field.DefaultValue()
					}
				}
			}
			// An unusable path shape sets nothing
			if text, isText := fields[field.Key].(string); isText && field.pathsUnusable(text) {
				fields[field.Key] = field.DefaultValue()
			}
			// A number is read by the rule in judge, as a setting's number is: outside its bounds it reads the field's default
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

// Value of the key as a user wrote it: what Get gives, but the text the session's layer or the settings file holds read as it is written,
// each ${NAME} and ${env:NAME} kept in its place rather than the value of the variable it names. What everything that shows a value to a
// person reads, so that no variable's value is ever shown for a reference to it, and what a write is planned against. Whatever uses the
// value reads Get
func (c *Config) Written(key string) any {
	value, _, _, _ := c.getWith(key, c.standing(), false)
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
	// What is declared is read from the sections found so far, those that come and go made no further while they are being made
	prevFixedOnly := look.fixedOnly
	look.fixedOnly = c.making
	defer func() { look.fixedOnly = prevFixedOnly }()
	pin, pinned := c.pinnedAt(read.path)
	_, partial := pin.(map[string]any)
	partial = partial && (!known || setting.Kind() == Table)
	if pinned && !partial {
		// As written, a pinned value is the text the administrator's file writes, whenever the value it reads as is one the setting takes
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
			// The first variable that is not blank decides, by the rule in judge. A variable is not expanded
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
			// A key kept once for every profile reads the variables every profile shares, the same whatever profile reads it
			if !known {
				if expand {
					value = c.expandedAt(read.path.String(), value)
				}
				return value
			}
			written := value
			if expand {
				// A reference to an unset or blank variable sets nothing, so the default applies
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
			// Every kind passes through the one rule. Read as written, a text that holds a reference is kept as the reference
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

// Whole value of the table setting under the key as Get reads it, or as Written does for no expand, read once for the reading that keeps it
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

// Words a variable may set a toggle with
var toggleWords = map[string]bool{"1": true, "on": true, "true": true, "yes": true, "y": true, "enable": true, "enabled": true,
	"0": false, "off": false, "false": false, "no": false, "n": false, "disable": false, "disabled": false}

// fromEnv returns the value that the setting takes from a variable's text, by the rule in judge.
// A variable is not expanded, so a reference in one sets nothing. Text that the setting can't take is logged once, and the default applies.
func (c *Config) fromEnv(setting Setting, variable, text string) (any, bool) {
	if !Referencing(text) {
		if taken, ok := setting.taken(text, false); ok {
			return taken, true
		}
	}
	if c.once("env", variable, text) {
		log.Warn().Msgf("The %s environment variable is set to %q, which %s can't take. The default applies.", variable, text, setting.Key)
	}
	return nil, false
}

// Tells the user once, for each value a settings file holds that its setting can't take as written, why and what the setting reads meanwhile:
// what the start of icebath says of a hand edit that went wrong, as the Settings check in /doctor finds it. taken says the setting still
// reads part of the value or the value as written, otherwise it reads its default. A blank or a reference says nothing here, and neither does
// a value of a session's own settings, which were checked as they were written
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
	message := fmt.Sprintf("%s sets %s to %s, which it can't take as written: %s", where, setting.Key, misfitSaid(setting, written), reason)
	if !taken {
		message += " Until it is fixed, " + setting.Key + " reads its default."
	}
	message += " The Settings check in /doctor can repair it."
	c.core.tell("⚠ "+message, message, where)
}

// Value a settings file holds as a warning about it says it: a secret never, a list or a set of named values by what it is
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

// Length of time the setting under the key holds, its number counting the setting's unit, seconds for a setting that names none. Zero when
// it holds no length
func (c *Config) GetDuration(key string) time.Duration {
	value, setting, known, look := c.getWith(key, c.standing(), true)
	value = c.inForceWith(key, value, setting, known, look)
	length, _ := Length(value, setting.unit())
	return length
}

// GetPath returns the key's value as an absolute path, or "" for empty text.
func (c *Config) GetPath(key string) string {
	value, setting, known, look := c.getWith(key, c.standing(), true)
	value = c.inForceWith(key, value, setting, known, look)
	return c.PathOf(setting, cast.ToString(value))
}

// PathOf returns the text of a path setting or an entry's path field as an absolute path, by GetPath's one rule.
// A reader of a path field in a record calls it with that field.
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
		// A reference left in the text, or a program's bare name, which the reader looks up on PATH
		return text
	case setting.Path.InProfile && filepath.IsLocal(path):
		return filepath.Join(c.ProfileDir(c.Profile()), path)
	case setting.Path.InSettings && filepath.IsLocal(path):
		return filepath.Join(c.Dir(), path)
	}
	// Any other relative path resolves in the folder icebath started in, so it reads as empty
	return ""
}

// Whether a value decoded from YAML or JSON counts as given: true, a number other than zero, a text, list or map that is not empty, and
// anything else but nil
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

// Whether a variable's text says yes: 1, true, yes or on in any case, spaces around it ignored
func Yes(text string) bool {
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// Saves the value under the key in the settings of its scope, nil removing the key and all under it; a *LockedError when something above the
// person decides the key, or when the administrator pins keys below it that a value other than a mapping would replace, and the refusal of a
// config.yaml that does not read or parse rather than replacing it
func (c *Config) Set(key string, value any) error {
	return c.write("", key, value)
}

// Saves the value under the names below the key, each name one part of the key whatever it holds, spelled as given and answering only
// exactly, nil removing it: how a thing named with a dot is kept, such as a model, which a key split on its dots can't say. Refused as Set
// refuses
func (c *Config) SetNamed(key string, value any, names ...string) error {
	return c.write("", key, value, names...)
}

// Saves every value under its key in the settings of its scope as one write, nil removing a key and Null keeping no value: refused as Set
// refuses any of them, and then nothing is written. The files they reach are held from the first write to the last, so no other write, here
// or in another process, lands between them, and the keys the profile's Remote Config holds go to the plane last as one change, which it
// takes whole or refuses whole. A write refused halfway, by a file or by the plane, puts back what the earlier ones replaced as the files
// held it themselves, without the administrator's pins over it and without a session's layer, a failure to put one back said beside the
// refusal. Through a session's layer each value is rebased as Set rebases it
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
	// Every file the values go to is held first, in the order of their paths, so what is read below is what the writes replace and two
	// processes writing the same files never hold one each while waiting for the other's
	if err := joined.holdAll(keys); err != nil {
		return err
	}
	look := joined.planner()
	// One write of a file, with what the file held under its key itself to put back: Null for a key held with no value, nil for none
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
	// What the files took is put back the last first, as the files held it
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
	// Nothing can fail once the plane took its change, so a refusal of the plane leaves no key of the group written anywhere
	if plane != nil {
		if err := plane.apply(writes); err != nil {
			return undo(err, files)
		}
	}
	return nil
}

// Why Set would refuse the value under the key, nil when it would save it: this run leaves the settings files out, a key no setting can be
// written under, one something above the person decides, a value that would replace keys the administrator pins below it, a masked copy of
// a key where a credential is kept, or a config.yaml of its scope that does not read or parse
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

// Why a write of the value under the key as the settings keep it can't be made, nil when it can: this run leaves the settings files out
// (*IgnoredError), a part of the key is empty, something above the person decides the key, or the value would replace keys the
// administrator pins below it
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

// Refusal of a value that puts a masked copy of a key where a credential is kept (*credential.MaskError), nil for one that puts none: each
// part a setting declares Secret or whose name names a credential, compared with what held reads the store holds under the key, which is
// read only when some part may be a mask. A mask held already at the same place stays
func (c *Config) maskRefusal(look *finder, path keyPath, value any, held func() any) error {
	if value == nil || isNull(value) {
		return nil
	}
	return credential.Refuse(value, held, path.parts, c.secretAt(look))
}

// Key of the table a write is kept within, none for no within and for a table the administrator pins, which is kept whatever the file holds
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

// Saves the value under the key in the settings of the scope, nil taking it out and Null keeping no value there: only while the table at
// within is kept when within names one, every name the schema declares spelled as declared where the layer keeps names as written
func lay(store layer, look *finder, within, path keyPath, value any) error {
	if amend, ok := store.(amender); ok {
		return amend.amend(within, path, value, look.schema())
	}
	if len(within.parts) > 0 && !store.holds(within) {
		return nil
	}
	return store.set(path, value)
}

// Puts back under the key what the settings of its scope held there themselves before a write of a group replaced it, nil taking the key
// out and Null for a key held with no value: written as it is, past a session's layer, which would rebase it on what the write left (write),
// and past the checks the write passed already. The file is held for the write unless the group holds it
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

// Layer that writes a key only while a table above it is kept, checked in the same write, and spells as declared every name the schema
// declares as it writes
type amender interface {
	amend(within, key keyPath, value any, declares *declared) error
}

// Saves the value as Set does, but only while the table at within is kept: once it is gone nothing is written, so that a write to a part
// of it never makes it again. Any write for no within. The names are parts of the key after it, each taken whole. A masked copy of a key
// where a credential is kept is refused against what the store holds. Through a session's layer that decides the key, the value is rebased
// on what the store holds now (rebased). A write through a reading is decided by the settings as they are, what the reading kept dropped
// before it and again after it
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

// Changes the value under the key as the file of its scope holds it at the moment of the write: the file is held from before the value is
// read until it is written, so no other write of it, here or in another process, lands between them. The value handed to edit is the
// file's own, the names icebath declares in it spelled as declared, without the administrator's pins and without a session's layer; edit
// returns the new value, nil taking the key out, or an error, which writes nothing, as a value equal to the one handed does. Refused as Set
// refuses, a masked copy of a key among it. Remote Config is read again before the value is handed, and takes the new one as one change
func (c *Config) Edit(key string, edit func(held any) (any, error)) error {
	return c.editAt("", key, edit)
}

// Changes the value under the key as Edit does, but only while the table at within is kept: once it is gone nothing is written. Any write
// for no within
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
	// A file that does not read or parse is refused before its last good copy could be handed as what it holds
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

// Why a write of the key can't be saved now, nil when it can: the refusal of a config.yaml of its scope that does not read or parse, which a
// write would replace
func (c *Config) Writable(key string) error {
	store, err := c.store(key)
	if err != nil {
		return err
	}
	return store.writable()
}

// Removes the key and all under it from the file of one scope, the settings every profile shares or the profile's own, whatever scope the
// key is kept in: how a key kept in the file that never reads it, or one no setting reads, is taken out. Refused as Set refuses a file that
// does not read or parse, and while this run leaves the settings files out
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

// Whether the settings of the key's scope hold a value under it, which unsetting it removes
func (c *Config) Holds(key string) bool {
	store, err := c.reader(key)
	return err == nil && store.holds(c.planner().path(key))
}

// Everything the file of a scope holds: the settings every profile shares, or the profile's own, the names icebath declares in them spelled
// as declared and the names nothing declares as written
func (c *Config) Held(global bool) map[string]any {
	store, err := c.scope(global)
	if err != nil {
		return nil
	}
	held, _ := c.planner().schema().canon(store.all()).(map[string]any)
	return held
}

// Keys under one prefix, read and written by the names below it, such as the settings of one provider
type View struct {
	config *Config
	prefix string
	// Holds nothing, the profile's environment the one thing read through it
	bare bool
	// Table that every write through the view needs kept, empty for writes that make the tables they need
	within string
}

// Config returns the profile settings that the view reads. It is nil for a view without settings.
func (v View) Config() *Config {
	return v.config
}

// View whose writes are kept only while the table it names is kept, such as the fields of one account: a write to one of them never
// makes the account again once something removed it
func (v View) Within() View {
	v.within = v.prefix
	return v
}

// View of the same profile that holds nothing and reads only its environment: what an account with no fields of its own is
func (v View) Bare() View {
	return View{config: v.config, bare: true}
}

// Variable of the environment of the view's profile, of this process for a view of no profile
func (v View) LookupEnv(name string) (string, bool) {
	if v.config == nil {
		return os.LookupEnv(name)
	}
	return v.config.LookupEnv(name)
}

// Variable of the environment of the view's profile, empty when it has none
func (v View) Getenv(name string) string {
	value, _ := v.LookupEnv(name)
	return value
}

// Every variable of the environment of the view's profile, of this process for a view of no profile
func (v View) Environ() map[string]string {
	if v.config == nil {
		return Process()
	}
	return v.config.Environ()
}

// Profile the view reads, empty for a view of no profile
func (v View) Profile() string {
	if v.config == nil {
		return ""
	}
	return v.config.Profile()
}

// Store the variable of the view's profile came from, empty for its .env, this process or a view of no profile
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

// Full key of the name under the prefix, the name as it is spelled
func (v View) Key(name string) string {
	return v.prefix + "." + name
}

func (v View) View(name string) View {
	return View{config: v.config, prefix: v.Key(name), within: v.within}
}

// Names of the tables kept under the prefix, in order, each as it is spelled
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

// Whether anything is kept under the prefix
func (v View) Exists() bool {
	return v.Stored("") != nil
}

// Value kept in the file under the name, the prefix itself for no name, without environment variables or defaults: what sections that
// come and go read. A view of nothing holds nothing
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

// Value under the name as a user wrote it, every ${NAME} kept as it is, as Config.Written reads it: what a view shows a person and what a
// change of a part of it starts from, so no variable's value is shown or written back for a reference to it. A view of nothing holds
// nothing
func (v View) Written(name string) any {
	if v.config == nil || v.bare {
		return nil
	}
	if name == "" {
		return v.config.Written(v.prefix)
	}
	return v.config.Written(v.Key(name))
}

// Text under the name as a user wrote it, as Written reads it
func (v View) WrittenString(name string) string { return cast.ToString(v.Written(name)) }

// Gives the entry under the name the name to in place, as Config.Move gives it, past any guard: how the owner of the keys renames an entry
// it checked itself, which keeps its place, its comments and all it holds as written
func (v View) Move(name, to string) error {
	if v.config == nil || v.bare {
		return errors.New("config: nothing to rename " + name + " under")
	}
	return v.config.Move(v.Key(name), to)
}

func (v View) GetString(name string) string        { return cast.ToString(v.Get(name)) }
func (v View) GetInt(name string) int              { return cast.ToInt(v.Get(name)) }
func (v View) GetBool(name string) bool            { return cast.ToBool(v.Get(name)) }
func (v View) GetStringSlice(name string) []string { return cast.ToStringSlice(v.Get(name)) }

// Length of time the setting under the name holds, as Config.GetDuration reads it. Zero when the view holds nothing
func (v View) GetDuration(name string) time.Duration {
	if v.config == nil || v.bare {
		return 0
	}
	return v.config.GetDuration(v.Key(name))
}

// Path the setting under the name holds, as Config.GetPath writes it out for the profile of the view. Empty when the view holds nothing
func (v View) GetPath(name string) string {
	if v.config == nil || v.bare {
		return ""
	}
	return v.config.GetPath(v.Key(name))
}

func (v View) Set(name string, value any) error {
	if v.config == nil || v.bare {
		return errors.New("config: nothing to keep " + name + " under")
	}
	return v.config.write(v.within, v.Key(name), value)
}

// Removes everything under the prefix
func (v View) Remove() error {
	if v.config == nil || v.bare {
		return nil
	}
	return v.config.Set(v.prefix, nil)
}

// Whole number a value decoded from JSON or YAML holds: an integer, a number with nothing after its point, or text of one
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
