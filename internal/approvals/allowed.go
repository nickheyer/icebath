package approvals

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cast"

	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Allowlist entry kinds, listed in display order (each group sorted alphabetically).
const (
	KindAction  = "kind"
	KindPattern = "pattern"
	KindCommand = "command"
)

// Entry is one allowlist item as the approvals RPCs and the /approvals verbs give it.
type Entry struct {
	// Value is the raw allowlist string, preserving any ${NAME} variable references.
	Value string
	// Kind is KindAction, KindPattern, or KindCommand based on the resolved entry text.
	Kind string
	// Title is the kind's title for an action kind, otherwise equal to Value.
	Title string
	// Through summarizes what the entry permits.
	Through string
	// About describes the action kind an entry names directly, empty otherwise.
	About string
	// Referencing is true when the entry refers to environment variables or stored values with ${NAME}.
	Referencing bool
	// Unset names the references of the entry that resolve to nothing, empty when every reference resolves.
	Unset string
}

// Risky registers the callback returning risky action kinds used in the allowlist.
func (a *Approvals) Risky(kinds func() []config.Option) {
	a.risks = kinds
}

// Kinds returns the registered risky action kinds.
func (a *Approvals) Kinds() []config.Option {
	if a.risks == nil {
		return nil
	}
	return a.risks()
}

// byValue indexes action kinds by value, keeping the first entry for duplicate values.
func byValue(kinds []config.Option) map[string]config.Option {
	out := make(map[string]config.Option, len(kinds))
	for _, kind := range kinds {
		if _, taken := out[kind.Value]; !taken {
			out[kind.Value] = kind
		}
	}
	return out
}

// kindOf classifies a single resolved allowlist entry against known action kinds.
func kindOf(entry string, kinds map[string]config.Option) string {
	switch _, kind := kinds[entry]; {
	case kind:
		return KindAction
	case strings.ContainsAny(entry, "*?["):
		return KindPattern
	}
	return KindCommand
}

// kindOfAll classifies an entry by selecting the broadest kind among its expanded values, or falls back to written when unexpanded.
func kindOfAll(written string, used []string, kinds map[string]config.Option) string {
	if len(used) == 0 {
		return kindOf(written, kinds)
	}
	kind := KindCommand
	for _, each := range used {
		if found := kindOf(each, kinds); place(found) < place(kind) {
			kind = found
		}
	}
	return kind
}

// place returns the sort order index for an entry kind.
func place(kind string) int {
	return slices.Index([]string{KindAction, KindPattern, KindCommand}, kind)
}

// items returns the configured list items for key in source precedence order.
func items(cfg *config.Config, key string) []config.Item {
	return cfg.Items(key)
}

// uses returns the trimmed, non-empty expanded values for held.
func uses(held config.Item) []string {
	var out []string
	for _, used := range held.Used {
		if used = strings.TrimSpace(used); used != "" {
			out = append(out, used)
		}
	}
	return out
}

// alone reports whether held equals entry directly or expands solely to entry.
func alone(each config.Item, entry string) bool {
	used := uses(each)
	return strings.TrimSpace(each.Written) == entry || len(used) == 1 && used[0] == entry
}

// raws extracts the underlying raw values from held so unmodified items preserve formatting.
func raws(held []config.Item) []any {
	out := make([]any, len(held))
	for i, each := range held {
		out[i] = each.Raw
	}
	return out
}

// count returns the number of unique non-empty written entries in held.
func count(held []config.Item) int {
	seen := map[string]bool{}
	for _, each := range held {
		if text := strings.TrimSpace(each.Written); text != "" {
			seen[text] = true
		}
	}
	return len(seen)
}

// trimmed returns deduplicated, trimmed, non-empty entries in order.
func trimmed(entries []string) []string {
	var out []string
	for _, entry := range entries {
		if entry = strings.TrimSpace(entry); entry != "" && !slices.Contains(out, entry) {
			out = append(out, entry)
		}
	}
	return out
}

// fresh returns entries not already covered by held (either as written or expanded).
func fresh(held []config.Item, entries []string) []string {
	var out []string
	for _, entry := range trimmed(entries) {
		if !slices.ContainsFunc(held, func(each config.Item) bool { return each.Is(entry) }) {
			out = append(out, entry)
		}
	}
	return out
}

// appended returns the raw items followed by added entries.
func appended(held []config.Item, added []string) []any {
	list := raws(held)
	for _, entry := range added {
		list = append(list, entry)
	}
	return list
}

// Allowed returns the profile's allowlist entries in display order.
func (a *Approvals) Allowed(cfg *config.Config) []Entry {
	return a.Listed(cfg, a.Kinds())
}

// Listed returns unique allowlist entries for cfg, preserving ${NAME} references, sorted by kind and value against the supplied kinds.
func (a *Approvals) Listed(cfg *config.Config, kinds []config.Option) []Entry {
	known := byValue(kinds)
	_, setting, _ := cfg.Setting(approvalsconfig.Allowlist)
	var out []Entry
	seen := map[string]bool{}
	for _, held := range items(cfg, approvalsconfig.Allowlist) {
		value := strings.TrimSpace(held.Written)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		referring := config.Referencing(value)
		entry := Entry{Value: value, Kind: kindOfAll(value, uses(held), known), Title: value, Referencing: referring}
		switch entry.Kind {
		case KindAction:
			entry.Through = "All actions of this kind"
			if !referring {
				kind := known[value]
				entry.Title, entry.About = kind.Title, kind.About
			}
		case KindPattern:
			entry.Through = "Every matching command"
		default:
			entry.Through = "Exact command"
		}
		if referring {
			entry.Unset = cfg.Unset(setting, value)
		}
		out = append(out, entry)
	}
	slices.SortStableFunc(out, func(x, y Entry) int {
		return cmp.Or(cmp.Compare(place(x.Kind), place(y.Kind)), strings.Compare(x.Value, y.Value))
	})
	return out
}

// Count returns the number of unique allowlist entries in cfg.
func (a *Approvals) Count(cfg *config.Config) int {
	return count(items(cfg, approvalsconfig.Allowlist))
}

// Allow appends entries not already present in the profile allowlist, returning newly added entries and the updated total count.
func (a *Approvals) Allow(cfg *config.Config, entries []string) ([]string, int, error) {
	a.allow.Lock()
	defer a.allow.Unlock()
	var added []string
	size := 0
	err := cfg.Edit(approvalsconfig.Allowlist, func(raw any) (any, error) {
		held := cfg.ItemsOf(approvalsconfig.Allowlist, raw)
		added = fresh(held, entries)
		size = count(held) + len(added)
		if len(added) == 0 {
			return raw, nil
		}
		return appended(held, added), nil
	})
	if err != nil {
		return nil, 0, err
	}
	return added, size, nil
}

// Forbid appends command globs not already present in the profile deny list and returns the newly added entries.
func (a *Approvals) Forbid(cfg *config.Config, entries []string) ([]string, error) {
	a.allow.Lock()
	defer a.allow.Unlock()
	var added []string
	err := cfg.Edit(approvalsconfig.Deny, func(raw any) (any, error) {
		held := cfg.ItemsOf(approvalsconfig.Deny, raw)
		if added = fresh(held, entries); len(added) == 0 {
			return raw, nil
		}
		return appended(held, added), nil
	})
	if err != nil {
		return nil, err
	}
	return added, nil
}

// Unforbid removes matching entries from the deny list, returning true if modified. Fails without modifying if an entry belongs to a
// multi-rule item (such as a variable expansion) that blocks additional commands.
func (a *Approvals) Unforbid(cfg *config.Config, entries []string) (bool, error) {
	a.allow.Lock()
	defer a.allow.Unlock()
	gone := trimmed(entries)
	if len(gone) == 0 {
		return false, nil
	}
	took := false
	err := cfg.Edit(approvalsconfig.Deny, func(raw any) (any, error) {
		held := cfg.ItemsOf(approvalsconfig.Deny, raw)
		kept := []any{}
		for _, each := range held {
			switch {
			case slices.ContainsFunc(gone, func(entry string) bool { return alone(each, entry) }):
			case slices.ContainsFunc(gone, each.Is):
				named := slices.DeleteFunc(slices.Clone(gone), func(entry string) bool { return !each.Is(entry) })
				written := strings.TrimSpace(each.Written)
				return nil, fmt.Errorf("%s blocks more than %s; nothing was unblocked. Edit %s directly.", written, strs.Or(named),
					written)
			default:
				kept = append(kept, each.Raw)
			}
		}
		if took = len(kept) < len(held); !took {
			return raw, nil
		}
		return kept, nil
	})
	if err != nil {
		return false, err
	}
	return took, nil
}

// Disallow removes matching entries from the profile allowlist, returning true if modified.
func (a *Approvals) Disallow(cfg *config.Config, entries []string) (bool, error) {
	a.allow.Lock()
	defer a.allow.Unlock()
	gone := trimmed(entries)
	if len(gone) == 0 {
		return false, nil
	}
	took := false
	err := cfg.Edit(approvalsconfig.Allowlist, func(raw any) (any, error) {
		held := cfg.ItemsOf(approvalsconfig.Allowlist, raw)
		kept := []any{}
		for _, each := range held {
			if !slices.ContainsFunc(gone, each.Is) {
				kept = append(kept, each.Raw)
			}
		}
		if took = len(kept) < len(held); !took {
			return raw, nil
		}
		return kept, nil
	})
	if err != nil {
		return false, err
	}
	return took, nil
}

// Change atomically replaces an existing allowlist entry with entry, preserving position and rejecting duplicates or partial variable matches.
func (a *Approvals) Change(cfg *config.Config, old, entry string) error {
	a.allow.Lock()
	defer a.allow.Unlock()
	old, entry = strings.TrimSpace(old), strings.TrimSpace(entry)
	switch {
	case entry == "":
		return errors.New("Enter a command or pattern.")
	case entry == old:
		return nil
	case old == "":
		return errors.New("Specify the allowed command or pattern to change.")
	}
	return cfg.Edit(approvalsconfig.Allowlist, func(raw any) (any, error) {
		held := cfg.ItemsOf(approvalsconfig.Allowlist, raw)
		match := func(each config.Item) bool { return strings.TrimSpace(each.Written) == old }
		if !slices.ContainsFunc(held, match) {
			match = func(each config.Item) bool { return alone(each, old) }
		}
		at := slices.IndexFunc(held, match)
		if at < 0 {
			if within := slices.IndexFunc(held, func(each config.Item) bool { return each.Is(old) }); within >= 0 {
				return nil, fmt.Errorf("%s is covered by %s; edit %s instead.", old,
					strings.TrimSpace(held[within].Written), strings.TrimSpace(held[within].Written))
			}
			return nil, fmt.Errorf("%s is no longer in the allowlist.", old)
		}
		list := make([]any, 0, len(held))
		for i, each := range held {
			switch {
			case i == at:
				list = append(list, entry)
			case match(each):
			case each.Is(entry):
				return nil, fmt.Errorf("%s is already allowed.", entry)
			default:
				list = append(list, each.Raw)
			}
		}
		return list, nil
	})
}

// writeAllowlist validates and deduplicates whole-list allowlist writes while preserving untouched raw items and variable references.
func (a *Approvals) writeAllowlist(cfg *config.Config, key string, value any) (bool, error) {
	if key != cfg.Key(approvalsconfig.Allowlist) {
		return false, nil
	}
	a.allow.Lock()
	defer a.allow.Unlock()
	if value == nil {
		return true, cfg.Set(approvalsconfig.Allowlist, nil)
	}
	_, setting, _ := cfg.Setting(approvalsconfig.Allowlist)
	// Convert []string to []any so setting.Check validates each element uniformly.
	if texts, ok := value.([]string); ok {
		list := make([]any, len(texts))
		for i, text := range texts {
			list[i] = text
		}
		value = list
	}
	checked, err := setting.Check(value)
	if err != nil {
		return true, err
	}
	sent, _ := checked.([]string)
	return true, cfg.Edit(approvalsconfig.Allowlist, func(raw any) (any, error) {
		held := cfg.ItemsOf(approvalsconfig.Allowlist, raw)
		if config.Equal(value, raws(held)) {
			return raw, nil
		}
		list := make([]any, 0, len(sent))
		var seen []string
		for _, text := range sent {
			entry := strings.TrimSpace(text)
			if entry == "" || slices.Contains(seen, entry) {
				continue
			}
			seen = append(seen, entry)
			if at := slices.IndexFunc(held, func(each config.Item) bool { return each.Written == text }); at >= 0 {
				list = append(list, held[at].Raw)
			} else {
				list = append(list, entry)
			}
		}
		if config.Equal(list, raws(held)) {
			return raw, nil
		}
		return list, nil
	})
}

// ErrModes is returned when an approval mode string is not recognized.
var ErrModes = fmt.Errorf("Mode must be %s, %s, or %s.", approvalsconfig.Manual, approvalsconfig.Smart, approvalsconfig.Off)

func moded(text string) bool {
	switch text {
	case approvalsconfig.Manual, approvalsconfig.Smart, approvalsconfig.Off:
		return true
	}
	return false
}

// checkMode validates approvals.mode, allowing valid literals or variable references that expand to a valid mode.
func checkMode(cfg *config.Config, _ string, value any) error {
	text, ok := value.(string)
	switch {
	case value == nil, ok && moded(text):
		return nil
	case !ok || !config.Referencing(text):
		return ErrModes
	}
	if moded(strings.ToLower(strings.TrimSpace(cast.ToString(cfg.Expanded(text))))) {
		return nil
	}
	_, setting, _ := cfg.Setting(approvalsconfig.Mode)
	if unset := cfg.Unset(setting, text); unset != "" {
		return errors.New(ErrModes.Error() + " " + unset)
	}
	return fmt.Errorf("%s is not a valid mode. %s", text, ErrModes.Error())
}

// writeMode delegates approvals.mode writes through SetMode; nil resets fall back to default handling.
func (a *Approvals) writeMode(cfg *config.Config, _ string, value any) (bool, error) {
	if value == nil {
		return false, nil
	}
	mode, _ := value.(string)
	_, err := a.SetMode(cfg, mode)
	return true, err
}

// ModeShown returns the display title for the active mode, or the unexpanded variable reference if configured via reference.
func ModeShown(cfg *config.Config) string {
	if written := strings.TrimSpace(cast.ToString(cfg.Written(approvalsconfig.Mode))); config.Referencing(written) {
		return written
	}
	return ModeTitle(cfg, Mode(cfg))
}

// ModeTitle returns the title the options of the approvals.mode setting give mode, or mode itself when none does.
func ModeTitle(cfg *config.Config, mode string) string {
	if _, setting, ok := cfg.Setting(approvalsconfig.Mode); ok && setting.Options != nil {
		for _, option := range setting.Options() {
			if option.Value == mode {
				return option.Title
			}
		}
	}
	return mode
}

// SetMode updates approvals.mode in cfg and returns a status note, including any active override notice.
func (a *Approvals) SetMode(cfg *config.Config, mode string) (string, error) {
	mode = strings.TrimSpace(mode)
	said := mode
	if !config.Referencing(mode) {
		mode = strings.ToLower(mode)
		said = ModeTitle(cfg, mode)
	}
	if mode == "" {
		return "", ErrModes
	}
	if err := checkMode(cfg, approvalsconfig.Mode, mode); err != nil {
		return "", err
	}
	if err := cfg.Set(approvalsconfig.Mode, mode); err != nil {
		return "", err
	}
	note := "Mode is now " + said + "."
	if winning := a.Winning(cfg); winning != "" {
		return note + " " + winning, nil
	}
	return note, nil
}

// DefaultWord clears any explicit mode override so a profile returns to its default mode and a session follows its profile.
const DefaultWord = "default"

// ResetMode takes approvals.mode of cfg back to the default mode by removing what the profile's settings say, and returns a status
// note, including any active override notice.
func (a *Approvals) ResetMode(cfg *config.Config) (string, error) {
	if err := cfg.Set(approvalsconfig.Mode, nil); err != nil {
		return "", err
	}
	note := "Mode is the default again, " + ModeShown(cfg) + "."
	if winning := a.Winning(cfg); winning != "" {
		return note + " " + winning, nil
	}
	return note, nil
}

// Winning returns a description of any active override (ICEBATH_YOLO_MODE, managed policy, or environment variable) taking precedence
// over Mode. A mode the managed policy pins that asks more than off wins over ICEBATH_YOLO_MODE too.
func (a *Approvals) Winning(cfg *config.Config) string {
	if a.Launching(cfg) {
		return ErrLaunched.Error()
	}
	_, setting, _ := cfg.Setting(approvalsconfig.Mode)
	switch source, variable := cfg.Source(setting); source {
	case config.FromManaged:
		return cfg.Pinner() + " overrides Mode to " + ModeShown(cfg) + "."
	case config.FromEnvironment:
		return "Environment variable " + variable + " overrides Mode to " + ModeShown(cfg) + "."
	}
	return ""
}

// Skip toggles per-session approval skipping for session id using cfg and returns the status message.
// Turning it on is refused while managed policy pins a stricter mode than off.
func (a *Approvals) Skip(cfg *config.Config, id string, on bool) (string, error) {
	switch {
	case id == "":
		return "", errors.New(approvalsconfig.NoSession)
	case on && belowPin(cfg, approvalsconfig.Off):
		return "", pinRefusal(cfg)
	case !on && a.Launching(cfg):
		return "", ErrLaunched
	}
	prev := a.SessionMode(id)
	a.SetYolo(id, on)
	if !on && prev != "" && prev != approvalsconfig.Off {
		return "This session now follows the profile approval mode.", nil
	}
	return SkipNote(on), nil
}

// SetSessionMode sets or clears an explicit per-session approval mode ("manual", "smart", "off", or "") for session id using cfg
// and returns a confirmation note. Modes less strict than a managed policy pin are refused, while stricter or equal modes and clearing
// the override back to profile default are accepted.
func (a *Approvals) SetSessionMode(cfg *config.Config, id, mode string) (string, error) {
	if id == "" {
		return "", errors.New(approvalsconfig.NoSessionMode)
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != "" && !moded(mode) {
		return "", ErrModes
	}
	if mode != "" && belowPin(cfg, mode) {
		return "", pinRefusal(cfg)
	}
	if a.Launching(cfg) && mode != approvalsconfig.Off {
		return "", ErrLaunched
	}
	a.setMode(id, mode)
	switch mode {
	case approvalsconfig.Off:
		return "This session now runs commands without asking.", nil
	case approvalsconfig.Smart:
		return "This session now uses smart approvals.", nil
	case approvalsconfig.Manual:
		return "This session now asks manually before risky commands.", nil
	default:
		return "This session now follows the profile approval mode.", nil
	}
}

// ErrLaunched is returned when changing session approval prompts while ICEBATH_YOLO_MODE is set for the process.
var ErrLaunched = errors.New("icebath started with ICEBATH_YOLO_MODE set, so no session asks for approval until restart.")

// SkipNote returns the confirmation note after toggling per-session approval skipping.
func SkipNote(on bool) string {
	if on {
		return approvalsconfig.SkipTitle + " is now On. The agent runs every command without asking."
	}
	return approvalsconfig.SkipTitle + " is now Off. The agent asks again before risky commands."
}

// SkipKept returns the notice the server gives when a session resumes with persisted yolo mode enabled.
func SkipKept() string {
	return approvalsconfig.SkipTitle + " is still On. The agent runs every command without asking."
}

// ModeKept returns the notice the server gives when a session with a stored approval mode loads: SkipKept for off, the mode title for
// manual or smart, or "" when no mode is stored.
func ModeKept(cfg *config.Config, mode string) string {
	switch mode {
	case approvalsconfig.Off:
		return SkipKept()
	case approvalsconfig.Manual, approvalsconfig.Smart:
		return "This session still uses " + ModeTitle(cfg, mode) + "."
	}
	return ""
}

// Standing formats the active approval mode, any winning override (Winning), and any governing session override (Own, EffectiveMode).
// Session overrides win over profile settings and environment overrides, and apply alongside managed pins only when at least as strict.
// When launched with approvals globally disabled via ICEBATH_YOLO_MODE, session overrides have no effect and are omitted.
func (a *Approvals) Standing(cfg *config.Config, id string) string {
	said := "Mode is " + ModeShown(cfg) + "."
	if winning := a.Winning(cfg); winning != "" {
		said += " " + winning
	}
	switch own := a.Own(cfg, id); {
	case a.Launching(cfg):
	case own == approvalsconfig.Off:
		said += " " + approvalsconfig.SkipTitle + " is On."
	case own != "":
		said += " This session uses " + ModeTitle(cfg, own) + "."
	}
	return said
}
