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

	"github.com/lotekrelay/icebath/v2/internal/config/credential"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Mask displayed for a stored secret. Writers preserve the existing secret instead of overwriting it.
const Hidden = credential.Hidden

// Label displayed for zero on a setting where zero disables the limit.
const unlimitedSaid = "Unlimited"

// Say formats a setting value for display.
// It formats numbers with units, durations in the largest dividing unit, and choices by title,
// returns "" for unset secrets or empty/zero Empty settings, returns "Unlimited" for Unlimited zeroes,
// and resolves Followed settings recursively.
func (s Setting) Say(value any) string {
	text, isText := value.(string)
	if s.Secret {
		switch {
		case Reference(text):
			// Show variable references for secrets rather than exposing the secret value.
			return text
		case text != "":
			return Hidden
		}
		return ""
	}
	// Display variable references verbatim for any kind of setting, since the expanded value is unavailable here.
	if isText && Referencing(text) {
		return strings.TrimSpace(text)
	}
	// Unlimited settings render zero, negative values, and limit keywords as "Unlimited".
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
		// Tables render as item counts.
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

// Followed returns the effective value and provenance tag.
// The tag is the top-level section name of the followed setting.
// Unknown keys and cyclic chains are logged once, falling back to the setting's own value.
func (c *Config) Followed(setting Setting, value any) (any, string) {
	return c.followed(setting, value, false)
}

// followed resolves Followed for evaluation or display when shown is true.
// In display mode it reads followed settings verbatim so variable references remain unexpanded.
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
				log.Error().Str("setting", key).Str("follows", followed).Msg("Setting follows an unknown key")
			}
			return value, ""
		case seen[next.Key]:
			if c.once("follows", key, followed) {
				log.Error().Str("setting", key).Str("follows", followed).Msg("Setting follows a cyclic chain")
			}
			return value, ""
		}
		// Non-Empty settings follow only when no explicit valid value is configured on the setting itself.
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
	// Direct values omit any provenance tag.
	if len(seen) == 1 {
		return value, ""
	}
	// Coerces the followed value using the follower's rules (such as unit conversion and fallback to default if invalid).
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

// Showing returns the effective value and provenance tag for a setting in the profile,
// resolving Followed settings and formatting profile-relative paths like GetPath.
func (c *Config) Showing(setting Setting, value any) (any, string) {
	value, tag := c.followed(setting, value, true)
	return c.inProfile(setting, value), tag
}

// fact caches a lazy host-level value computed once per process.
type fact struct {
	once  sync.Once
	of    func() any
	value any
}

// facts stores registered host facts and the built-in host facts read so far, keyed by Follows key.
var facts sync.Map

// Fact registers a host-level value and returns its Follows key.
// The function runs at most once per process without launching external processes, and duplicate names retain the first registration.
// The built-in host facts hold their names, so a registration under one of those names keeps the built-in value.
func Fact(name string, of func() any) string {
	key := "@" + name
	if hostFact(key) == nil {
		facts.LoadOrStore(key, &fact{of: of})
	}
	return key
}

// computerFact looks up a built-in or registered host fact by key.
func computerFact(key string) (any, bool) {
	held, ok := facts.Load(key)
	if !ok {
		of := hostFact(key)
		if of == nil {
			return nil, false
		}
		held, _ = facts.LoadOrStore(key, &fact{of: of})
	}
	f := held.(*fact)
	f.once.Do(func() { f.value = f.of() })
	return f.value, true
}

// Follows keys that name built-in host facts.
const (
	FollowsCores = "@cores"
	FollowsHost  = "@host"
	FollowsHome  = "@home"
	FollowsTemp  = "@temp"
)

// hostFact returns the function computing the built-in host fact under key, or nil when key is not a built-in fact key.
func hostFact(key string) func() any {
	switch key {
	case FollowsCores:
		return func() any { return runtime.NumCPU() }
	case FollowsHost:
		return func() any {
			host, _ := os.Hostname()
			return host
		}
	case FollowsHome:
		return func() any {
			home, _ := os.UserHomeDir()
			return home
		}
	case FollowsTemp:
		return func() any { return os.TempDir() }
	}
	return nil
}

// named returns the option or item title matching value, or the raw value if none matches.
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

// noun returns the plural entry label for a table setting, defaulting to "entries".
func (s Setting) noun() string {
	if s.Entry == nil || s.Entry.Noun == "" {
		return "entries"
	}
	return strs.Plural(s.Entry.Noun)
}

// IsZero reports whether value is the zero value for this setting's kind.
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

// Zeroed returns the typed zero value stored for empty input on an Empty setting.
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

// Takes returns a short hint describing valid inputs (such as "1 to 10", "30s to 2h",
// "http:// or https://", or "an existing folder"), or "" if any value of that type is allowed.
func (s Setting) Takes() string {
	var least, most string
	switch s.Kind() {
	case Number:
		// Empty number settings omit bounds at or below 0 because only blank input stores 0.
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
		// Empty duration settings omit bounds at or below 0 because only blank input stores 0.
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

// limited formats a range hint with ", or unlimited" appended for Unlimited settings.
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

// bound formats a numeric bound: byte counts use the largest fitting unit, shares use percentages, and other numbers stay plain.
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

// shortLength formats length using the largest dividing unit among hours, minutes, seconds, and milliseconds.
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

// Blank reports whether the setting is optional text or a choice with an empty default.
// Clearing its input restores that empty default.
func (s Setting) Blank() bool {
	if kind := s.Kind(); s.Need || kind != Text && kind != Choice {
		return false
	}
	def, isText := s.Default.(string)
	return isText && strings.TrimSpace(def) == ""
}

// Input converts typed input into a YAML-ready value, a bare number counting in the setting's own unit (percent for a share).
// Empty input yields Zeroed() for Empty settings, resets Blank settings to their default, and fails otherwise unless an option allows "".
// Typing 0 is rejected for Empty numbers and durations except on Unlimited settings (which also accept negative values, "unlimited", or "none").
// Choices match case-insensitively with trimmed whitespace. Nil, resets, and other values are left to Check.
func (s Setting) Input(value any) (any, error) {
	return s.InputIn(value, "")
}

// InputIn converts typed input as Input does, with a bare number of a number or duration setting counting in tag, the unit a client
// showed beside the field (InputText): a time unit such as "s" or "min", a size unit such as "GiB", "%" for a share, or the noun a count
// counts. A number value given with a tag counts in it too, so 3 with tag "GiB" is 3221225472 bytes. An empty tag takes the setting's own
// unit, and percent for a share typed as text.
func (s Setting) InputIn(value any, tag string) (any, error) {
	tag = strings.TrimSpace(tag)
	if n, ok := numeric(value); ok && tag != "" && (s.Kind() == Number || s.Kind() == Duration) {
		value = plainNumber(n)
	}
	text, isText := value.(string)
	// Accept "unlimited", "none", or negative values for Unlimited settings.
	if s.limitless(value) {
		return s.Zeroed(), nil
	}
	// Accept toggle strings matching file/env parsing.
	if isText && s.Kind() == Toggle {
		if on, ok := toggleWord(strings.ToLower(strings.TrimFunc(text, strs.Space))); ok {
			return on, nil
		}
	}
	// Match option values case-insensitively.
	if isText && s.Kind() == Choice {
		if option, ok := s.optionSpelled(text); ok {
			return option, nil
		}
	}
	// Split string input into list items using the setting's separator.
	if isText && strings.TrimSpace(text) != "" && s.Kind() == List {
		if items, ok := s.Listed(text); ok {
			return items, nil
		}
	}
	// Parse string input for numbers and durations in the tag's unit, else the display unit (percent for shares, setting unit otherwise).
	if isText && strings.TrimSpace(text) != "" && (s.Kind() == Number || s.Kind() == Duration) {
		typed, err := s.typedIn(text, tag)
		if err != nil {
			return nil, fmt.Errorf("%s is not valid. %s", s.Title, err.Error())
		}
		value = typed
		text, isText = value.(string)
	}
	switch {
	case isText && strings.TrimSpace(text) == "" && s.Empty:
		return s.Zeroed(), nil
	case isText && strings.TrimSpace(text) == "" && s.Nullable:
		// Empty input clears the setting, whereas an explicit 0 is invalid.
		return nil, nil
	case isText && strings.TrimSpace(text) == "" && s.Blank():
		// Empty input on a Blank setting restores its empty default.
		return nil, nil
	case isText && strings.TrimSpace(text) == "" && !(s.Kind() == Choice && s.option("")):
		if takes := s.Takes(); takes != "" {
			return nil, fmt.Errorf("%s takes %s.", s.Title, takes)
		}
		return nil, fmt.Errorf("%s needs a value.", s.Title)
	case s.Empty && !s.Unlimited && value != nil && (s.Kind() == Number || s.Kind() == Duration) && s.IsZero(value):
		return nil, fmt.Errorf("%s takes %s.", s.Title, s.Takes())
	}
	return value, nil
}

// within validates numeric bounds, returning nil when in range, for an Empty zero value, or for negative Unlimited values.
func (s Setting) within(number any) error {
	n, ok := numeric(number)
	if !ok || (s.Empty && s.IsZero(number)) || s.limitless(number) {
		return nil
	}
	if (s.Least != nil && n < *s.Least) || (s.Most != nil && n > *s.Most) || s.outsideShare(n) {
		return fmt.Errorf("%s takes %s.", s.Title, s.Takes())
	}
	if n < 0 && !s.Negative() {
		return fmt.Errorf("%s takes 0 or more.", s.Title)
	}
	return nil
}

// outsideShare reports whether an unbounded share lies outside 0 to 1.
func (s Setting) outsideShare(n float64) bool {
	return s.Counts == Share && (s.Least == nil && n < 0 || s.Most == nil && n > 1)
}

// Invalid reports whether the deciding source contains a value that failed partial or full coercion in judge.
// Invalid numbers, durations, toggles, and paths fall back to the default, whereas invalid choices remain as written.
func (c *Config) Invalid(setting Setting) bool {
	written, set, whole := c.judged(setting)
	return written && (!set || !whole)
}

// Untaken reports whether the deciding source contains a value that was rejected outright in judge
// and replaced by the setting's default.
func (c *Config) Untaken(setting Setting) bool {
	written, set, _ := c.judged(setting)
	return written && !set
}

// Deciding returns the raw unexpanded value from the highest-precedence source
// (managed pin, environment variable, session layer, or config file), or nil if only the default applies.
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

// Unusable returns a validation error message if the deciding value cannot be used, or "".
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

// Negative reports whether the setting accepts negative numbers or durations based on its minimum bound or negative default.
func (s Setting) Negative() bool {
	if s.Least != nil {
		return *s.Least < 0
	}
	if s.Min != nil {
		return *s.Min < 0
	}
	if d, ok := s.Default.(time.Duration); ok {
		return d < 0
	}
	n, ok := numeric(s.Default)
	return ok && n < 0
}

// count formats n with the setting's unit (byte sizes, percentages, IDs, or singular/plural counted nouns).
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

// started validates required URL or string prefixes, returning nil for empty values or matching prefixes.
func (s Setting) started(text string) error {
	if len(s.Starts) == 0 || strings.TrimSpace(text) == "" {
		return nil
	}
	for _, start := range s.Starts {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(text)), strings.ToLower(start)) {
			return nil
		}
	}
	return fmt.Errorf("%s must start with %s.", s.Title, strs.Or(s.Starts))
}
