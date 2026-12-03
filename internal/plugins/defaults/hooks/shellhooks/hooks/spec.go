package hooks

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	"github.com/nickheyer/icebath/v2/internal/tools/diff"
)

// Longest a matcher may take to match a tool name
const matchTimeout = time.Second

// Tool names a hook or a webhook is for, every tool for an empty one
type Matcher struct {
	// Pattern as it is read for use, and as the settings write it, every ${NAME} in its place, which is what a person is shown
	Text, Written string
	// Pattern the whole name must match, nil for one that did not compile and is matched as it is written
	re *regexp2.Regexp
}

// Matcher of the text, trimmed, with the text as the settings write it; one that is not a valid pattern is warned about once and matched
// literally
func (r *Registrant) matcher(profile, kind, text, written string) Matcher {
	m := Matcher{Text: strings.TrimSpace(text), Written: strings.TrimSpace(written)}
	if m.Text == "" {
		return Matcher{}
	}
	re, err := regexp2.Compile(`\A(?:`+m.Text+`)\z`, regexp2.None)
	if err != nil {
		// The error quotes the pattern it read, which says what a variable holds where the pattern names one
		why := ""
		if m.Written == m.Text {
			why = fmt.Sprintf(" (%v)", err)
		}
		r.warn(profile, fmt.Sprintf("%s matcher %s is not a valid regex%s, so it matches only a tool of exactly that name", kind,
			show(m.Written), why))
		return m
	}
	re.MatchTimeout = matchTimeout
	m.re = re
	return m
}

// Whether the tool is one the matcher is for
func (m Matcher) Matches(tool string) (bool, error) {
	switch {
	case m.Text == "":
		return true, nil
	case m.re == nil:
		return tool == m.Text, nil
	}
	return m.re.MatchString(tool)
}

// One hook of the events setting
type Spec struct {
	Event string
	// Command that runs, as it is read for use, each ${NAME} in it the variable it names: what the consent given to the hook is of
	Command string
	// Command as the settings write it, every ${NAME} in its place: what a person is shown and names the hook by
	Written string
	Matcher Matcher
	// Seconds it may take
	Timeout int
	// It blocks the call when it fails, for a point that can be blocked
	FailClosed bool
}

// Identity of a hook as it is wired: what it runs on, for which tools, and what it runs
type key struct{ event, matcher, command string }

func (s Spec) key() key { return key{s.Event, s.Matcher.Text, s.Command} }

func (s Spec) pair() pair { return pair{s.Event, consentOf(s.Written, s.Command)} }

// Hooks of the events setting as the settings write it, each read as raw, the same value read for use, reads it, each malformed entry
// warned about once and left out, and whether none was left out
func (r *Registrant) specs(profile string, written, raw any) ([]Spec, bool) {
	if raw == nil {
		return nil, true
	}
	block, ok := raw.(map[string]any)
	if !ok {
		r.warn(profile, fmt.Sprintf("%s must be a table of event names to lists of hooks, not %s", shellconfig.Events, kindOf(raw)))
		return nil, false
	}
	shown, _ := written.(map[string]any)
	var specs []Spec
	complete := true
	for _, event := range slices.Sorted(maps.Keys(block)) {
		entries := block[event]
		point, known := hooks.PointOf(event)
		switch {
		case known && point.NoShell:
			r.warn(profile, fmt.Sprintf("the hook event %s is for plugins only, as a shell hook cannot return its directive, so this hook is refused "+
				"rather than quietly ignored", show(event)))
			continue
		case !known:
			if close := diff.Close(event, hooks.Points(), 1, 0.6); len(close) > 0 {
				r.warn(profile, fmt.Sprintf("unknown hook event %s in %s. Did you mean %s?", show(event), shellconfig.Events, show(close[0])))
			} else {
				r.warn(profile, fmt.Sprintf("unknown hook event %s in %s (valid: %s)", show(event), shellconfig.Events, strings.Join(hooks.Points(), ", ")))
			}
			complete = false
			continue
		case entries == nil:
			continue
		}
		list, ok := entries.([]any)
		if !ok {
			r.warn(profile, fmt.Sprintf("%s.%s must be a list of hook definitions; got %s", shellconfig.Events, event, kindOf(entries)))
			complete = false
			continue
		}
		writ, _ := shown[event].([]any)
		for i, entry := range list {
			var as any
			if i < len(writ) {
				as = writ[i]
			}
			spec, ok := r.entry(profile, point, i, entry, as)
			if !ok {
				complete = false
				continue
			}
			specs = append(specs, spec)
		}
	}
	return specs, complete
}

// One entry of an event's list as it is read for use, with the entry as the settings write it, which every value a warning or a person is
// shown comes from; false with a warning when it is malformed; a field it gets wrong is warned about and its default taken
func (r *Registrant) entry(profile string, point hooks.Point, index int, raw, written any) (Spec, bool) {
	where := fmt.Sprintf("%s.%s[%d]", shellconfig.Events, point.Name, index)
	warn := func(text string) { r.warn(profile, where+text) }
	entry, ok := raw.(map[string]any)
	if !ok {
		warn(fmt.Sprintf(" must be a mapping with a 'command' key; got %s", kindOf(raw)))
		return Spec{}, false
	}
	shown := func(field string) any { return writtenField(written, field) }
	command, _ := entry[shellconfig.Command].(string)
	if command = strings.TrimSpace(command); command == "" {
		warn(" is missing a non-empty 'command' field")
		return Spec{}, false
	}
	matcher, writ := "", ""
	if value, given := entry[shellconfig.Matcher]; given && value != nil {
		text, isText := value.(string)
		switch {
		case !isText:
			warn(".matcher must be a regex in text, so it is ignored")
		case !point.Tool:
			warn(fmt.Sprintf(".matcher=%s is ignored, as only pre_tool_call and post_tool_call hooks take a matcher. The hook fires on every %s event.",
				show(shown(shellconfig.Matcher)), point.Name))
		default:
			matcher = text
			writ, _ = shown(shellconfig.Matcher).(string)
		}
	}
	timeout := shellconfig.HookTimeout
	if value, given := entry[shellconfig.Timeout]; given {
		n, whole := config.Whole(value)
		switch {
		case !whole:
			warn(fmt.Sprintf(".timeout must be a whole number (got %s), so the default of %ds is used", show(shown(shellconfig.Timeout)),
				shellconfig.HookTimeout))
		case n < 1:
			warn(fmt.Sprintf(".timeout must be 1 or more, so the default of %ds is used", shellconfig.HookTimeout))
		case n > shellconfig.MaxHookTimeout:
			warn(fmt.Sprintf(".timeout=%s is over the most of %ds, so %ds is used", limit(shown(shellconfig.Timeout)),
				shellconfig.MaxHookTimeout, shellconfig.MaxHookTimeout))
			timeout = shellconfig.MaxHookTimeout
		default:
			timeout = n
		}
	}
	closed := false
	if value, given := entry[shellconfig.Block]; given {
		on, isBool := value.(bool)
		switch {
		case !isBool:
			warn(fmt.Sprintf(".fail_closed must be true or false (got %s), so it stays false and the hook fails open",
				show(shown(shellconfig.Block))))
		case on && !point.Blocking:
			warn(fmt.Sprintf(".fail_closed=true is ignored, as only events that can block take it (%s). The hook fails open on %s like any other hook.",
				hooks.PreToolCall, point.Name))
		default:
			closed = on
		}
	}
	text, _ := shown(shellconfig.Command).(string)
	return Spec{Event: point.Name, Command: command, Written: strings.TrimSpace(text),
		Matcher: r.matcher(profile, "shell hook", matcher, writ), Timeout: timeout, FailClosed: closed}, true
}

// Value a field of an entry as the settings write it holds, every ${NAME} in its place, nil for none
func writtenField(written any, field string) any {
	entry, _ := written.(map[string]any)
	return entry[field]
}

// Kind of a value read from the settings, as a warning names it
func kindOf(value any) string {
	switch value.(type) {
	case nil:
		return "NoneType"
	case string:
		return "str"
	case bool:
		return "bool"
	case int, int64:
		return "int"
	case float64:
		return "float"
	case []any:
		return "list"
	case map[string]any:
		return "dict"
	}
	return fmt.Sprintf("%T", value)
}

// Time limit as a warning shows it, as the settings write it: whole seconds as seconds, anything else as show shows it
func limit(value any) string {
	if n, whole := config.Whole(value); whole {
		return fmt.Sprintf("%ds", n)
	}
	return show(value)
}

// Value as a warning shows it: text quoted, true and false and nothing by name
func show(value any) string {
	switch v := value.(type) {
	case nil:
		return "nothing"
	case string:
		return "'" + strings.ReplaceAll(v, "'", `\'`) + "'"
	case bool:
		if v {
			return "True"
		}
		return "False"
	}
	return fmt.Sprint(value)
}
