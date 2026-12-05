package uninstall

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Mode is what an uninstall removes.
type Mode string

const (
	// Keep removes the program and everything installing and running it created, and keeps every profile's data.
	Keep Mode = "program"
	// Everything removes the program and the selected profiles' data.
	Everything Mode = "everything"
	// Wipe removes the selected profiles' data and keeps the program.
	Wipe Mode = "data"
)

// Modes lists every mode in the order they are offered to the user.
var Modes = []Mode{Keep, Everything, Wipe}

// ModeOf returns the mode for the word, and false when the word is not a mode.
func ModeOf(word string) (Mode, bool) {
	mode := Mode(strings.ToLower(strings.TrimSpace(word)))
	return mode, slices.Contains(Modes, mode)
}

// Title returns the mode's name for the user.
func (m Mode) Title() string {
	switch m {
	case Everything:
		return "Program and data"
	case Wipe:
		return "Data only"
	}
	return "Program only"
}

// About returns one sentence that says what the mode removes.
func (m Mode) About() string {
	switch m {
	case Everything:
		return "Removes icebath and profile data."
	case Wipe:
		return "Deletes profile data and keeps icebath installed."
	}
	return "Removes icebath and keeps every profile's data."
}

// Scope is what an uninstall removes: the mode and, for a mode that removes data, the profiles to remove.
type Scope struct {
	Mode Mode
	// Profiles lists the profiles to remove, by name. All removes every profile and their shared settings.
	Profiles []string
	All      bool
}

// program reports whether the scope removes the program.
func (s Scope) program() bool { return s.Mode == Keep || s.Mode == Everything }

// data reports whether the scope removes any data.
func (s Scope) data() bool { return s.Mode == Everything || s.Mode == Wipe }

// takes reports whether the scope removes the profile's data.
func (s Scope) takes(name string) bool {
	return s.data() && (s.All || slices.Contains(s.Profiles, name))
}

// everyone reports whether the scope removes all shared profile data, including the settings folder.
func (s Scope) everyone() bool { return s.data() && s.All }

// same reports whether two checked scopes remove the same things.
func (s Scope) same(other Scope) bool {
	return s.Mode == other.Mode && s.All == other.All && slices.Equal(s.Profiles, other.Profiles)
}

// key returns the scope's key in the review store.
func (s Scope) key() string {
	if s.All {
		return string(s.Mode) + "|*"
	}
	return string(s.Mode) + "|" + strings.Join(s.Profiles, ",")
}

// Takes reports whether the scope removes an item with the given part and profile. An empty profile means the item belongs to every
// profile.
func (s Scope) Takes(part Part, profile string) bool {
	switch {
	case part&Program != 0 && s.program():
		return true
	case part&Data != 0 && profile == "":
		return s.everyone()
	case part&Data != 0:
		return s.takes(profile)
	}
	return false
}

// keeps returns why the scope leaves the item in place. It is empty when the scope removes the item.
func (s Scope) keeps(l Leftover) string {
	switch {
	case l.Kept != "":
		return l.Kept
	case s.Takes(l.Part, l.Profile):
		return ""
	case l.Part&Data == 0:
		return "It belongs to icebath, which stays installed."
	case !s.data():
		return "It belongs to profile data, which stays."
	case l.Profile != "":
		return "It belongs to profile " + l.Profile + ", which stays."
	}
	return "Every profile shares it, and some profiles stay."
}

// Item is a leftover with its place in one uninstall plan.
type Item struct {
	Leftover
	// Goes is true when the planned uninstall stops or removes the item. Kept says why an item stays.
	Goes bool
	// folder is the profile when the item is that profile's folder, or all when the item is the settings folder. It is empty when a
	// registrant reported the item.
	folder string
}

// all marks the settings folder's item.
const all = "*"

// Titles of the items the plan adds itself.
const (
	profileFolder   = "Profile folder"
	settingsFolder  = "Settings folder"
	profileActivity = "Profile activity"
	// linkSuffix is added to a folder's title when the folder is a link, which the uninstall removes without following it.
	linkSuffix = " link"
)

// Plan lists what an uninstall would stop, remove and keep for one scope, read without changing anything.
type Plan struct {
	Scope Scope
	// Computer is the name of the computer the uninstall runs on. Confirm is the word the user types to confirm: the computer's name, or
	// uninstall when the computer has no name.
	Computer, Confirm string
	// Profiles lists every profile, the default one first.
	Profiles []string
	Items    []Item
}

// Refused is an uninstall refusal caused by a wrong request. Its text is shown to the user unchanged.
type Refused string

func (r Refused) Error() string { return string(r) }

// check validates the scope against the existing profiles. It returns the scope with canonical profile names in list order, and a scope
// that lists every profile becomes a scope for all profiles.
func (u *Uninstall) check(scope Scope, names []string) (Scope, error) {
	if _, ok := ModeOf(string(scope.Mode)); !ok {
		return Scope{}, Refused(fmt.Sprintf("%q is not a valid uninstall mode. Use %s.", scope.Mode,
			strs.Or([]string{string(Keep), string(Everything), string(Wipe)})))
	}
	if !scope.data() {
		return Scope{Mode: scope.Mode}, nil
	}
	if scope.All {
		return Scope{Mode: scope.Mode, All: true}, nil
	}
	if len(scope.Profiles) == 0 {
		return Scope{}, Refused("Select one or more profiles to remove.")
	}
	chosen := map[string]bool{}
	for _, name := range scope.Profiles {
		canon, err := profile.Normalize(name)
		if err != nil {
			return Scope{}, Refused(strs.Full(err.Error()))
		}
		if !slices.Contains(names, canon) {
			return Scope{}, Refused("There is no profile " + canon + ". The profiles are " + strs.And(names) + ".")
		}
		chosen[canon] = true
	}
	// A scope that lists every profile also removes their shared settings.
	if len(chosen) == len(names) {
		return Scope{Mode: scope.Mode, All: true}, nil
	}
	out := Scope{Mode: scope.Mode}
	for _, name := range names {
		if chosen[name] {
			out.Profiles = append(out.Profiles, name)
		}
	}
	return out, nil
}

// computer returns this computer's name. It is empty when the computer has no name.
func computer() string {
	name, err := os.Hostname()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(name)
}

// confirmWord returns the word the user types to confirm an uninstall on the named computer.
func confirmWord(name string) string {
	if name == "" {
		return "uninstall"
	}
	return name
}

// confirmed reports whether the typed text confirms the uninstall, ignoring case and surrounding spaces.
func confirmed(typed, word string) bool {
	return strings.EqualFold(strings.TrimSpace(typed), word)
}

// Plan lists what an uninstall with the scope would stop, remove and keep, without changing anything. Each affected profile's activity
// comes first, then every registrant's items, then the profile folders and the settings folder.
func (u *Uninstall) Plan(ctx context.Context, scope Scope) (Plan, error) {
	names, err := u.profiles.List()
	if err != nil {
		return Plan{}, err
	}
	scope, err = u.check(scope, names)
	if err != nil {
		return Plan{}, err
	}
	name := computer()
	plan := Plan{Scope: scope, Computer: name, Confirm: confirmWord(name), Profiles: names}
	for _, name := range names {
		if !scope.program() && !scope.takes(name) {
			continue
		}
		activity := Leftover{Title: profileActivity, Where: name, Part: Program | Data, Profile: name, Runs: true,
			Remove: func(context.Context) error { return u.profiles.Registry.Stop(name) }}
		plan.Items = append(plan.Items, item(scope, activity, ""))
	}
	for _, leftover := range u.Registry.Leftovers(context.WithValue(ctx, scopeKey{}, scope), u.config) {
		plan.Items = append(plan.Items, item(scope, leftover, ""))
	}
	for _, name := range names {
		dir := u.profiles.Dir(name)
		folder := Leftover{Title: linked(profileFolder, dir), Where: dir, Part: Data, Profile: name}
		// The record keeps the folder's path so the doctor can remove it again. The default profile and the settings folder have no path
		// there, because icebath recreates both at every start and the doctor must never offer to delete what the user uses again.
		if name != profile.Default {
			folder.Paths = []string{dir}
		}
		plan.Items = append(plan.Items, item(scope, folder, name))
	}
	settings := Leftover{Title: linked(settingsFolder, u.config.Dir()), Where: u.config.Dir(), Part: Data, Again: true}
	plan.Items = append(plan.Items, item(scope, settings, all))
	return plan, nil
}

// linked returns the folder's title, marked as a link when the folder is one.
func linked(title, dir string) string {
	if info, err := os.Lstat(dir); err == nil && info.Mode()&fs.ModeSymlink != 0 {
		return title + linkSuffix
	}
	return title
}

// Review plans the scope like Plan and stores the result as the plan the asking window showed the user. Run starts only when it would
// remove exactly what the window last reviewed for the scope.
func (u *Uninstall) Review(ctx context.Context, scope Scope) (Plan, error) {
	plan, err := u.Plan(ctx, scope)
	if err != nil {
		return Plan{}, err
	}
	now := time.Now()
	u.mu.Lock()
	defer u.mu.Unlock()
	for key, kept := range u.reviews {
		if now.Sub(kept.at) > reviewKeep {
			delete(u.reviews, key)
		}
	}
	u.reviews[reviewKey(AskerOf(ctx).Window, plan.Scope)] = review{plan: plan, at: now}
	return plan, nil
}

// reviewKey returns the review store key for one window and one scope.
func reviewKey(window string, scope Scope) string {
	return window + "\x00" + scope.key()
}

// reviewed returns the plan the window last reviewed for the checked scope, and false when it reviewed none.
func (u *Uninstall) reviewed(window string, scope Scope) (Plan, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	kept, ok := u.reviews[reviewKey(window, scope)]
	if !ok || time.Since(kept.at) > reviewKeep {
		return Plan{}, false
	}
	return kept.plan, true
}

// forget drops every review the window kept, once its uninstall started.
func (u *Uninstall) forget(window string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for key := range u.reviews {
		if strings.HasPrefix(key, window+"\x00") {
			delete(u.reviews, key)
		}
	}
}

// item returns the leftover with the scope's decision and reason.
func item(scope Scope, leftover Leftover, folder string) Item {
	why := scope.keeps(leftover)
	out := Item{Leftover: leftover, Goes: why == "", folder: folder}
	out.Kept = why
	return out
}

// shown returns the item's title and place as one phrase.
func shown(l Leftover) string {
	if l.Where == "" {
		return l.Title
	}
	return l.Title + " " + l.Where
}

// Removes reports whether the plan stops or removes anything.
func (p Plan) Removes() bool {
	return slices.ContainsFunc(p.Items, func(i Item) bool { return i.Goes })
}

// identity identifies an item when two plans are compared. A running item is also matched by kind, because a reviewed process kind can
// restart under a new process id between review and run.
type identity struct {
	title, where, profile string
	runs                  bool
}

func (it Item) identity() identity {
	return identity{title: it.Title, where: it.Where, profile: it.Profile, runs: it.Runs}
}

func (it Item) kind() identity {
	return identity{title: it.Title, profile: it.Profile, runs: true}
}

// changed compares a fresh plan with the plan the user reviewed. It returns why the fresh plan would do something the user did not review,
// or an empty string when it would not. It also returns the reviewed items that would go but are no longer on the computer, which the run
// reports as already removed.
func changed(reviewed, fresh Plan) (string, []Item) {
	switch {
	case !reviewed.Scope.same(fresh.Scope):
		return "the scope changed after review", nil
	case !slices.Equal(reviewed.Profiles, fresh.Profiles):
		return "the profile list changed after review", nil
	case reviewed.Computer != fresh.Computer:
		return "the computer's name changed after review", nil
	}
	before := map[identity]bool{}
	kinds := map[identity]bool{}
	for _, it := range reviewed.Items {
		if it.Goes {
			before[it.identity()] = true
			if it.Runs {
				kinds[it.kind()] = true
			}
		}
	}
	after := map[identity]bool{}
	for _, it := range fresh.Items {
		id := it.identity()
		after[id] = it.Goes
		if !it.Goes {
			continue
		}
		if !before[id] && !(it.Runs && kinds[it.kind()]) {
			return "this item was found after review: " + shown(it.Leftover), nil
		}
	}
	var vanished []Item
	for _, it := range reviewed.Items {
		if !it.Goes {
			continue
		}
		goes, there := after[it.identity()]
		switch {
		case there && !goes:
			return "this item can no longer be removed: " + shown(it.Leftover), nil
		case !there:
			vanished = append(vanished, it)
		}
	}
	return "", vanished
}
