package uninstall

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Mode specifies what an uninstall removes.
type Mode string

const (
	// Keep removes the binary and installation artifacts while preserving all profile data.
	Keep Mode = "program"
	// Everything removes the binary and selected profile data.
	Everything Mode = "everything"
	// Wipe deletes selected profile data while keeping the binary installed.
	Wipe Mode = "data"
)

// Modes lists all uninstall modes in display order.
var Modes = []Mode{Keep, Everything, Wipe}

// ModeOf parses a mode string and reports whether it is valid.
func ModeOf(word string) (Mode, bool) {
	mode := Mode(strings.ToLower(strings.TrimSpace(word)))
	return mode, slices.Contains(Modes, mode)
}

// Title returns the display name for the mode.
func (m Mode) Title() string {
	switch m {
	case Everything:
		return "Program and data"
	case Wipe:
		return "Data only"
	}
	return "Program only"
}

// About returns a short summary of what the mode removes.
func (m Mode) About() string {
	switch m {
	case Everything:
		return "Removes icebath and profile data."
	case Wipe:
		return "Deletes profile data and keeps icebath installed."
	}
	return "Removes icebath while keeping profile data."
}

// Scope defines the uninstall mode and target profiles.
type Scope struct {
	Mode Mode
	// Profiles lists profile names to delete. All deletes every profile and shared settings.
	Profiles []string
	All      bool
}

// program reports whether the scope removes the program.
func (s Scope) program() bool { return s.Mode == Keep || s.Mode == Everything }

// data reports whether the scope removes any profile data.
func (s Scope) data() bool { return s.Mode == Everything || s.Mode == Wipe }

// takes reports whether the scope removes the given profile's data.
func (s Scope) takes(name string) bool {
	return s.data() && (s.All || slices.Contains(s.Profiles, name))
}

// everyone reports whether the scope removes all profile data, including shared settings.
func (s Scope) everyone() bool { return s.data() && s.All }

// same reports whether two validated scopes are identical.
func (s Scope) same(other Scope) bool {
	return s.Mode == other.Mode && s.All == other.All && slices.Equal(s.Profiles, other.Profiles)
}

// key returns the review store key for the scope.
func (s Scope) key() string {
	if s.All {
		return string(s.Mode) + "|*"
	}
	return string(s.Mode) + "|" + strings.Join(s.Profiles, ",")
}

// Takes reports whether the scope removes an item with the given part and profile. An empty profile indicates a shared item across all
// profiles.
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

// keeps returns the reason an item is preserved, or an empty string if the scope removes it.
func (s Scope) keeps(l Leftover) string {
	switch {
	case l.Kept != "":
		return l.Kept
	case s.Takes(l.Part, l.Profile):
		return ""
	case l.Part&Data == 0:
		return "Belongs to icebath, which remains installed."
	case !s.data():
		return "Belongs to profile data, which is kept."
	case l.Profile != "":
		return "Belongs to profile " + l.Profile + ", which is kept."
	}
	return "Shared across profiles, and some profiles are kept."
}

// Item pairs a Leftover with its plan decision.
type Item struct {
	Leftover
	// Goes is true when the plan stops or removes the item; Kept explains why an item is preserved.
	Goes bool
	// folder is the profile name for a profile directory, all for the settings directory, or empty for registrant items.
	folder string
}

// all marks the settings directory item.
const all = "*"

// Plan item titles added by the planner.
const (
	profileFolder   = "Profile folder"
	settingsFolder  = "Settings folder"
	profileActivity = "Profile activity"
	// linkSuffix is appended to a directory title when the path is a symlink (removed without following it).
	linkSuffix = " link"
)

// Plan lists items that an uninstall would stop, remove, or keep for a scope without modifying disk state.
type Plan struct {
	Scope Scope
	// Computer is the hostname. Confirm is the confirmation string (the hostname, or "uninstall" if empty).
	Computer, Confirm string
	// Profiles lists all profiles, with the default profile first.
	Profiles []string
	Items    []Item
}

// Refused is a user-facing refusal error returned as-is.
type Refused string

func (r Refused) Error() string { return string(r) }

// check validates scope against existing profiles, normalizing names and collapsing full selections into All.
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
		canon, err := NormalizeProfile(name)
		if err != nil {
			return Scope{}, Refused(strs.Full(err.Error()))
		}
		if !slices.Contains(names, canon) {
			return Scope{}, Refused("Unknown profile " + canon + ". Available profiles: " + strs.And(names) + ".")
		}
		chosen[canon] = true
	}
	// Selecting every profile also removes shared settings.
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

// computer returns the local hostname, or empty if unavailable.
func computer() string {
	name, err := os.Hostname()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(name)
}

// confirmWord returns the confirmation string required for the given hostname.
func confirmWord(name string) string {
	if name == "" {
		return "uninstall"
	}
	return name
}

// confirmed reports whether typed matches the confirmation word (case-insensitive, trimmed).
func confirmed(typed, word string) bool {
	return strings.EqualFold(strings.TrimSpace(typed), word)
}

// Plan computes what an uninstall would stop, remove, or keep without modifying anything.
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
			Remove: func(context.Context) error { return u.profiles.Stop(name) }}
		plan.Items = append(plan.Items, item(scope, activity, ""))
	}
	for _, leftover := range u.Registry.Leftovers(context.WithValue(ctx, scopeKey{}, scope), u.config) {
		plan.Items = append(plan.Items, item(scope, leftover, ""))
	}
	for _, name := range names {
		dir := u.profiles.Dir(name)
		folder := Leftover{Title: linked(profileFolder, dir), Where: dir, Part: Data, Profile: name}
		// Record non-default profile paths for doctor cleanup; omit default profile and settings paths because icebath recreates both on startup.
		if name != DefaultProfile {
			folder.Paths = []string{dir}
		}
		plan.Items = append(plan.Items, item(scope, folder, name))
	}
	settings := Leftover{Title: linked(settingsFolder, u.config.Dir()), Where: u.config.Dir(), Part: Data, Again: true}
	plan.Items = append(plan.Items, item(scope, settings, all))
	return plan, nil
}

// linked appends linkSuffix if dir is a symlink.
func linked(title, dir string) string {
	if info, err := os.Lstat(dir); err == nil && info.Mode()&fs.ModeSymlink != 0 {
		return title + linkSuffix
	}
	return title
}

// Review generates a plan and stores it as the last plan shown to the requesting window; Run requires an exact match.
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

// reviewKey returns the review store key for a window and scope.
func reviewKey(window string, scope Scope) string {
	return window + "\x00" + scope.key()
}

// reviewed returns the last valid plan reviewed by window for scope.
func (u *Uninstall) reviewed(window string, scope Scope) (Plan, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	kept, ok := u.reviews[reviewKey(window, scope)]
	if !ok || time.Since(kept.at) > reviewKeep {
		return Plan{}, false
	}
	return kept.plan, true
}

// forget clears stored reviews for window once an uninstall starts.
func (u *Uninstall) forget(window string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for key := range u.reviews {
		if strings.HasPrefix(key, window+"\x00") {
			delete(u.reviews, key)
		}
	}
}

// item pairs a Leftover with its scope decision and reason.
func item(scope Scope, leftover Leftover, folder string) Item {
	why := scope.keeps(leftover)
	out := Item{Leftover: leftover, Goes: why == "", folder: folder}
	out.Kept = why
	return out
}

// shown combines an item's title and location into one string.
func shown(l Leftover) string {
	if l.Where == "" {
		return l.Title
	}
	return l.Title + " " + l.Where
}

// Removes reports whether the plan stops or removes any item.
func (p Plan) Removes() bool {
	return slices.ContainsFunc(p.Items, func(i Item) bool { return i.Goes })
}

// identity identifies an item across plans. Running items also match by kind because a process can restart with a new PID between review
// and run.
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

// changed compares a fresh plan against the reviewed plan. It returns a mismatch reason if they differ, plus reviewed items that no longer
// exist.
func changed(reviewed, fresh Plan) (string, []Item) {
	switch {
	case !reviewed.Scope.same(fresh.Scope):
		return "the scope changed after review", nil
	case !slices.Equal(reviewed.Profiles, fresh.Profiles):
		return "the profile list changed after review", nil
	case reviewed.Computer != fresh.Computer:
		return "the hostname changed after review", nil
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
			return "an item appeared after review: " + shown(it.Leftover), nil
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
			return "an item can no longer be removed: " + shown(it.Leftover), nil
		case !there:
			vanished = append(vanished, it)
		}
	}
	return "", vanished
}
