package migrate

import (
	"fmt"
	"slices"
	"strings"
)

// Edit is one change a person makes to the plan of an import, which Ask.Edit applies by the rules a plan follows.
type Edit int

const (
	// EditTake takes an item into the import, or leaves it out when it comes (Ask.Take).
	EditTake Edit = iota + 1
	// EditSettle moves an item to another conflict resolution (Ask.Resolve).
	EditSettle
	// EditPart turns an option of the source on or off (Ask.Part).
	EditPart
)

// Item returns the item of p whose key is key.
func (p Plan) Item(key string) (Item, bool) {
	at := slices.IndexFunc(p.Items, func(item Item) bool { return item.Thing.Key == key })
	if at < 0 {
		return Item{}, false
	}
	return p.Items[at], true
}

// conflicts reports whether item meets a value of the profile, so taking it needs a resolution other than keeping that value.
func (i Item) conflicts() bool {
	return i.Fit.State == Differs || i.Again == Edited
}

// firstSettle returns the resolution a conflicting item takes when a person takes it without choosing one: the first it offers, or
// replacing the profile's value when it offers none.
func (i Item) firstSettle() Settle {
	if len(i.Fit.Settles) > 0 {
		return i.Fit.Settles[0]
	}
	return Replace
}

// Edit applies edit to a, for the item of plan whose key is key or the option named option, and says what changed. It refuses, with a
// sentence that says why, a key the plan does not have and every edit the rules of Take, Settle and Part refuse. to is the resolution an
// EditSettle gives, empty for the next one.
func (a *Ask) Edit(plan Plan, edit Edit, key, option string, to Settle) (string, error) {
	if edit == EditPart {
		if option == "" {
			item, ok := plan.Item(key)
			if !ok {
				return "", fmt.Errorf("The plan has no item %s. Plan again to see its items.", key)
			}
			option = item.Thing.Option
		}
		return a.Part(plan.Source, option, plan.Items)
	}
	item, ok := plan.Item(key)
	if !ok {
		return "", fmt.Errorf("The plan has no item %s. Plan again to see its items.", key)
	}
	switch edit {
	case EditTake:
		return a.Take(item)
	case EditSettle:
		return a.Resolve(item, to)
	}
	return "", fmt.Errorf("Name an edit of the plan: take an item, settle its conflict, or turn its part on or off.")
}

// Take takes item into the import, or leaves it out when it comes. An item the plan refuses cannot be taken, and says why. Taking an
// item that conflicts with the profile while it keeps the profile's value gives it the first resolution it offers, or replaces the
// value when it offers none, so taking it imports it. Taking an item that holds a secret turns keys on. Taking an item that asks for
// confirmation confirms it.
func (a *Ask) Take(item Item) (string, error) {
	title := item.Thing.Title
	if item.Fit.State == Refused {
		return "", fmt.Errorf("%s cannot be imported. %s", title, strings.TrimSpace(item.Fit.Why))
	}
	take, settle := !item.Comes(), item.Settle
	if take && item.Fit.State == Same && item.Again != Edited {
		return "", fmt.Errorf("%s is already in the profile as the source has it, so there is nothing to import.", title)
	}
	var said []string
	if take && item.conflicts() && (settle == "" || settle == Keep) {
		settle = item.firstSettle()
	}
	if take && item.Thing.Secret && !a.Keys {
		a.Keys = true
		said = append(said, title+" holds a secret, so keys are included now.")
	}
	if take && item.Fit.Ask != "" {
		said = append(said, "Taking it confirms this: "+strings.TrimSpace(item.Fit.Ask))
	}
	if a.Choices == nil {
		a.Choices = map[string]Choice{}
	}
	a.Choices[item.Thing.Key] = Choice{Take: take, Settle: settle}
	switch {
	case !take:
		said = append([]string{title + " is left out."}, said...)
	case item.conflicts():
		said = append([]string{title + " will be imported, settling its conflict by " + settled(settle) + "."}, said...)
	default:
		said = append([]string{title + " will be imported."}, said...)
	}
	return strings.Join(said, " "), nil
}

// Resolve gives item the resolution to, or when to is empty the one after its current resolution, in the order keeping the profile's
// value and then each resolution the item offers. Keeping the profile's value leaves the item out, and every other resolution takes
// it. An item with no conflict to resolve, and a resolution it does not offer, are refused.
func (a *Ask) Resolve(item Item, to Settle) (string, error) {
	title := item.Thing.Title
	if item.Fit.State == Refused {
		return "", fmt.Errorf("%s cannot be imported. %s", title, strings.TrimSpace(item.Fit.Why))
	}
	ways := []Settle{Keep}
	if item.conflicts() {
		ways = append(ways, item.Fit.Settles...)
		if len(item.Fit.Settles) == 0 && item.Again == Edited {
			ways = append(ways, Replace)
		}
	}
	if len(ways) == 1 {
		return "", fmt.Errorf("%s has no conflict to resolve.", title)
	}
	next := to
	if next == "" {
		next = ways[(slices.Index(ways, item.Settle)+1)%len(ways)]
	}
	if !slices.Contains(ways, next) {
		var named []string
		for _, way := range ways {
			named = append(named, string(way))
		}
		return "", fmt.Errorf("%s cannot be settled by %s. It offers %s.", title, next, strings.Join(named, ", "))
	}
	if a.Choices == nil {
		a.Choices = map[string]Choice{}
	}
	a.Choices[item.Thing.Key] = Choice{Take: next != Keep, Settle: next}
	if next == Keep {
		return title + " keeps the profile's value and is left out.", nil
	}
	return title + " will be imported, settling its conflict by " + settled(next) + ".", nil
}

// Part turns the option named option of source off when the import takes it, and on when it does not, and drops the choices made for
// the items of that option, which follow the option again. An option the source does not have is refused.
func (a *Ask) Part(source Source, option string, items []Item) (string, error) {
	if option == "" {
		return "", fmt.Errorf("That item belongs to no part of %s that can be turned on or off.", source.Title)
	}
	found, ok := source.Option(option)
	if !ok {
		return "", fmt.Errorf("%s has no option named %s. Available options: %s.", source.Title, option, strings.Join(optionIDs(source), ", "))
	}
	taken := taking(source, *a, option)
	a.With = slices.DeleteFunc(slices.Clone(a.With), func(each string) bool { return each == option })
	a.Without = slices.DeleteFunc(slices.Clone(a.Without), func(each string) bool { return each == option })
	if taken {
		a.Without = append(a.Without, option)
	} else {
		a.With = append(a.With, option)
	}
	for _, item := range items {
		if item.Thing.Option == option {
			delete(a.Choices, item.Thing.Key)
		}
	}
	title := optionTitle(found.Title, option)
	if taken {
		return title + " is left out of the import.", nil
	}
	said := title + " is part of the import."
	if found.Keys && !a.Keys {
		said += " It brings keys, which come only once keys are included."
	}
	return said, nil
}

// optionTitle returns the title of an option, or its name when it has no title.
func optionTitle(title, name string) string {
	if strings.TrimSpace(title) == "" {
		return name
	}
	return title
}

// settled says in words how a conflict is settled by settle.
func settled(settle Settle) string {
	switch settle {
	case Replace:
		return "replacing the profile's value"
	case Rename:
		return "importing it under a new name"
	case Merge:
		return "merging it into the profile's value"
	}
	return string(settle)
}
