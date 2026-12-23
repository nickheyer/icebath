package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/vault"
	vaultv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/vault/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Verbs is what VaultService and /vault do with the autofill vault of a profile: list its items, password managers and key, save,
// change and remove items of the profile's own vault, turn password managers on and off, unlock and lock them, and move the vault key.
// Each verb that changes something answers with the sentence a person reads.
type Verbs struct {
	config *config.Config
	vault  *vault.Vault
}

// Profile returns the configuration of the profile a request names, or of the caller's profile when the name is empty.
func (v *Verbs) Profile(ctx context.Context, name string) (*config.Config, error) {
	return server.Profile(ctx, v.config, name)
}

// refusal converts user-facing vault errors into FailedPrecondition RPC errors.
func refusal(err error) error {
	var shown *vault.Error
	var locked *vault.Locked
	if errors.As(err, &shown) || errors.As(err, &locked) {
		return connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return err
}

func item(listed vault.Listed) *vaultv1.Item {
	return &vaultv1.Item{Handle: listed.ID, Source: listed.Source, Kind: listed.Kind, Label: listed.Label, Identifier: listed.Identifier,
		Origin: listed.Origin, Local: listed.Local, Otp: listed.OTP}
}

func field(f vault.Field) *vaultv1.Field {
	message := &vaultv1.Field{Key: f.Key, Required: f.Required, Secret: f.Secret, Title: f.Title, About: f.About}
	for _, choice := range f.Choices {
		message.Choices = append(message.Choices, &vaultv1.Choice{Value: choice.Value, Title: choice.Title})
	}
	return message
}

func key(view vault.KeyView) *vaultv1.Key {
	return &vaultv1.Key{Storage: view.Storage, Path: view.Path, Service: view.Service, Account: view.Account, Configured: view.Configured,
		Keychain: view.Keychain, KeychainLeft: view.Left, Moves: moves(view)}
}

// moves returns where the key can move to now: to the keychain unless it is there or is to be made there, and to a file when it is in
// the keychain, a copy was left there, or it is to be made there.
func moves(view vault.KeyView) []string {
	var out []string
	if view.Storage != "keychain" && (view.Storage != "none" || view.Configured != "keychain") {
		out = append(out, "keychain")
	}
	if view.Storage == "keychain" || view.Left != "" || view.Storage == "none" && view.Configured == "keychain" {
		out = append(out, "file")
	}
	return out
}

// kinds returns every kind of item with its fields, its name, its purpose and the steps that ask for an item of it.
func kinds() []*vaultv1.Kind {
	var out []*vaultv1.Kind
	for _, kind := range vault.Kinds {
		said := vault.KindOf(kind)
		message := &vaultv1.Kind{Kind: kind, Title: said.Title, About: said.About, Noun: said.Noun}
		for _, each := range vault.KindFields(kind) {
			message.Fields = append(message.Fields, field(each))
		}
		for _, step := range said.Steps {
			message.Steps = append(message.Steps, &vaultv1.Step{Intro: step.Intro, Keys: step.Keys})
		}
		out = append(out, message)
	}
	return out
}

// place returns where kind sorts among vault.Kinds, unknown kinds last.
func place(kind string) int {
	if at := slices.Index(vault.Kinds, kind); at >= 0 {
		return at
	}
	return len(vault.Kinds)
}

// List lists the items of cfg's profile in kind order, each source in its own order, with the password managers, the key and the
// kinds. bare lists the items of the profile's own vault and the names of the password managers alone.
func (v *Verbs) List(ctx context.Context, cfg *config.Config, bare bool) (*vaultv1.ListResponse, error) {
	if bare {
		response := &vaultv1.ListResponse{}
		items, err := v.vault.Store(cfg).Items()
		if err != nil {
			return nil, refusal(err)
		}
		for _, own := range items {
			response.Items = append(response.Items, item(vault.Listed{Item: own, Source: vault.OwnTitle, Local: true}))
		}
		for _, backend := range v.vault.Of(cfg) {
			response.Sources = append(response.Sources, &vaultv1.Source{Name: backend.Name, DisplayName: backend.TitleOf(cfg)})
		}
		return response, nil
	}
	rows, locked, sources, err := v.vault.Overview(ctx, cfg)
	if err != nil {
		return nil, refusal(err)
	}
	view, err := v.vault.Key(cfg)
	if err != nil {
		return nil, refusal(err)
	}
	slices.SortStableFunc(rows, func(a, b vault.Listed) int { return cmp.Compare(place(a.Kind), place(b.Kind)) })
	response := &vaultv1.ListResponse{Locked: locked, Key: key(view), Kinds: kinds()}
	for _, row := range rows {
		response.Items = append(response.Items, item(row))
	}
	for _, source := range sources {
		response.Sources = append(response.Sources, &vaultv1.Source{Name: source.Name, DisplayName: source.Title, State: source.State,
			Locked: source.Locked, Ready: source.Ready, Missing: source.Missing})
	}
	for _, each := range vault.ItemFields() {
		response.ItemFields = append(response.ItemFields, field(each))
	}
	return response, nil
}

// noun returns the noun of kind with its article, such as "an account".
func noun(kind string) string {
	return article(vault.KindOf(kind).Noun)
}

// Add saves a new item in the profile's own vault and says what it saved.
func (v *Verbs) Add(cfg *config.Config, kind, label, origin string, values map[string]string) (*vaultv1.AddResponse, error) {
	added, err := v.vault.Add(cfg, kind, label, origin, values)
	if err != nil {
		return nil, refusal(err)
	}
	return &vaultv1.AddResponse{Item: item(vault.Listed{Item: added, Source: vault.OwnTitle, Local: true}),
		Note: "Saved " + added.Label + ", " + noun(added.Kind) + " for " + added.Origin + ", as " + added.ID + "."}, nil
}

// Item returns the item with handle and, for an item of the profile's own vault, each of its fields without a secret value.
func (v *Verbs) Item(ctx context.Context, cfg *config.Config, handle string) (*vaultv1.ItemResponse, error) {
	listed, fields, err := v.vault.Item(ctx, cfg, handle)
	if err != nil {
		return nil, refusal(err)
	}
	response := &vaultv1.ItemResponse{Item: item(listed)}
	for _, shown := range fields {
		response.Values = append(response.Values, &vaultv1.Value{Field: field(shown.Field), Value: shown.Value, Set: shown.Set})
	}
	return response, nil
}

// Change changes one field of an item of the profile's own vault and says which.
func (v *Verbs) Change(ctx context.Context, cfg *config.Config, handle, which, value string) (*vaultv1.AddResponse, error) {
	changed, err := v.vault.Change(ctx, cfg, handle, which, value)
	if err != nil {
		return nil, refusal(err)
	}
	note := "Changed the " + strs.Lower(vault.WordOf(which).Title) + " of " + changed.Label + "."
	if which == "identifier_type" {
		note = changed.Label + " signs in with " + article(strs.Lower(vault.WordOf(changed.IdentifierType).Title)) + "."
	}
	return &vaultv1.AddResponse{Item: item(vault.Listed{Item: changed, Source: vault.OwnTitle, Local: true}), Note: note}, nil
}

// article returns word with "a" or "an" before it.
func article(word string) string {
	if word != "" && strings.ContainsRune("aeiou", rune(word[0])) {
		return "an " + word
	}
	return "a " + word
}

// Remove removes an item from the profile's own vault and says so, or says no item has handle.
func (v *Verbs) Remove(ctx context.Context, cfg *config.Config, handle string) (*vaultv1.RemoveResponse, error) {
	label := handle
	if found, err := v.vault.Store(cfg).Item(handle); err == nil && found != nil {
		label = found.Label
	}
	removed, err := v.vault.Remove(ctx, cfg, handle)
	if err != nil {
		return nil, refusal(err)
	}
	if !removed {
		return &vaultv1.RemoveResponse{Note: "No vault item has the handle " + handle + ". /vault list shows the handles."}, nil
	}
	return &vaultv1.RemoveResponse{Removed: true, Note: "Removed " + label + " from the vault. The agent can no longer fill it in."}, nil
}

// SetSource turns a password manager on or off as a source of website accounts and says what it does now.
func (v *Verbs) SetSource(cfg *config.Config, name string, on bool) (*vaultv1.SetSourceResponse, error) {
	backend, err := v.vault.SetSource(cfg, name, on)
	if err != nil {
		return nil, refusal(err)
	}
	title := backend.TitleOf(cfg)
	response := &vaultv1.SetSourceResponse{DisplayName: title, Note: title + " is off and locked. The agent no longer fills its accounts."}
	if !on {
		return response, nil
	}
	response.Note = title + " is in use. The agent fills its accounts, after it is unlocked when it needs to be."
	for _, source := range v.vault.Sources(cfg) {
		if source.Name == backend.Name && source.State == "missing" {
			response.Note = title + " is in use once it is installed. " + strs.Full(cmp.Or(source.Missing, "Its program was not found."))
		}
	}
	return response, nil
}

// MoveKey moves the vault key of cfg's profile to the keychain or to a file and says where it is and what to know about it.
func (v *Verbs) MoveKey(cfg *config.Config, to string) (*vaultv1.MoveKeyResponse, error) {
	view, err := v.vault.MoveKey(cfg, strings.ToLower(strings.TrimSpace(to)))
	if err != nil {
		return nil, refusal(err)
	}
	return &vaultv1.MoveKeyResponse{Key: key(view), Note: moved(view, strings.ToLower(strings.TrimSpace(to)))}, nil
}

// moved says where a move to to left the key described by view.
func moved(view vault.KeyView, to string) string {
	switch {
	case view.Storage == "none" && to == "keychain":
		return "There is no vault key yet. icebath makes it in this computer's keychain when the first item is saved."
	case view.Storage == "none":
		return "There is no vault key yet. icebath makes it in a file beside the vault when the first item is saved."
	case view.Left != "":
		return "The vault key is in " + view.Path + " now, but a copy is left in the keychain under " + view.Left + ". Move the key to a " +
			"file again when the keychain can be reached to remove that copy."
	case to == "keychain":
		return "The vault key is in " + view.Keychain + " now, and vault.key was deleted once the keychain copy opened the vault. Backups " +
			"of this profile hold the encrypted vault without its key, so move the key to a file with /vault key move file before you " +
			"move the profile to another computer."
	}
	return "The vault key is in " + view.Path + " now, which only you can read, and the keychain entry was removed."
}

// Keyed says where the vault key of cfg's profile is, the system keychain and where it can move.
func (v *Verbs) Keyed(cfg *config.Config) (string, error) {
	view, err := v.vault.Key(cfg)
	if err != nil {
		return "", refusal(err)
	}
	var said string
	switch view.Storage {
	case "file":
		said = "The vault key is in the file " + view.Path + ", beside the encrypted vault. Only you can read it."
	case "keychain":
		said = fmt.Sprintf("The vault key is in the keychain, under %q for %q.", view.Service, view.Account)
	default:
		where := "a file beside the vault"
		if view.Configured == "keychain" {
			where = "this computer's keychain"
		}
		said = "There is no vault key yet. icebath makes it in " + where + " when the first item is saved."
	}
	if view.Left != "" {
		said += " A copy is left in the keychain under " + view.Left + "."
	}
	said += " System keychain: " + view.Keychain + "."
	for _, to := range moves(view) {
		said += " Move it with /vault key move " + to + "."
	}
	return said, nil
}

// Unlock unlocks a password manager of cfg's profile with its master password and says for how long.
func (v *Verbs) Unlock(ctx context.Context, cfg *config.Config, name, master string) (*vaultv1.UnlockResponse, error) {
	if err := v.vault.Unlock(ctx, cfg, name, master, ""); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &vaultv1.UnlockResponse{Note: v.title(cfg, name) + " is unlocked until icebath stops or the unlock times out."}, nil
}

// Lock locks a password manager of cfg's profile, or every one when name is empty, and says so.
func (v *Verbs) Lock(cfg *config.Config, name string) (*vaultv1.LockResponse, error) {
	locked, err := v.vault.Lock(cfg, name)
	if err != nil {
		return nil, refusal(err)
	}
	if name == "" {
		return &vaultv1.LockResponse{Note: "Every password manager is locked. Unlock one when the agent needs it to sign in."}, nil
	}
	return &vaultv1.LockResponse{Note: locked.TitleOf(cfg) + " is locked. Unlock it when the agent needs it to sign in."}, nil
}

// title returns the name for people of the password manager name in cfg's profile, or name when none has it.
func (v *Verbs) title(cfg *config.Config, name string) string {
	for _, backend := range v.vault.Of(cfg) {
		if backend.Name == name {
			return backend.TitleOf(cfg)
		}
	}
	return name
}

// Named returns the name of the password manager of cfg's profile that typed names by its name or its title, in any letter case, or
// typed itself when none has it, so the verb refuses it with the password managers there are.
func (v *Verbs) Named(cfg *config.Config, typed string) string {
	typed = strings.TrimSpace(typed)
	for _, backend := range v.vault.Of(cfg) {
		if strings.EqualFold(backend.Name, typed) || strings.EqualFold(backend.TitleOf(cfg), typed) {
			return backend.Name
		}
	}
	return typed
}
