package credentials

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials/command"
	credentialsconfig "github.com/nickheyer/icebath/v2/internal/credentials/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// Where a credential was found
type Origin int

const (
	// Saved in an account of the provider
	Saved Origin = iota + 1
	// Read from an environment variable, the one the source names
	Environment
	// Taken from the sign in of another program, the one the source names
	External
	// None is needed, the stand in of a server on this machine
	Unneeded
	// Printed by the account's key command
	Command
)

// Source of a credential the account's key command prints
const commandSource = "key command"

type Credential struct {
	APIKey string
	// Gives the key for each request, for a credential minted as requests go out, such as the token a key command prints
	Token   func(ctx context.Context) (string, error)
	BaseURL string
	// BaseURL as the settings it was read from write it, every ${NAME} kept, for an address read from settings of the account. Empty for
	// one read from nowhere a user writes or made from the provider's own, which the provider's Address puts back
	Address provider.Written
	Auth    provider.AuthKind
	Origin  Origin
	// Variable or program the credential came from, empty for one saved in icebath
	Source string
	// Headers its requests carry, such as the ChatGPT account a Codex sign-in is of
	Headers map[string]string
	// When it stops working, zero when it doesn't or that isn't known
	Expires time.Time
	// Who it signs in as, such as an email. Never a secret
	Identity string
	// Signs each request, for a credential that signs requests rather than sending a key, such as AWS SigV4
	Sign func(request *http.Request, body []byte) error
	// Region its requests are signed for and served in, such as an AWS region. Empty when its provider has none
	Region string
	// Address of another service of its provider in a region, resolved as BaseURL was, such as the control plane of Bedrock. nil for a
	// provider of one address
	Endpoint func(service, region string) (string, error)
	// Google Cloud project its requests are made for, such as the one Google's Code Assist API gave a Gemini CLI or Antigravity sign-in.
	// Empty when its provider has none or the account was given none yet
	Project string
}

// Whether the credential gives something a request can sign in with: a key, a key it mints for each request, or a signature
func (c Credential) held() bool {
	return c.APIKey != "" || c.Sign != nil || c.Token != nil
}

// One account of a provider of the profile: the fields it keeps, under the provider's accounts. Its credential is what it keeps alone: a
// secret of its own, the variable it reads its key from, or the program whose sign-in it uses. The account with no name and no fields is
// the provider's credential outside its accounts, which comes from the environment or another program's sign-in on this computer
type Account struct {
	Name     string
	Provider provider.Instance
	Fields   config.View
}

// Kind of the provider the account is of
func (a Account) Spec() string {
	return a.Provider.Spec.Name
}

type Registrant interface {
	Credential(account Account) (Credential, bool)
}

type Registry struct {
	registrants []Registrant
	// What every registry of the host shares, nil for a registry of its own
	pool *pool
	// Registry this one was registered into, which holds what it registers. nil for the host's own
	into *Registry
}

// Adds a source of credentials to the host's one list. A registry registered into another hands over its sources once, and from then on
// registers into the host and answers as the host does, so no list is nested in another
func (r *Registry) Register(registrant Registrant) {
	root := r.root()
	if nested, ok := registrant.(*Registry); ok {
		if nested.root() == root {
			return
		}
		held := nested.registrants
		nested.registrants, nested.into = nil, root
		if nested.pool == nil {
			nested.pool = root.pool
		}
		root.registrants = append(root.registrants, held...)
		return
	}
	root.registrants = append(root.registrants, registrant)
}

// The registry that holds every source: the host's own, which every registry registered into it answers through
func (r *Registry) root() *Registry {
	for r.into != nil {
		r = r.into
	}
	return r
}

// Credential of the account: the token its key command prints, before any registrant is asked, otherwise the first registrant's
func (r *Registry) Credential(account Account) (Credential, bool) {
	if minter, ok := r.minter(account); ok {
		return Credential{Token: minter.token, Origin: Command, Source: commandSource, Auth: account.Provider.Spec.Auth,
			Identity: minter.source.Identity()}, true
	}
	if p := r.root().pool; p != nil && (account.Name == "" || account.Program() != "") {
		if cfg := account.Fields.Config(); cfg != nil && !adopts(cfg) {
			p.unadopted.Do(func() {
				log.Info().Msg("icebath uses no sign-in that another program keeps on this computer, because Borrow program sign-ins is " +
					"off. Connect an account in /providers to sign in.")
			})
		}
	}
	for _, registrant := range r.root().registrants {
		if credential, ok := registrant.Credential(account); ok {
			// Its key and the secrets of its headers reach the logs before anything uses them, as a key another program's sign-in holds or
			// one a renewal minted comes from nowhere the settings keep
			secrets := []string{credential.APIKey}
			for name, value := range credential.Headers {
				secrets = append(secrets, redact.Carried(map[string][]string{name: {value}})...)
			}
			redact.Got(account.Provider.Settings.Profile(), secrets...)
			return credential, true
		}
	}
	return Credential{}, false
}

// Account of the provider with the name, the one the provider's choice names for no name. With none, its credential outside its accounts
func Of(instance provider.Instance, name string) Account {
	name = cmp.Or(name, instance.Account)
	if name == "" {
		return Outside(instance)
	}
	return Account{Name: name, Provider: instance, Fields: instance.AccountFields(name)}
}

// Credential the provider takes from outside its accounts: from the variables of its kind or the sign-in of another program on this
// computer, those it ignores left out
func Outside(instance provider.Instance) Account {
	return Account{Provider: instance, Fields: instance.Settings.Bare()}
}

// Account whose credential a route of the provider carries: the account the route names, of the default profile's provider for a provider
// that borrows its accounts, otherwise the credential outside its accounts
func (r *Registry) Carried(instance provider.Instance, route provider.Route) Account {
	if route.Account == "" {
		return Outside(instance)
	}
	return Of(r.accountsOf(instance), route.Account)
}

// Credential of a kind no provider of the profile has yet, found in the profile's environment or another program
func (r *Registry) Detect(cfg *config.Config, spec provider.Spec) (Credential, bool) {
	return r.Credential(Account{Provider: provider.Instance{ID: spec.Name, Spec: spec, Known: true}, Fields: cfg.View("").Bare()})
}

// Whether the provider of the account may not take its credential from the source, a variable or another program by name. Every program
// is left out while the profile adopts no sign-in of another program
func (a Account) Ignores(source string) bool {
	if source == "" {
		return false
	}
	if !envName(source) && !adopts(cmp.Or(a.Provider.Settings.Config(), a.Fields.Config())) {
		return true
	}
	return slices.Contains(a.Provider.Settings.GetStringSlice(providerconfig.Ignored), source)
}

// Whether the profile takes the sign-ins other programs keep on this computer, as it does unless its settings turn that off
func adopts(cfg *config.Config) bool {
	if cfg == nil {
		return true
	}
	value := cfg.Get(credentialsconfig.AdoptExternal)
	on, err := cast.ToBoolE(value)
	return value == nil || err != nil || on
}

// Whether the source of a credential names an environment variable rather than a program: upper case letters, digits and underscores,
// not starting with a digit
func envName(source string) bool {
	return source != "" && (source[0] < '0' || source[0] > '9') && !strings.ContainsFunc(source, func(r rune) bool {
		return (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_'
	})
}

// Credential of a key: for an account, the key kept in its field, otherwise the one in the variable it reads its key from. For the
// credential outside the accounts, the first of the variables set that its provider doesn't ignore
func (a Account) Lookup(field string, variables ...string) (Credential, bool) {
	if a.Name == "" {
		return Lookup(a.Fields, "", slices.DeleteFunc(slices.Clone(variables), a.Ignores)...)
	}
	if linked := strings.TrimSpace(a.Fields.GetString(providerconfig.KeyEnv)); linked != "" {
		return Lookup(a.Fields, field, linked)
	}
	return Lookup(a.Fields, field)
}

// Program whose sign-in on this computer the account uses, empty for one that uses none
func (a Account) Program() string {
	if a.Name == "" {
		return ""
	}
	return strings.TrimSpace(a.Fields.GetString(providerconfig.Program))
}

// Whether the account keeps text that signs in, usable or not, besides the fields named: a secret or a choice its kind keeps, the variable
// it reads its key from or the program whose sign-in it uses
func (a Account) Holds(except ...string) bool {
	if a.Name == "" {
		return false
	}
	names := []string{providerconfig.KeyEnv, providerconfig.KeyCmd, providerconfig.Program}
	for _, field := range a.Provider.Spec.AccountFields() {
		if kind := field.Kind(); kind == config.Text || kind == config.Choice {
			names = append(names, field.Key)
		}
	}
	names = slices.DeleteFunc(names, func(name string) bool { return slices.Contains(except, name) })
	return slices.ContainsFunc(names, func(name string) bool {
		text, _ := a.Fields.Stored(name).(string)
		return strings.TrimSpace(text) != ""
	})
}

// What follows a variable's name in the source of its credential when a secret store supplied the variable, before that store's name
const suppliedBy = " (from "

// Variable or program the source of a credential names, as a provider leaves it out or takes it again by: without the secret store that
// supplied the variable
func SourceName(source string) string {
	name, _, _ := strings.Cut(source, suppliedBy)
	return strings.TrimSpace(name)
}

// Credential kept in the field of the account, otherwise in the first of the variables the account's profile has set, a variable a secret
// store supplied naming the store
func Lookup(fields config.View, field string, variables ...string) (Credential, bool) {
	if field != "" {
		if value := strings.TrimSpace(fields.GetString(field)); Usable(value) {
			return Credential{APIKey: value, Origin: Saved}, true
		}
	}
	for _, variable := range variables {
		value, _ := fields.LookupEnv(variable)
		if value = strings.TrimSpace(value); !Usable(value) {
			continue
		}
		source := variable
		if store := fields.EnvOrigin(variable); store != "" {
			source += suppliedBy + store + ")"
		}
		return Credential{APIKey: value, Origin: Environment, Source: source}, true
	}
	return Credential{}, false
}

// Values shipped in examples and documentation in place of a key, one of them the word place holder written as one word
var exampleKeys = map[string]bool{"*": true, "**": true, "***": true, "changeme": true, "your_api_key": true, "your_api_key_here": true,
	"your-api-key": true, "place" + "holder": true, "example": true, "dummy": true, "null": true, "none": true}

// Key families whose example key is the family's prefix with x's after it
var exampleFamilies = []string{"sk-", "ghp_", "hf_"}

// Whether a secret looks like one that can work rather than nothing or the example key of an example file
func Usable(value string) bool {
	value = strings.TrimSpace(value)
	lower := strings.ToLower(value)
	if utf8.RuneCountInString(value) < 4 || exampleKeys[lower] || strings.HasPrefix(lower, "your_") && strings.HasSuffix(lower, "_here") {
		return false
	}
	xs := func(s string) bool { return s != "" && strings.Trim(s, "x") == "" }
	for _, prefix := range exampleFamilies {
		if rest, ok := strings.CutPrefix(lower, prefix); ok && xs(rest) {
			return false
		}
	}
	return !xs(strings.NewReplacer(" ", "", "-", "", "_", "").Replace(lower))
}

// Credential of a kind whose accounts keep an API key, read from the environment when an account keeps none
type Keyed struct {
	Provider  string
	Variables []string
}

func (k Keyed) Credential(account Account) (Credential, bool) {
	if account.Spec() != k.Provider {
		return Credential{}, false
	}
	return account.Lookup(providerconfig.APIKeyField, k.Variables...)
}

// Command line of the account's key command, empty for an account of a kind that keeps no API key or one that names no command
func commandLine(account Account) string {
	if account.Name == "" || !account.Provider.Spec.Keyed() {
		return ""
	}
	return strings.TrimSpace(account.Fields.GetString(providerconfig.KeyCmd))
}

// Key command of an account, run in the environment of the profile that keeps the account, with the token it last gave
type minted struct {
	line, profile string
	source        *command.Source
	mu            sync.Mutex
	last          string
}

// The token the command prints, kept as its source keeps it, and known to the redactor of its profile once it is given
func (m *minted) token(ctx context.Context) (string, error) {
	token, err := m.source.Token(ctx)
	if err != nil {
		return "", err
	}
	redact.Got(m.profile, token)
	m.mu.Lock()
	m.last = token
	m.mu.Unlock()
	return token, nil
}

// Runs the command again in place of the token it gave, as after the provider refused that token. Renewed when the token changed
func (m *minted) renew(ctx context.Context) (bool, error) {
	m.mu.Lock()
	before := m.last
	m.mu.Unlock()
	m.source.Forget()
	token, err := m.token(ctx)
	if err != nil {
		return false, err
	}
	return token != before, nil
}

// Key command of the account, one kept for each profile, account and command so every request and probe shares its token. false for an
// account with none
func (r *Registry) minter(account Account) (*minted, bool) {
	line := commandLine(account)
	if line == "" {
		return nil, false
	}
	profile := account.Fields.Profile()
	made := func() *minted {
		// A command of a profile that runs elsewhere is never started
		away := func() string { return r.pool.away(profile) }
		return &minted{line: line, profile: profile, source: command.New(line, account.Provider.Label(), account.Fields.Environ, away)}
	}
	if r.pool == nil {
		return made(), true
	}
	k := key(account)
	r.pool.mu.Lock()
	defer r.pool.mu.Unlock()
	if kept, ok := r.pool.commands[k]; ok && kept.line == line {
		return kept, true
	}
	if r.pool.commands == nil {
		r.pool.commands = map[string]*minted{}
	}
	m := made()
	r.pool.commands[k] = m
	return m, true
}

type Credentials struct {
	Registry
}

// Hands the credentials what says a profile's backend runs elsewhere, the reason in words, empty while it runs here. A key command of
// such a profile is never started
func (c *Credentials) Elsewhere(runs func(profile string) string) {
	c.pool.mu.Lock()
	defer c.pool.mu.Unlock()
	c.pool.elsewhere = runs
}

func New() *Credentials {
	return &Credentials{Registry{pool: newPool()}}
}

// Renews the credentials of the config's profiles under its folder's locks, reading the config again before each renewal so that what
// another process renewed is seen, and keeps what it learns of their accounts in each profile's state folder
func (c *Credentials) Keep(cfg *config.Config) {
	c.pool.config = cfg
}

// Know makes routes read the providers' model facts from known: the model a route takes when the caller asks for no model, and the API a
// request for the model uses.
func (c *Credentials) Know(known provider.Knower) {
	c.pool.known = known
}

// knower returns the source of the providers' model facts. It is nil for a registry without a host, or before Know.
func (r *Registry) knower() provider.Knower {
	if r.pool == nil {
		return nil
	}
	return r.pool.known
}

// Ends the hooks told in the background that an account was benched, and waits for them
func (c *Credentials) Close() error {
	c.pool.mu.Lock()
	c.pool.end()
	c.pool.mu.Unlock()
	c.pool.fires.Wait()
	return nil
}

// ASCIIKey returns the key without its characters that are not plain ASCII, such as a letter a copy and paste brought in, which no provider
// takes in a header, and whether it held any
func ASCIIKey(key string) (string, bool) {
	plain := strings.Map(func(r rune) rune {
		if r > unicode.MaxASCII {
			return -1
		}
		return r
	}, key)
	return plain, plain != key
}

// Writes the fields given into the account in one write of its whole entry, a nil value taking a field away, so no reader sees part of
// the change, such as a renewed token without its refresh token
func (a Account) Rewrite(fields map[string]any) error {
	if a.Name == "" {
		return errors.New("There is no account to keep a sign-in in.")
	}
	// Each key a renewal hands over is kept in the profile's keys file as Connect keeps it, the account keeping the reference
	secret := map[string]bool{providerconfig.APIKeyField: true, providerconfig.SignInKept: true}
	for _, field := range a.Provider.Spec.AccountFields() {
		if field.Secret {
			secret[field.Key] = true
		}
	}
	routed := maps.Clone(fields)
	var holds []config.Held
	befores := map[string]map[string]string{}
	if cfg := a.Fields.Config(); cfg != nil {
		for _, name := range slices.Sorted(maps.Keys(fields)) {
			text, ok := fields[name].(string)
			if !ok || !secret[name] || strings.TrimSpace(text) == "" {
				continue
			}
			key := a.Fields.Key(name)
			profiles := []string{cfg.Profile()}
			if cfg.Global(key) {
				profiles = cfg.Profiles()
			}
			for _, profile := range profiles {
				if _, ok := befores[profile]; !ok {
					befores[profile] = maps.Clone(heldIn(cfg, profile).Dotenv())
				}
			}
			held, err := cfg.Hold(key, text)
			if err != nil {
				return errors.Join(err, putHeldBack(cfg, holds, befores))
			}
			holds = append(holds, held)
			routed[name] = held.Kept
		}
	}
	// Read and written under one hold of the settings file, so a change another process or a person made to the account meanwhile is kept
	err := a.Fields.Merge(routed)
	if err != nil {
		if cfg := a.Fields.Config(); cfg != nil {
			err = errors.Join(err, putHeldBack(cfg, holds, befores))
		}
	}
	if errors.Is(err, config.ErrGone) {
		return fmt.Errorf("The account %s is gone, so its sign-in was not kept.", a.Name)
	}
	return err
}

// Settings of the profile as the settings given reach it: those given for their own profile, which keep what a session laid over them
func heldIn(cfg *config.Config, profile string) *config.Config {
	if profile == cfg.Profile() {
		return cfg
	}
	return cfg.In(profile)
}

// Puts each variable Hold wrote for a write that did not happen back in every .env it went to, as the .env held it before
func putHeldBack(cfg *config.Config, holds []config.Held, befores map[string]map[string]string) error {
	var errs []error
	for _, held := range slices.Backward(holds) {
		for _, profile := range held.Profiles {
			was, had := befores[profile][held.Variable]
			errs = append(errs, heldIn(cfg, profile).RestoreEnv(held.Variable, was, had))
		}
	}
	return errors.Join(errs...)
}

// Adds a registrant, a nested registry sharing what the host keeps of its accounts
func (c *Credentials) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.pool = c.pool
	}
	c.Registry.Register(registrant)
}
