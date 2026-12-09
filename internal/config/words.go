package config

import (
	"fmt"
	"math"
	"os"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config/credential"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What a secret shows once one is kept, which every writer puts back to the value kept and never stores
const Hidden = credential.Hidden

// What a setting whose zero means no limit says for that zero
const unlimitedSaid = "Unlimited"

// Value of the setting as a row of the settings screen and config show say it: a number with what it counts, a length of time in the
// largest unit that divides it, a choice by its title. Nothing for a secret not kept, empty text, an empty list or table, or the zero value
// of an Empty setting. Unlimited for the zero of an Unlimited setting and for every value it reads as that zero. A setting that follows
// another is said by the value Followed gives it
func (s Setting) Say(value any) string {
	text, isText := value.(string)
	if s.Secret {
		switch {
		case Reference(text):
			// A secret held by reference to a variable is said by the reference, which shows no secret
			return text
		case text != "":
			return Hidden
		}
		return ""
	}
	// Text that holds a reference is said as it is written, whatever the setting's kind, as what it stands for is no value to show
	if isText && Referencing(text) {
		return strings.TrimSpace(text)
	}
	// The zero of a setting whose zero means no limit is said as no limit, and so is each word and number under 0 it reads as that zero
	if s.Unlimited && (s.IsZero(value) || s.limitless(value)) {
		return unlimitedSaid
	}
	if s.Empty && s.IsZero(value) {
		return ""
	}
	switch s.Kind() {
	case Toggle:
		if cast.ToBool(value) {
			return "On"
		}
		return "Off"
	case Number:
		if n, ok := numeric(value); ok {
			return s.count(n)
		}
	case Duration:
		if value == nil {
			return ""
		}
		if length, ok := Length(value, s.unit()); ok {
			return strs.Span(length)
		}
	case List:
		// A list of records is said as how many it holds
		if s.Entry != nil && len(s.Entry.Fields) > 0 {
			records, _ := value.([]any)
			if len(records) == 0 {
				return ""
			}
			return strs.Counted(float64(len(records)), s.noun())
		}
		items := cast.ToStringSlice(value)
		titles := make([]string, len(items))
		for i, item := range items {
			titles[i] = s.named(item)
		}
		return strings.Join(titles, ", ")
	case Table:
		entries, _ := value.(map[string]any)
		if len(entries) == 0 {
			return ""
		}
		return strs.Counted(float64(len(entries)), s.noun())
	}
	return s.named(strings.TrimSpace(cast.ToString(value)))
}

// Followed returns the value in force and its tag.
// The tag is the first part of the key the value came from.
// A bad key or a loop is logged once, and the setting keeps its own value.
func (c *Config) Followed(setting Setting, value any) (any, string) {
	return c.followed(setting, value, false)
}

// followed is Followed for use, and for showing when shown is set.
// For showing it reads each followed setting as written, so a reference in one is shown as the reference and never as its variable's value.
func (c *Config) followed(setting Setting, value any, shown bool) (any, string) {
	follower := setting
	key, seen := setting.Key, map[string]bool{setting.Key: true}
	for setting.Follows != "" && (!setting.Empty || setting.IsZero(value)) {
		fact, isFact := computerFact(setting.Follows)
		switch {
		case isFact && setting.Empty:
			return fact, followsComputer
		case isFact:
			return value, ""
		}
		followed := setting.Follows
		next, ok := c.lookup().settingOnly(followed)
		switch {
		case !ok:
			if c.once("follows", key, followed) {
				log.Error().Str("setting", key).Str("follows", followed).Msg("A setting follows a key no setting has")
			}
			return value, ""
		case seen[next.Key]:
			if c.once("follows", key, followed) {
				log.Error().Str("setting", key).Str("follows", followed).Msg("A setting follows a chain that comes back to itself")
			}
			return value, ""
		}
		// A setting without Empty follows only while no source sets it, and only a value that a source sets.
		// Set is judged by the rule in judge, so a written value that the setting can't take does not keep it from following
		if !setting.Empty {
			_, own, _ := c.judged(setting)
			if _, other, _ := c.judged(next); own || !other {
				break
			}
		}
		seen[next.Key] = true
		setting, value = next, c.Raw(next.Key)
		if shown {
			value = c.Written(next.Key)
		}
		key = next.Key
	}
	// A value of its own has no tag
	if len(seen) == 1 {
		return value, ""
	}
	// The follower takes the followed value by its own rule: a length is counted in the follower's unit, and a value that the follower
	// can't take, such as a blank or none, leaves the follower at its own default
	if length, isLength := Length(value, setting.unit()); isLength && follower.Kind() == Duration && setting.Kind() == Duration {
		value = follower.Kept(length)
	}
	taken, ok := follower.taken(value, shown)
	if !ok {
		return follower.DefaultValue(), ""
	}
	tag, _, _ := strings.Cut(key, ".")
	return taken, tag
}

// Value the setting shows for the profile of the settings and the tag after it: the value Followed gives, a path of a setting kept in the
// profile written out below that profile's folder as GetPath writes it
func (c *Config) Showing(setting Setting, value any) (any, string) {
	value, tag := c.followed(setting, value, true)
	return c.inProfile(setting, value), tag
}

// fact is one fact of this computer, worked out once.
type fact struct {
	once  sync.Once
	of    func() any
	value any
}

// facts holds the registered facts by their Follows key.
var facts sync.Map

// Fact registers a fact of this computer and returns the key a setting puts in Follows.
// The fact is worked out once per process, the first time a setting needs it. Its function runs no program.
// A second Fact of the same name keeps the first.
func Fact(name string, of func() any) string {
	key := "@" + name
	facts.LoadOrStore(key, &fact{of: of})
	return key
}

// computerFact returns the fact registered under the key, false for a key no Fact registered.
func computerFact(key string) (any, bool) {
	held, ok := facts.Load(key)
	if !ok {
		return nil, false
	}
	f := held.(*fact)
	f.once.Do(func() { f.value = f.of() })
	return f.value, true
}

// The facts the base registers itself
var (
	FollowsCores = Fact("cores", func() any { return runtime.NumCPU() })
	FollowsHost  = Fact("host", func() any {
		host, _ := os.Hostname()
		return host
	})
	FollowsHome = Fact("home", func() any {
		home, _ := os.UserHomeDir()
		return home
	})
	FollowsTemp = Fact("temp", func() any { return os.TempDir() })
)

// Title of the choice or of the named thing with the value, the value itself when none has it or has a title
func (s Setting) named(value string) string {
	for _, listed := range []func() []Option{s.Options, s.Names} {
		if listed == nil {
			continue
		}
		for _, option := range listed() {
			if option.Value == value && option.Title != "" {
				return option.Title
			}
		}
	}
	return value
}

// What one entry of the table is called in the plural, entries for a table that does not say
func (s Setting) noun() string {
	if s.Entry == nil || s.Entry.Noun == "" {
		return "entries"
	}
	return strs.Plural(s.Entry.Noun)
}

// Whether the value is the zero value of the setting's kind: nothing, 0, empty text, off, an empty list or table
func (s Setting) IsZero(value any) bool {
	if value == nil {
		return true
	}
	if n, ok := numeric(value); ok {
		return n == 0
	}
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v) == ""
	case bool:
		return !v
	}
	held := reflect.ValueOf(value)
	switch held.Kind() {
	case reflect.Slice, reflect.Map, reflect.Array:
		return held.Len() == 0
	}
	return false
}

// Zero value of the setting's kind, as the setting keeps it: what an empty input of an Empty setting stores
func (s Setting) Zeroed() any {
	switch s.Kind() {
	case Toggle:
		return false
	case Number:
		if _, fraction := s.Default.(float64); fraction {
			return 0.0
		}
		return 0
	case Duration:
		return 0
	case List:
		if _, records := s.Default.([]any); records {
			return []any{}
		}
		return []string{}
	case Table:
		return map[string]any{}
	}
	return ""
}

// What an input of the setting may be, in a few words, as a refused input is told: "1 to 10", "at least 1", "0 to 1", "30s, 5m or 2h",
// "30s to 2h", "http:// or https://", "a folder that exists", and for a setting whose zero means no limit "1 or more, or unlimited". Empty
// for a value that may be anything of its kind
func (s Setting) Takes() string {
	var least, most string
	switch s.Kind() {
	case Number:
		// An Empty number never shows a minimum at or below 0, because only an empty input stores its 0
		_, fraction := s.Default.(float64)
		switch {
		case s.Least != nil && !(s.Empty && *s.Least <= 0):
			least = s.bound(*s.Least)
		case s.Empty && !fraction:
			least = "1"
		}
		if s.Most != nil {
			most = s.bound(*s.Most)
		}
		if s.Unlimited {
			return limited(least, most, "more than 0")
		}
		if least == "" && most == "" && s.Counts == Share {
			return "0% to 100%"
		}
	case Duration:
		// An Empty length never shows a minimum at or below 0, because only an empty input stores its 0
		if s.Min != nil && !(s.Empty && *s.Min <= 0) {
			least = shortLength(*s.Min)
		}
		if s.Max != nil {
			most = shortLength(*s.Max)
		}
		if s.Unlimited {
			return limited(least, most, "30s, 5m, 2h")
		}
		if least == "" && most == "" {
			return "30s, 5m or 2h"
		}
	case Text:
		switch {
		case len(s.Starts) > 0:
			return strs.Or(s.Starts)
		case s.Path != nil:
			return s.Path.takes()
		}
	case List:
		if s.Path != nil {
			return s.Path.takes()
		}
	}
	switch {
	case least != "" && most != "":
		return least + " to " + most
	case least != "":
		return "at least " + least
	case most != "":
		return "at most " + most
	}
	return ""
}

// What a setting whose zero means no limit takes, in a few words: its bounds, or what it takes with no bound to say, then unlimited, such
// as "1 or more, or unlimited", "1 to 50, or unlimited" or "30s, 5m, 2h or unlimited"
func limited(least, most, unbound string) string {
	switch {
	case least != "" && most != "":
		return least + " to " + most + ", or unlimited"
	case least != "":
		return least + " or more, or unlimited"
	case most != "":
		return "at most " + most + ", or unlimited"
	}
	return unbound + " or unlimited"
}

// bound returns a number bound in typed form: a byte count in its largest whole unit, a share in percent, and any other number unchanged.
func (s Setting) bound(n float64) string {
	switch s.Counts {
	case Bytes:
		number, unit := sizeIn(n)
		return number + " " + unit
	case Share:
		return plainNumber(math.Round(n*100*1e9)/1e9) + "%"
	}
	return strs.Number(n)
}

// Length of time as it is typed: in the largest of hours, minutes, seconds and milliseconds that divides it
func shortLength(length time.Duration) string {
	switch {
	case length != 0 && length%time.Hour == 0:
		return strconv.FormatInt(int64(length/time.Hour), 10) + "h"
	case length != 0 && length%time.Minute == 0:
		return strconv.FormatInt(int64(length/time.Minute), 10) + "m"
	case length%time.Second == 0:
		return strconv.FormatInt(int64(length/time.Second), 10) + "s"
	}
	return strconv.FormatInt(int64(length/time.Millisecond), 10) + "ms"
}

// Blank reports whether the setting is text or a choice whose default is empty and that an entry can do without.
// An empty input of such a setting puts its default back, as the default is that same emptiness.
func (s Setting) Blank() bool {
	if kind := s.Kind(); s.Need || kind != Text && kind != Choice {
		return false
	}
	def, isText := s.Default.(string)
	return isText && strings.TrimSpace(def) == ""
}

// Value an input of the settings screen stores for the setting, the input sent as YAML: empty text stores the zero value of an Empty
// setting, puts the default of a Blank one back, and is refused for any other, but a choice that has an empty option. A 0 typed for an
// Empty number or length of time is refused with what it takes, as only an empty input writes that value, but where that zero means no
// limit: there a 0, a number under 0 and a word for no limit such as unlimited or none store it. A choice typed in another case or with
// spaces around it stores the option it spells. Null, the reset, and any other value are left to Check
func (s Setting) Input(value any) (any, error) {
	text, isText := value.(string)
	// A word for no limit and a number under 0 are the zero of a setting whose zero means no limit, as a file or a variable reads them
	if s.limitless(value) {
		return s.Zeroed(), nil
	}
	// A toggle typed as a word is the toggle that a file or a variable reads from the same word
	if isText && s.Kind() == Toggle {
		if on, ok := toggleWords[strings.ToLower(strings.TrimFunc(text, strs.Space))]; ok {
			return on, nil
		}
	}
	// A choice typed in any case is the option that a file or a variable reads from the same text
	if isText && s.Kind() == Choice {
		if option, ok := s.optionSpelled(text); ok {
			return option, nil
		}
	}
	// A list typed as one text is the list that a file or a variable reads from the same text, split by the setting's Split
	if isText && strings.TrimSpace(text) != "" && s.Kind() == List {
		if items, ok := s.Listed(text); ok {
			return items, nil
		}
	}
	// Typed reads text for a number or a length. A bare number counts in the unit that the row shows: a percent for a share, and the
	// setting's own unit for the rest
	if isText && strings.TrimSpace(text) != "" && (s.Kind() == Number || s.Kind() == Duration) {
		unit, tag := time.Duration(0), ""
		if s.Kind() == Duration {
			unit = s.unit()
		}
		if s.Counts == Share {
			tag = "%"
		}
		typed, err := Typed(text, s.Counts, unit, tag)
		if err != nil {
			return nil, fmt.Errorf("%s: %s", s.Title, strs.Lower(err.Error()))
		}
		value = typed
		text, isText = value.(string)
	}
	switch {
	case isText && strings.TrimSpace(text) == "" && s.Empty:
		return s.Zeroed(), nil
	case isText && strings.TrimSpace(text) == "" && s.Nullable:
		// An empty input stores no value, which a typed 0 does not
		return nil, nil
	case isText && strings.TrimSpace(text) == "" && s.Blank():
		// An empty input of a text whose default is empty puts that default back
		return nil, nil
	case isText && strings.TrimSpace(text) == "" && !(s.Kind() == Choice && s.option("")):
		if takes := s.Takes(); takes != "" {
			return nil, fmt.Errorf("%s: %s", s.Title, takes)
		}
		return nil, fmt.Errorf("%s: required", s.Title)
	case s.Empty && !s.Unlimited && value != nil && (s.Kind() == Number || s.Kind() == Duration) && s.IsZero(value):
		return nil, fmt.Errorf("%s: %s", s.Title, s.Takes())
	}
	return value, nil
}

// Why a number is outside the bounds of the setting, nil when it is within them, is the zero value of an Empty setting, or is a number
// under 0 that a setting whose zero means no limit reads as that zero
func (s Setting) within(number any) error {
	n, ok := numeric(number)
	if !ok || (s.Empty && s.IsZero(number)) || s.limitless(number) {
		return nil
	}
	if (s.Least != nil && n < *s.Least) || (s.Most != nil && n > *s.Most) || s.outsideShare(n) {
		return fmt.Errorf("%s: %s", s.Title, s.Takes())
	}
	if n < 0 && !s.Negative() {
		return fmt.Errorf("%s: 0 or more", s.Title)
	}
	return nil
}

// outsideShare reports whether a share with no bound of its own lies outside 0 to 1.
func (s Setting) outsideShare(n float64) bool {
	return s.Counts == Share && (s.Least == nil && n < 0 || s.Most == nil && n > 1)
}

// Invalid reports whether the source that decides the setting holds a value that was not taken whole, by the rule in judge.
// A number, a length, a toggle or a path that can't be taken reads the default. A text that is not an option is read as written.
func (c *Config) Invalid(setting Setting) bool {
	written, set, whole := c.judged(setting)
	return written && (!set || !whole)
}

// Untaken reports whether the source that decides the setting holds a value that the setting can't take at all, by the rule in judge,
// so that its default applies in its place. A reader that must not run on the default, such as one whose value is a list it hands on,
// refuses rather than read it.
func (c *Config) Untaken(setting Setting) bool {
	written, set, _ := c.judged(setting)
	return written && !set
}

// Deciding returns the value that the source deciding the setting holds, as that source writes it, every ${NAME} kept: the
// administrator's pin, the variable, or the session's layer or the file. It is nil when only the default decides. A refusal quotes it, as
// Written gives the default in place of a value that is not taken.
func (c *Config) Deciding(setting Setting) any {
	look := c.planner()
	read := reading{look: look, path: look.path(setting.Key)}
	switch source, variable := c.Source(setting); source {
	case FromManaged:
		written, _ := c.writtenPinAt(read.path)
		return read.canon(written)
	case FromEnvironment:
		return c.Getenv(variable)
	case FromFile:
		return read.canon(c.stored(read.path))
	}
	return nil
}

// Unusable returns why the setting's written value can't be used, in the words a refusal says, and "" when it can.
// A reader that refuses rather than take the default asks it before it acts.
func (c *Config) Unusable(setting Setting) string {
	if !c.Invalid(setting) {
		return ""
	}
	written := c.Stored(setting.Key)
	for _, variable := range setting.Env {
		if text := c.Getenv(variable); strings.TrimSpace(text) != "" {
			written = text
			break
		}
	}
	if missing := c.Unresolved(setting, written); len(missing) > 0 {
		return c.Note(setting, missing)
	}
	if takes := setting.Takes(); takes != "" {
		return setting.Title + ": " + takes
	}
	return setting.Title + ": required"
}

// Reports whether the setting takes a number or a length of time under 0. One does only where its setting says so: by a least bound or by
// a default under 0
func (s Setting) Negative() bool {
	if s.Least != nil || s.Min != nil {
		return true
	}
	n, ok := numeric(s.Default)
	return ok && n < 0
}

// Number with what the setting counts: a count of bytes in the largest unit that fits, a share as a percentage, a number that names a
// thing as it is written, any other with the word for what it counts, in the singular for exactly one
func (s Setting) count(n float64) string {
	switch s.Counts {
	case "":
		return strs.Number(n)
	case Bytes:
		return strs.Size(n)
	case Share:
		return strs.Number(math.Round(n*1000)/10) + "%"
	case Plain:
		return strconv.FormatFloat(n, 'f', -1, 64)
	}
	return strs.Counted(n, s.Counts)
}

// Why text does not start the way the setting says it must, nil when it does, says nothing of it, or is empty
func (s Setting) started(text string) error {
	if len(s.Starts) == 0 || strings.TrimSpace(text) == "" {
		return nil
	}
	for _, start := range s.Starts {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(text)), strings.ToLower(start)) {
			return nil
		}
	}
	return fmt.Errorf("%s: %s", s.Title, s.Takes())
}
