package hooks

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Hook specifies a user-configured shell hook to add.
type Hook struct {
	Event, Command, Matcher string
	Timeout                 int
	Block                   bool
}

// Valid config field keys for shell hooks and outbound webhooks.
var (
	hookFields    = []string{shellconfig.Command, shellconfig.Matcher, shellconfig.Timeout, shellconfig.Block}
	webhookFields = []string{shellconfig.URL, shellconfig.Posted, shellconfig.Name, shellconfig.Matcher, shellconfig.Timeout, shellconfig.Secret,
		shellconfig.SecretEnv}
)

// State returns the display label for the hook approval and drift state.
func (v View) State(acceptAll bool) string {
	switch {
	case v.Allowed && v.Drift == 1:
		return "Changed since you allowed it"
	case v.Allowed, acceptAll:
		return "Allowed"
	}
	return "Not allowed"
}

// State returns the display label for the webhook signing status.
func (t *Target) State() string {
	if t.Secret != "" {
		return "Signed"
	}
	return "Not signed"
}

// title returns the display title for a hook event.
func title(event string) string { return shellconfig.PointOf(event).Title }

// hooksOf returns a cloned slice of raw configured hook entries for event, preserving ${NAME} placeholders.
func hooksOf(cfg *config.Config, event string) []any {
	block, _ := cfg.Written(shellconfig.Events).(map[string]any)
	list, _ := block[event].([]any)
	return slices.Clone(list)
}

// running expands env variable references in command and trims surrounding whitespace.
func running(cfg *config.Config, command string) string {
	text, _ := cfg.Expanded(strings.TrimSpace(command)).(string)
	return strings.TrimSpace(text)
}

// placeOf returns the index of the entry matching command in list, or -1 if absent.
func placeOf(list []any, command string) int {
	return slices.IndexFunc(list, func(item any) bool {
		entry, _ := item.(map[string]any)
		text, _ := entry[shellconfig.Command].(string)
		return strings.TrimSpace(text) == command
	})
}

// Stored resolves a user-supplied hook command to its raw configured string by matching raw text, tilde-expanded paths, or env-expanded
// commands, falling back to the input command if no configured or allowlisted match exists.
func (r *Registrant) Stored(cfg *config.Config, event, command string) string {
	command = strings.TrimSpace(command)
	var specs []Spec
	var kept []string
	for _, spec := range r.Configured(cfg) {
		if event == "" || spec.Event == event {
			specs, kept = append(specs, spec), append(kept, spec.Written)
		}
	}
	if event == "" {
		allowed, _ := r.allowed(cfg)
		for _, consent := range slices.SortedFunc(maps.Keys(allowed), func(a, b pair) int { return strings.Compare(a.command, b.command) }) {
			if written := consent.written(); !slices.Contains(kept, written) {
				kept = append(kept, written)
			}
		}
	}
	if slices.Contains(kept, command) {
		return command
	}
	home := fsx.ExpandHome(command)
	for _, each := range kept {
		if fsx.ExpandHome(each) == home {
			return each
		}
	}
	for _, spec := range specs {
		if spec.Command == command || fsx.ExpandHome(spec.Command) == home {
			return spec.Written
		}
	}
	return command
}

// entry converts h into a config map, omitting fields that equal their default values.
func (h Hook) entry() map[string]any {
	entry := map[string]any{shellconfig.Command: strings.TrimSpace(h.Command)}
	if matcher := strings.TrimSpace(h.Matcher); matcher != "" {
		entry[shellconfig.Matcher] = matcher
	}
	if h.Timeout > 0 {
		entry[shellconfig.Timeout] = h.Timeout
	}
	if h.Block {
		entry[shellconfig.Block] = true
	}
	return entry
}

// AddHook appends a shell hook to event, optionally recording immediate approval, and returns a status summary.
func (r *Registrant) AddHook(cfg *config.Config, h Hook, allow bool) (string, error) {
	h.Command = strings.TrimSpace(h.Command)
	list := hooksOf(cfg, h.Event)
	if placeOf(list, h.Command) >= 0 {
		return "", &Refusal{Message: "A hook running " + h.Command + " already exists on " + title(h.Event) + "."}
	}
	if err := r.keepEvent(cfg, h.Event, append(list, h.entry())); err != nil {
		return "", err
	}
	said := "Added " + h.Command + " to " + title(h.Event) + "."
	switch {
	case allow:
		if err := r.record(cfg, h.Event, h.Command, running(cfg, h.Command)); err != nil {
			return "", err
		}
	case !cfg.GetBool(shellconfig.AutoAccept):
		said += " It will run once you approve it."
	}
	return said, nil
}

// EditHook updates specific fields on the matching hook while preserving existing comments, placeholders, and approval state across command
// renames. Setting a field to nil resets it to its default.
func (r *Registrant) EditHook(cfg *config.Config, event, command string, fields map[string]any) (string, error) {
	list := hooksOf(cfg, event)
	at := placeOf(list, command)
	if at < 0 {
		return "", &Refusal{Message: "Hook " + command + " was not found on " + title(event) + "."}
	}
	old, _ := list[at].(map[string]any)
	entry := maps.Clone(old)
	for field, value := range fields {
		if !slices.Contains(hookFields, field) {
			return "", &Refusal{Message: "Unknown hook setting " + field + "."}
		}
		if text, ok := value.(string); ok && field != shellconfig.Command {
			value = strings.TrimSpace(text)
		}
		if value == nil || value == "" && field != shellconfig.Command {
			delete(entry, field)
			continue
		}
		entry[field] = value
	}
	// Only rewrite the command field when modified so existing whitespace is preserved.
	to := command
	if _, changed := fields[shellconfig.Command]; changed {
		to, _ = entry[shellconfig.Command].(string)
		to = strings.TrimSpace(to)
		entry[shellconfig.Command] = to
	}
	if to != command && placeOf(list, to) >= 0 {
		return "", &Refusal{Message: "A hook running " + to + " already exists on " + title(event) + "."}
	}
	list[at] = entry
	if err := r.keepEvent(cfg, event, list); err != nil {
		return "", err
	}
	// Carry existing approval over when the command changes.
	if was, now := consentOf(command, running(cfg, command)), consentOf(to, running(cfg, to)); now != was {
		allowed, _ := r.allowed(cfg)
		if allowed[pair{event, was}] {
			if err := r.record(cfg, event, to, running(cfg, to)); err != nil {
				return "", err
			}
		}
		if err := r.forgetPair(cfg, event, was); err != nil {
			return "", err
		}
	}
	return edited(event, command, to, fields), nil
}

// edited summarizes which hook fields were modified.
func edited(event, command, to string, fields map[string]any) string {
	var changed []string
	for _, field := range hookFields {
		if _, set := fields[field]; set && (field != shellconfig.Command || to != command) {
			changed = append(changed, shellconfig.HookTitle(field))
		}
	}
	if len(changed) == 0 {
		return "No changes made to " + to + " on " + title(event) + "."
	}
	return "Updated " + strs.And(changed) + " for " + to + " on " + title(event) + "."
}

// ToolWords formats a pipe-delimited tool matcher into a readable list when it contains only plain tool names.
func ToolWords(pattern string) string {
	parts := strings.Split(pattern, "|")
	plain := plainName()
	for _, part := range parts {
		if !plain.MatchString(part) {
			return pattern
		}
	}
	return strs.And(parts)
}

// plainName matches literal tool identifiers with no regex metacharacters, compiled on first use.
var plainName = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[A-Za-z0-9_-]+$`) })

// Remove deletes hooks matching command from event along with their allowlist approvals, returning the count removed.
func (r *Registrant) Remove(cfg *config.Config, event, command string) (int, error) {
	list := hooksOf(cfg, event)
	kept := slices.DeleteFunc(slices.Clone(list), func(item any) bool { return placeOf([]any{item}, command) == 0 })
	removed := len(list) - len(kept)
	if removed == 0 {
		return 0, nil
	}
	var value []any
	if len(kept) > 0 {
		value = kept
	}
	if err := r.keepEvent(cfg, event, value); err != nil {
		return 0, err
	}
	return removed, r.forgetPair(cfg, event, consentOf(command, running(cfg, command)))
}

// forgetPair removes the allowlist entry matching event and command.
func (r *Registrant) forgetPair(cfg *config.Config, event, command string) error {
	return r.update(cfg, func(doc map[string]any) {
		list, _ := doc["approvals"].([]any)
		doc["approvals"] = slices.DeleteFunc(slices.Clone(list), func(item any) bool { return matches(item, &event, command) })
	})
}

// checkHook validates a raw configured hook entry after expanding variables, while keeping unexpanded text in error messages.
func checkHook(cfg *config.Config, event string, raw any) error {
	point, known := hooks.PointOf(event)
	if !known || point.NoShell {
		return &Refusal{Message: fmt.Sprintf("Unknown hook event %q.", event)}
	}
	entry, ok := raw.(map[string]any)
	if !ok {
		return &Refusal{Message: "Hook must be a map of named fields, such as {command: ~/hooks/check.sh}."}
	}
	for field := range entry {
		if !slices.Contains(hookFields, field) {
			return &Refusal{Message: "Unknown hook setting " + field + "."}
		}
	}
	used, _ := cfg.Expanded(entry).(map[string]any)
	if command, _ := used[shellconfig.Command].(string); strings.TrimSpace(command) == "" {
		return &Refusal{Message: "Hook requires a command, such as ~/hooks/check.sh."}
	}
	elsewhere := "Only " + title(hooks.PreToolCall) + " and " + title(hooks.PostToolCall) + " hooks can set Tools. This hook runs on " +
		title(event) + "."
	if err := checkMatcher(entry[shellconfig.Matcher], used[shellconfig.Matcher], point.Tool, elsewhere); err != nil {
		return err
	}
	if err := checkTimeout(used[shellconfig.Timeout], shellconfig.MaxHookTimeout, "Hook"); err != nil {
		return err
	}
	if value, given := used[shellconfig.Block]; given && value != nil {
		on, ok := value.(bool)
		switch {
		case !ok:
			return &Refusal{Message: "Block must be true or false."}
		case on && !point.Blocking:
			return &Refusal{Message: "Only " + title(hooks.PreToolCall) + " hooks can block tool calls. This hook runs on " + title(event) + "."}
		}
	}
	return nil
}

// checkMatcher validates an expanded tool matcher pattern, reporting written on syntax errors.
func checkMatcher(written, value any, tools bool, elsewhere string) error {
	if value == nil {
		return nil
	}
	text, ok := value.(string)
	switch {
	case !ok:
		return &Refusal{Message: "Tools is a pattern of tool names, such as terminal|write_file."}
	case strings.TrimSpace(text) == "":
		return nil
	case !tools:
		return &Refusal{Message: elsewhere}
	}
	if _, err := shellconfig.Pattern(strings.TrimSpace(text)); err != nil {
		shown, _ := written.(string)
		return &Refusal{Message: fmt.Sprintf("%q is not a valid tool pattern. Join names with |, such as terminal|write_file.", shown)}
	}
	return nil
}

// checkTimeout validates that a timeout value is an integer between 1 and most seconds.
func checkTimeout(value any, most int, what string) error {
	if value == nil {
		return nil
	}
	if n, whole := config.Whole(value); !whole || n < 1 || n > most {
		return &Refusal{Message: what + " timeout must be between 1 second and " + strs.Span(time.Duration(most)*time.Second) + "."}
	}
	return nil
}

// checkList validates all raw hook entries configured for event, including duplicate expanded commands.
func checkList(cfg *config.Config, event string, value any) error {
	if value == nil {
		return nil
	}
	if point, known := hooks.PointOf(event); !known || point.NoShell {
		return &Refusal{Message: fmt.Sprintf("Unknown hook event %q.", event)}
	}
	list, ok := value.([]any)
	if !ok {
		return &Refusal{Message: "Hooks for " + title(event) + " must be a list."}
	}
	seen := map[string]bool{}
	for _, item := range list {
		if err := checkHook(cfg, event, item); err != nil {
			return err
		}
		entry, _ := item.(map[string]any)
		command, _ := entry[shellconfig.Command].(string)
		runs := running(cfg, command)
		if seen[runs] {
			return &Refusal{Message: "A hook running " + strings.TrimSpace(command) + " already exists on " + title(event) + "."}
		}
		seen[runs] = true
	}
	return nil
}

// keepEvent validates and writes list to the config entry for event, removing the key if empty.
func (r *Registrant) keepEvent(cfg *config.Config, event string, list []any) error {
	if err := checkList(cfg, event, list); err != nil {
		return err
	}
	var value any
	if len(list) > 0 {
		value = list
	}
	return cfg.Set(shellconfig.Events+"."+event, value)
}

// eventAt splits a setting key under shellconfig.Events into its event name and nested subpath.
func eventAt(key string) (event, path string) {
	rest := strings.TrimPrefix(strings.TrimPrefix(key, shellconfig.Events), ".")
	event, path, _ = strings.Cut(rest, ".")
	return event, path
}

// checkEvents validates a config write under shellconfig.Events.
func (r *Registrant) checkEvents(cfg *config.Config, key string, value any) error {
	event, path := eventAt(key)
	switch {
	case path != "":
		return &Refusal{Message: "Update hooks by setting the full event list."}
	case event != "":
		return checkList(cfg, event, value)
	case value == nil:
		return nil
	}
	table, ok := value.(map[string]any)
	if !ok {
		return &Refusal{Message: "Hooks must be grouped by event, each mapping to a list of hooks."}
	}
	for name, list := range table {
		if err := checkList(cfg, name, list); err != nil {
			return err
		}
	}
	return nil
}

// writeEvents validates and applies a config write under shellconfig.Events.
func (r *Registrant) writeEvents(cfg *config.Config, key string, value any) (bool, error) {
	if err := r.checkEvents(cfg, key, value); err != nil {
		return true, err
	}
	if event, _ := eventAt(key); event != "" {
		list, _ := value.([]any)
		return true, r.keepEvent(cfg, event, list)
	}
	return true, cfg.Set(shellconfig.Events, value)
}

// webhookEntry returns a mutable copy of the raw configured webhook map for key, or nil if missing.
func webhookEntry(cfg *config.Config, key string) map[string]any {
	table, _ := cfg.Written(shellconfig.Outbound).(map[string]any)
	entry, ok := table[key].(map[string]any)
	if !ok {
		return nil
	}
	return maps.Clone(entry)
}

// webhookKey derives a unique config key from the hostname of address.
func webhookKey(cfg *config.Config, address string) string {
	base := "webhook"
	if parsed, err := url.Parse(address); err == nil && parsed.Hostname() != "" {
		base = strings.Trim(nonName().ReplaceAllString(strings.ToLower(parsed.Hostname()), "-"), "-")
	}
	if base == "" {
		base = "webhook"
	}
	table, _ := cfg.Written(shellconfig.Outbound).(map[string]any)
	key := base
	for n := 2; table[key] != nil; n++ {
		key = base + "-" + strconv.Itoa(n)
	}
	return key
}

// nonName matches characters disallowed in generated webhook keys, compiled on first use.
var nonName = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`[^a-z0-9_-]+`) })

// items normalizes []any or []string config values into []any.
func items(value any) []any {
	switch list := value.(type) {
	case []any:
		return list
	case []string:
		out := make([]any, len(list))
		for i, item := range list {
			out[i] = item
		}
		return out
	}
	return nil
}

// AddWebhook validates and stores a new outbound webhook, returning its generated key and status message.
func (r *Registrant) AddWebhook(cfg *config.Config, address string, events []string) (string, string, error) {
	address = strings.TrimSpace(address)
	entry := map[string]any{shellconfig.URL: address, shellconfig.Posted: items(events)}
	if err := checkWebhook(cfg, entry); err != nil {
		return "", "", err
	}
	key := webhookKey(cfg, address)
	if err := cfg.SetNamed(shellconfig.Outbound, entry, key); err != nil {
		return "", "", err
	}
	return key, "Added webhook for " + address + " (" + strs.Count(len(events), "event") + ").", nil
}

// EditWebhook updates a single field on webhook key, resetting to default when value is nil or empty.
func (r *Registrant) EditWebhook(cfg *config.Config, key, field string, value any) (string, error) {
	entry := webhookEntry(cfg, key)
	switch {
	case entry == nil:
		return "", &Refusal{Message: "Webhook " + key + " was not found."}
	case !slices.Contains(webhookFields, field):
		return "", &Refusal{Message: "Unknown webhook setting " + field + "."}
	}
	if list := items(value); list != nil {
		value = list
	}
	if text, ok := value.(string); ok {
		value = strings.TrimSpace(text)
	}
	// Preserve existing secret when the UI echoes back the masked placeholder.
	if field == shellconfig.Secret && value == config.Hidden {
		address, _ := entry[shellconfig.URL].(string)
		return "No changes made to webhook for " + address + ".", nil
	}
	// Treat a timeout of 0 as clearing the field to its default.
	if n, whole := config.Whole(value); field == shellconfig.Timeout && whole && n == 0 {
		value = nil
	}
	if value == nil || value == "" {
		delete(entry, field)
		value = nil
	} else {
		entry[field] = value
	}
	if err := checkWebhook(cfg, entry); err != nil {
		return "", err
	}
	// Use SetNamed because user-defined webhook keys may contain dots.
	if err := cfg.SetNamed(shellconfig.Outbound, value, key, field); err != nil {
		return "", err
	}
	return webhookEdited(entry, field), nil
}

// webhookEdited formats a status summary for a webhook field update.
func webhookEdited(entry map[string]any, field string) string {
	address, _ := entry[shellconfig.URL].(string)
	said := "Updated " + shellconfig.WebhookTitle(field) + " for webhook " + address + "."
	// Remind the user when SecretEnv overrides an inline Secret.
	if variable, _ := entry[shellconfig.SecretEnv].(string); field == shellconfig.Secret && variable != "" {
		said += " Clear " + shellconfig.WebhookTitle(shellconfig.SecretEnv) + " to sign posts with this secret."
	}
	return said
}

// RemoveWebhook deletes webhook key from settings and returns a status message.
func (r *Registrant) RemoveWebhook(cfg *config.Config, key string) (string, error) {
	entry := webhookEntry(cfg, key)
	if entry == nil {
		return "", &Refusal{Message: "Webhook " + key + " was not found."}
	}
	if err := cfg.SetNamed(shellconfig.Outbound, nil, key); err != nil {
		return "", err
	}
	address, _ := entry[shellconfig.URL].(string)
	return "Removed webhook for " + address + ".", nil
}

// TestWebhook sends a signed sample event to webhook key and returns success, HTTP status, and a summary message.
func (r *Registrant) TestWebhook(ctx context.Context, cfg *config.Config, key string) (bool, int, string, error) {
	target := r.Target(cfg, key)
	if target == nil {
		return false, 0, "", &Refusal{Message: "Webhook " + key + " is missing or misconfigured."}
	}
	event := target.Events[0]
	id := strs.Random(16)
	text, err := postBody(ctx, cfg, event, Sample(event, ""), id)
	if err != nil {
		return false, 0, "", err
	}
	status, _, err := r.outbound.send(delivery(cfg, event, target, []byte(text), id))
	switch {
	case err != nil:
		return false, 0, "Failed to reach " + target.Address + ": " + strs.Sentence(err.Error()), nil
	case status >= 200 && status < 300:
		return true, status, fmt.Sprintf("Sent sample %s event to %s (HTTP %d %s).", title(event), target.Address, status,
			http.StatusText(status)), nil
	}
	return false, status, fmt.Sprintf("%s responded to sample %s event with HTTP %d %s.", target.Address, title(event), status,
		http.StatusText(status)), nil
}

// checkWebhook validates a raw webhook entry after expanding variables, keeping unexpanded values in error messages.
func checkWebhook(cfg *config.Config, raw any) error {
	entry, ok := raw.(map[string]any)
	if !ok {
		return &Refusal{Message: "Webhook must be a map of named fields, such as {url: https://example.com/hooks, events: [post_tool_call]}."}
	}
	for field, value := range entry {
		if !slices.Contains(webhookFields, field) {
			return &Refusal{Message: "Unknown webhook setting " + field + "."}
		}
		if _, text := value.(string); !text && value != nil && slices.Contains([]string{shellconfig.URL, shellconfig.Name, shellconfig.Secret,
			shellconfig.SecretEnv}, field) {
			return &Refusal{Message: "Webhook " + field + " must be a string."}
		}
	}
	used, _ := cfg.Expanded(entry).(map[string]any)
	address, _ := used[shellconfig.URL].(string)
	lower := strings.ToLower(strings.TrimSpace(address))
	if !strings.HasPrefix(lower, "https://") && !strings.HasPrefix(lower, "http://") || len(lower) <= len("https://") {
		return &Refusal{Message: "Webhook URL must start with https:// or http://."}
	}
	written := items(entry[shellconfig.Posted])
	var events []string
	for i, item := range items(used[shellconfig.Posted]) {
		name, _ := item.(string)
		if _, known := hooks.PointOf(name); !known {
			if i < len(written) {
				item = written[i]
			}
			return &Refusal{Message: fmt.Sprintf("Unknown webhook event %q.", item)}
		}
		events = append(events, name)
	}
	if len(events) == 0 {
		return &Refusal{Message: "Webhook requires at least one event."}
	}
	if err := checkMatcher(entry[shellconfig.Matcher], used[shellconfig.Matcher], toolScoped(events), "Only webhooks for "+
		title(hooks.PreToolCall)+" or "+title(hooks.PostToolCall)+" can filter by tools."); err != nil {
		return err
	}
	return checkTimeout(used[shellconfig.Timeout], shellconfig.MaxPostTimeout, "Webhook post")
}

// webhookAt splits a setting key under shellconfig.Outbound into its webhook name and field name.
func webhookAt(key string) (name, field string) {
	rest := strings.TrimPrefix(strings.TrimPrefix(key, shellconfig.Outbound), ".")
	name, field, _ = strings.Cut(rest, ".")
	return name, field
}

// checkOutbound validates a config write under shellconfig.Outbound.
func (r *Registrant) checkOutbound(cfg *config.Config, key string, value any) error {
	name, field := webhookAt(key)
	switch {
	case field != "":
		entry := webhookEntry(cfg, name)
		if entry == nil {
			return &Refusal{Message: "Webhook " + name + " was not found."}
		}
		if value == nil {
			delete(entry, field)
		} else {
			entry[field] = value
		}
		return checkWebhook(cfg, entry)
	case name != "":
		if value == nil {
			return nil
		}
		return checkWebhook(cfg, value)
	case value == nil:
		return nil
	}
	table, ok := value.(map[string]any)
	if !ok {
		return &Refusal{Message: "Webhooks must be a map of names to webhook configurations."}
	}
	for _, entry := range table {
		if err := checkWebhook(cfg, entry); err != nil {
			return err
		}
	}
	return nil
}

// writeOutbound validates and applies a config write under shellconfig.Outbound while preserving masked secrets.
func (r *Registrant) writeOutbound(cfg *config.Config, key string, value any) (bool, error) {
	name, field := webhookAt(key)
	switch {
	case field != "":
		_, err := r.EditWebhook(cfg, name, field, value)
		return true, err
	case name != "" && value == nil:
		_, err := r.RemoveWebhook(cfg, name)
		return true, err
	case name != "":
		value = unmasked(cfg, name, value)
	default:
		if table, ok := value.(map[string]any); ok {
			kept := make(map[string]any, len(table))
			for each, entry := range table {
				kept[each] = unmasked(cfg, each, entry)
			}
			value = kept
		}
	}
	if err := r.checkOutbound(cfg, key, value); err != nil {
		return true, err
	}
	return true, cfg.Set(key, value)
}

// unmasked restores the stored secret when value contains the masked placeholder instead of a new secret.
func unmasked(cfg *config.Config, name string, value any) any {
	entry, ok := value.(map[string]any)
	if !ok || entry[shellconfig.Secret] != config.Hidden {
		return value
	}
	out := maps.Clone(entry)
	held, _ := cfg.Stored(shellconfig.Outbound + "." + name + "." + shellconfig.Secret).(string)
	if held == "" || held == config.Hidden {
		delete(out, shellconfig.Secret)
	} else {
		out[shellconfig.Secret] = held
	}
	return out
}

// renameEvent moves an event hook list to a new event key, preserving comments, placeholders, and hook approvals.
func (r *Registrant) renameEvent(cfg *config.Config, key, to string) (bool, error) {
	event, path := eventAt(key)
	switch {
	case event == "" || path != "":
		return true, &Refusal{Message: "Only an entire event entry can be moved to another event."}
	case to == event:
		return true, nil
	}
	if point, known := hooks.PointOf(to); !known || point.NoShell {
		return true, &Refusal{Message: fmt.Sprintf("Unknown hook event %q.", to)}
	}
	block, _ := cfg.Written(shellconfig.Events).(map[string]any)
	list, there := block[event]
	if !there {
		return true, &Refusal{Message: "No hooks configured on " + title(event) + "."}
	}
	if _, taken := block[to]; taken {
		return true, &Refusal{Message: title(to) + " already has hooks. Move each hook individually."}
	}
	if err := checkList(cfg, to, list); err != nil {
		return true, err
	}
	var commands []string
	for _, spec := range r.Configured(cfg) {
		if spec.Event == event {
			commands = append(commands, spec.pair().command)
		}
	}
	if err := cfg.Move(key, to); err != nil {
		return true, err
	}
	return true, r.moveConsent(cfg, event, to, commands)
}

// renameWebhook renames a webhook entry while preserving its position, comments, and variable references.
func (r *Registrant) renameWebhook(cfg *config.Config, key, to string) (bool, error) {
	name, field := webhookAt(key)
	switch {
	case name == "" || field != "":
		return true, &Refusal{Message: "Only a webhook entry can be renamed, not its fields."}
	case to == name:
		return true, nil
	}
	entry := webhookEntry(cfg, name)
	switch {
	case entry == nil:
		return true, &Refusal{Message: "Webhook " + name + " was not found."}
	case webhookEntry(cfg, to) != nil:
		return true, &Refusal{Message: "Webhook " + to + " already exists."}
	}
	if err := checkWebhook(cfg, entry); err != nil {
		return true, err
	}
	return true, cfg.Move(key, to)
}

// Guard registers validation, write, and rename guards for shell hooks and outbound webhooks on cfg.
func (r *Registrant) Guard(cfg *config.Config) {
	cfg.Guard(shellconfig.Events, config.Guard{Check: r.checkEvents, Write: r.writeEvents, Rename: r.renameEvent})
	cfg.Guard(shellconfig.Outbound, config.Guard{Check: r.checkOutbound, Write: r.writeOutbound, Rename: r.renameWebhook})
}
