// The autofill vault: accounts, cards and addresses the agent may fill into web pages for the user, kept encrypted in the profile or read
// from the password managers plugins bring, the agent only ever seeing their handles and metadata
package vault

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	vaultconfig "github.com/nickheyer/icebath/v2/internal/vault/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Handles of the profile's own store begin with this
const localPrefix = "vault_"

// Name of the profile's own store as people read it
const OwnTitle = "icebath vault"

// A password manager the vault reads website accounts from beside its own store
type Backend struct {
	// Name of its settings, vault.<name>, and of its handles, <name>:
	Name string
	// Name a user reads
	Title string
	// Name a user reads for the profile, Title when nil or empty
	Label func(cfg *config.Config) string
	// Whether its program is there for the profile
	Installed func(cfg *config.Config) bool
	// Why it is not there for the profile and what to do, the usual words when nil or empty
	Missing func(cfg *config.Config) string
	// The manager for the profile
	Open func(cfg *config.Config) Manager
}

// Name a user reads for the profile
func (b Backend) TitleOf(cfg *config.Config) string {
	if b.Label == nil {
		return b.Title
	}
	return cmp.Or(b.Label(cfg), b.Title)
}

// What a password manager does for the vault. Every call but Unlock carries the session token its Unlock answered, empty while Ready
type Manager interface {
	// Works now without an unlock, such as 1Password with a service account token
	Ready() bool
	// Signs in with the master password, answering the session token later calls carry
	Unlock(ctx context.Context, master string) (string, error)
	// Accounts with a site, by their ids in the manager
	Items(ctx context.Context, session string) ([]Item, error)
	Password(ctx context.Context, session, id string) (string, error)
	// Current one time code of the account, false when it has none
	OTP(ctx context.Context, session, id string) (string, bool)
}

// A manager's answer that its session ended or never began, which locks it again
var ErrLocked = errors.New("The password manager is locked.")

// Account of a password manager from the Login item it keeps: every address saved on it as an origin, the first one its site and its label when
// it has no title, the web ones the sites it may be filled on. false for an item with no usable address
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

// One time code a manager printed, false when it printed something else
func Code(out string) (string, bool) {
	code := strings.TrimSpace(out)
	if code == "" || strings.ContainsFunc(code, func(r rune) bool { return r < '0' || r > '9' }) {
		return "", false
	}
	return code, true
}

// A password manager to unlock before it is read
type Locked struct{ Title string }

func (e *Locked) Error() string {
	return e.Title + " is locked. The user unlocks it with /vault."
}

type Registrant interface {
	Backends() []Backend
}

// Registrant whose password managers come and go as it runs, such as those the extensions of a profile bring: its Backends has none, and
// those it offers a profile are read again on every look, one whose name is no lower case word or is taken left out. Reading them reads no
// setting and starts nothing
type Live interface {
	Registrant
	Live(profile string) []Backend
}

// Backends fixed once they are registered
type Backends []Backend

func (b Backends) Backends() []Backend { return b }

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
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

// Password managers the live registrants offer the profile now, those of the registries nested in this one among them
func (r *Registry) Live(profile string) []Backend {
	var backends []Backend
	for _, registrant := range r.registrants {
		if live, ok := registrant.(Live); ok {
			backends = append(backends, live.Live(profile)...)
		}
	}
	return backends
}

// Host the registry is nested in
func (r *Registry) Host() *Vault {
	return r.host
}

// The vault of every profile and the password managers it reads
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

// Adds a registrant. A registry nested in the host reaches it through Host
func (v *Vault) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = v
	}
	v.Registry.Register(registrant)
}

var backendName = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// Every password manager, checked once every plugin registered: a bad name, one the own store takes or one taken twice is a mistake of the
// code
func (v *Vault) all() []Backend {
	v.once.Do(func() {
		seen := map[string]bool{}
		for _, b := range v.Registry.Backends() {
			switch {
			case !backendName.MatchString(b.Name):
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

// Password managers of the profile: every fixed one, then those the live registrants offer it, one whose name is no lower case word, is
// the own store's or is taken left out
func (v *Vault) Of(cfg *config.Config) []Backend {
	out := slices.Clone(v.all())
	seen := map[string]bool{}
	for _, b := range out {
		seen[b.Name] = true
	}
	for _, b := range v.Registry.Live(cfg.Profile()) {
		if !backendName.MatchString(b.Name) || b.Name == "local" || b.Name == "vault" || seen[b.Name] || b.Open == nil {
			continue
		}
		seen[b.Name] = true
		out = append(out, b)
	}
	return out
}

// Password manager of the name the profile has
func (v *Vault) backend(cfg *config.Config, name string) (Backend, bool) {
	for _, b := range v.Of(cfg) {
		if b.Name == name {
			return b, true
		}
	}
	return Backend{}, false
}

// The profile's own encrypted vault, whose setting of where its key is follows a key it makes
func (v *Vault) Store(cfg *config.Config) *Store {
	storage := strings.ToLower(strings.TrimSpace(cfg.GetString(vaultconfig.KeyStorage)))
	return &Store{dir: filepath.Join(cfg.ProfileDir(cfg.Profile()), "vault"), storage: storage, made: func(made string) {
		if made != storage {
			if err := cfg.Set(vaultconfig.KeyStorage, made); err != nil {
				log.Warn().Err(err).Msg("Where the vault key is could not be kept in the settings")
			}
		}
	}}
}

func (b Backend) installed(cfg *config.Config) bool {
	return b.Installed == nil || b.Installed(cfg)
}

// Whether the profile reads accounts from the manager: its program is there and the profile did not turn it off
func (v *Vault) enabled(cfg *config.Config, b Backend) bool {
	return b.installed(cfg) && cfg.GetBool(vaultconfig.Of(b.Name, vaultconfig.Enabled))
}

// A source of accounts for a profile: its own store, or a password manager it reads
type Login struct {
	Name, Title string
	vault       *Vault
	cfg         *config.Config
	// Nil for the profile's own store
	manager Manager
}

// A password manager with whether its program is there for the profile and whether the profile reads accounts from it
type standing struct {
	backend       Backend
	installed, on bool
}

// Every password manager with how it stands for the profile, the program of each looked for once
func (v *Vault) standings(cfg *config.Config) []standing {
	all := v.Of(cfg)
	out := make([]standing, len(all))
	for i, b := range all {
		installed := b.installed(cfg)
		out[i] = standing{backend: b, installed: installed, on: installed && cfg.GetBool(vaultconfig.Of(b.Name, vaultconfig.Enabled))}
	}
	return out
}

// The profile's own store as a source of accounts
func (v *Vault) local(cfg *config.Config) Login {
	return Login{Name: "local", Title: OwnTitle, vault: v, cfg: cfg}
}

// The password manager, opened for the profile, as a source of accounts
func (v *Vault) opened(cfg *config.Config, b Backend) Login {
	return Login{Name: b.Name, Title: b.TitleOf(cfg), vault: v, cfg: cfg, manager: b.Open(cfg)}
}

// Sources of accounts of the profile: its own store first, then every password manager it reads
func (v *Vault) Logins(cfg *config.Config) []Login {
	return v.logins(cfg, v.standings(cfg))
}

// Sources of accounts of the profile from how each password manager stands: its own store first, then every manager it reads
func (v *Vault) logins(cfg *config.Config, standings []standing) []Login {
	out := []Login{v.local(cfg)}
	for _, s := range standings {
		if s.on {
			out = append(out, v.opened(cfg, s.backend))
		}
	}
	return out
}

// Source of accounts the handle is of, false when no source the profile reads owns it. Of the password managers only the one whose handles
// begin as the handle does is looked for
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

// Beginning of every handle of the source
func (l Login) Prefix() string {
	if l.manager == nil {
		return localPrefix
	}
	return l.Name + ":"
}

func (l Login) Owns(handle string) bool { return strings.HasPrefix(handle, l.Prefix()) }

// The profile's own store, whose items can be removed here
func (l Login) Local() bool { return l.manager == nil }

// Unlocked with the user's master password before it is read
func (l Login) NeedsUnlock() bool { return l.manager != nil }

func (l Login) key() tokenKey { return tokenKey{l.cfg.Profile(), l.Name} }

func (l Login) Unlocked() bool {
	if l.manager == nil || l.manager.Ready() {
		return true
	}
	_, ok := l.vault.tokens.live(l.key(), false)
	return ok
}

// Session token of a real call to the manager, Locked when it waits for an unlock
func (l Login) session() (string, error) {
	if l.manager.Ready() {
		return "", nil
	}
	if value, ok := l.vault.tokens.live(l.key(), true); ok {
		return value, nil
	}
	return "", &Locked{Title: l.Title}
}

// A failure of the manager, its locking again said as Locked and the token forgotten
func (l Login) failed(err error) error {
	if errors.Is(err, ErrLocked) {
		l.vault.tokens.lock(l.cfg.Profile(), l.Name)
		return &Locked{Title: l.Title}
	}
	return err
}

// Unlocks the manager with the master password, for the session given or, with none, until it goes idle or is locked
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
		return fmt.Errorf("%s was locked again while it was unlocking. Unlock it again.", l.Title)
	}
	return nil
}

// Every item of the source, none of a manager waiting for an unlock
func (l Login) Items(ctx context.Context) ([]Item, error) {
	if l.manager == nil {
		return l.vault.Store(l.cfg).Items()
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

// Metadata of the item, nil when the source has none of the handle
func (l Login) Item(ctx context.Context, handle string) (*Item, error) {
	if !l.Owns(handle) {
		return nil, nil
	}
	if l.manager == nil {
		return l.vault.Store(l.cfg).Item(handle)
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
		return "", &Error{fmt.Sprintf("%s is not an item handle in %s.", handle, l.Title)}
	}
	return strings.TrimPrefix(handle, l.Prefix()), nil
}

// Password of the account, for a fill on the server only
func (l Login) Password(ctx context.Context, handle string) (string, error) {
	if l.manager == nil {
		secret, err := l.vault.Store(l.cfg).Secret(handle)
		if err != nil {
			return "", err
		}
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

// Current one time code of the account, false when it keeps no authenticator key
func (l Login) OTP(ctx context.Context, handle string) (string, bool, error) {
	if l.manager == nil {
		secret, err := l.vault.Store(l.cfg).Secret(handle)
		if err != nil {
			return "", false, err
		}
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

// Every value of the item by field, for a fill on the server only: a password manager's account is its password alone
func (l Login) Secret(ctx context.Context, handle string) (map[string]string, error) {
	if l.manager == nil {
		return l.vault.Store(l.cfg).Secret(handle)
	}
	password, err := l.Password(ctx, handle)
	if err != nil {
		return nil, err
	}
	return map[string]string{"password": password}, nil
}

// Unlocks the password manager of the name for the profile with its master password, for the session given or, with none, until idle; only
// that manager is looked for
func (v *Vault) Unlock(ctx context.Context, cfg *config.Config, name, master, session string) error {
	if b, ok := v.backend(cfg, name); ok && v.enabled(cfg, b) {
		return v.opened(cfg, b).Unlock(ctx, master, session)
	}
	return &Error{"There is no password manager named " + name + " to unlock that is on and installed."}
}

// Locks the password manager of the name for the profile, every one for no name. The manager locked, none for every one. A name of no
// password manager is refused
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

// Refusal of a name that is no password manager of the profile, naming those it has
func (v *Vault) unknown(cfg *config.Config, name string) error {
	backends := v.Of(cfg)
	names := make([]string, len(backends))
	for i, known := range backends {
		names[i] = known.Name
	}
	return &Error{fmt.Sprintf("icebath does not support a password manager named %q. Supported: %s.", name, strs.And(names))}
}

// Locks what the ended session unlocked
func (v *Vault) Release(_ context.Context, session string) {
	v.tokens.release(session)
}

// Locks every password manager of the deleted profile, forgets the items kept of its vault and removes the key its vault made in the
// keychain of this computer, which would outlive the folder
func (v *Vault) Delete(profile string) error {
	v.tokens.lock(profile, "")
	unsighted(filepath.Join(v.config.ProfileDir(profile), "vault"))
	return v.ForgetKey(profile)
}

// Store of the vault of the profile as its folder holds it, read without its settings
func (v *Vault) stored(profile string) *Store {
	return &Store{dir: filepath.Join(v.config.ProfileDir(profile), "vault")}
}

// Account of the entry the vault of the profile made for its key in the keychain of this computer. Empty when its key is a file, it has no
// vault, or the entry came with a copy of another profile's vault and is that one's
func (v *Vault) KeychainEntry(profile string) string {
	store := v.stored(profile)
	ref, err := readRef(store.refPath())
	if err != nil || ref == nil || !ref.owned(store.dir) {
		return ""
	}
	return ref.Account
}

// Removes the key the vault of the profile made in the keychain of this computer, for a profile whose vault goes. Nothing for a key that
// is a file or an entry the vault did not make
func (v *Vault) ForgetKey(profile string) error {
	store := v.stored(profile)
	ref, err := readRef(store.refPath())
	if err != nil || ref == nil || !ref.owned(store.dir) {
		return err
	}
	if !deleteKey(ref) {
		return &Error{fmt.Sprintf("The vault key for %s could not be removed from this computer's keychain, where it is %s under %s.",
			profile, ref.Account, ref.service())}
	}
	return nil
}

// Locks every password manager of a profile and forgets the items kept of its vault before its folder moves to a new name
func (v *Vault) Stop(profile string) error {
	v.tokens.lock(profile, "")
	unsighted(filepath.Join(v.config.ProfileDir(profile), "vault"))
	return nil
}

// Keeps the keychain entry of a renamed profile's vault its own: the entry named the vault's old folder, which moved with the profile
func (v *Vault) Move(old, renamed string) ([]string, error) {
	return nil, v.rekey(old, renamed)
}

// Points the keychain entry of the vault of the profile renamed from old at its new folder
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

// Locks every password manager as icebath stops
func (v *Vault) Close() error {
	v.tokens.close()
	return nil
}

// One item listed with the source it comes from
type Listed struct {
	Item
	Source string
	Local  bool
}

// Items of every source the profile reads that is unlocked, its own first, and the names of the password managers waiting to be unlocked
func (v *Vault) Listing(ctx context.Context, cfg *config.Config) ([]Listed, []string, error) {
	return listing(ctx, v.Logins(cfg))
}

// Items of the sources that are unlocked, in their order, and the names of those waiting to be unlocked. The sources are asked side by side,
// each password manager running its own program, and the first failure in their order is the answer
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

// Everything the vault page shows of the profile's accounts: the items of every source that is unlocked, its own first, the names of the
// password managers waiting to be unlocked, and every password manager with how it stands. The program of each manager is looked for and
// each manager opened once for all of it
func (v *Vault) Overview(ctx context.Context, cfg *config.Config) ([]Listed, []string, []Source, error) {
	standings := v.standings(cfg)
	logins := v.logins(cfg, standings)
	rows, locked, err := listing(ctx, logins)
	if err != nil {
		return nil, nil, nil, err
	}
	return rows, locked, sources(cfg, standings, logins), nil
}

// One password manager and whether the profile reads it: on, off for one turned off, missing for one whose program is not there
type Source struct {
	Name, Title, State string
	// Why a missing one is not there and what to do, empty for the usual words
	Missing string
	// Waits to be unlocked, or works with no unlock at all, such as 1Password with a service account token
	Locked, Ready bool
}

func (v *Vault) Sources(cfg *config.Config) []Source {
	standings := v.standings(cfg)
	return sources(cfg, standings, v.logins(cfg, standings))
}

// How every password manager stands, each one the profile reads by the source of accounts it was opened as among the sources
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

// Takes every write a user asks for of where the vault key is and whether a password manager is used through the functions the page uses:
// the key moves, and a manager turned off is locked
func (v *Vault) guard(cfg *config.Config) {
	cfg.Guard(vaultconfig.Key, config.Guard{Write: func(cfg *config.Config, key string, value any) (bool, error) {
		// A value written as a reference to a variable acts as what the variable gives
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

// Keeps a value written as a reference to a variable as it is written, once what it stands for was acted on, so the reference is never
// written over by the variable's value. Nothing for any other value
func keepWritten(cfg *config.Config, key string, value any) error {
	if text, ok := value.(string); ok && config.Referencing(text) {
		return cfg.Set(key, text)
	}
	return nil
}

// Turns a password manager on or off for the profile's accounts, on being the absence of the opt out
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

// One field of an item of a kind besides its label and site, in the order they are asked
type Field struct {
	Key              string
	Required, Secret bool
	// Values it takes, nil for free text
	Choices []string
}

// Fields of an item of the kind, nil for a kind the vault does not keep
func KindFields(kind string) []Field {
	switch kind {
	case "login":
		return []Field{{Key: "identifier_type", Required: true, Choices: slices.Clone(IdentifierTypes)}, {Key: "identifier", Required: true},
			{Key: "password", Required: true, Secret: true}, {Key: "otp_secret", Secret: true}}
	case "payment", "address":
		fields := AddressFields
		if kind == "payment" {
			fields = PaymentFields
		}
		out := make([]Field, len(fields))
		for i, f := range fields {
			out[i] = Field{Key: f[0], Required: slices.Contains(required[kind], f[0]), Secret: kind == "payment"}
		}
		return out
	}
	return nil
}

// Saves an item of a kind in the profile's own vault from its values by field, the fields left empty staying out
func (v *Vault) Add(cfg *config.Config, kind, label, origin string, values map[string]string) (Item, error) {
	fields := KindFields(kind)
	if fields == nil {
		return Item{}, &Error{fmt.Sprintf("The vault keeps accounts (login), payment cards (payment) and addresses (address), not “%s”.", kind)}
	}
	secret := map[string]string{}
	for _, field := range fields {
		value := values[field.Key]
		if field.Required && strings.TrimSpace(value) == "" {
			return Item{}, &Error{"Fill in the " + FieldName(field.Key) + "."}
		}
		if strings.TrimSpace(value) != "" {
			secret[field.Key] = value
		}
	}
	return v.Store(cfg).Add(kind, label, origin, secret)
}

// The profile's own vault, a refusal in a user's words for an item kept in a password manager, which is changed there
func (v *Vault) own(ctx context.Context, cfg *config.Config, handle string) (*Store, error) {
	login, ok := v.Login(cfg, handle)
	switch {
	case !ok:
		return nil, &Error{fmt.Sprintf("The vault has no item with the handle %q.", handle)}
	case !login.Local():
		item, _ := login.Item(ctx, handle)
		name := "That item"
		if item != nil {
			name = item.Label
		}
		return nil, &Error{name + " is kept in " + login.Title + ", so it is changed there."}
	}
	return v.Store(cfg), nil
}

// Changes one field of an item of the profile's own vault, as Store.Change does
func (v *Vault) Change(ctx context.Context, cfg *config.Config, handle, field, value string) (Item, error) {
	store, err := v.own(ctx, cfg, handle)
	if err != nil {
		return Item{}, err
	}
	return store.Change(handle, field, value)
}

// Removes an item of the profile's own vault, false when there was none of the handle
func (v *Vault) Remove(ctx context.Context, cfg *config.Config, handle string) (bool, error) {
	store, err := v.own(ctx, cfg, handle)
	if err != nil {
		return false, err
	}
	return store.Remove(handle)
}

// An item with the fields its page shows: every field of its kind for an item of the profile's own vault, its metadata alone for one of a
// password manager
func (v *Vault) Item(ctx context.Context, cfg *config.Config, handle string) (Listed, []Shown, error) {
	login, ok := v.Login(cfg, handle)
	if !ok {
		return Listed{}, nil, &Error{fmt.Sprintf("The vault has no item with the handle %q.", handle)}
	}
	item, err := login.Item(ctx, handle)
	if err != nil {
		return Listed{}, nil, err
	}
	if item == nil {
		return Listed{}, nil, &Error{fmt.Sprintf("The vault has no item with the handle %q.", handle)}
	}
	listed := Listed{Item: *item, Source: login.Title, Local: login.Local()}
	if !login.Local() {
		return listed, nil, nil
	}
	fields, err := v.Store(cfg).Fields(handle)
	return listed, fields, err
}

// Where the key of the profile's own vault lives, where a new one goes and the keychain of this computer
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

// Moves the key of the profile's own vault to the keychain or back to its file, the setting of where the key is following it, and answers
// where it lives after it. With no key yet, where the first one is made
func (v *Vault) MoveKey(cfg *config.Config, target string) (KeyView, error) {
	if target != "keychain" && target != "file" {
		return KeyView{}, &Error{"The vault key can be kept in the keychain or in a file, not in “" + target + "”."}
	}
	if err := v.Store(cfg).Migrate(target); err != nil {
		return KeyView{}, err
	}
	if err := cfg.Set(vaultconfig.KeyStorage, target); err != nil {
		return KeyView{}, err
	}
	return v.Key(cfg)
}
