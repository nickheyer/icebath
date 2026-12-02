package uninstall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What an uninstall removes
type Mode string

const (
	// The program and what installing and running it left go, the data of every profile stays
	Keep Mode = "program"
	// The program and the data of the profiles chosen go
	Everything Mode = "everything"
	// The data of the profiles chosen goes, the program stays
	Wipe Mode = "data"
)

// Every mode, in the order a person is offered them
var Modes = []Mode{Keep, Everything, Wipe}

// Mode the word names, false for a word that names none
func ModeOf(word string) (Mode, bool) {
	mode := Mode(strings.ToLower(strings.TrimSpace(word)))
	return mode, slices.Contains(Modes, mode)
}

// What a person calls the mode, and what it does in one line
func (m Mode) Title() string {
	switch m {
	case Everything:
		return "Everything"
	case Wipe:
		return "Data only"
	}
	return "Keep my data"
}

func (m Mode) About() string {
	switch m {
	case Everything:
		return "Removes icebath and the data of the profiles chosen, every profile unless some are picked"
	case Wipe:
		return "Removes the data of the profiles chosen and keeps icebath installed"
	}
	return "Removes icebath and what installing it put on this computer, keeping every profile's data"
}

// What an uninstall removes: the mode, and for one that removes data the profiles whose data goes
type Scope struct {
	Mode Mode
	// Profiles whose data goes, by name; every profile and the settings they share with All
	Profiles []string
	All      bool
}

// Whether the scope takes the program
func (s Scope) program() bool { return s.Mode == Keep || s.Mode == Everything }

// Whether the scope takes data
func (s Scope) data() bool { return s.Mode == Everything || s.Mode == Wipe }

// Whether the scope takes the data of the profile
func (s Scope) takes(name string) bool {
	return s.data() && (s.All || slices.Contains(s.Profiles, name))
}

// Whether the scope takes what icebath keeps for every profile, the folder of the settings with it
func (s Scope) everyone() bool { return s.data() && s.All }

// Whether the scope takes what belongs to the part and is of the profile, of every profile when it names none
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

// Why the scope leaves the leftover where it is, empty when it takes it
func (s Scope) keeps(l Leftover) string {
	switch {
	case l.Kept != "":
		return l.Kept
	case s.Takes(l.Part, l.Profile):
		return ""
	case l.Part&Data == 0:
		return "The program stays."
	case !s.data():
		return "Your data stays."
	case l.Profile != "":
		return "The data of " + l.Profile + " stays."
	}
	return "What every profile shares stays."
}

// A leftover as an uninstall of a scope takes it
type Item struct {
	Leftover
	// It goes in the uninstall planned; Kept says why one stays
	Goes bool
	// Profile whose folder the item is, all for the folder of the settings every profile sits in; empty for a leftover of a registrant
	folder string
}

// Folder marker of the item of the folder of the settings
const all = "*"

// What an uninstall of a scope would stop and remove and what it would leave, read without changing anything: the dry run
type Plan struct {
	Scope Scope
	// Name of the computer the uninstall is of, and the word a person types to confirm it, its name or uninstall for one without
	Computer, Confirm string
	// Every profile, the default one first
	Profiles []string
	Items    []Item
}

// Refusal of an uninstall a person asked for wrongly, said to them as it is
type Refused string

func (r Refused) Error() string { return string(r) }

// Scope checked against the profiles there are, the profiles named canonical and in the order the profiles are listed
func (u *Uninstall) check(scope Scope, names []string) (Scope, error) {
	if _, ok := ModeOf(string(scope.Mode)); !ok {
		return Scope{}, Refused(fmt.Sprintf("%q is no way to uninstall. Ways are %s.", scope.Mode,
			strs.Or([]string{string(Keep), string(Everything), string(Wipe)})))
	}
	if !scope.data() {
		return Scope{Mode: scope.Mode}, nil
	}
	if scope.All {
		return Scope{Mode: scope.Mode, All: true}, nil
	}
	if len(scope.Profiles) == 0 {
		return Scope{}, Refused("Choose the profiles whose data goes, or every profile.")
	}
	chosen := map[string]bool{}
	for _, name := range scope.Profiles {
		canon, err := profile.Normalize(name)
		if err != nil {
			return Scope{}, Refused(strs.Sentence(err.Error()))
		}
		if !slices.Contains(names, canon) {
			return Scope{}, Refused("There is no profile named " + canon + ". The profiles are " + strs.And(names) + ".")
		}
		chosen[canon] = true
	}
	// Every profile chosen by name is every profile, the settings they share with them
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

// Name of this computer, empty when it has none
func computer() string {
	name, err := os.Hostname()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(name)
}

// Word a person types to confirm an uninstall of the computer of the name
func confirmWord(name string) string {
	if name == "" {
		return "uninstall"
	}
	return name
}

// Whether what a person typed confirms the uninstall, case and spaces around it aside
func confirmed(typed, word string) bool {
	return strings.EqualFold(strings.TrimSpace(typed), word)
}

// What an uninstall of the scope would stop and remove and what it would leave, every leftover of the registrants with the folders of
// the profiles and of the settings after them; nothing changes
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
	for _, leftover := range u.Registry.Leftovers(context.WithValue(ctx, scopeKey{}, scope), u.config) {
		plan.Items = append(plan.Items, item(scope, leftover, ""))
	}
	for _, name := range names {
		folder := Leftover{Title: "Data of the profile " + name, Where: u.profiles.Dir(name), Part: Data, Profile: name}
		plan.Items = append(plan.Items, item(scope, folder, name))
	}
	settings := Leftover{Title: "Settings and data every profile shares", Where: u.config.Dir(), Part: Data}
	plan.Items = append(plan.Items, item(scope, settings, all))
	return plan, nil
}

// The leftover as the scope takes it
func item(scope Scope, leftover Leftover, folder string) Item {
	why := scope.keeps(leftover)
	out := Item{Leftover: leftover, Goes: why == "", folder: folder}
	out.Kept = why
	return out
}

// Whether the plan stops or removes anything at all
func (p Plan) Removes() bool {
	return slices.ContainsFunc(p.Items, func(i Item) bool { return i.Goes })
}

// Refusal of a plan that removes nothing, nil for one that does
func (p Plan) empty() error {
	if p.Removes() {
		return nil
	}
	return errors.New("Nothing of icebath is on this computer for this uninstall to remove.")
}
