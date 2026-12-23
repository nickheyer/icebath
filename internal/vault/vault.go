// Package vault manages encrypted autofill credentials and password manager integrations, exposing only handles and metadata to agents.
package vault

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	vaultconfig "github.com/lotekrelay/icebath/v2/internal/vault/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Prefix for local vault item handles.
const localPrefix = "vault_"

// OwnTitle is the display name for the profile's built-in vault.
const OwnTitle = "icebath vault"

// Backend describes an external password manager integration.
type Backend struct {
	// Config key suffix (vault.<Name>) and handle prefix (<Name>:).
	Name string
	// Default display name.
	Title string
	// Optional profile-specific display name override.
	Label func(cfg *config.Config) string
	// Reports whether the backend binary or integration is installed.
	Installed func(cfg *config.Config) bool
	// Optional custom message explaining why the backend is unavailable.
	Missing func(cfg *config.Config) string
	// Opens a Manager instance for the profile.
	Open func(cfg *config.Config) Manager
}

// TitleOf returns the display name for cfg.
func (b Backend) TitleOf(cfg *config.Config) string {
	if b.Label == nil {
		return b.Title
	}
	return cmp.Or(b.Label(cfg), b.Title)
}

// Manager provides read-only credential access for an external password manager.
type Manager interface {
	// Ready reports whether the manager can be queried without unlocking.
	Ready() bool
	// Unlock authenticates with the master password and returns a session token.
	Unlock(ctx context.Context, master string) (string, error)
	// Items lists login entries keyed by manager-specific IDs.
	Items(ctx context.Context, session string) ([]Item, error)
	Password(ctx context.Context, session, id string) (string, error)
	// OTP returns the current TOTP code for id, or false if unavailable.
	OTP(ctx context.Context, session, id string) (string, bool)
}

// ErrLocked indicates the password manager session has expired or is locked.
var ErrLocked = errors.New("The password manager is locked.")

// Site builds a login Item from a password manager entry, returning false if no valid URL is present.
func Site(id, title, created, username string, urls []string) (Item, bool) {
	var origins []string
	for _, raw := range urls {
		if origin, err := NormalizeOrigin(raw); err == nil && !slices.Contains(origins, origin) {
			origins = append(origins, origin)
		}
	}
	if len(origins) == 0 {
		return Item{}, false
	}
	item := Item{ID: id, Kind: "login", Label: cmp.Or(strings.TrimSpace(title), origins[0]), Origin: origins[0], Created: created}
	if username = strings.TrimSpace(username); username != "" {
		item.IdentifierType, item.Identifier = "username", username
	}
	for _, origin := range origins {
		if strings.HasPrefix(origin, "http://") || strings.HasPrefix(origin, "https://") {
			item.Origins = append(item.Origins, origin)
		}
	}
	if len(item.Origins) == 0 {
		item.Origins = origins[:1]
	}
	return item, true
}

// Code parses a numeric OTP code from raw command output.
func Code(out string) (string, bool) {
	code := strings.TrimSpace(out)
	if code == "" || strings.ContainsFunc(code, func(r rune) bool { return r < '0' || r > '9' }) {
		return "", false
	}
	return code, true
}

// Locked indicates a password manager must be unlocked before reading.
type Locked struct{ Title string }

func (e *Locked) Error() string {
	return e.Title + " is locked. Unlock it with its master password from your icebath client."
}

type Registrant interface {
	Backends() []Backend
}

// Live is a Registrant with backends that can change dynamically per profile.
type Live interface {
	Registrant
	Live(profile string) []Backend
}

// Backends is a static list of password manager backends.
type Backends []Backend

func (b Backends) Backends() []Backend { return b }

type Registry struct {
	registrants []Registrant
	// Parent Vault when this registry is nested.
	host *Vault
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

func (r *Registry) Backends() []Backend {
	var backends []Backend
	for _, registrant := range r.registrants {
		backends = append(backends, registrant.Backends()...)
	}
	return backends
}

// Live returns dynamic backends currently offered for profile.
func (r *Registry) Live(profile string) []Backend {
	var backends []Backend
	for _, registrant := range r.registrants {
		if live, ok := registrant.(Live); ok {
			backends = append(backends, live.Live(profile)...)
		}
	}
	return backends
}

// Host returns the parent Vault for a nested registry.
func (r *Registry) Host() *Vault {
	return r.host
}

// Vault coordinates profile stores and external password managers.
type Vault struct {
	Registry
	config   *config.Config
	tokens   *tokens
	once     sync.Once
	backends []Backend
}

func New(cfg *config.Config) *Vault {
	vaultconfig.Register(cfg)
	v := &Vault{config: cfg, tokens: newTokens()}
	v.Registry.host = v
	v.guard(cfg)
	return v
}

// Register adds a backend registrant to the vault.
func (v *Vault) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = v
	}
	v.Registry.Register(registrant)
}

var backendName = lazyRegexp(`^[a-z][a-z0-9_]*$`)

// all validates and caches all statically registered backends.
func (v *Vault) all() []Backend {
	v.once.Do(func() {
		seen := map[string]bool{}
		named := backendName()
		for _, b := range v.Registry.Backends() {
			switch {
			case !named.MatchString(b.Name):
				panic(fmt.Sprintf("vault: password manager name %q is not a lower case identifier", b.Name))
			case b.Name == "local" || b.Name == "vault":
				panic("vault: password manager name " + b.Name + " is reserved for the profile's built-in store")
			case seen[b.Name]:
				panic("vault: password manager " + b.Name + " is registered twice")
			case b.Open == nil:
				panic("vault: password manager " + b.Name + " has no open function")
			}
			seen[b.Name] = true
			v.backends = append(v.backends, b)
		}
	})
	return v.backends
}

// Vault.Of returns all valid static and dynamic backends for cfg.
func (v *Vault) Of(cfg *config.Config) []Backend {
	out := slices.Clone(v.all())
	seen := map[string]bool{}
	for _, b := range out {
		seen[b.Name] = true
	}
	named := backendName()
	for _, b := range v.Registry.Live(cfg.Profile()) {
		if !named.MatchString(b.Name) || b.Name == "local" || b.Name == "vault" || seen[b.Name] || b.Open == nil {
			continue
		}
		seen[b.Name] = true
		out = append(out, b)
	}
	return out
}

// backend looks up a backend by name for cfg.
func (v *Vault) backend(cfg *config.Config, name string) (Backend, bool) {
	for _, b := range v.Of(cfg) {
		if b.Name == name {
			return b, true
		}
	}
	return Backend{}, false
}

// Store returns the local encrypted vault store for cfg.
func (v *Vault) Store(cfg *config.Config) *Store {
	storage := strings.ToLower(strings.TrimSpace(cfg.GetString(vaultconfig.KeyStorage)))
	return &Store{dir: filepath.Join(cfg.ProfileDir(cfg.Profile()), "vault"), storage: storage, made: func(made string) {
		if made != storage {
			if err := cfg.Set(vaultconfig.KeyStorage, made); err != nil {
				log.Warn().Err(err).Msg("Failed to save vault key storage location in settings")
			}
		}
	}}
}

func (b Backend) installed(cfg *config.Config) bool {
	return b.Installed == nil || b.Installed(cfg)
}

// enabled reports whether backend b is installed and enabled for cfg.
func (v *Vault) enabled(cfg *config.Config, b Backend) bool {
	return b.installed(cfg) && cfg.GetBool(vaultconfig.Of(b.Name, vaultconfig.Enabled))
}

// Login represents either the local vault store or an external password manager.
type Login struct {
	Name, Title string
	vault       *Vault
	cfg         *config.Config
	// Nil for the local vault store.
	manager Manager
	// Fill window this Login holds open, nil for a Login that resolved no source.
	window *fillWindow
}

// standing caches installation and enabled state for a backend.
type standing struct {
	backend       Backend
	installed, on bool
}

// standings evaluates installation and enabled state for each backend once.
func (v *Vault) standings(cfg *config.Config) []standing {
	all := v.Of(cfg)
	out := make([]standing, len(all))
	for i, b := range all {
		installed := b.installed(cfg)
		out[i] = standing{backend: b, installed: installed, on: installed && cfg.GetBool(vaultconfig.Of(b.Name, vaultconfig.Enabled))}
	}
	return out
}

// local returns a Login backed by the local vault store.
func (v *Vault) local(cfg *config.Config) Login {
	return Login{Name: "local", Title: OwnTitle, vault: v, cfg: cfg, window: &fillWindow{}}
}

// opened returns a Login backed by password manager b.
func (v *Vault) opened(cfg *config.Config, b Backend) Login {
	return Login{Name: b.Name, Title: b.TitleOf(cfg), vault: v, cfg: cfg, manager: b.Open(cfg), window: &fillWindow{}}
}

// Logins returns the local vault followed by all enabled password managers.
func (v *Vault) Logins(cfg *config.Config) []Login {
	return v.logins(cfg, v.standings(cfg))
}

// logins builds Login instances from precomputed standings.
func (v *Vault) logins(cfg *config.Config, standings []standing) []Login {
	out := []Login{v.local(cfg)}
	for _, s := range standings {
		if s.on {
			out = append(out, v.opened(cfg, s.backend))
		}
	}
	return out
}

// Login resolves the Login source that owns handle.
func (v *Vault) Login(cfg *config.Config, handle string) (Login, bool) {
	if own := v.local(cfg); own.Owns(handle) {
		return own, true
	}
	for _, b := range v.Of(cfg) {
		if strings.HasPrefix(handle, b.Name+":") && v.enabled(cfg, b) {
			return v.opened(cfg, b), true
		}
	}
	return Login{}, false
}

// Prefix returns the handle prefix for this login source.
func (l Login) Prefix() string {
	if l.manager == nil {
		return localPrefix
	}
	return l.Name + ":"
}

func (l Login) Owns(handle string) bool { return strings.HasPrefix(handle, l.Prefix()) }

// Local reports whether this source is the profile's local vault.
func (l Login) Local() bool { return l.manager == nil }

// NeedsUnlock reports whether this source requires unlocking before use.
func (l Login) NeedsUnlock() bool { return l.manager != nil }

func (l Login) key() tokenKey { return tokenKey{l.cfg.Profile(), l.Name} }

func (l Login) Unlocked() bool {
	if l.manager == nil || l.manager.Ready() {
		return true
	}
	_, ok := l.vault.tokens.live(l.key(), false)
	return ok
}

// session returns an active unlock token or *Locked.
func (l Login) session() (string, error) {
	if l.manager.Ready() {
		return "", nil
	}
	if value, ok := l.vault.tokens.live(l.key(), true); ok {
		return value, nil
	}
	return "", &Locked{Title: l.Title}
}

// failed maps ErrLocked to *Locked and clears any cached token.
func (l Login) failed(err error) error {
	if errors.Is(err, ErrLocked) {
		l.vault.tokens.lock(l.cfg.Profile(), l.Name)
		return &Locked{Title: l.Title}
	}
	return err
}

// Unlock authenticates the manager with master and caches the session token.
func (l Login) Unlock(ctx context.Context, master, session string) error {
	if l.manager == nil {
		return nil
	}
	generation := l.vault.tokens.begin(l.key())
	value, err := l.manager.Unlock(ctx, master)
	if err != nil {
		return err
	}
	if !l.vault.tokens.commit(l.key(), value, generation, session) {
		return fmt.Errorf("%s was locked while unlocking. Try again.", l.Title)
	}
	return nil
}

// Items returns all items from this source (empty if locked).
func (l Login) Items(ctx context.Context) ([]Item, error) {
	if l.manager == nil {
		return l.localItems()
	}
	if !l.Unlocked() {
		return []Item{}, nil
	}
	session, err := l.session()
	if err != nil {
		return nil, err
	}
	got, err := l.manager.Items(ctx, session)
	if err != nil {
		return nil, l.failed(err)
	}
	out := make([]Item, 0, len(got))
	for _, item := range got {
		if slices.Contains(Kinds, item.Kind) {
			item.ID = l.Prefix() + item.ID
			out = append(out, item)
		}
	}
	return out, nil
}

// Item returns metadata for handle, or nil if not found.
func (l Login) Item(ctx context.Context, handle string) (*Item, error) {
	if !l.Owns(handle) {
		return nil, nil
	}
	items, err := l.Items(ctx)
	if err != nil {
		return nil, err
	}
	for i := range items {
		if items[i].ID == handle {
			return &items[i], nil
		}
	}
	return nil, nil
}

func (l Login) id(handle string) (string, error) {
	if !l.Owns(handle) {
		return "", &Error{fmt.Sprintf("%s is not a valid handle for %s.", handle, l.Title)}
	}
	return strings.TrimPrefix(handle, l.Prefix()), nil
}

// Password returns the password for handle (for server-side autofill only).
func (l Login) Password(ctx context.Context, handle string) (string, error) {
	if l.manager == nil {
		secret, err := l.localSecret(handle)
		if err != nil {
			return "", err
		}
		defer clear(secret)
		return secret["password"], nil
	}
	id, err := l.id(handle)
	if err != nil {
		return "", err
	}
	session, err := l.session()
	if err != nil {
		return "", err
	}
	password, err := l.manager.Password(ctx, session, id)
	if err != nil {
		return "", l.failed(err)
	}
	return password, nil
}

// OTP returns the current TOTP code for handle, or false if none is configured.
func (l Login) OTP(ctx context.Context, handle string) (string, bool, error) {
	if l.manager == nil {
		secret, err := l.localSecret(handle)
		if err != nil {
			return "", false, err
		}
		defer clear(secret)
		if secret["otp_secret"] == "" {
			return "", false, nil
		}
		code, err := totp(secret["otp_secret"], time.Now())
		return code, err == nil, err
	}
	id, err := l.id(handle)
	if err != nil {
		return "", false, err
	}
	session, err := l.session()
	if err != nil {
		return "", false, err
	}
	code, ok := l.manager.OTP(ctx, session, id)
	return code, ok, nil
}

// Secret returns all secret fields for handle (for server-side autofill only).
func (l Login) Secret(ctx context.Context, handle string) (map[string]string, error) {
	if l.manager == nil {
		return l.localSecret(handle)
	}
	password, err := l.Password(ctx, handle)
	if err != nil {
		return nil, err
	}
	return map[string]string{"password": password}, nil
}

// Unlock authenticates the named password manager with master for the given session.
func (v *Vault) Unlock(ctx context.Context, cfg *config.Config, name, master, session string) error {
	if b, ok := v.backend(cfg, name); ok && v.enabled(cfg, b) {
		return v.opened(cfg, b).Unlock(ctx, master, session)
	}
	return &Error{"No enabled and installed password manager named " + name + "."}
}

// Lock locks the named password manager for cfg's profile, or all managers if name is empty.
func (v *Vault) Lock(cfg *config.Config, name string) (Backend, error) {
	var locked Backend
	if name != "" {
		b, ok := v.backend(cfg, name)
		if !ok {
			return Backend{}, v.unknown(cfg, name)
		}
		locked = b
	}
	v.tokens.lock(cfg.Profile(), name)
	return locked, nil
}

// unknown returns an error listing supported password manager names.
func (v *Vault) unknown(cfg *config.Config, name string) error {
	backends := v.Of(cfg)
	names := make([]string, len(backends))
	for i, known := range backends {
		names[i] = known.Name
	}
	return &Error{fmt.Sprintf("Unknown password manager %q. Supported: %s.", name, strs.And(names))}
}

// Release locks any managers unlocked for session.
func (v *Vault) Release(_ context.Context, session string) {
	v.tokens.release(session)
}

// Delete locks managers, clears caches, and removes any keychain key for a deleted profile.
func (v *Vault) Delete(profile string) error {
	v.tokens.lock(profile, "")
	unsighted(filepath.Join(v.config.ProfileDir(profile), "vault"))
	return v.ForgetKey(profile)
}

// stored returns a Store for profile without reading its config settings.
func (v *Vault) stored(profile string) *Store {
	return &Store{dir: filepath.Join(v.config.ProfileDir(profile), "vault")}
}

// KeychainEntry returns the keychain account owned by profile's vault, or empty if none.
func (v *Vault) KeychainEntry(profile string) string {
	store := v.stored(profile)
	ref, err := readRef(store.refPath())
	if err != nil || ref == nil || !ref.owned(store.dir) {
		return ""
	}
	return ref.Account
}

// ForgetKey deletes the keychain entry owned by profile's vault.
func (v *Vault) ForgetKey(profile string) error {
	store := v.stored(profile)
	ref, err := readRef(store.refPath())
	if err != nil || ref == nil || !ref.owned(store.dir) {
		return err
	}
	if !deleteKey(ref) {
		return &Error{fmt.Sprintf("Failed to remove the vault key for %s from the system keychain (account %s under %s).",
			profile, ref.Account, ref.service())}
	}
	return nil
}

// Stop locks managers and clears cached vault items before renaming a profile.
func (v *Vault) Stop(profile string) error {
	v.tokens.lock(profile, "")
	unsighted(filepath.Join(v.config.ProfileDir(profile), "vault"))
	return nil
}

// Move updates the keychain reference when a profile is renamed.
func (v *Vault) Move(old, renamed string) ([]string, error) {
	return nil, v.rekey(old, renamed)
}

// rekey updates vault.keyref to point to the renamed profile's directory.
func (v *Vault) rekey(old, renamed string) error {
	store := v.Store(v.config.In(renamed))
	ref, err := readRef(store.refPath())
	if err != nil || ref == nil {
		return err
	}
	parent := filepath.Dir(v.config.ProfileDir(old))
	if ref.Dir != filepath.Join(fsx.Resolved(parent), filepath.Base(v.config.ProfileDir(old)), "vault") {
		return nil
	}
	ref.Dir = fsx.Resolved(store.dir)
	defer unsighted(store.dir)
	return writeRef(store.refPath(), ref)
}

// Close locks all password managers on shutdown.
func (v *Vault) Close() error {
	v.tokens.close()
	return nil
}

// Listed pairs a vault item with its source display name.
type Listed struct {
	Item
	Source string
	Local  bool
}

// Listing returns items from all unlocked sources and the titles of locked managers.
func (v *Vault) Listing(ctx context.Context, cfg *config.Config) ([]Listed, []string, error) {
	return listing(ctx, v.Logins(cfg))
}

// listing queries unlocked login sources concurrently and collects locked manager titles.
func listing(ctx context.Context, logins []Login) ([]Listed, []string, error) {
	got := make([][]Item, len(logins))
	failed := make([]error, len(logins))
	waiting := make([]bool, len(logins))
	var asking sync.WaitGroup
	for i, login := range logins {
		if login.NeedsUnlock() && !login.Unlocked() {
			waiting[i] = true
			continue
		}
		asking.Go(func() { got[i], failed[i] = login.Items(ctx) })
	}
	asking.Wait()
	var rows []Listed
	var locked []string
	for i, login := range logins {
		if waiting[i] {
			locked = append(locked, login.Title)
			continue
		}
		if failed[i] != nil {
			return nil, nil, failed[i]
		}
		for _, item := range got[i] {
			rows = append(rows, Listed{Item: item, Source: login.Title, Local: login.Local()})
		}
	}
	return rows, locked, nil
}

// Overview returns listed items, locked manager titles, and status for all password managers.
func (v *Vault) Overview(ctx context.Context, cfg *config.Config) ([]Listed, []string, []Source, error) {
	standings := v.standings(cfg)
	logins := v.logins(cfg, standings)
	rows, locked, err := listing(ctx, logins)
	if err != nil {
		return nil, nil, nil, err
	}
	return rows, locked, sources(cfg, standings, logins), nil
}

// Source describes the status of an external password manager for a profile.
type Source struct {
	Name, Title, State string
	// Custom unavailability message when State is "missing".
	Missing string
	// Lock and readiness flags.
	Locked, Ready bool
}

func (v *Vault) Sources(cfg *config.Config) []Source {
	standings := v.standings(cfg)
	return sources(cfg, standings, v.logins(cfg, standings))
}

// sources builds Source status summaries from precomputed standings and logins.
func sources(cfg *config.Config, standings []standing, logins []Login) []Source {
	var out []Source
	for _, s := range standings {
		source := Source{Name: s.backend.Name, Title: s.backend.TitleOf(cfg), State: "on"}
		switch {
		case !s.installed:
			source.State = "missing"
			if s.backend.Missing != nil {
				source.Missing = s.backend.Missing(cfg)
			}
		case !s.on:
			source.State = "off"
		default:
			for _, login := range logins {
				if login.Name == s.backend.Name && !login.Local() {
					source.Locked, source.Ready = !login.Unlocked(), login.manager.Ready()
				}
			}
		}
		out = append(out, source)
	}
	return out
}

// guard intercepts config writes under vault.* to migrate keys and lock disabled managers.
func (v *Vault) guard(cfg *config.Config) {
	cfg.Guard(vaultconfig.Key, config.Guard{Write: func(cfg *config.Config, key string, value any) (bool, error) {
		// Resolve variable references before acting on the value.
		used := cfg.Expanded(value)
		if strings.EqualFold(key, vaultconfig.KeyStorage) {
			target, _ := used.(string)
			if value == nil {
				target = "file"
			}
			if _, err := v.MoveKey(cfg, strings.ToLower(strings.TrimSpace(target))); err != nil {
				return true, err
			}
			return true, keepWritten(cfg, key, value)
		}
		name, setting, _ := strings.Cut(strings.TrimPrefix(key, vaultconfig.Key+"."), ".")
		if _, ok := v.backend(cfg, name); !ok || setting != vaultconfig.Enabled {
			return false, nil
		}
		on, ok := used.(bool)
		if text, isText := used.(string); isText {
			on, ok = cast.ToBool(strings.TrimSpace(text)), true
		}
		if _, err := v.SetSource(cfg, name, on || !ok); err != nil {
			return true, err
		}
		return true, keepWritten(cfg, key, value)
	}})
}

// keepWritten preserves env-var reference strings in config after evaluating their target value.
func keepWritten(cfg *config.Config, key string, value any) error {
	if text, ok := value.(string); ok && config.Referencing(text) {
		return cfg.Set(key, text)
	}
	return nil
}

// SetSource enables or disables a password manager for cfg, locking it when disabled.
func (v *Vault) SetSource(cfg *config.Config, name string, on bool) (Backend, error) {
	b, ok := v.backend(cfg, name)
	if !ok {
		return Backend{}, v.unknown(cfg, name)
	}
	var value any
	if !on {
		value = false
	}
	if err := cfg.Set(vaultconfig.Of(name, vaultconfig.Enabled), value); err != nil {
		return Backend{}, err
	}
	if !on {
		v.tokens.lock(cfg.Profile(), name)
	}
	return b, nil
}

// Choice is a value a field takes and its name for people.
type Choice struct{ Value, Title string }

// Field describes a schema field for a vault item kind.
type Field struct {
	Key              string
	Required, Secret bool
	// Title is the field's name for people and About what to enter in it, from the table of words
	Title, About string
	// Allowed values, or nil for free text.
	Choices []Choice
}

// KindFields returns the field definitions for kind, with their names and help, or nil if unknown.
func KindFields(kind string) []Field {
	switch kind {
	case "login":
		choices := make([]Choice, len(IdentifierTypes))
		for i, id := range IdentifierTypes {
			choices[i] = Choice{Value: id, Title: WordOf(id).Title}
		}
		return []Field{titled(Field{Key: "identifier_type", Required: true, Choices: choices}), titled(Field{Key: "identifier", Required: true}),
			titled(Field{Key: "password", Required: true, Secret: true}), titled(Field{Key: "otp_secret", Secret: true})}
	case "payment", "address":
		fields := AddressFields
		if kind == "payment" {
			fields = PaymentFields
		}
		out := make([]Field, len(fields))
		need := required()[kind]
		for i, f := range fields {
			out[i] = titled(Field{Key: f[0], Required: slices.Contains(need, f[0]), Secret: kind == "payment"})
		}
		return out
	}
	return nil
}

// Add validates and stores a new item in the profile's local vault.
func (v *Vault) Add(cfg *config.Config, kind, label, origin string, values map[string]string) (Item, error) {
	fields := KindFields(kind)
	if fields == nil {
		return Item{}, &Error{fmt.Sprintf("Unsupported vault item kind %q (expected login, payment, or address).", kind)}
	}
	secret := map[string]string{}
	for _, field := range fields {
		value := values[field.Key]
		if field.Required && strings.TrimSpace(value) == "" {
			return Item{}, &Error{"Missing required field: " + FieldName(field.Key) + "."}
		}
		if strings.TrimSpace(value) != "" {
			secret[field.Key] = value
		}
	}
	return v.Store(cfg).Add(kind, label, origin, secret)
}

// own returns the local Store for handle, or an error if handle belongs to an external password manager.
func (v *Vault) own(ctx context.Context, cfg *config.Config, handle string) (*Store, error) {
	login, ok := v.Login(cfg, handle)
	switch {
	case !ok:
		return nil, &Error{fmt.Sprintf("No vault item found with handle %q.", handle)}
	case !login.Local():
		item, _ := login.Item(ctx, handle)
		name := "That item"
		if item != nil {
			name = item.Label
		}
		return nil, &Error{name + " is stored in " + login.Title + " and must be edited there."}
	}
	return v.Store(cfg), nil
}

// Change updates one field of a local vault item.
func (v *Vault) Change(ctx context.Context, cfg *config.Config, handle, field, value string) (Item, error) {
	store, err := v.own(ctx, cfg, handle)
	if err != nil {
		return Item{}, err
	}
	return store.Change(handle, field, value)
}

// Remove deletes a local vault item, returning false if not found.
func (v *Vault) Remove(ctx context.Context, cfg *config.Config, handle string) (bool, error) {
	store, err := v.own(ctx, cfg, handle)
	if err != nil {
		return false, err
	}
	return store.Remove(handle)
}

// Item returns metadata and (for local items) display fields for handle.
func (v *Vault) Item(ctx context.Context, cfg *config.Config, handle string) (Listed, []Shown, error) {
	login, ok := v.Login(cfg, handle)
	if !ok {
		return Listed{}, nil, &Error{fmt.Sprintf("No vault item found with handle %q.", handle)}
	}
	item, err := login.Item(ctx, handle)
	if err != nil {
		return Listed{}, nil, err
	}
	if item == nil {
		return Listed{}, nil, &Error{fmt.Sprintf("No vault item found with handle %q.", handle)}
	}
	listed := Listed{Item: *item, Source: login.Title, Local: login.Local()}
	if !login.Local() {
		return listed, nil, nil
	}
	fields, err := v.Store(cfg).Fields(handle)
	return listed, fields, err
}

// KeyView summarizes current and configured vault key storage.
type KeyView struct {
	Location
	Configured, Keychain string
}

func (v *Vault) Key(cfg *config.Config) (KeyView, error) {
	store := v.Store(cfg)
	where, err := store.Location()
	if err != nil {
		return KeyView{}, err
	}
	return KeyView{Location: where, Configured: store.storage, Keychain: KeychainLabel()}, nil
}

// MoveKey migrates the vault key between file and keychain storage and updates config.
func (v *Vault) MoveKey(cfg *config.Config, target string) (KeyView, error) {
	if target != "keychain" && target != "file" {
		return KeyView{}, &Error{"Vault key storage must be keychain or file, not “" + target + "”."}
	}
	if err := v.Store(cfg).Migrate(target); err != nil {
		return KeyView{}, err
	}
	if err := cfg.Set(vaultconfig.KeyStorage, target); err != nil {
		return KeyView{}, err
	}
	return v.Key(cfg)
}
