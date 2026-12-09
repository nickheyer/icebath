package app

import (
	"strings"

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

// fieldWords maps each field key to its title and the help line under its input. The identifier field takes the title and help from its
// identifier type
var fieldWords = map[string]struct{ title, help string }{
	"label":               {"Name", "A name for you."},
	"origin":              {"Site", "The site's address, where it is filled in."},
	"identifier_type":     {"Signs in with", "What you sign in to the account with."},
	"email":               {"Email address", ""},
	"phone":               {"Phone number", ""},
	"username":            {"Username", ""},
	"password":            {"Password", "It is never shown again."},
	"otp_secret":          {"Authenticator key", "The setup key the site shows for two-step sign-in, or an otpauth:// link. It is never shown again."},
	"card_number":         {"Card number", "It is never shown again."},
	"cardholder_name":     {"Name on the card", ""},
	"exp_month":           {"Expiry month", ""},
	"exp_year":            {"Expiry year", ""},
	"cvc":                 {"Security code", "Enter the three- or four-digit code on your card. The vault won't show it again."},
	"billing_postal_code": {"Billing postal code", ""},
	"address_line1":       {"Address line 1", "The street and number."},
	"address_line2":       {"Address line 2", "The flat, floor or building."},
	"city":                {"City", ""},
	"state":               {"State or region", ""},
	"postal_code":         {"Postal code", ""},
	"country":             {"Country", ""},
}

// steps lists, for each item kind, the forms that ask for new item fields after the item name and site. Each form has up to three fields
// under an intro line. The add flow then asks for every field that no step lists, three at a time
var steps = map[string][]struct {
	intro string
	keys  []string
}{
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

// fieldTitle returns the title for a field key. The identifier field takes the title for its identifier type
func fieldTitle(key, identifier string) string {
	if key == "identifier" {
		key = identifier
	}
	if words, ok := fieldWords[key]; ok {
		return words.title
	}
	return key
}

// formField returns a form field for one item field. A secret field always starts empty and never shows the stored value.
func formField(f *vaultv1.Field, identifier, value string) cards.Field {
	key := f.GetKey()
	words := fieldWords[key]
	if key == "identifier" {
		words = fieldWords[identifier]
	}
	field := cards.Field{ID: key, Label: words.title, Value: value, Required: f.GetRequired(), Help: words.help}
	if f.GetSecret() {
		field.Kind, field.Value = cards.FieldSecret, ""
	}
	return field
}

// itemPage opens the page for an item in this vault. Its rows show the name, the site and every field for the item kind, with secrets as
// dots, then a Remove row. Each row opens its own form to change the value
func (p *page) itemPage(listed *vaultv1.Item) tea.Cmd {
	handle := listed.GetHandle()
	t := p.kit.Env.Theme
	var item *vaultv1.ItemResponse
	var err error
	loaded := false
	var view *cards.List
	// fieldRow is one page row: the name, the site, a field for the item kind, or Remove
	type fieldRow struct {
		key    string
		value  *vaultv1.Value
		remove bool
	}
	var shown []fieldRow
	// asked numbers each item read request and heard is the number for the last answer applied, so an answer that arrives after a later
	// answer is dropped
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
			return []string{withArticle(kinds[item.GetItem().GetKind()]) + " the agent may fill in on " + item.GetItem().GetOrigin() + "."}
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
			case r.key == "identifier" && fieldWords[identifier()].help != "":
				return []string{fieldWords[identifier()].help}
			case r.key == "identifier" || fieldWords[r.key].help == "":
				return nil
			}
			return []string{fieldWords[r.key].help}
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
						// The page goes by the name of its item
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
					field := cards.Field{Label: fieldWords[r.key].title, Help: fieldWords[r.key].help, Select: true, Value: item.GetItem().GetLabel()}
					if r.key == "origin" {
						field.Value = item.GetItem().GetOrigin()
					}
					return p.kit.Ask(p.hub, field.Label, field, "Save", save)
				case r.key == "identifier_type":
					return p.kit.PickFrom(p.hub, "Signs in with", []string{"What you sign in to the account with."}, "choose", identifierChoices(), identifier(),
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

// askField asks for one typed field. An optional field accepts an empty answer, which clears the value
func (p *page) askField(field cards.Field, required bool, save func(value string) tea.Cmd) tea.Cmd {
	if required {
		return p.kit.Ask(p.hub, field.Label, field, "Save", save)
	}
	return p.kit.AskAny(p.hub, field.Label, field, "Save", save)
}

// valueWords returns the row text for a field value: dots for a secret, and an empty string for an unset field
func valueWords(value *vaultv1.Value) string {
	switch {
	case !value.GetSet():
		return ""
	case value.GetField().GetSecret():
		return "••••••••"
	case value.GetField().GetKey() == "identifier_type":
		return fieldWords[value.GetValue()].title
	}
	return value.GetValue()
}

// identifierChoices returns the sign-in identifier types for an account as picker choices
func identifierChoices() []tui.Choice {
	choices := make([]tui.Choice, len(vault.IdentifierTypes))
	for i, id := range vault.IdentifierTypes {
		choices[i] = tui.Choice{ID: id, Title: fieldWords[id].title}
	}
	return choices
}

// changeField changes one item field, shows what changed, then reads the item and the vault again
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

// add adds an item in steps: its kind, its name and site, then its fields in forms of up to three. An account picks its identifier type
// before the field forms. Nothing is saved until the user answers the last step and the vault accepts the item
func (p *page) add() tea.Cmd {
	if p.state == nil {
		return nil
	}
	f := p.kit.Flow(p.hub, "Add an item")
	var choices []tui.Choice
	for _, kind := range p.state.GetKinds() {
		choices = append(choices, tui.Choice{ID: kind.GetKind(), Title: titles[kind.GetKind()], Detail: purposes[kind.GetKind()]})
	}
	return f.Pick("What to save.", choices, "", func(choice tui.Choice) tea.Cmd {
		var kind *vaultv1.Kind
		for _, k := range p.state.GetKinds() {
			if k.GetKind() == choice.ID {
				kind = k
			}
		}
		named := []cards.Field{
			{ID: "label", Label: "Name", Required: true, Help: fieldWords["label"].help},
			{ID: "origin", Label: "Site", Required: true, Help: fieldWords["origin"].help, Check: func(value string) string {
				if value = strings.TrimSpace(value); !strings.HasPrefix(value, "https://") && !strings.HasPrefix(value, "http://") {
					return "An address starts with https://."
				}
				return ""
			}},
		}
		return f.Ask("Which "+kinds[kind.GetKind()]+" it is and where it is filled in.", named, "", func(values map[string]string) tea.Cmd {
			request := &vaultv1.AddRequest{Profile: p.profile, Kind: kind.GetKind(), Label: strings.TrimSpace(values["label"]),
				Origin: strings.TrimSpace(values["origin"]), Values: map[string]string{}}
			if kind.GetKind() != "login" {
				return p.fields(f, "", request, batches(kind), 0)
			}
			return f.Pick("What you sign in to the account with.", identifierChoices(), "", func(choice tui.Choice) tea.Cmd {
				request.Values["identifier_type"] = choice.ID
				return p.fields(f, choice.ID, request, batches(kind), 0)
			})
		})
	})
}

// batch is one form in the add flow: a group of new item fields and the intro line above them
type batch struct {
	intro  string
	fields []*vaultv1.Field
}

// batches returns the forms for new item fields after the item name and site: first the forms from steps for this kind, then the remaining
// fields three at a time. The identifier type for an account is picked before these forms
func batches(kind *vaultv1.Kind) []batch {
	byKey := map[string]*vaultv1.Field{}
	for _, field := range kind.GetFields() {
		byKey[field.GetKey()] = field
	}
	asked := map[string]bool{"identifier_type": true}
	var out []batch
	for _, step := range steps[kind.GetKind()] {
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
		out = append(out, batch{intro: "The rest of the " + kinds[kind.GetKind()] + ".", fields: rest[:n]})
		rest = rest[n:]
	}
	return out
}

// fields asks the form at position at, then each later form, then saves the item. When the vault refuses the item, the hub shows the reason
// and the flow stays on its last step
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
			done := p.hub.Done("Saved " + item.GetLabel() + ", which the agent may fill in on " + item.GetOrigin() + ".")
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
