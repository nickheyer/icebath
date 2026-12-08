package config

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

	"github.com/nickheyer/icebath/v2/internal/config/remote"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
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
func (c *Config) dangling(setting Setting, text string) bool {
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
			if value, ok := c.LookupEnv(name); !ok || strings.TrimSpace(value) == "" {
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
			if !isText || !c.dangling(field, text) {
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
	switch kind := s.Kind(); kind {
	case Toggle:
		if on, ok := value.(bool); ok {
			return on, nil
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
// settings folder: the administrator's .env, otherwise the variable this process was started with, otherwise Kept in of the settings every
// profile shares, never a profile's own .env. Read once for the process, as a deployment is chosen once
func (c *Config) Backend() (string, error) {
	c.mu.RLock()
	name := c.backend
	c.mu.RUnlock()
	if name == "" {
		name = strings.ToLower(strings.TrimSpace(cmp.Or(c.loadedAdminEnv()[BackendEnv], os.Getenv(BackendEnv),
			cast.ToString(c.shared.get(registered(BackendKey))))))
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

// Settings of the profile with the name, the one in use for no name. They share everything with these but the profile
func (c *Config) In(profile string) *Config {
	return &Config{core: c.core, profile: profile, plain: c.plain, making: c.making, batch: c.batch}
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
	if path := c.ignoredPins(); path != "" && c.once("ignored", path) {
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
		plain := c.In(name).Plain()
		profile, err := c.plane.Profile(context.Background(), name, plain.Getenv)
		if err != nil {
			return nil, err
		}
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
		if when := setting.ShownWhen; when != nil && (when.Key == "" || len(when.Is) == 0) {
			panic("config: setting " + setting.Key + " has a ShownWhen without a key or without values")
		}
		if setting.Entry != nil {
			for _, field := range setting.Entry.Fields {
				if problem := c.followsCheck(field, nil); problem != "" {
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
func Dig(value any, path string) any {
	for _, part := range strings.Split(path, ".") {
		table, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value = table[part]
	}
	return value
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
				if c.dangling(field, text) {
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
			if !known {
				if expand {
					value = c.expand(value, c.LookupEnv, func() string { return filepath.Clean(c.EnvPath()) })
				}
				return value
			}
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
				value = c.expand(value, c.LookupEnv, func() string { return filepath.Clean(c.EnvPath()) })
			}
			// Every kind passes through the one rule. Read as written, a text that holds a reference is kept as the reference
			if taken, ok := setting.taken(value, !expand); ok {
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

// Saves every value under its key in the settings of its scope as one write, nil removing a key: refused as Set refuses any of them, and
// then nothing is written. The files they reach are held from the first write to the last, so no other write, here or in another process,
// lands between them. A write that fails halfway puts back what the earlier ones replaced
func (c *Config) SetAll(values map[string]any) error {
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
	before := make(map[string]any, len(keys))
	for _, key := range keys {
		// What the file holds, without the administrator's pins over it, so putting it back writes no pin into the file
		before[key] = joined.stored(joined.planner().path(key))
	}
	for i, key := range keys {
		if err := joined.Set(key, values[key]); err != nil {
			// What was written already is put back, and a key that could not be put back is said beside the refusal
			for _, done := range keys[:i] {
				err = errors.Join(err, joined.Set(done, before[done]))
			}
			return err
		}
	}
	return nil
}

// Why Set would refuse the value under the key, nil when it would save it: a key no setting can be written under, one something above the
// person decides, a value that would replace keys the administrator pins below it, or a config.yaml of its scope that does not read or parse
func (c *Config) refusal(key string, value any) error {
	look := c.planner()
	path := look.path(key)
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
	store, err := c.store(path.String())
	if err != nil {
		return err
	}
	return store.writable()
}

// Layer that writes a key only while a table above it is kept, checked in the same write, and spells as declared every name the schema
// declares as it writes
type amender interface {
	amend(within, key keyPath, value any, declares *declared) error
}

// Saves the value as Set does, but only while the table at within is kept: once it is gone nothing is written, so that a write to a part
// of it never makes it again. Any write for no within. The names are parts of the key after it, each taken whole. A write through a reading
// is decided by the settings as they are, what the reading kept dropped before it and again after it
func (c *Config) write(within, key string, value any, names ...string) error {
	c.readAgain()
	defer c.readAgain()
	look := c.planner()
	path := look.path(key)
	for _, name := range names {
		path.add(name, exact)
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
	store, err := c.store(path.String())
	if err != nil {
		return err
	}
	release, err := c.holding(store)
	if err != nil {
		return err
	}
	defer release()
	var kept keyPath
	if within != "" {
		kept = look.path(within)
		// A table the administrator pins is kept whatever the file holds
		if _, pinned := c.pinnedAt(kept); pinned {
			kept = keyPath{}
		}
	}
	if amend, ok := store.(amender); ok {
		return amend.amend(kept, path, value, look.schema())
	}
	if len(kept.parts) > 0 && !store.holds(kept) {
		return nil
	}
	return store.set(path, value)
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
// does not read or parse
func (c *Config) Drop(global bool, key string) error {
	c.readAgain()
	defer c.readAgain()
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
