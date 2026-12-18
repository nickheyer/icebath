package app

import (
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/vault"
	vaultv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/vault/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// fieldWord is a field's display label and help text.
type fieldWord struct{ title, help string }

// fieldWords maps field keys to their display labels and help text.
var fieldWords = sync.OnceValue(func() map[string]fieldWord {
	return map[string]fieldWord{
		"label":               {"Name", "Display name for this item."},
		"origin":              {"Site", "Site URL where this item can be filled."},
		"identifier_type":     {"Signs in with", "Identifier type used to sign in."},
		"email":               {"Email address", ""},
		"phone":               {"Phone number", ""},
		"username":            {"Username", ""},
		"password":            {"Password", "Stored encrypted and never shown again."},
		"otp_secret":          {"Authenticator key", "Base32 setup key or otpauth://totp URI. Never shown again."},
		"card_number":         {"Card number", "Stored encrypted and never shown again."},
		"cardholder_name":     {"Name on the card", ""},
		"exp_month":           {"Expiry month", ""},
		"exp_year":            {"Expiry year", ""},
		"cvc":                 {"Security code", "Enter the three- or four-digit code on your card. Never shown again."},
		"billing_postal_code": {"Billing postal code", ""},
		"address_line1":       {"Address line 1", "The street and number."},
		"address_line2":       {"Address line 2", "The flat, floor or building."},
		"city":                {"City", ""},
		"state":               {"State or region", ""},
		"postal_code":         {"Postal code", ""},
		"country":             {"Country", ""},
	}
})

// formStep is one add-item wizard page: its intro line and the field keys it asks for.
type formStep struct {
	intro string
	keys  []string
}

// steps defines grouped form pages (up to 3 fields each) for the add-item wizard.
var steps = sync.OnceValue(func() map[string][]formStep {
	return map[string][]formStep{
		"login": {{"Enter your sign-in details.", []string{"identifier", "password", "otp_secret"}}},
		"payment": {
			{"Enter your card and billing details.", []string{"card_number", "cardholder_name", "billing_postal_code"}},
			{"Enter the expiration date and security code.", []string{"exp_month", "exp_year", "cvc"}},
		},
		"address": {
			{"The street and the town.", []string{"address_line1", "address_line2", "city"}},
			{"The region, the postal code and the country.", []string{"state", "postal_code", "country"}},
		},
	}
})

// fieldTitle returns the display label for key, using identifier for the identifier field.
func fieldTitle(key, identifier string) string {
	if key == "identifier" {
		key = identifier
	}
	if words, ok := fieldWords()[key]; ok {
		return words.title
	}
	return key
}

// formField returns a form field for one item field. A secret field always starts empty and never shows the stored value.
func formField(f *vaultv1.Field, identifier, value string) cards.Field {
	key := f.GetKey()
	words := fieldWords()[key]
	if key == "identifier" {
		words = fieldWords()[identifier]
	}
	field := cards.Field{ID: key, Label: words.title, Value: value, Required: f.GetRequired(), Help: words.help}
	if f.GetSecret() {
		field.Kind, field.Value = cards.FieldSecret, ""
	}
	return field
}

// itemPage opens the detail and edit screen for a local vault item.
func (p *page) itemPage(listed *vaultv1.Item) tea.Cmd {
	handle := listed.GetHandle()
	t := p.kit.Env.Theme
	var item *vaultv1.ItemResponse
	var err error
	loaded := false
	var view *cards.List
	// fieldRow represents a row on the item detail screen.
	type fieldRow struct {
		key    string
		value  *vaultv1.Value
		remove bool
	}
	var shown []fieldRow
	// Track request sequence numbers to ignore stale responses.
	var asked, heard uint64
	read := func() tea.Cmd {
		asked++
		at := asked
		return tui.Async(func() func() tea.Cmd {
			got, failed := p.service.Item(p.kit.Env.Ctx, &vaultv1.ItemRequest{Profile: p.profile, Handle: handle})
			return func() tea.Cmd {
				if at <= heard {
					return nil
				}
				heard = at
				item, err, loaded = got, failed, true
				view.Refresh()
				if failed != nil {
					return p.hub.Fail(lang.Reason(failed))
				}
				return nil
			}
		})
	}
	identifier := func() string {
		for _, value := range item.GetValues() {
			if value.GetField().GetKey() == "identifier_type" {
				return value.GetValue()
			}
		}
		return "username"
	}
	view = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   listed.GetLabel(),
		Glyph:   t.Glyphs.Keys,
		Key:     Screen + ":" + handle,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			if item == nil {
				return nil
			}
			return []string{withArticle(kinds()[item.GetItem().GetKind()]) + " the agent may fill in on " + item.GetItem().GetOrigin() + "."}
		},
		Columns: configapp.Columns,
		Rows: func() [][]string {
			shown = nil
			if item == nil {
				return nil
			}
			shown = append(shown, fieldRow{key: "label"}, fieldRow{key: "origin"})
			for _, value := range item.GetValues() {
				shown = append(shown, fieldRow{key: value.GetField().GetKey(), value: value})
			}
			shown = append(shown, fieldRow{remove: true})
			signs := identifier()
			cells := make([][]string, len(shown))
			for i, r := range shown {
				switch {
				case r.remove:
					cells[i] = []string{"Remove", "", ""}
				case r.key == "label":
					cells[i] = []string{"Name", "", item.GetItem().GetLabel()}
				case r.key == "origin":
					cells[i] = []string{"Site", "", item.GetItem().GetOrigin()}
				default:
					cells[i] = []string{fieldTitle(r.key, signs), "", valueWords(r.value)}
				}
			}
			return cells
		},
		Detail: func(i int) []string {
			r := shown[i]
			switch {
			case r.remove:
				return []string{"Permanently remove " + item.GetItem().GetLabel() + " from this vault."}
			case r.key == "identifier" && fieldWords()[identifier()].help != "":
				return []string{fieldWords()[identifier()].help}
			case r.key == "identifier" || fieldWords()[r.key].help == "":
				return nil
			}
			return []string{fieldWords()[r.key].help}
		},
		Empty: func() string { return tui.Waiting(loaded, err, "") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return nil
			}
			if shown[i].remove {
				return []wm.Hint{{Action: "hub.use", Label: "remove"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "change"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				r := shown[i]
				save := func(value string) tea.Cmd {
					return p.changeField(item.GetItem(), r.key, value, func() tea.Cmd {
						// Keep the page title synced with the item label.
						if r.key == "label" {
							view.Retitle(value)
						}
						return read()
					})
				}
				switch {
				case r.remove:
					question := cards.Question{Text: "Remove " + item.GetItem().GetLabel() + "? The agent can no longer fill it in, and its contents are " +
						"permanently deleted.", Verb: "Remove", Deletes: true}
					l.Confirm(question, func() tea.Cmd {
						label := item.GetItem().GetLabel()
						p.hub.Busy("Removing " + label + "...")
						return tui.Call(p.hub, func() (*vaultv1.RemoveResponse, error) {
							return p.service.Remove(p.kit.Env.Ctx, &vaultv1.RemoveRequest{Profile: p.profile, Handle: handle})
						}, func(*vaultv1.RemoveResponse) tea.Cmd {
							return tea.Batch(p.hub.Done("Removed "+label+"."), p.hub.Close(view), p.load(nil))
						})
					})
					return nil
				case r.key == "label", r.key == "origin":
					field := cards.Field{Label: fieldWords()[r.key].title, Help: fieldWords()[r.key].help, Select: true, Value: item.GetItem().GetLabel()}
					if r.key == "origin" {
						field.Value = item.GetItem().GetOrigin()
					}
					return p.kit.Ask(p.hub, field.Label, field, "Save", save)
				case r.key == "identifier_type":
					return p.kit.PickFrom(p.hub, "Signs in with", []string{"Identifier type used to sign in."}, "choose", identifierChoices(), identifier(),
						func(choice tui.Choice) tea.Cmd { return save(choice.ID) })
				}
				field := formField(r.value.GetField(), identifier(), r.value.GetValue())
				field.Select = true
				return p.askField(field, r.value.GetField().GetRequired(), save)
			},
		},
	})
	view.ToggleDetail()
	p.views.Add(view)
	return tea.Batch(p.hub.Push(view), read())
}

// askField prompts for a field value, allowing empty input to clear optional fields.
func (p *page) askField(field cards.Field, required bool, save func(value string) tea.Cmd) tea.Cmd {
	if required {
		return p.kit.Ask(p.hub, field.Label, field, "Save", save)
	}
	return p.kit.AskAny(p.hub, field.Label, field, "Save", save)
}

// valueWords formats a field value for list display, masking secrets.
func valueWords(value *vaultv1.Value) string {
	switch {
	case !value.GetSet():
		return ""
	case value.GetField().GetSecret():
		return "••••••••"
	case value.GetField().GetKey() == "identifier_type":
		return fieldWords()[value.GetValue()].title
	}
	return value.GetValue()
}

// identifierChoices builds picker options for login identifier types.
func identifierChoices() []tui.Choice {
	choices := make([]tui.Choice, len(vault.IdentifierTypes))
	words := fieldWords()
	for i, id := range vault.IdentifierTypes {
		choices[i] = tui.Choice{ID: id, Title: words[id].title}
	}
	return choices
}

// changeField updates a field on item, shows confirmation, and refreshes the views.
func (p *page) changeField(item *vaultv1.Item, field, value string, then func() tea.Cmd) tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*vaultv1.AddResponse, error) {
		return p.service.Change(p.kit.Env.Ctx, &vaultv1.ChangeRequest{Profile: p.profile, Handle: item.GetHandle(), Field: field, Value: value})
	}, func(changed *vaultv1.AddResponse) tea.Cmd {
		title := fieldTitle(field, "")
		if field == "identifier" {
			title = "Credentials"
		}
		return tea.Batch(p.hub.Done("Changed "+strs.Lower(title)+" of "+changed.GetItem().GetLabel()+"."), then(), p.load(nil))
	})
}

// add runs the multi-step wizard to create a new vault item.
func (p *page) add() tea.Cmd {
	if p.state == nil {
		return nil
	}
	f := p.kit.Flow(p.hub, "Add an item")
	var choices []tui.Choice
	about := purposes()
	kindTitles := titles()
	for _, kind := range p.state.GetKinds() {
		choices = append(choices, tui.Choice{ID: kind.GetKind(), Title: kindTitles[kind.GetKind()], Detail: about[kind.GetKind()]})
	}
	return f.Pick("What to save.", choices, "", func(choice tui.Choice) tea.Cmd {
		var kind *vaultv1.Kind
		for _, k := range p.state.GetKinds() {
			if k.GetKind() == choice.ID {
				kind = k
			}
		}
		named := []cards.Field{
			{ID: "label", Label: "Name", Required: true, Help: fieldWords()["label"].help},
			{ID: "origin", Label: "Site", Required: true, Help: fieldWords()["origin"].help, Check: func(value string) string {
				if value = strings.TrimSpace(value); !strings.HasPrefix(value, "https://") && !strings.HasPrefix(value, "http://") {
					return "An address starts with https://."
				}
				return ""
			}},
		}
		return f.Ask("Enter the item name and site URL.", named, "", func(values map[string]string) tea.Cmd {
			request := &vaultv1.AddRequest{Profile: p.profile, Kind: kind.GetKind(), Label: strings.TrimSpace(values["label"]),
				Origin: strings.TrimSpace(values["origin"]), Values: map[string]string{}}
			if kind.GetKind() != "login" {
				return p.fields(f, "", request, batches(kind), 0)
			}
			return f.Pick("Choose how you sign in to this account.", identifierChoices(), "", func(choice tui.Choice) tea.Cmd {
				request.Values["identifier_type"] = choice.ID
				return p.fields(f, choice.ID, request, batches(kind), 0)
			})
		})
	})
}

// batch groups up to three fields for one step of the add-item wizard.
type batch struct {
	intro  string
	fields []*vaultv1.Field
}

// batches splits a kind's fields into wizard steps of up to three fields.
func batches(kind *vaultv1.Kind) []batch {
	byKey := map[string]*vaultv1.Field{}
	for _, field := range kind.GetFields() {
		byKey[field.GetKey()] = field
	}
	asked := map[string]bool{"identifier_type": true}
	var out []batch
	for _, step := range steps()[kind.GetKind()] {
		b := batch{intro: step.intro}
		for _, key := range step.keys {
			if field, ok := byKey[key]; ok {
				b.fields, asked[key] = append(b.fields, field), true
			}
		}
		if len(b.fields) > 0 {
			out = append(out, b)
		}
	}
	var rest []*vaultv1.Field
	for _, field := range kind.GetFields() {
		if !asked[field.GetKey()] {
			rest = append(rest, field)
		}
	}
	for len(rest) > 0 {
		n := min(len(rest), 3)
		out = append(out, batch{intro: "Additional details.", fields: rest[:n]})
		rest = rest[n:]
	}
	return out
}

// fields presents wizard step at recursively and submits the item on the final step.
func (p *page) fields(f *tui.Flow, identifier string, request *vaultv1.AddRequest, forms []batch, at int) tea.Cmd {
	form := forms[at]
	var asked []cards.Field
	for _, field := range form.fields {
		asked = append(asked, formField(field, identifier, ""))
	}
	last := at == len(forms)-1
	verb := ""
	if last {
		verb = "Add"
	}
	return f.Ask(form.intro, asked, verb, func(values map[string]string) tea.Cmd {
		for _, field := range form.fields {
			request.Values[field.GetKey()] = values[field.GetKey()]
		}
		if !last {
			return p.fields(f, identifier, request, forms, at+1)
		}
		p.hub.Busy("Saving " + request.GetLabel() + "...")
		return tui.Call(p.hub, func() (*vaultv1.AddResponse, error) {
			return p.service.Add(p.kit.Env.Ctx, request)
		}, func(added *vaultv1.AddResponse) tea.Cmd {
			item := added.GetItem()
			done := p.hub.Done("Saved " + item.GetLabel() + " for " + item.GetOrigin() + ".")
			return tea.Batch(f.End(), done, p.load(func() tea.Cmd {
				for i, r := range p.listed {
					if r.item != nil && r.item.GetHandle() == item.GetHandle() {
						p.root.Select(i)
					}
				}
				return nil
			}))
		})
	})
}
