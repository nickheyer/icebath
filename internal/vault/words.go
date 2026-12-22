package vault

import (
	"slices"
	"sync"
)

// Word is the name for people of a field or of a value a field takes, and what to enter in the field.
type Word struct {
	Title string
	// About says what to enter, empty when the title says it all
	About string
}

// words holds the name and the help of every field an item has, and of every identifier type, by key. The identifier field of a login
// takes the name of its identifier type when one is chosen.
var words = sync.OnceValue(func() map[string]Word {
	return map[string]Word{
		"label":               {"Name", "The name the item is listed under, such as GitHub work account."},
		"origin":              {"Site", "Address of the site the item may be filled on, starting with https:// or http://."},
		"identifier_type":     {"Signs in with", "What the site takes as the account name."},
		"identifier":          {"Email, phone or username", "What you sign in to the site with."},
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

// WordOf returns the name and the help of the field or identifier type key, and the key itself as the name when it has none.
func WordOf(key string) Word {
	if word, ok := words()[key]; ok {
		return word
	}
	return Word{Title: key}
}

// Step is one step of adding an item: a sentence and the keys of the fields asked together.
type Step struct {
	Intro string
	Keys  []string
}

// Kind is what a kind of item is for people: its name, what it is for, the noun a sentence names it with, and the steps that ask for
// everything an item of the kind holds.
type Kind struct {
	Title, About, Noun string
	Steps              []Step
}

// itemStep asks for the name and the site every item has.
var itemStep = Step{Intro: "Enter the item name and site URL.", Keys: []string{"label", "origin"}}

// kinds holds the name, the purpose and the noun of every kind, and the steps that ask for its fields, up to three fields each.
var kinds = sync.OnceValue(func() map[string]Kind {
	return map[string]Kind{
		"login": {Title: "Account", About: "Sign in to a site with a saved username and password", Noun: "account", Steps: []Step{
			{Intro: "Choose how you sign in to this account.", Keys: []string{"identifier_type"}},
			{Intro: "Enter your sign-in details.", Keys: []string{"identifier", "password", "otp_secret"}},
		}},
		"payment": {Title: "Card", About: "Fill in card details at checkout", Noun: "card", Steps: []Step{
			{Intro: "Enter your card and billing details.", Keys: []string{"card_number", "cardholder_name", "billing_postal_code"}},
			{Intro: "Enter the expiration date and security code.", Keys: []string{"exp_month", "exp_year", "cvc"}},
		}},
		"address": {Title: "Address", About: "Fill in an address on a web form", Noun: "address", Steps: []Step{
			{Intro: "The street and the town.", Keys: []string{"address_line1", "address_line2", "city"}},
			{Intro: "The region, the postal code and the country.", Keys: []string{"state", "postal_code", "country"}},
		}},
	}
})

// KindOf returns what kind is for people, with steps that ask for the name and the site first and for every field of the kind after
// them: a field no step of the table names is asked in further steps of up to three fields. An unknown kind has its key as its name.
func KindOf(kind string) Kind {
	found, ok := kinds()[kind]
	if !ok {
		return Kind{Title: kind, Noun: kind}
	}
	asked := map[string]bool{}
	steps := []Step{itemStep}
	for _, step := range found.Steps {
		steps = append(steps, Step{Intro: step.Intro, Keys: slices.Clone(step.Keys)})
		for _, key := range step.Keys {
			asked[key] = true
		}
	}
	var rest []string
	for _, field := range KindFields(kind) {
		if !asked[field.Key] {
			rest = append(rest, field.Key)
		}
	}
	for len(rest) > 0 {
		n := min(len(rest), 3)
		steps = append(steps, Step{Intro: "Additional details.", Keys: rest[:n]})
		rest = rest[n:]
	}
	found.Steps = steps
	return found
}

// ItemFields returns the fields every item has, whatever its kind: its name (label) and its site (origin).
func ItemFields() []Field {
	return []Field{titled(Field{Key: "label", Required: true}), titled(Field{Key: "origin", Required: true})}
}

// titled returns f with its name and help from the table.
func titled(f Field) Field {
	word := WordOf(f.Key)
	f.Title, f.About = word.Title, word.About
	return f
}
