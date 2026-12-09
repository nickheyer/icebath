package app

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/provider"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// act is a row on the account page: a named action, or a setting for the account kind, which the page draws the way Settings does
type act struct {
	name    string
	setting *configv1.Setting
}

// Action names for the account page rows
const (
	actSignIn  = "sign in"
	actKey     = "key"
	actRenew   = "renew"
	actForget  = "forget"
	actTurns   = "turns"
	actUp      = "up"
	actDown    = "down"
	actKeep    = "keep"
	actRename  = "rename"
	actRemove  = "remove"
	actFieldOf = "field"
)

// limited reports whether the account is held back by a state that clearing its limit resets
func limited(account *providerv1.Account) bool {
	switch account.GetStatus() {
	case "limited", "dead", "needs_sign_in":
		return true
	}
	return account.GetResets() != nil
}

// signsIn reports whether the account signs in rather than keeping a key, through a sign-in from the provider or from another program
func signsIn(entry *providerv1.Provider, account *providerv1.Account) bool {
	return account.GetAuth() == "oauth" || account.GetProgram() != "" || account.GetAuth() == "" && entry.GetSignsIn() && account.GetKeyEnv() == ""
}

// acts returns the rows for the account page, each only when it applies: signing in or changing the key, renewing the sign-in, clearing the
// limit, rotation and moving up or down when the provider has two or more accounts, storing the key, a row for each setting in fields, then
// renaming and removing the account
func (p *providers) acts(entry *providerv1.Provider, account *providerv1.Account, fields []*configv1.Setting) []act {
	var rows []act
	if signsIn(entry, account) {
		rows = append(rows, act{name: actSignIn})
	} else if entry.GetKeyed() {
		rows = append(rows, act{name: actKey})
	}
	if account.GetRenewable() {
		rows = append(rows, act{name: actRenew})
	}
	if limited(account) {
		rows = append(rows, act{name: actForget})
	}
	all := entry.GetAccounts()
	if len(all) > 1 {
		place := slices.IndexFunc(all, func(other *providerv1.Account) bool { return other.GetName() == account.GetName() })
		rows = append(rows, act{name: actTurns})
		if place > 0 {
			rows = append(rows, act{name: actUp})
		}
		if place >= 0 && place < len(all)-1 {
			rows = append(rows, act{name: actDown})
		}
	}
	if account.GetKeyEnv() != "" {
		rows = append(rows, act{name: actKeep})
	}
	for _, setting := range fields {
		rows = append(rows, act{name: actFieldOf, setting: setting})
	}
	return append(rows, act{name: actRename}, act{name: actRemove})
}

// accountKey records the inputs that built the rows on an account page: the read provider and account, the theme, the count of provider
// name listings kept so far and the current day for relative clock words. The page keeps the account kind settings beside the key
type accountKey struct {
	entry   *providerv1.Provider
	account *providerv1.Account
	look    theme.ID
	names   uint64
	day     int
}

// today returns the current day as a number for relative clock words, such as the time a sign-in ends
func today() int {
	now := time.Now()
	return now.Year()*1000 + now.YearDay()
}

// accountPage opens the account page over the provider page: the account state as a sentence, then its rows
func (p *providers) accountPage(of, name string) tea.Cmd {
	t := p.kit.Env.Theme
	current := func() (*providerv1.Provider, *providerv1.Account) {
		entry := p.find(of)
		for _, account := range entry.GetAccounts() {
			if account.GetName() == name {
				return entry, account
			}
		}
		return entry, nil
	}
	_, account := current()
	if account == nil {
		return nil
	}
	var rows []act
	// The cells from the last build and the inputs that built them. Rows returns the same cells while those inputs stay unchanged
	var cells [][]string
	var made accountKey
	var madeOf []*configv1.Setting
	madeOK := false
	var list *cards.List
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   account.GetTitle(),
		Glyph:   t.Glyphs.Models,
		Key:     "providers:account:" + name,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			if _, account := current(); account != nil {
				return []string{account.GetStanding()}
			}
			return nil
		},
		Columns: pageColumns,
		Rows: func() [][]string {
			entry, account := current()
			if account == nil {
				rows, cells, madeOK = nil, nil, false
				return nil
			}
			everyday, rare := p.options.Section(account.GetSection())
			fields := slices.Concat(everyday, rare)
			key := accountKey{entry: entry, account: account, look: p.kit.Env.Theme.ID(), names: p.names.seen(), day: today()}
			if madeOK && made == key && slices.Equal(madeOf, fields) {
				return cells
			}
			rows = p.acts(entry, account, fields)
			cells = make([][]string, len(rows))
			for i, row := range rows {
				cells[i] = p.actCells(entry, account, row)
			}
			made, madeOf, madeOK = key, fields, true
			return cells
		},
		Detail: func(i int) []string {
			entry, account := current()
			if account == nil || i < 0 || i >= len(rows) {
				return nil
			}
			if rows[i].setting != nil {
				return p.options.Detail(rows[i].setting)
			}
			if about := actAbout(entry, account, rows[i].name); about != "" {
				return []string{about}
			}
			return nil
		},
		Facts: func(i int) []render.Fact {
			if _, account := current(); account == nil || i < 0 || i >= len(rows) {
				return nil
			}
			return p.options.Facts(rows[i].setting)
		},
		Empty: func() string { return "This account was removed." },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			_, account := current()
			if account == nil || i < 0 || i >= len(rows) {
				return nil
			}
			if rows[i].setting != nil {
				return p.options.Hints(rows[i].setting)
			}
			return []wm.Hint{{Action: "hub.use", Label: actVerb(account, rows[i].name)}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				entry, account := current()
				if account == nil {
					return nil
				}
				return p.doAct(l, entry, account, rows[i])
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				entry, account := current()
				switch {
				case account == nil:
					return nil
				case rows[i].setting != nil:
					return p.options.Reset(l, rows[i].setting)
				}
				return p.removeAccount(l, entry, account)
			},
		},
	})
	list.ToggleDetail()
	list.Refresh()
	p.views.Add(list)
	p.options.Watch(list)
	return p.hub.Push(list)
}

// troubleOf returns the account's problem and its remedy in one line. It is empty when the account has no problem.
func troubleOf(entry *providerv1.Provider, account *providerv1.Account) string {
	switch account.GetStatus() {
	case "limited":
		if at := account.GetResets(); at != nil {
			return "Limit reached until " + provider.Clock(at.AsTime()) + "."
		}
		return "Limit reached."
	case "needs_sign_in":
		return "Sign-in expired. Sign in again."
	case "dead":
		return entry.GetDisplayName() + " rejected this account. Enter a new key or sign in again."
	case "unavailable":
		return cmp.Or(account.GetMissing(), "No API key or active sign-in.")
	}
	return ""
}

// actCells returns an account page row's cells.
func (p *providers) actCells(entry *providerv1.Provider, account *providerv1.Account, row act) []string {
	if row.setting != nil {
		return p.options.Cells(row.setting)
	}
	t := p.kit.Env.Theme
	switch row.name {
	case actSignIn:
		if account.GetCredentialOrigin() == providerv1.Origin_ORIGIN_UNSPECIFIED {
			return []string{"Sign in", "", ""}
		}
		return []string{"Reconnect", "", ""}
	case actKey:
		return []string{"Edit key", "", ""}
	case actRenew:
		if expires := account.GetExpires(); expires != nil {
			return []string{"Renew", "", render.Dim("Expires "+provider.Clock(expires.AsTime()), t)}
		}
		return []string{"Renew", "", ""}
	case actForget:
		return []string{"Clear limit", "", ""}
	case actTurns:
		if account.GetRotate() {
			return []string{"Rotation", "", "On"}
		}
		return []string{"Rotation", "", "Off"}
	case actUp:
		return []string{"Move up", "", ""}
	case actDown:
		return []string{"Move down", "", ""}
	case actKeep:
		return []string{"Store key", "", render.Dim("Read from "+account.GetKeyEnv(), t)}
	case actRename:
		return []string{"Rename", "", ""}
	}
	return []string{"Remove", "", ""}
}

// actAbout returns the line under an account page row. It is empty when the row's title says enough.
func actAbout(entry *providerv1.Provider, account *providerv1.Account, name string) string {
	all := entry.GetAccounts()
	place := slices.IndexFunc(all, func(other *providerv1.Account) bool { return other.GetName() == account.GetName() })
	switch name {
	case actTurns:
		return "Share sessions with the other accounts in rotation."
	case actUp:
		return "Try this account before " + all[max(place-1, 0)].GetTitle() + "."
	case actDown:
		return "Try this account after " + all[min(place+1, len(all)-1)].GetTitle() + "."
	case actKeep:
		return "Copy the key into icebath and stop reading " + account.GetKeyEnv() + "."
	}
	return ""
}

// actVerb returns the button label for an account page row.
func actVerb(account *providerv1.Account, name string) string {
	switch name {
	case actSignIn:
		return "sign in"
	case actKey:
		return "edit"
	case actRenew:
		return "renew"
	case actForget:
		return "clear"
	case actTurns:
		if account.GetRotate() {
			return "disable"
		}
		return "enable"
	case actUp:
		return "move up"
	case actDown:
		return "move down"
	case actKeep:
		return "store"
	case actRename:
		return "rename"
	}
	return "remove"
}

// doAct runs an account page row's enter action.
func (p *providers) doAct(l *cards.List, entry *providerv1.Provider, account *providerv1.Account, row act) tea.Cmd {
	if row.setting != nil {
		return p.options.Change(row.setting)
	}
	switch row.name {
	case actSignIn, actKey:
		return p.reconnect(entry, account, row.name == actKey)
	case actRenew:
		p.hub.Busy("Renewing the sign-in for " + account.GetTitle() + "...")
		return tui.Call(p.hub, func() (*providerv1.RenewResponse, error) {
			return p.service.Renew(p.kit.Env.Ctx, &providerv1.RenewRequest{Profile: p.profile, Provider: entry.GetName(), Account: account.GetName()})
		}, func(*providerv1.RenewResponse) tea.Cmd {
			return tea.Batch(p.hub.Done("Renewed the sign-in for "+account.GetTitle()+"."), p.load(entry.GetName()))
		})
	case actForget:
		p.hub.Busy("Clearing the limit...")
		return tui.Call(p.hub, func() (*providerv1.ResetResponse, error) {
			return p.service.Reset(p.kit.Env.Ctx, &providerv1.ResetRequest{Profile: p.profile, Provider: entry.GetName(), Account: account.GetName()})
		}, func(*providerv1.ResetResponse) tea.Cmd {
			return tea.Batch(p.hub.Done("Cleared the limit for "+account.GetTitle()+"."), p.load(entry.GetName()))
		})
	case actTurns:
		p.hub.Busy("Saving...")
		return tui.Call(p.hub, func() (*providerv1.SetTurnsResponse, error) {
			return p.service.SetTurns(p.kit.Env.Ctx, &providerv1.SetTurnsRequest{Profile: p.profile, Provider: entry.GetName(), Account: account.GetName(),
				On: !account.GetRotate()})
		}, func(turned *providerv1.SetTurnsResponse) tea.Cmd {
			return tea.Batch(p.hub.Done(turned.GetSaid()), p.load(entry.GetName()), p.options.Load(nil))
		})
	case actUp, actDown:
		return p.move(entry, account, map[bool]int{true: -1, false: 1}[row.name == actUp])
	case actKeep:
		l.Confirm(cards.Question{Text: "Store the key from " + account.GetKeyEnv() + " in icebath? The account stops reading the variable.",
			Verb: "Store"}, func() tea.Cmd {
			p.hub.Busy("Storing the key...")
			return tui.Call(p.hub, func() (*providerv1.KeepKeyResponse, error) {
				return p.service.KeepKey(p.kit.Env.Ctx, &providerv1.KeepKeyRequest{Profile: p.profile, Provider: entry.GetName(), Account: account.GetName()})
			}, func(*providerv1.KeepKeyResponse) tea.Cmd {
				return tea.Batch(p.hub.Done("Stored the key for "+account.GetTitle()+" in icebath."), p.load(entry.GetName()))
			})
		})
		return nil
	case actRename:
		return p.renameAccount(entry, account)
	}
	return p.removeAccount(l, entry, account)
}

// reconnect connects an account again as a job. With key set it offers a new key or a variable, otherwise the sign-in options, and then
// runs the chosen option's step.
func (p *providers) reconnect(entry *providerv1.Provider, account *providerv1.Account, key bool) tea.Cmd {
	title := "Reconnect"
	if key {
		title = "Edit key"
	}
	ways := slices.DeleteFunc(p.ways(entry), func(w way) bool { return (w.key || w.variable) != key })
	if len(ways) == 0 {
		return nil
	}
	j := newJob(p.kit, p.hub, title)
	target := Target{Profile: p.profile, Provider: entry, Account: account, Hub: p.hub, Next: j.Show, Getenv: p.env}
	target.Done = func(kept *providerv1.Account) tea.Cmd {
		return tea.Batch(j.End(), p.hub.Done("Connected the "+entry.GetDisplayName()+" account "+kept.GetTitle()+"."), p.load(entry.GetName()))
	}
	return p.wayStep(j, "How do you want to connect "+account.GetTitle()+"?", ways, target)
}

// move moves the account one place earlier or later in the provider's account order.
func (p *providers) move(entry *providerv1.Provider, account *providerv1.Account, step int) tea.Cmd {
	all := entry.GetAccounts()
	to := slices.IndexFunc(all, func(other *providerv1.Account) bool { return other.GetName() == account.GetName() }) + step
	if to < 0 || to >= len(all) {
		return nil
	}
	p.hub.Busy("Moving " + account.GetTitle() + "...")
	return tui.Call(p.hub, func() (*providerv1.MoveAccountResponse, error) {
		return p.service.MoveAccount(p.kit.Env.Ctx, &providerv1.MoveAccountRequest{Profile: p.profile, Provider: entry.GetName(), Account: account.GetName(),
			Priority: int32(to)})
	}, func(moved *providerv1.MoveAccountResponse) tea.Cmd {
		return tea.Batch(p.hub.Done(fmt.Sprintf("Moved %s to %s of %d.", account.GetTitle(), strs.Ordinal(int(moved.GetPriority())+1), len(all))),
			p.load(entry.GetName()), p.options.Load(nil))
	})
}

// Asks the account's new name: the name shown changes, and the key it is kept under follows it
func (p *providers) renameAccount(entry *providerv1.Provider, account *providerv1.Account) tea.Cmd {
	field := cards.Field{Label: "Name", Value: account.GetTitle(), Select: true}
	return p.kit.Ask(p.hub, "Rename", field, "Rename", func(title string) tea.Cmd {
		if title == account.GetTitle() {
			return nil
		}
		p.hub.Busy("Renaming...")
		return tui.Call(p.hub, func() (*providerv1.RenameAccountResponse, error) {
			return p.service.RenameAccount(p.kit.Env.Ctx, &providerv1.RenameAccountRequest{Profile: p.profile, Provider: entry.GetName(),
				Account: account.GetName(), Name: title})
		}, func(renamed *providerv1.RenameAccountResponse) tea.Cmd {
			moved := renamed.GetAccount().GetName()
			return tea.Batch(p.closeView("providers:account:"+account.GetName()), p.hub.Done("Renamed "+account.GetTitle()+" to "+title+"."),
				p.options.Load(nil), p.reload(entry.GetName(), func() tea.Cmd { return p.accountPage(entry.GetName(), moved) }))
		})
	})
}

// inHand selects the given account on its provider page, which lists the accounts first in the order they are tried
func (p *providers) inHand(of, account string) tea.Cmd {
	entry := p.find(of)
	at := slices.IndexFunc(entry.GetAccounts(), func(have *providerv1.Account) bool { return have.GetName() == account })
	for _, view := range slices.Backward(p.views.Lists()) {
		if view.Key() == "providers:"+of && at >= 0 {
			view.Select(at)
			break
		}
	}
	return nil
}

// accountDetail returns the lines about an account separated cleanly by block.
func (p *providers) accountDetail(entry *providerv1.Provider, account *providerv1.Account) []string {
	t := p.kit.Env.Theme
	var blocks [][]string
	if standing := account.GetStanding(); standing != entry.GetStanding() && strings.TrimSuffix(standing, ".") != account.GetState() {
		blocks = append(blocks, []string{standing})
	}
	// The row's state already shows a reached limit with its reset time
	if trouble := troubleOf(entry, account); trouble != "" && (account.GetStatus() != "limited" || account.GetResets() == nil) {
		blocks = append(blocks, []string{render.Warm(trouble, t)})
	}
	if reason := account.GetReason(); reason != "" {
		blocks = append(blocks, []string{render.Dim(entry.GetDisplayName()+" said: "+reason, t)})
	}
	return render.Blocks(blocks...)
}

// accountFacts returns the labeled values that tell an account apart: its place in the order the accounts are tried, its sign-in expiry
// and its fingerprint.
func accountFacts(entry *providerv1.Provider, account *providerv1.Account) []render.Fact {
	order, expires := "", ""
	if n := len(entry.GetAccounts()); n > 1 {
		place := slices.IndexFunc(entry.GetAccounts(), func(other *providerv1.Account) bool { return other.GetName() == account.GetName() })
		order = fmt.Sprintf("%s of %d", strs.Ordinal(place+1), n)
	}
	if at := account.GetExpires(); at != nil {
		expires = provider.Clock(at.AsTime())
	}
	return []render.Fact{{Label: "Order", Value: order}, {Label: "Sign-in expires", Value: expires},
		{Label: "Fingerprint", Value: account.GetFingerprint()}}
}

// Time left before a moment in words: in about 2 hours, in 5 minutes, soon
func left(at time.Time) string {
	span := time.Until(at)
	switch {
	case span <= time.Minute:
		return "soon"
	case span >= 48*time.Hour:
		return "in about " + strconv.Itoa(int(span.Round(24*time.Hour)/(24*time.Hour))) + " days"
	case span >= 2*time.Hour:
		return "in about " + strconv.Itoa(int(span.Round(time.Hour)/time.Hour)) + " hours"
	case span >= time.Hour:
		return "in about an hour"
	}
	minutes := int((span + time.Minute - 1) / time.Minute)
	if minutes == 1 {
		return "in a minute"
	}
	return "in " + strconv.Itoa(minutes) + " minutes"
}
