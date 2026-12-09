package approvals

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cast"

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What an entry of the allowlist names: a kind of risky action, a pattern of commands or one command exactly. Every page and command lists
// them in this order, each group sorted
const (
	KindAction  = "kind"
	KindPattern = "pattern"
	KindCommand = "command"
)

// One entry of the allowlist as every page and command shows it
type Entry struct {
	// As the user wrote it, every ${NAME} kept
	Value string
	// KindAction, KindPattern or KindCommand, by what it reads as
	Kind string
	// How a user reads it: a kind of risky action with a capital first letter, any other as written
	Title string
	// What it lets through, in a few words
	Through string
	// What asks about it, for a kind of risky action. For an entry that refers to a variable, which of the variables it names are not set
	About string
}

// Has the approvals know the kinds of risky action the tools ask about, which the allowlist may hold by name
func (a *Approvals) Risky(kinds func() []config.Option) {
	a.risks = kinds
}

// Kinds of risky action the tools ask about
func (a *Approvals) Kinds() []config.Option {
	if a.risks == nil {
		return nil
	}
	return a.risks()
}

// Kinds of risky action by their value, the first of a value kept: what the entries of one call are read against, the tools asked once
func byValue(kinds []config.Option) map[string]config.Option {
	out := make(map[string]config.Option, len(kinds))
	for _, kind := range kinds {
		if _, taken := out[kind.Value]; !taken {
			out[kind.Value] = kind
		}
	}
	return out
}

// What the entry names, among the kinds of risky action by their value
func kindOf(entry string, kinds map[string]config.Option) string {
	switch _, kind := kinds[entry]; {
	case kind:
		return KindAction
	case strings.ContainsAny(entry, "*?["):
		return KindPattern
	}
	return KindCommand
}

// What an entry of the allowlist names by what it reads as for use: the broadest kind among them, as an entry lets through all of them,
// and by its text as written when it reads as nothing, such as one whose variable is not set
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

// Place of a kind of entry in the listing of the allowlist
func place(kind string) int {
	return slices.Index([]string{KindAction, KindPattern, KindCommand}, kind)
}

// Items of the list of text under the key, such as the allowlist or the blocked commands, in the order the source that decides it holds
// them: each as that source holds it. As a user wrote it, every ${NAME} kept, which is what a person is shown. And as it reads for use,
// which is what a command is matched against. A list written as one text is one item for each of its lines, never one for each of its
// words. A change starts from the file's own list instead (ItemsOf inside Edit), so no pin and no session's layer is copied into the file
func items(cfg *config.Config, key string) []config.Item {
	return cfg.Items(key)
}

// The texts the item reads as for use, trimmed, empty ones left out
func uses(held config.Item) []string {
	var out []string
	for _, used := range held.Used {
		if used = strings.TrimSpace(used); used != "" {
			out = append(out, used)
		}
	}
	return out
}

// Whether the item is the entry alone: written as it, or reading as it and as nothing else
func alone(each config.Item, entry string) bool {
	used := uses(each)
	return strings.TrimSpace(each.Written) == entry || len(used) == 1 && used[0] == entry
}

// The items as the settings hold them, each written back as it is
func raws(held []config.Item) []any {
	out := make([]any, len(held))
	for i, each := range held {
		out[i] = each.Raw
	}
	return out
}

// How many entries the items come to as Listed lists them: each text as written once, empty ones left out
func count(held []config.Item) int {
	seen := map[string]bool{}
	for _, each := range held {
		if text := strings.TrimSpace(each.Written); text != "" {
			seen[text] = true
		}
	}
	return len(seen)
}

// The entries trimmed, each once, empty ones left out
func trimmed(entries []string) []string {
	var out []string
	for _, entry := range entries {
		if entry = strings.TrimSpace(entry); entry != "" && !slices.Contains(out, entry) {
			out = append(out, entry)
		}
	}
	return out
}

// The entries the items hold neither as written nor as one of them reads, trimmed, each once, empty ones left out
func fresh(held []config.Item, entries []string) []string {
	var out []string
	for _, entry := range trimmed(entries) {
		if !slices.ContainsFunc(held, func(each config.Item) bool { return each.Is(entry) }) {
			out = append(out, entry)
		}
	}
	return out
}

// The items as the settings hold them, each written back as it is, with the entries after them
func appended(held []config.Item, added []string) []any {
	list := raws(held)
	for _, entry := range added {
		list = append(list, entry)
	}
	return list
}

// Every entry of the profile's allowlist, in its order
func (a *Approvals) Allowed(cfg *config.Config) []Entry {
	return a.Listed(cfg, a.Kinds())
}

// Every entry of the profile's allowlist as a user wrote it, every ${NAME} kept and never the value of the variable it names, each
// once: the kinds of risky action first, then the patterns, then the commands, each group sorted. What an entry lets through is read from
// what it reads as. An entry that refers to a variable is titled as written, with what is not set of it said in its About. Read against
// the kinds of risky action Kinds gave, so a caller that shows those too asks the tools for them once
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
		entry := Entry{Value: value, Kind: kindOfAll(value, uses(held), known), Title: value}
		switch entry.Kind {
		case KindAction:
			entry.Through = "All actions like this"
			if !referring {
				kind := known[value]
				entry.Title, entry.About = kind.Title, kind.About
			}
		case KindPattern:
			entry.Through = "Every command that matches"
		default:
			entry.Through = "This command exactly"
		}
		if referring {
			entry.About = cfg.Unset(setting, value)
		}
		out = append(out, entry)
	}
	slices.SortStableFunc(out, func(x, y Entry) int {
		return cmp.Or(cmp.Compare(place(x.Kind), place(y.Kind)), strings.Compare(x.Value, y.Value))
	})
	return out
}

// How many entries the profile's allowlist holds, as Listed lists them
func (a *Approvals) Count(cfg *config.Config) int {
	return count(items(cfg, approvalsconfig.Allowlist))
}

// Adds the entries to the profile's allowlist, the one way anything is allowed for good: the page, an answer of always, /approve always,
// the command line and Settings all end here. Each new one is added after those the allowlist holds, which stay exactly as they are
// written. One the allowlist holds already, as written or as an entry that refers to a variable reads, is not added again. Gives those
// that were new and how many it holds now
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

// Adds command globs to the profile's list of commands blocked always, even in yolo or with approvals off, as the allowlist takes its
// entries: each new one after those the list holds, which stay exactly as they are written, one it holds already left out. Gives those
// that were new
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

// Takes command globs out of the profile's list of commands blocked always, every other item kept exactly as it is written. Whether it took
// anything out. A glob that an item blocks among others, such as one of the globs a variable it refers to holds, is refused and nothing is
// taken out, as taking the item out would let the others through too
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
				return nil, fmt.Errorf("%s blocks more than %s, so nothing was unblocked. Change %s itself.", written, strs.Or(named),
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

// Takes entries out of the profile's allowlist, the one way anything stops being allowed for good: every item written as one of them, or
// that refers to a variable and reads as one, every other item kept exactly as it is written. Whether it took anything out. Nothing is
// written when it took nothing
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

// Puts one allowed command or pattern in the place of another in one write, so neither is ever missing: the item written as the old one, or
// otherwise that refers to a variable and reads as it, is given the new text where it stands, any other item written so taken out, and
// every other item kept exactly as it is written. Refused when another item is the new one already
func (a *Approvals) Change(cfg *config.Config, old, entry string) error {
	a.allow.Lock()
	defer a.allow.Unlock()
	old, entry = strings.TrimSpace(old), strings.TrimSpace(entry)
	switch {
	case entry == "":
		return errors.New("Type a command or a pattern.")
	case entry == old:
		return nil
	case old == "":
		return errors.New("Name the allowed command or pattern to change.")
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
				return nil, fmt.Errorf("%s is allowed through %s, which allows more than it. Change %s instead.", old,
					strings.TrimSpace(held[within].Written), strings.TrimSpace(held[within].Written))
			}
			return nil, fmt.Errorf("%s is no longer allowed, so there is nothing to change.", old)
		}
		list := make([]any, 0, len(held))
		for i, each := range held {
			switch {
			case i == at:
				list = append(list, entry)
			case match(each):
			case each.Is(entry):
				return nil, fmt.Errorf("%s is allowed already.", entry)
			default:
				list = append(list, each.Raw)
			}
		}
		return list, nil
	})
}

// Write of the allowlist that Settings and the command line ask for: the entries in the order sent, each once and without empty ones, an
// entry sent as the allowlist writes it kept exactly as it is written, references and all. Nothing is written for the allowlist sent as it
// is written, so the file stays exactly as it was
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
	// A list of text is checked as the list of anything it is read as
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

// What Mode takes, as a refusal says it
var errModes = fmt.Errorf("Mode takes %s, %s or %s.", approvalsconfig.Manual, approvalsconfig.Smart, approvalsconfig.Off)

// Whether the text is a value of Mode
func moded(text string) bool {
	switch text {
	case approvalsconfig.Manual, approvalsconfig.Smart, approvalsconfig.Off:
		return true
	}
	return false
}

// Why the value can't be Mode, nil when it can: one of its values, or text that refers to a variable and reads as one, which is kept as it
// is written and judged by what it reads as
func checkMode(cfg *config.Config, _ string, value any) error {
	text, ok := value.(string)
	switch {
	case value == nil, ok && moded(text):
		return nil
	case !ok || !config.Referencing(text):
		return errModes
	}
	if moded(strings.ToLower(strings.TrimSpace(cast.ToString(cfg.Expanded(text))))) {
		return nil
	}
	_, setting, _ := cfg.Setting(approvalsconfig.Mode)
	if unset := cfg.Unset(setting, text); unset != "" {
		return errors.New(errModes.Error() + " " + unset)
	}
	return fmt.Errorf("%s is not a mode. %s", text, errModes.Error())
}

// Write of Mode that its row and the command line ask for, made by SetMode as every other change of it. The default put back as
// any other default is
func (a *Approvals) writeMode(cfg *config.Config, _ string, value any) (bool, error) {
	if value == nil {
		return false, nil
	}
	mode, _ := value.(string)
	_, err := a.SetMode(cfg, mode)
	return true, err
}

// Mode as a user is shown it: the title of the mode in effect, or the text written for it where that refers to a variable, whose value is
// never shown
func ModeShown(cfg *config.Config) string {
	if written := strings.TrimSpace(cast.ToString(cfg.Written(approvalsconfig.Mode))); config.Referencing(written) {
		return written
	}
	return ModeTitle(cfg, Mode(cfg))
}

// Title of a value of Mode as its row shows it, read from the choices the setting declares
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

// Sets when the agent asks before risky commands, for every session of the profile: the one way Mode changes from a command, with
// the note its row gives and, as a second sentence, what wins over it while something does. Text that refers to a variable is kept as it
// is written and said so, once it reads as a mode
func (a *Approvals) SetMode(cfg *config.Config, mode string) (string, error) {
	mode = strings.TrimSpace(mode)
	said := mode
	if !config.Referencing(mode) {
		mode = strings.ToLower(mode)
		said = ModeTitle(cfg, mode)
	}
	if mode == "" {
		return "", errModes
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

// What wins over Mode now, as a sentence, empty while nothing does: icebath started with every session running without asking, or
// the administrator or an environment variable sets another mode
func (a *Approvals) Winning(cfg *config.Config) string {
	if a.launch {
		return launched
	}
	_, setting, _ := cfg.Setting(approvalsconfig.Mode)
	switch source, variable := cfg.Source(setting); source {
	case config.FromManaged:
		return cfg.Pinner() + " sets Mode to " + ModeShown(cfg) + ", which wins."
	case config.FromEnvironment:
		return "The environment variable " + variable + " sets Mode to " + ModeShown(cfg) + ", which wins."
	}
	return ""
}

// Skips asking before risky commands in one session, or asks again, for the switch of the Approvals page, /yolo and /approvals --session:
// through SetYolo, which every way to change it ends in, and with the note they give
func (a *Approvals) Skip(id string, on bool) (string, error) {
	switch {
	case id == "":
		return "", errors.New(approvalsconfig.NoSession)
	case !on && a.launch:
		return "", errors.New(launched)
	}
	a.SetYolo(id, on)
	return SkipNote(on), nil
}

// Why nothing asks while icebath runs, which wins over Mode and over a session that asks again
const launched = "icebath started with ICEBATH_YOLO_MODE set, so no session asks until icebath starts again."

// What skipping approvals in a session says once it changed
func SkipNote(on bool) string {
	if on {
		return approvalsconfig.SkipTitle + " is now On. The agent runs every command without asking."
	}
	return approvalsconfig.SkipTitle + " is now Off. The agent asks again before risky commands."
}

// What a window says when it opens on a session whose record kept skipping approvals
func SkipKept() string {
	return approvalsconfig.SkipTitle + " is still On. The agent runs every command without asking."
}

// Mode and how the session stands against it, for a command that shows them: the mode, then what wins over it, or that the session
// skips asking
func (a *Approvals) Standing(cfg *config.Config, id string) string {
	said := "Mode is " + ModeShown(cfg) + "."
	switch winning := a.Winning(cfg); {
	case winning != "":
		return said + " " + winning
	case id != "" && a.Yolo(id):
		return said + " " + approvalsconfig.SkipTitle + " is On."
	}
	return said
}
