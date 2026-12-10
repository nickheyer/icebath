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

// Maximum duration allowed when matching a tool name regex.
const matchTimeout = time.Second

// Matcher filters tool names for a hook or webhook, matching all tools when empty.
type Matcher struct {
	// Expanded pattern for matching and unexpanded pattern for display.
	Text, Written string
	// Compiled pattern, or nil when compilation failed (falls back to exact match).
	re *regexp2.Regexp
}

// matcher compiles text as a regex while keeping written for warning messages; invalid patterns fall back to exact matching.
func (r *Registrant) matcher(profile, kind, text, written string) Matcher {
	m := Matcher{Text: strings.TrimSpace(text), Written: strings.TrimSpace(written)}
	if m.Text == "" {
		return Matcher{}
	}
	re, err := regexp2.Compile(`\A(?:`+m.Text+`)\z`, regexp2.None)
	if err != nil {
		// Omit the compile error when written uses env vars so expanded values are not logged.
		why := ""
		if m.Written == m.Text {
			why = fmt.Sprintf(" (%v)", err)
		}
		r.warn(profile, fmt.Sprintf("%s matcher %s is not a valid regex%s; falling back to exact tool name match", kind,
			show(m.Written), why))
		return m
	}
	re.MatchTimeout = matchTimeout
	m.re = re
	return m
}

// Matches reports whether tool matches the matcher pattern.
func (m Matcher) Matches(tool string) (bool, error) {
	switch {
	case m.Text == "":
		return true, nil
	case m.re == nil:
		return tool == m.Text, nil
	}
	return m.re.MatchString(tool)
}

// Spec describes one configured shell hook entry.
type Spec struct {
	Event string
	// Expanded command executed by the hook and used as the approval digest key.
	Command string
	// Unexpanded command string from config, used for display and user lookup.
	Written string
	Matcher Matcher
	// Timeout in seconds.
	Timeout int
	// Whether failures block execution on blocking hook points.
	FailClosed bool
}

// key uniquely identifies a registered hook callback.
type key struct{ event, matcher, command string }

func (s Spec) key() key { return key{s.Event, s.Matcher.Text, s.Command} }

func (s Spec) pair() pair { return pair{s.Event, consentOf(s.Written, s.Command)} }

// specs parses configured shell hooks from raw (expanded) and written (unexpanded) config maps, returning whether all entries were valid.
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
			r.warn(profile, fmt.Sprintf("hook event %s is plugin-only because shell hooks cannot return its directive; skipping hook", show(event)))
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

// entry parses one hook entry, using written for unexpanded display values in warnings.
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
			warn(".matcher must be a regex string; ignoring")
		case !point.Tool:
			warn(fmt.Sprintf(".matcher=%s is ignored because only pre_tool_call and post_tool_call hooks support a matcher; firing on every %s event",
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
			warn(fmt.Sprintf(".timeout must be an integer (got %s); using default %ds", show(shown(shellconfig.Timeout)),
				shellconfig.HookTimeout))
		case n < 1:
			warn(fmt.Sprintf(".timeout must be at least 1; using default %ds", shellconfig.HookTimeout))
		case n > shellconfig.MaxHookTimeout:
			warn(fmt.Sprintf(".timeout=%s exceeds maximum of %ds; clamping to %ds", limit(shown(shellconfig.Timeout)),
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
			warn(fmt.Sprintf(".fail_closed must be a boolean (got %s); defaulting to false (fail-open)",
				show(shown(shellconfig.Block))))
		case on && !point.Blocking:
			warn(fmt.Sprintf(".fail_closed=true is ignored because only blocking events (%s) support it; failing open on %s",
				hooks.PreToolCall, point.Name))
		default:
			closed = on
		}
	}
	text, _ := shown(shellconfig.Command).(string)
	return Spec{Event: point.Name, Command: command, Written: strings.TrimSpace(text),
		Matcher: r.matcher(profile, "shell hook", matcher, writ), Timeout: timeout, FailClosed: closed}, true
}

// writtenField extracts field from an unexpanded config map, returning nil if absent.
func writtenField(written any, field string) any {
	entry, _ := written.(map[string]any)
	return entry[field]
}

// kindOf returns a readable type name for value in config warning messages.
func kindOf(value any) string {
	switch value.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case bool:
		return "bool"
	case int, int64:
		return "int"
	case float64:
		return "float"
	case []any:
		return "list"
	case map[string]any:
		return "map"
	}
	return fmt.Sprintf("%T", value)
}

// limit formats a configured timeout value for warning messages.
func limit(value any) string {
	if n, whole := config.Whole(value); whole {
		return fmt.Sprintf("%ds", n)
	}
	return show(value)
}

// show formats a config value for warning messages.
func show(value any) string {
	switch v := value.(type) {
	case nil:
		return "null"
	case string:
		return "'" + strings.ReplaceAll(v, "'", `\'`) + "'"
	case bool:
		if v {
			return "true"
		}
		return "false"
	}
	return fmt.Sprint(value)
}
