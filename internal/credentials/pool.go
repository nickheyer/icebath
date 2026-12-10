package credentials

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials/command"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// States an account's credential can be in, as icebath last found it
const (
	// Waiting out a limit
	Exhausted = "exhausted"
	// Refused for good, until signed in again
	Dead = "dead"
)

// How long an account waits out a limit when the provider didn't say when it ends
const (
	ttlAuth    = 5 * time.Minute
	ttlLimit   = time.Hour
	ttlDefault = time.Hour
	// An account with nothing else to move to is tried again soon
	ttlSole = time.Minute
	// How many times a run of refusals may renew one account before it leaves the failure to the caller
	maxRenewals = 2
	// How long a renewal waits at most for another process renewing the same account
	renewWait = 25 * time.Second
)

// Reasons an auth refusal names that mean the credential is gone for good. A type a provider gives every refused sign-in, such as
// authentication_error, says nothing of the credential and is not one
var terminal = map[string]bool{"token_invalidated": true, "token_revoked": true, "invalid_token": true, "invalid_grant": true,
	"unauthorized_client": true, "refresh_token_reused": true, "invalid_api_key": true, "account_deactivated": true}

// Sentinel when a run of refusals already renewed an account maxRenewals times and the provider still refuses it
var errRenewalsExhausted = errors.New("account renewals exhausted")

// Registrant with credentials that expire and that it renews, such as an OAuth sign-in
type Renewer interface {
	// Whether the account's credential is close enough to expiring to be renewed before it is used
	Due(account Account) bool
	// Renews the account's credential now, and keeps the renewed credential in the account or wherever the program it came from keeps
	// it. false when the account has nothing to renew
	Renew(ctx context.Context, account Account) (bool, error)
}

// Registrant that knows refusals besides a 401 which renewing its credentials fixes, such as a token that stopped serving a model after the
// vendor moved the model
type Staler interface {
	Stale(account Account, failure *provider.APIError) bool
}

// Registrant that knows the refusals its vendor sends when the account's subscription lacks the resources or permission a request asked
// for. No renewal fixes such a refusal, so the account is set aside instead
type Subscriber interface {
	Lacks(account Account, failure *provider.APIError) bool
}

// Reports whether a registrant reads the refusal as the account's subscription lacking what the request asked for
func (r *Registry) unsubscribed(account Account, failure *provider.APIError) bool {
	for _, registrant := range r.root().registrants {
		if subscriber, ok := registrant.(Subscriber); ok && subscriber.Lacks(account, failure) {
			return true
		}
	}
	return false
}

// Registrant that knows the refusal its vendor sends when the account's plan doesn't include the model a request asked for. The model is
// then set aside on that account, which keeps serving its other models
type Planned interface {
	Excludes(account Account, failure *provider.APIError) bool
}

// Reports whether a registrant reads the refusal as the account's plan leaving out the model
func (r *Registry) excludes(account Account, failure *provider.APIError) bool {
	for _, registrant := range r.root().registrants {
		if planned, ok := registrant.(Planned); ok && planned.Excludes(account, failure) {
			return true
		}
	}
	return false
}

// Registrant that can tell when an account's limit lifted before the time it was given, such as a plan with a window that reset early.
// status is what icebath learned about the account
type Restorer interface {
	Restored(ctx context.Context, account Account, status Status) bool
}

// Registrant that can explain why it has no credential for an account at one of its kinds, such as the answer a token service gave it.
// false when it has nothing to say
type Explainer interface {
	Why(account Account) (string, bool)
}

// Why returns the reason the account has no credential, from the first registrant with a reason to give. false when no registrant
// explains it
func (r *Registry) Why(account Account) (string, bool) {
	for _, registrant := range r.root().registrants {
		if explainer, ok := registrant.(Explainer); ok {
			if reason, ok := explainer.Why(account); ok {
				return reason, true
			}
		}
	}
	return "", false
}

// why returns the reason the account has no credential, from its registrant. Empty when no registrant explains it
func (r *Registry) why(account Account) string {
	reason, _ := r.Why(account)
	return reason
}

// State that one host's registries share: the settings that govern renewals, the renewals in progress, the locks that guard each choice
// of a new seat, the count of sessions on each account, the ledgers with each account's last state read, and the hooks that hear when an
// account is benched
type pool struct {
	config   *config.Config
	mu       sync.Mutex
	renewing map[string]*sync.Mutex
	// One choice of a new account at a time for each profile and provider, held by a send and waited for under the request's context
	picking map[string]chan struct{}
	count   Sessions
	ledgers ledgers
	told    *hooks.Hooks
	// known answers for the providers' models: the model a route takes when the caller leaves the model out, and the APIs each model serves
	known provider.Knower
	// Providers of every profile, through which a provider of a named profile with no accounts of its own borrows the default profile's.
	// nil before Lend
	providers *provider.Registry
	// The log said once that sign-ins other programs keep are not used, while a profile turns them off
	unadopted sync.Once
	// Key commands of the accounts that name one, by the key of the account
	commands map[string]*minted
	// Says why a profile's backend runs elsewhere, empty while it runs here. nil while nothing can mark a profile
	elsewhere func(profile string) string
	// Life of the hooks told in the background that an account was benched, ended by Close, which waits for them
	life  context.Context
	end   context.CancelFunc
	fires sync.WaitGroup
}

func newPool() *pool {
	life, end := context.WithCancel(context.Background())
	return &pool{renewing: map[string]*sync.Mutex{}, picking: map[string]chan struct{}{}, commands: map[string]*minted{}, life: life, end: end}
}

// Why a key command of the profile may not run now, empty while it may
func (p *pool) away(profile string) string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	runs := p.elsewhere
	p.mu.Unlock()
	if runs == nil || profile == "" {
		return ""
	}
	return strings.TrimSpace(runs(profile))
}

// Key that tells an account apart across every profile on the host: its profile, then the account, so two accounts with one name in two
// profiles never share a renewal
func key(account Account) string {
	if account.Name == "" {
		return account.Fields.Profile() + ":" + account.Provider.Settings.Prefix() + "#" + account.Spec()
	}
	return account.Fields.Profile() + ":" + account.Fields.Prefix()
}

// Holds the account for one renewal, in this process and across processes. The releaser
func (p *pool) hold(ctx context.Context, account Account) (func(), error) {
	if p == nil {
		return func() {}, nil
	}
	k := key(account)
	p.mu.Lock()
	local, ok := p.renewing[k]
	if !ok {
		local = &sync.Mutex{}
		p.renewing[k] = local
	}
	p.mu.Unlock()
	local.Lock()
	if p.config == nil {
		return local.Unlock, nil
	}
	// The lock lies in the profile folder, beside everything else the account keeps
	sum := sha256.Sum256([]byte(k))
	profile := account.Fields.Profile()
	if profile == "" {
		local.Unlock()
		return nil, errors.New("The account has no profile, so its sign-in can't be renewed.")
	}
	folder := p.config.ProfileDir(profile)
	unlock, err := fsx.Lock(ctx, filepath.Join(folder, "locks", "credentials", hex.EncodeToString(sum[:8])+".lock"), renewWait)
	if err != nil {
		local.Unlock()
		return nil, err
	}
	return func() { unlock(); local.Unlock() }, nil
}

// When an exhausted account is tried again. Zero when the account isn't exhausted
func (s Status) Until(sole bool) time.Time {
	switch {
	case s.State != Exhausted:
		return time.Time{}
	case !s.Resets.IsZero():
		return s.Resets
	case s.At.IsZero():
		return time.Time{}
	}
	return s.At.Add(ttl(s, sole))
}

// Words for an account's state in lists
const (
	Ready       = "ready"
	AtLimit     = "limited"
	NeedsSignIn = "needs_sign_in"
	Gone        = "dead"
	Unavailable = "unavailable"
)

// How an account lists: ready, limited until a time, waiting to be signed in again, gone for good, or without a credential to use. A
// refusal for good seen on a credential the account no longer holds is not its state
func (r *Registry) State(account Account) (string, time.Time) {
	credential, ok := r.Credential(account)
	if !ok || !credential.held() {
		return Unavailable, time.Time{}
	}
	status := r.statusWith(account, credential)
	oauth := credential.Auth == provider.AuthOAuth
	if deadFor(status, credential) {
		if oauth {
			return NeedsSignIn, time.Time{}
		}
		return Gone, time.Time{}
	}
	if status.State == Exhausted {
		if until := status.Until(r.sole(account.Provider)); time.Now().Before(until) {
			if status.signInRefused() && oauth {
				return NeedsSignIn, until
			}
			return AtLimit, until
		}
	}
	if until := status.Cooled(""); !until.IsZero() {
		return AtLimit, until
	}
	return Ready, time.Time{}
}

// Mark a refusal for good keeps of the credential it was seen on, so a new sign-in or key of the account is not held to it: the key with
// who it signs in as, which also tells apart credentials that sign requests rather than sending a key
func signature(credential Credential) string {
	return Fingerprint(credential.APIKey + "\x00" + credential.Identity)
}

// Whether the status holds the account refused for good: a refusal seen on the credential the account holds now, not on one that a new
// sign-in or key replaced since
func (r *Registry) dead(account Account, status Status) bool {
	if status.State != Dead {
		return false
	}
	credential, ok := r.Credential(account)
	return !ok || !credential.held() || deadFor(status, credential)
}

// Whether the status holds the credential refused for good
func deadFor(status Status, credential Credential) bool {
	return status.State == Dead && status.Seen == signature(credential)
}

// Whether the provider has at most one credential it may take that may still work, so a refusal of it has nothing to move to: the
// accounts its choice allows, the credential outside them where it takes that, each key counted once, as accounts that keep one key are
// refused together. A provider that borrows the default profile's accounts counts those
func (r *Registry) sole(instance provider.Instance) bool {
	seen := map[string]bool{}
	for _, account := range r.candidates(instance) {
		credential, ok := r.Credential(account)
		if !ok || !credential.held() || deadFor(r.statusWith(account, credential), credential) {
			continue
		}
		seen[r.identity(account, credential)] = true
		if len(seen) > 1 {
			return false
		}
	}
	return true
}

// Rotates reports whether the provider has another account to move to when the one in use runs into a limit: more than one credential it
// may take, one of them able to take a request now
func (r *Registry) Rotates(instance provider.Instance) bool {
	if r.sole(instance) {
		return false
	}
	_, _, err := r.choose(context.Background(), instance, "", false)
	return err == nil
}

// Accounts the provider's requests may take, in the order its choice tries them: the rows of its choice, and for a provider that borrows
// the default profile's accounts, its own credential outside them first, then the lender's named accounts
func (r *Registry) candidates(instance provider.Instance) []Account {
	owner := r.accountsOf(instance)
	if len(owner.Accounts) == 0 {
		return []Account{Outside(instance)}
	}
	first, spare, _ := rows(owner)
	every := slices.Concat(first, spare)
	if len(instance.Accounts) == 0 {
		return append([]Account{Outside(instance)}, named(every)...)
	}
	return every
}

// Every account of the provider, whatever its choice allows, and the credentials outside them: the provider's own, and the lender's for a
// provider that borrows the default profile's accounts
func (r *Registry) every(instance provider.Instance) []Account {
	owner := r.accountsOf(instance)
	all := []Account{Outside(instance)}
	if owner.ID != instance.ID || owner.Settings.Profile() != instance.Settings.Profile() {
		all = append(all, Outside(owner))
	}
	for _, name := range owner.Accounts {
		all = append(all, Of(owner, name))
	}
	return all
}

// Key the account's requests carry: the credential's key without what is not plain text, or the token its key command printed last.
// Empty for a credential that signs requests, or a command that printed nothing yet
func (r *Registry) keyOf(account Account, credential Credential) string {
	key := credential.APIKey
	if key == "" && credential.Token != nil {
		if minter, ok := r.minter(account); ok {
			minter.mu.Lock()
			key = minter.last
			minter.mu.Unlock()
		}
	}
	key, _ = ASCIIKey(strings.TrimSpace(key))
	return key
}

// What tells the account's credential from others: the key its requests carry, otherwise the account itself
func (r *Registry) identity(account Account, credential Credential) string {
	if carried := r.keyOf(account, credential); carried != "" {
		return "key\x00" + carried
	}
	return "account\x00" + key(account)
}

// An account of the provider with the credential it holds
type twin struct {
	account    Account
	credential Credential
}

// Every other account of the provider whose requests carry the key given, the credentials outside the accounts among them: accounts that
// keep one key reach the same limits and the same refusals, so they are benched with the one refused
func (r *Registry) twins(instance provider.Instance, failed Account, used string) []twin {
	used, _ = ASCIIKey(strings.TrimSpace(used))
	if used == "" {
		return nil
	}
	var out []twin
	for _, account := range r.every(instance) {
		if account.Name == failed.Name && account.Provider.ID == failed.Provider.ID &&
			account.Fields.Profile() == failed.Fields.Profile() {
			continue
		}
		credential, ok := r.Credential(account)
		if ok && credential.held() && r.keyOf(account, credential) == used {
			out = append(out, twin{account: account, credential: credential})
		}
	}
	return out
}

// Provider whose accounts the provider's requests take: the default profile's provider whose accounts a provider of a named profile with
// none of its own borrows, otherwise the provider itself
func (r *Registry) accountsOf(instance provider.Instance) provider.Instance {
	if len(instance.Accounts) > 0 {
		return instance
	}
	if lender, ok := r.Lender(instance); ok && len(lender.Accounts) > 0 {
		return lender
	}
	return instance
}

// How the provider picks among accounts that are equally ready: providerconfig.RoundRobin for the one picked longest ago,
// providerconfig.Random for any of them, empty for the first in order
func picking(instance provider.Instance) string {
	switch choice := instance.Settings.GetString(providerconfig.Account); choice {
	case providerconfig.RoundRobin, providerconfig.Random:
		return choice
	}
	return ""
}

// Whether the provider's new sessions take turns between its accounts by what every process working on the profile keeps: the sessions
// on each account, or the account picked longest ago
func turns(instance provider.Instance) bool {
	return instance.Rotate || picking(instance) == providerconfig.RoundRobin
}

// Accounts the provider's choice puts first, and the spares a provider held to one account moves on to when allowed. The credential
// outside the accounts comes after them where every account is tried in order, and where a provider held to one account moves on to the
// accounts outside the rotation. Turning picks the list with the accounts that take turns, 0 or 1, and a new session takes the account
// in it with the fewest sessions. -1 means neither list has them, and each account is tried in its order
func rows(instance provider.Instance) (first, spare []Account, turning int) {
	var rotation, others []Account
	for _, name := range instance.Accounts {
		account := Of(instance, name)
		marked := account.Fields.GetBool(providerconfig.InRotation)
		switch {
		case instance.Pinned && name == instance.Account, !instance.Pinned && !instance.Rotate, instance.Rotate && marked:
			first = append(first, account)
		case marked:
			rotation = append(rotation, account)
		default:
			others = append(others, account)
		}
	}
	switch {
	case !instance.Pinned && !instance.Rotate:
		return append(first, Outside(instance)), nil, -1
	case !instance.Pinned:
		return first, nil, 0
	case instance.Settings.GetString(providerconfig.OnExhausted) != providerconfig.Rotate:
		return first, nil, -1
	case len(rotation) > 0:
		return first, rotation, 1
	}
	return first, append(others, Outside(instance)), -1
}

// Why no account could be used
type blocked struct {
	account string
	status  Status
	until   time.Time
	// HTTP status of the refusal that holds it back: the account's own, or the one that set the model aside
	code int
	// The model alone is set aside on the account, which serves its other models, with the kind of that bench
	cooled bool
	kind   string
	// Address the provider sends requests to, which its credential may not go to. Empty for an account held back by a refusal
	away string
	// The credential outside the accounts in words, for one held back by an address or a refusal
	words string
}

// Whether the account was refused for good
func (b blocked) dead() bool {
	return b.until.IsZero() && b.away == ""
}

// Whether the account's plan leaves out the model, which no wait brings back
func (b blocked) plan() bool {
	return b.cooled && b.kind == CooldownEntitlement
}

// Whether a rate limit holds the account back: HTTP status 429, or a rate limit a stream reported with no status, which a model set aside
// for anything but a plan that leaves it out is
func (b blocked) throttled() bool {
	switch {
	case b.code == 429:
		return true
	case b.code != 0:
		return false
	case b.cooled:
		return b.kind != CooldownEntitlement
	}
	return b.status.Verdict == provider.ReasonRateLimit
}

// Whether the account is out of credit or over its spending limit: a billing verdict read from a body that only an account out of credit
// sends, or HTTP status 402
func (b blocked) billing() bool {
	return !b.cooled && b.status.State == Exhausted &&
		(b.status.Code == 402 || b.status.Verdict == provider.ReasonBilling && !b.status.Unverified)
}

// Picks the account a request for the model goes out with, by the provider's choice among its accounts, and returns it with its
// credential: the first usable account in the rows the choice gives, the accounts that take turns ordered by their sessions, fewest
// first, or under round robin the one picked longest ago, or at random any of them. Accounts named in skip are left out. A provider that
// borrows the default profile's accounts tries its own credential outside them first, then the lender's accounts by the lender's
// choice. With renew, a credential about to expire is renewed and a limit that lifted early is found and cleared. Without renew,
// everything is read as kept, so viewing the provider changes nothing that another process or program shares
func (r *Registry) choose(ctx context.Context, instance provider.Instance, model string, renew bool, skip ...string) (Account, Credential, error) {
	owner := r.accountsOf(instance)
	sole := r.soleOnce(instance)
	if len(owner.Accounts) == 0 {
		account := Outside(instance)
		if renew {
			r.renewDue(ctx, account)
		}
		credential, ok := r.Credential(account)
		if ok && credential.held() {
			// The credential outside the accounts is held to its limits and its refusals for good as an account is
			if usable, why := r.vet(ctx, instance, account, credential, model, sole, renew); !usable {
				return account, Credential{}, refusal(instance, model, []blocked{*why}, "")
			}
		}
		if !ok && !instance.Spec.Local && instance.Spec.Auth != provider.AuthNone {
			return account, credential, refusal(instance, model, nil, r.why(account))
		}
		return account, credential, nil
	}
	lent := len(instance.Accounts) == 0
	var stopped []blocked
	if lent {
		account := Outside(instance)
		credential, ok, why := r.takes(ctx, instance, account, model, sole, renew)
		if ok {
			return account, credential, nil
		}
		if why != nil {
			stopped = append(stopped, *why)
		}
	}
	first, spare, turning := rows(owner)
	if lent {
		// The default profile's credential outside its accounts is that profile's own, never lent
		first, spare = named(first), named(spare)
	}
	order := picking(owner)
	for turn, accounts := range [][]Account{first, spare} {
		var usable []Account
		credentials := map[string]Credential{}
		for _, account := range accounts {
			if account.Name != "" && slices.Contains(skip, account.Name) {
				continue
			}
			credential, ok, why := r.takes(ctx, instance, account, model, sole, renew)
			if why != nil {
				if why.account != "" {
					why.account = owner.AccountTitle(why.account)
				}
				stopped = append(stopped, *why)
			}
			if ok {
				usable = append(usable, account)
				credentials[account.Name] = credential
			}
		}
		if len(usable) == 0 {
			continue
		}
		account := usable[0]
		switch {
		case turn == turning:
			account = r.fewest(ctx, owner, instance, usable)
		case turn == 0 && order == providerconfig.RoundRobin:
			account = r.oldest(usable)
		case turn == 0 && order == providerconfig.Random:
			account = pickAny(usable)
		}
		return account, credentials[account.Name], nil
	}
	if len(stopped) > 0 {
		return Account{}, Credential{}, refusal(owner, model, stopped, "")
	}
	return Account{}, Credential{}, r.unconnected(owner)
}

// The named accounts among those given, the credential outside the accounts left out
func named(accounts []Account) []Account {
	return slices.DeleteFunc(slices.Clone(accounts), func(account Account) bool { return account.Name == "" })
}

// Picks the given account with the fewest ongoing sessions: among equals the one used longest ago, then the first in order. owner is the
// provider whose accounts they are, and instance the one the sessions ask for, whose sessions on a borrowed account count beside the
// lender's own
func (r *Registry) fewest(ctx context.Context, owner, instance provider.Instance, usable []Account) Account {
	counts := map[string]int{}
	for name, n := range r.pool.seated(ctx, owner.Settings.Profile(), owner.ID) {
		counts[name] += n
	}
	if instance.Settings.Profile() != owner.Settings.Profile() {
		for name, n := range r.pool.seated(ctx, instance.Settings.Profile(), instance.ID) {
			counts[name] += n
		}
	}
	// When a session last took the credential outside the accounts is never kept, so it reads as never
	used := map[string]time.Time{}
	for _, account := range named(usable) {
		used[account.Name] = r.Status(account).Used
	}
	ordered := slices.Clone(usable)
	slices.SortStableFunc(ordered, func(a, b Account) int {
		return cmp.Or(cmp.Compare(counts[a.Name], counts[b.Name]), used[a.Name].Compare(used[b.Name]))
	})
	return ordered[0]
}

// Picks the given named account picked longest ago, never picked first, then the first in order: each pick goes to the back of the
// turn. The credential outside the accounts only when no account is given
func (r *Registry) oldest(usable []Account) Account {
	accounts := named(usable)
	if len(accounts) == 0 {
		return usable[0]
	}
	used := map[string]time.Time{}
	for _, account := range accounts {
		used[account.Name] = r.Status(account).Used
	}
	slices.SortStableFunc(accounts, func(a, b Account) int { return used[a.Name].Compare(used[b.Name]) })
	return accounts[0]
}

// Picks any of the given named accounts at random, the credential outside the accounts only when no account is given
func pickAny(usable []Account) Account {
	accounts := named(usable)
	if len(accounts) == 0 {
		return usable[0]
	}
	return accounts[rand.IntN(len(accounts))]
}

// Returns the provider's held account with its credential, while the provider's choice still allows it and it can take a request for the
// model
func (r *Registry) holding(ctx context.Context, instance provider.Instance, model, held string, renew bool) (Account, Credential, bool) {
	owner := r.accountsOf(instance)
	// A provider with no accounts is held on the credential outside them, the same one choose takes, so its requests never choose again
	if len(owner.Accounts) == 0 {
		if held != "" {
			return Account{}, Credential{}, false
		}
		account := Outside(instance)
		if instance.Spec.Local || instance.Spec.Auth == provider.AuthNone {
			credential, _ := r.Credential(account)
			return account, credential, true
		}
		// One that ran out, is cooling down for the model or was turned away is not held, so choose says why and until when
		credential, ok, _ := r.usable(ctx, instance, account, model, true, renew)
		return account, credential, ok
	}
	// A provider that borrows accounts holds a session on its own credential outside them while that one can take the request
	if held == "" && len(instance.Accounts) == 0 {
		account := Outside(instance)
		credential, ok, _ := r.takes(ctx, instance, account, model, r.soleOnce(instance), renew)
		return account, credential, ok
	}
	first, spare, _ := rows(owner)
	at := slices.IndexFunc(slices.Concat(first, spare), func(account Account) bool { return account.Name == held })
	if at < 0 {
		return Account{}, Credential{}, false
	}
	account := slices.Concat(first, spare)[at]
	credential, ok, _ := r.takes(ctx, instance, account, model, r.soleOnce(instance), renew)
	return account, credential, ok
}

// Whether the provider has nothing to move to, read once and only when a bench asks it, as reading it reads every credential it may take
func (r *Registry) soleOnce(instance provider.Instance) func() bool {
	return sync.OnceValue(func() bool { return r.sole(instance) })
}

// Why a provider can't take a request now. Text is the whole reason a refused request gives, and Short is the first line on the
// provider's page: the one thing wrong and the one thing to do. Instead is the other way out, which an option's pane says, and Of gives
// that option's setting below the provider. Frees is when the first account the provider may use frees up, zero when that isn't
// known
type Unready struct {
	Text, Short string
	Instead, Of string
	Frees       time.Time
	// What stops it
	Stop Stop
	// Every account it may use waits out a rate limit, a refusal with HTTP status 429
	throttled bool
}

func (u *Unready) Error() string { return u.Text }

// Whether the provider waits out rate limits alone, so a refusal that is not a rate limit keeps its own remedy
func (u *Unready) RateLimited() bool {
	return u.Stop == StopWaiting && u.throttled
}

// Why none of the accounts the provider may take has a credential to use, nor the credential outside them where it may take that, and
// what to do
func (r *Registry) unconnected(instance provider.Instance) error {
	label := instance.Label()
	if !instance.Pinned {
		if instance.Rotate {
			return &Unready{Text: fmt.Sprintf("None of the accounts that %s takes turns between can sign in. Connect them again, or let others take "+
				"turns.", label), Short: "None of the accounts that take turns can sign in. Connect an account again.",
				Instead: "Every account in order would also try the accounts that don't take turns.", Of: providerconfig.Account, Stop: StopUnset}
		}
		return &Unready{Text: fmt.Sprintf("No %s account can sign in, and %s has no other API key or sign-in. Connect an "+
			"account again.", label, label), Short: "None of the accounts can sign in. Connect an account again.", Stop: StopUnset}
	}
	account, title := Of(instance, instance.Account), instance.AccountTitle(instance.Account)
	unready := &Unready{Text: fmt.Sprintf("%s always uses the account %s, which %s.", label, title, lacks(account)), Short: short(instance, account, title),
		Stop: StopUnset}
	if reason := r.why(account); reason != "" {
		unready.Text = fmt.Sprintf("%s always uses the account %s, which can't sign in. %s", label, title, strs.Full(reason))
		unready.Short = title + " can't sign in. Connect it again."
	}
	if found, ok := r.Credential(Outside(instance)); ok && found.held() {
		unready.Text += fmt.Sprintf(" Connect that account again, or let %s try every account in order, which takes %s.", label, Words(found))
		unready.Instead, unready.Of = "Every account in order would take "+Words(found)+" instead.", providerconfig.Account
		return unready
	}
	unready.Text += " Connect that account again."
	return unready
}

// Says what is wrong with the one account a provider always uses and what to do, in a line short enough to fit under the page's first
// line. The variable and the program appear the way the account's settings write them
func short(instance provider.Instance, account Account, title string) string {
	linked := strings.TrimSpace(account.Fields.GetString(providerconfig.KeyEnv))
	shown := strings.TrimSpace(account.Fields.WrittenString(providerconfig.KeyEnv))
	program := cmp.Or(strings.TrimSpace(account.Fields.WrittenString(providerconfig.Program)), account.Program())
	switch {
	case linked != "" && shown != linked:
		return title + " reads its API key from the variable " + shown + " names, which is not set. Set that variable."
	case linked != "":
		return title + " reads its API key from " + linked + ", which is not set. Set " + linked + "."
	case account.Program() != "":
		return "icebath can't find the " + program + " sign-in that " + title + " uses. Sign in to " + program + " again."
	case account.Holds():
		return title + " keeps nothing that can sign in. Connect it again."
	case instance.Spec.SignIn:
		return title + " is not signed in. Sign in to it again."
	}
	return title + " is not connected. Connect it again."
}

// Says what an account with no credential lacks, worded to end a sentence about the account. The variable and the program appear the way
// the account's settings write them
func lacks(account Account) string {
	linked := strings.TrimSpace(account.Fields.GetString(providerconfig.KeyEnv))
	shown := strings.TrimSpace(account.Fields.WrittenString(providerconfig.KeyEnv))
	switch {
	case linked != "" && shown != linked:
		return "reads its API key from the variable " + shown + " names, and that variable is not set"
	case linked != "":
		return "reads its API key from " + linked + ", and " + linked + " is not set"
	case account.Program() != "":
		return "uses the " + cmp.Or(strings.TrimSpace(account.Fields.WrittenString(providerconfig.Program)), account.Program()) +
			" sign-in on this computer, and icebath can't find it"
	case account.Holds():
		return "keeps nothing that can sign in"
	}
	return "has no API key or sign-in"
}

// Words returns a phrase for the credential outside the accounts, for use in a sentence: the key in a variable, or the sign-in another
// program keeps on this computer
func Words(credential Credential) string {
	switch credential.Origin {
	case Environment:
		return "the API key in " + credential.Source
	case External:
		return "the " + credential.Source + " sign-in on this computer"
	case Command:
		return "the key its command prints"
	}
	return "the credential it finds"
}

// Missing explains in sentences why the account has no usable credential now: the program or service it uses to sign in, according to its
// registrant, an unset variable for its key, an unusable stored credential, or no stored credential. It is empty when the account has a
// usable credential.
func (r *Registry) Missing(account Account) string {
	if credential, ok := r.Credential(account); ok && credential.held() {
		return ""
	}
	if reason := r.why(account); reason != "" {
		return strs.Full(reason)
	}
	if account.Name == "" {
		return ""
	}
	if account.Holds() {
		return "It " + lacks(account) + "."
	}
	return "It " + lacks(account) + ". It was never connected, or what it signed in with was removed."
}

// Route, account and credential a request to a provider would go out with now. An account with no name stands for the credential outside
// the accounts
type Viewed struct {
	Route      provider.Route
	Account    Account
	Credential Credential
}

// View returns what a request to the provider for the model would go out with now, read only from what is kept. Nothing is renewed, probed
// or written, so a page that shows it never renews a sign-in another process or program shares. held is the account a session is on, by
// the name its record keeps, empty when the session is on no account. The view keeps to that account while the provider's choice allows it
// and it can take a request. With wires given, a provider with an API that icebath can't send is not ready either. The error is nil while
// a request can go to the provider, and otherwise says why not in words a user acts on
func (r *Registry) View(instance provider.Instance, model, held string, wires map[provider.APIMode]provider.Factory) (Viewed, error) {
	route := r.base(instance, model)
	if !instance.Known {
		return Viewed{Route: route}, unknown(instance)
	}
	if instance.Disabled {
		return Viewed{Route: route}, &provider.Disabled{ID: instance.ID, Label: instance.Label()}
	}
	if _, wired := wires[instance.Spec.Mode]; wires != nil && !wired {
		return Viewed{Route: route}, fmt.Errorf("%s takes requests in the %s format, which icebath can't send yet.", instance.Label(),
			format(instance.Spec.Mode))
	}
	account, credential, ok := Account{}, Credential{}, false
	if held != "" {
		account, credential, ok = r.holding(context.Background(), instance, route.Model, held, false)
	}
	if !ok {
		var err error
		account, credential, err = r.choose(context.Background(), instance, route.Model, false)
		if err != nil {
			return Viewed{Route: route, Account: account, Credential: credential}, err
		}
	}
	viewed, err := r.routed(context.WithValue(context.Background(), viewing{}, true), instance, route, account, credential, nil, &episode{renewals: map[string]int{}})
	viewed.Keeper = nil
	return Viewed{Route: viewed, Account: account, Credential: credential}, err
}

// Frees returns when the first account the provider's choice allows frees up, while no account can take a request for the model now. false
// while an account can take it, or when nothing says when an account frees up
func (r *Registry) Frees(instance provider.Instance, model string) (time.Time, bool) {
	_, err := r.View(instance, model, "", nil)
	if unready, ok := errors.AsType[*Unready](err); ok && !unready.Frees.IsZero() {
		return unready.Frees, true
	}
	return time.Time{}, false
}

// Refuses a provider with a kind that no plugin registers
func unknown(instance provider.Instance) error {
	return fmt.Errorf("%s has the provider type %s, which no plugin supports.", instance.Label(), instance.Spec.Name)
}

// Returns the title that the Request format setting gives the API
func format(mode provider.APIMode) string {
	for _, option := range providerconfig.Modes() {
		if option.Value == string(mode) && option.Value != "" {
			return option.Title
		}
	}
	return strings.ReplaceAll(string(mode), "_", " ")
}

// Whether the account can take a request of the provider for the model now, and what stops it when something does. With renew, its
// credential is renewed when due, a limit is cleared once it lifted on time or early, when the registrant can tell, and a refusal for good
// of a credential the account no longer holds is cleared. Without renew, a limit holds until the time it was given. sole says whether the
// account has another to move to
func (r *Registry) usable(ctx context.Context, instance provider.Instance, account Account, model string, sole, renew bool) (Credential, bool,
	*blocked) {
	return r.takes(ctx, instance, account, model, func() bool { return sole }, renew)
}

// Whether the account can take the request as usable says, with sole asked only when a bench of the account needs it
func (r *Registry) takes(ctx context.Context, instance provider.Instance, account Account, model string, sole func() bool,
	renew bool) (Credential, bool, *blocked) {
	if renew {
		r.renewDue(ctx, account)
	}
	credential, ok := r.Credential(account)
	if !ok || !credential.held() {
		return credential, false, nil
	}
	usable, why := r.vet(ctx, instance, account, credential, model, sole, renew)
	return credential, usable, why
}

// Whether the account can take a request of the provider for the model now with the credential it holds, and what stops it when something
// does, as usable says. A model named holds the account back while that model is set aside on it; with no model named, any model set aside
// for a limit does, as a caller that names none may ask for it
func (r *Registry) vet(ctx context.Context, instance provider.Instance, account Account, credential Credential, model string, sole func() bool,
	renew bool) (bool, *blocked) {
	words := ""
	if account.Name == "" {
		words = Words(credential)
	}
	if away := r.bound(instance, account, credential); away != "" {
		return false, &blocked{account: account.Name, away: away, words: Words(credential)}
	}
	status := r.statusWith(account, credential)
	if status.State == Dead {
		mark := signature(credential)
		if status.Seen == mark {
			return false, &blocked{account: account.Name, status: status, code: status.Code, words: words}
		}
		// A new sign-in or key of the account is not held to the refusal of the credential it replaced. Its limits stay, as they are the
		// account's
		if renew {
			if err := r.saveWith(account, credential, func(status *Status) {
				if status.State == Dead && status.Seen != mark {
					status.clear()
				}
			}); err != nil {
				log.Warn().Str("account", account.Fields.Prefix()).Err(err).Msg("A refusal of an account's old sign-in could not be cleared")
			}
		}
		status.clear()
	}
	if model != "" {
		if cooldown, cooling := status.cooling(model); cooling {
			return false, &blocked{account: account.Name, status: status, until: cooldown.Until, code: cooldown.Code, cooled: true,
				kind: cooldown.Kind, words: words}
		}
	} else if cooldown, limited := status.limited(); limited {
		return false, &blocked{account: account.Name, status: status, until: cooldown.Until, code: cooldown.Code, cooled: true,
			kind: cooldown.Kind, words: words}
	}
	if status.State != Exhausted {
		return true, nil
	}
	if until := status.Until(sole()); !until.IsZero() {
		if time.Now().Before(until) && (!renew || !r.early(ctx, account)) {
			return false, &blocked{account: account.Name, status: status, until: until, code: status.Code, words: words}
		}
		if !renew {
			return true, nil
		}
		if err := r.saveWith(account, credential, func(status *Status) {
			if status.State == Exhausted {
				status.clear()
			}
		}); err != nil {
			log.Warn().Str("account", account.Fields.Prefix()).Err(err).Msg("An account's lifted limit could not be cleared")
		}
	}
	return true, nil
}

// Address the provider sends requests to that the account's credential may not go to, empty while it may. A credential that names its own
// address goes there. One from outside the accounts, a variable's or another program's sign-in, and a sign-in token an account keeps go
// only to an address of the provider's kind. An account borrowed from the default profile is lent only to a provider at its lender's
// origin, which Lender sees to
func (r *Registry) bound(instance provider.Instance, account Account, credential Credential) string {
	address := strings.TrimRight(strings.TrimSpace(instance.Spec.BaseURL), "/")
	if credential.BaseURL != "" || address == "" {
		return ""
	}
	outside := credential.Origin == Environment || credential.Origin == External || signedIn(account, credential)
	if !outside || r.owns(instance, address) {
		return ""
	}
	return address
}

// Whether the credential is a sign-in token the account keeps, rather than a key the user gave it: the value of a secret field its kind
// fills from a sign-in, or any credential of an account an extension signed in
func signedIn(account Account, credential Credential) bool {
	if account.Name == "" || credential.Origin != Saved {
		return false
	}
	if strings.TrimSpace(account.Fields.GetString(providerconfig.SignIn)) != "" {
		return true
	}
	key := strings.TrimSpace(credential.APIKey)
	return key != "" && slices.ContainsFunc(account.Provider.Spec.AccountFields(), func(field config.Setting) bool {
		return field.Secret && field.Internal && strings.TrimSpace(account.Fields.GetString(field.Key)) == key
	})
}

// Whether the address is one of the provider's kind: its own address or host, any address for a kind whose address is the user's to give,
// or the address the kind's own variable sets in the profile's environment
func (r *Registry) owns(instance provider.Instance, address string) bool {
	kind := r.registered(instance)
	if kind.BaseURLEnv != "" {
		if set, ok := instance.Settings.LookupEnv(kind.BaseURLEnv); ok && strings.TrimRight(strings.TrimSpace(set), "/") == address {
			return true
		}
	}
	return kind.Owns(address)
}

// The provider's kind as its plugin registers it, with the address the kind gives every provider of it rather than the one the provider's
// settings give
func (r *Registry) registered(instance provider.Instance) provider.Spec {
	if r.pool != nil && r.pool.providers != nil {
		if spec, ok := r.pool.providers.Spec(instance.Spec.Name); ok {
			return spec
		}
	}
	kind := instance.Spec
	kind.BaseURL = ""
	if cfg := instance.Settings.Config(); cfg != nil {
		if _, setting, ok := cfg.Setting(instance.Settings.Key(providerconfig.BaseURL)); ok {
			kind.BaseURL, _ = setting.Default.(string)
		}
	}
	return kind
}

// Builds the error that says why none of the provider's accounts can be used now, what stops it, what to do about it, and when the first
// frees up. In upstream's order: every account refused for good needs a new sign-in; otherwise an account out of credit makes it billing,
// one whose plan leaves out the model or whose credential may not go to the provider's address makes it setup, and the rest wait for the
// first limit to lift. With nothing stopped, the provider has no credential at all, which reason explains when given
func refusal(instance provider.Instance, model string, stopped []blocked, reason string) error {
	label := instance.Label()
	if len(stopped) == 0 {
		return unconnectedKind(instance, reason)
	}
	// The refusal that holds the account back, in words: the model's own for a model set aside, of which no message is kept
	why := func(b blocked) string {
		if b.cooled {
			return statusText(b.code)
		}
		return strings.TrimSuffix(cmp.Or(strings.TrimSpace(b.status.Message), statusText(b.status.Code)), ".")
	}
	scope := ""
	if model != "" {
		scope = " for " + model
	}
	var live, plans, aways []blocked
	for _, b := range stopped {
		switch {
		case b.away != "":
			aways = append(aways, b)
		case b.plan():
			plans = append(plans, b)
		case !b.dead():
			live = append(live, b)
		}
	}
	pinned := len(stopped) == 1 && instance.Pinned
	// The one credential that stopped is the one outside the accounts, a key in a variable or another program's sign-in, said in its words
	if len(stopped) == 1 && stopped[0].account == "" && stopped[0].away == "" && stopped[0].words != "" {
		return outsideRefusal(instance, model, stopped[0], scope, why)
	}
	if len(live) == 0 && len(plans) == 0 && len(aways) == 0 {
		if pinned {
			b := stopped[0]
			return &Unready{Text: fmt.Sprintf("The %s account %s can't sign in any more: %s. Connect it again.", label, b.account, why(b)),
				Short: b.account + " can't sign in any more. Connect it again.", Stop: StopSignIn}
		}
		return &Unready{Text: fmt.Sprintf("No %s account can be used because every sign-in was permanently refused. Connect one of them "+
			"again.", label), Short: "Every account's sign-in was refused. Connect an account again.", Stop: StopSignIn}
	}
	if i := slices.IndexFunc(live, blocked.billing); i >= 0 {
		b := live[i]
		refused := statusText(b.status.Code)
		if message := strings.TrimSuffix(strings.TrimSpace(b.status.Message), "."); message != "" {
			refused += ": " + message
		}
		if pinned {
			return &Unready{Text: fmt.Sprintf("The %s account %s is out of credit%s, as the last refusal says: %s. Add credit or update billing "+
				"with %s, then try again, or pick another account.", label, b.account, scope, refused, label),
				Short:   b.account + " is out of credit. Add credit, or pick another account to continue.",
				Instead: "Move on would switch to the next account automatically.", Of: providerconfig.OnExhausted, Stop: StopBilling}
		}
		return &Unready{Text: fmt.Sprintf("Every %s account is out of credit%s, as the last refusal says: %s. Add credit or update billing "+
			"with %s, then try again, or pick another provider in /providers.", label, scope, refused, label),
			Short: "Every account is out of credit. Add credit, or pick another provider.", Stop: StopBilling}
	}
	if len(live) == 0 && len(plans) > 0 {
		if pinned {
			b := plans[0]
			return &Unready{Text: fmt.Sprintf("The plan of the %s account %s doesn't include %s, as %s. Pick another model, or another account.",
				label, b.account, cmp.Or(model, "this model"), why(b)),
				Short: b.account + "'s plan doesn't include " + cmp.Or(model, "this model") + ". Pick another model.", Stop: StopUnset}
		}
		return &Unready{Text: fmt.Sprintf("The plan of no %s account includes %s. Pick another model, or add an account whose plan includes "+
			"it.", label, cmp.Or(model, "this model")), Short: "No account's plan includes " + cmp.Or(model, "this model") + ". Pick another model.",
			Stop: StopUnset}
	}
	if len(live) == 0 {
		b := aways[0]
		address := instance.Address.Put(b.away)
		what := b.words
		if b.account != "" {
			what = "the sign-in of the account " + b.account
		}
		return &Unready{Text: fmt.Sprintf("%s sends requests to %s, which is not an address of the provider, so icebath doesn't send %s "+
			"there. Add an account with an API key for that address in /providers, or set the address back.", label, address, what),
			Short: "Its sign-in doesn't go to " + address + ". Add an API key for that address.", Stop: StopUnset}
	}
	var next time.Time
	throttled, models := true, true
	for _, b := range live {
		if next.IsZero() || b.until.Before(next) {
			next = b.until
		}
		throttled = throttled && b.throttled()
		models = models && b.cooled
	}
	if !models {
		scope = ""
	}
	until := Resets(next)
	if pinned {
		b := live[0]
		return &Unready{Text: fmt.Sprintf("The %s account %s has reached its limit%s until %s: %s. Pick another account, or set When an "+
			"account runs out to Move on.", label, b.account, scope, until, why(b)),
			Short:   b.account + " reached its limit until " + until + ". Pick another account to continue.",
			Instead: "Move on would switch to the next account automatically.", Of: providerconfig.OnExhausted, Frees: next, Stop: StopWaiting,
			throttled: throttled}
	}
	return &Unready{Text: fmt.Sprintf("Every %s account is at its limit%s, and the first frees up at %s. Add another account, or clear "+
		"one account's limit.", label, scope, until), Short: "Every account reached its limit until " + until + ". Add another account.",
		Frees: next, Stop: StopWaiting, throttled: throttled}
}

// Why the credential outside the accounts can't take a request, when it is the one credential the provider may take: refused for good, out
// of credit, without the model in its plan, or at its limit until a time. scope names the model, and why gives the refusal that holds the
// credential back in words
func outsideRefusal(instance provider.Instance, model string, b blocked, scope string, why func(blocked) string) error {
	label, what := instance.Label(), b.words
	switch {
	case b.dead():
		return &Unready{Text: fmt.Sprintf("%s refused %s for good: %s. Set a new key or sign in again, or add an account in /providers.",
			label, what, why(b)), Short: "Its sign-in was refused for good. Set a new key, or add an account.", Stop: StopSignIn}
	case b.billing():
		refused := statusText(b.status.Code)
		if message := strings.TrimSuffix(strings.TrimSpace(b.status.Message), "."); message != "" {
			refused += ": " + message
		}
		return &Unready{Text: fmt.Sprintf("%s says %s is out of credit%s, as the last refusal says: %s. Add credit or update billing with %s, "+
			"then try again, or add an account in /providers.", label, what, scope, refused, label),
			Short: "Its key is out of credit. Add credit, or add an account.", Stop: StopBilling}
	case b.plan():
		return &Unready{Text: fmt.Sprintf("The plan behind %s doesn't include %s, as %s. Pick another model, or add an account whose plan "+
			"includes it.", what, cmp.Or(model, "this model"), why(b)), Short: "Its plan doesn't include " + cmp.Or(model, "this model") +
			". Pick another model.", Stop: StopUnset}
	}
	if !b.cooled {
		scope = ""
	}
	until := Resets(b.until)
	return &Unready{Text: fmt.Sprintf("%s has reached its limit%s with %s until %s: %s. Wait until then, or add an account in /providers.",
		label, scope, what, until, why(b)), Short: "Its key reached its limit until " + until + ". Add an account.", Frees: b.until,
		Stop: StopWaiting, throttled: b.throttled()}
}

// Why a key given with an address of the provider can't take a request: an account of the provider that carries it reached a limit, for
// the model or as a whole, that lifts at the time given, or the plan behind it leaves out the model
func keyLimited(instance provider.Instance, model string, until time.Time, plan bool) error {
	if plan {
		return &Unready{Text: fmt.Sprintf("The plan behind the key given for %s doesn't include %s, as the provider's last refusal of it says. "+
			"Pick another model, or use another key.", instance.Label(), model), Short: "Its plan doesn't include " + model +
			". Pick another model.", Stop: StopUnset}
	}
	scope := ""
	if model != "" {
		scope = " for " + model
	}
	at := Resets(until)
	return &Unready{Text: fmt.Sprintf("The key given for %s reached its limit%s until %s, as the provider's last refusal of it says. Wait "+
		"until then, or use another key.", instance.Label(), scope, at), Short: "Its key reached its limit until " + at + ". Use another key.",
		Frees: until, Stop: StopWaiting, throttled: true}
}

// Why a provider with no account and no credential outside its accounts can't take a request: reason when a registrant gave one,
// otherwise the sign-in its kind offers or the variable its kind reads a key from
func unconnectedKind(instance provider.Instance, reason string) error {
	label := instance.Label()
	added := label + " is not connected. Add an account."
	if reason != "" {
		return &Unready{Text: fmt.Sprintf("%s is not connected. %s", label, strs.Full(reason)), Short: added, Stop: StopUnset}
	}
	outside := Outside(instance)
	variable := ""
	for _, name := range instance.Spec.KeyEnvNames() {
		if !slices.Contains(instance.Spec.UserEnv, name) && !outside.Ignores(name) {
			variable = name
			break
		}
	}
	switch {
	case instance.Spec.SignIn && variable != "":
		return &Unready{Text: fmt.Sprintf("%s is not connected. Sign in to it in /providers, or set %s.", label, variable),
			Short: label + " is not signed in. Sign in to it.", Stop: StopUnset}
	case instance.Spec.SignIn:
		return &Unready{Text: fmt.Sprintf("%s is not connected. Sign in to it in /providers.", label),
			Short: label + " is not signed in. Sign in to it.", Stop: StopUnset}
	case variable != "":
		return &Unready{Text: fmt.Sprintf("%s is not connected. Set %s, or add an account with an API key in /providers.", label, variable),
			Short: added, Stop: StopUnset}
	}
	return &Unready{Text: fmt.Sprintf("%s is not connected. Add an account or an API key to it.", label), Short: added, Stop: StopUnset}
}

func statusText(code int) string {
	if code == 0 {
		return "the provider refused it"
	}
	return "the provider answered with HTTP status " + strconv.Itoa(code)
}

// Renews the account's credential when its registrant says it is about to expire, keeping a failure on the account
func (r *Registry) renewDue(ctx context.Context, account Account) {
	if !r.Due(account) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, renewWait)
	defer cancel()
	if err := r.Refresh(ctx, account, false); err != nil {
		log.Warn().Str("provider", account.Provider.ID).Str("account", account.Name).Err(err).Msg("A sign-in could not be renewed")
	}
}

// Whether the account's credential is about to expire and is renewed before it is used. The token of a key command is never due here, as
// its command runs again by itself once the token it keeps is within a minute of expiring
func (r *Registry) Due(account Account) bool {
	if commandLine(account) != "" {
		return false
	}
	for _, registrant := range r.root().registrants {
		if renewer, ok := registrant.(Renewer); ok && renewer.Due(account) {
			return true
		}
	}
	return false
}

// Renews the account's credential now: the token of its key command printed again, otherwise what its registrant renews
func (r *Registry) Renew(ctx context.Context, account Account) (bool, error) {
	if minter, ok := r.minter(account); ok {
		return minter.renew(ctx)
	}
	for _, registrant := range r.root().registrants {
		if renewer, ok := registrant.(Renewer); ok {
			if renewed, err := renewer.Renew(ctx, account); renewed || err != nil {
				return renewed, err
			}
		}
	}
	return false, nil
}

func (r *Registry) Stale(account Account, failure *provider.APIError) bool {
	for _, registrant := range r.root().registrants {
		if staler, ok := registrant.(Staler); ok && staler.Stale(account, failure) {
			return true
		}
	}
	return false
}

// Whether the account's limit lifted before its time, which only its registrant can tell
func (r *Registry) early(ctx context.Context, account Account) bool {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return r.Restored(ctx, account)
}

func (r *Registry) Restored(ctx context.Context, account Account) bool {
	status := r.Status(account)
	for _, registrant := range r.root().registrants {
		if restorer, ok := registrant.(Restorer); ok && restorer.Restored(ctx, account, status) {
			return true
		}
	}
	return false
}

// Error for an account with a credential that nothing renews
var ErrNotRenewable = errors.New("This account can't be renewed because it is an API key or a non-renewable sign-in.")

// Renews the account's credential when it is due, or now when forced, one renewal at a time across processes. What another process
// renewed meanwhile is taken instead of renewing again. A refusal that only signing in again fixes leaves the account dead
func (r *Registry) Refresh(ctx context.Context, account Account, force bool) error {
	return r.refresh(ctx, account, force, "", true)
}

// Refreshes the credential after the provider refused the key used. used is empty when no key was refused. Once the lock is held, the
// credential is read again from where it is kept. A key that differs from the key used, or from the key read before the lock, was renewed
// by another process or program meanwhile, so it is taken as it is rather than spending the refresh token again. Without mark, a renewal
// refused for good leaves the account as it was, for a read that must not change the account's state
func (r *Registry) refresh(ctx context.Context, account Account, force bool, used string, mark bool) error {
	release, err := r.pool.hold(ctx, account)
	if err != nil {
		return err
	}
	defer release()
	before, _ := r.Credential(account)
	if r.pool != nil && r.pool.config != nil {
		if err := r.pool.config.Load(); err != nil {
			return err
		}
	}
	after, _ := r.Credential(account)
	plain := func(key string) string {
		key, _ = ASCIIKey(strings.TrimSpace(key))
		return key
	}
	moved := after.APIKey != before.APIKey || used != "" && after.APIKey != "" && plain(after.APIKey) != plain(used)
	if !r.Due(account) && (!force || moved) {
		return nil
	}
	renewed, err := r.Renew(ctx, account)
	switch {
	case err != nil:
		if failure, ok := errors.AsType[*AuthError](err); ok && failure.Relogin && mark {
			// The refusal holds for the credential it was seen on, never for a new sign-in or key of the account, and what it says is kept
			// with every secret of the account masked
			seen, held := signature(after), secrets(account, after, used)
			if saved := r.saveWith(account, after, func(status *Status) {
				status.State, status.At, status.Verdict, status.Kind = Dead, time.Now(), provider.ReasonAuthPermanent, ""
				status.Reason, status.Message = Masked(cmp.Or(failure.Code, "invalid_grant"), held...), Masked(failure.Message, held...)
				status.Seen = seen
			}); saved != nil {
				return errors.Join(err, saved)
			}
		}
		return err
	case !renewed:
		return ErrNotRenewable
	}
	// A renewed sign-in clears the limit its old token ran into
	if status := r.statusWith(account, after); status.State == Dead || status.signInRefused() {
		return r.saveWith(account, after, func(status *Status) {
			if status.State == Dead || status.signInRefused() {
				status.clear()
			}
		})
	}
	return nil
}

// Lessons one run of requests learned from its refusals: whether a limit already got one more try, and how many renewals each account
// had
type episode struct {
	mu       sync.Mutex
	retried  bool
	renewals map[string]int
	// A refusal for credit that names the output tokens the credit covers went back to the caller once, for a lower output cap
	afforded bool
}

// Route returns a route for a request to the provider for the model, renewed when due, with a keeper that renews it or moves to the next
// account when the provider refuses it. A seat keeps the session on its account: the route goes out with the seat's account while the
// provider's choice allows it and it can take the request, otherwise with an account chosen again, which the seat keeps on the session's
// record. A nil seat means a request outside any session, which goes out with the account the choice gives now
func (r *Registry) Route(ctx context.Context, instance provider.Instance, model string, seat *Seat) (provider.Route, error) {
	route := r.base(instance, model)
	if !instance.Known {
		return route, unknown(instance)
	}
	if instance.Disabled {
		return route, &provider.Disabled{ID: instance.ID, Label: instance.Label()}
	}
	account, credential, err := r.seated(ctx, instance, route.Model, seat)
	if err != nil {
		return route, err
	}
	return r.routed(ctx, instance, route, account, credential, seat, &episode{renewals: map[string]int{}})
}

// Picks the account a request from the seat goes out with on the provider: the seat's account while it can take the request, otherwise an
// account chosen again and kept on the seat, under the provider's lock for choosing new seats. Accounts named in skip are left out. Under
// round robin every pick, a request outside any session's included, is kept as the account's last, so the next pick takes another
func (r *Registry) seated(ctx context.Context, instance provider.Instance, model string, seat *Seat, skip ...string) (Account, Credential, error) {
	if held, holds := seat.on(instance.ID); holds && !slices.Contains(skip, held) {
		if account, credential, ok := r.holding(ctx, instance, model, held, true); ok {
			return account, credential, nil
		}
	}
	owner := r.accountsOf(instance)
	if seat == nil && picking(owner) != providerconfig.RoundRobin {
		return r.choose(ctx, instance, model, true, skip...)
	}
	// The lock is the one of the provider whose accounts are picked, so profiles that borrow them pick in turn with the profile that keeps
	// them
	release, err := r.pool.choosing(ctx, owner)
	if err != nil {
		return Account{}, Credential{}, err
	}
	unlock := sync.OnceFunc(release)
	defer unlock()
	// The seat is chosen among the accounts that are ready in what is kept, so sessions choosing meanwhile never wait on a renewal. Only
	// when no account is ready does the choice look for renewals and for limits that lifted early
	account, credential, err := r.choose(ctx, instance, model, false, skip...)
	if err != nil {
		account, credential, err = r.choose(ctx, instance, model, true, skip...)
	}
	if err != nil {
		return account, credential, err
	}
	if err := seat.move(instance.ID, account.Name); err != nil {
		return account, credential, err
	}
	// When a session took the credential outside the accounts is not kept, as no turn among accounts reads it
	if account.Name != "" {
		if err := r.save(account, func(status *Status) { status.Used = time.Now() }); err != nil {
			log.Warn().Str("account", account.Fields.Prefix()).Err(err).Msg("When a session took an account could not be kept")
		}
	}
	unlock()
	// A credential about to expire is renewed once the seat is taken, outside the lock
	if r.Due(account) {
		r.renewDue(ctx, account)
		if renewed, ok := r.Credential(account); ok {
			credential = renewed
		}
	}
	return account, credential, nil
}

// base returns the provider's route before any credential. Its model is the requested model, otherwise the provider's default model from
// the models host: the default model setting, then the listing's default. The model is empty when neither source gives a model.
func (r *Registry) base(instance provider.Instance, model string) provider.Route {
	spec := instance.Spec
	model = strings.TrimSpace(model)
	if model == "" {
		model = instance.Model.Read
		if known, cfg := r.knower(), instance.Settings.Config(); known != nil && cfg != nil {
			model = known.DefaultModel(cfg, instance)
		}
	}
	return provider.Route{Provider: instance.ID, Spec: spec.Name, Model: model, BaseURL: spec.BaseURL, Address: instance.Address,
		Headers: spec.Headers, Mode: spec.Mode, Auth: spec.Auth, KeyHeader: spec.KeyHeader, Local: spec.Local, Resolved: &spec}
}

// Fills the route with the account's credential and a keeper for both
func (r *Registry) routed(ctx context.Context, instance provider.Instance, route provider.Route, account Account, credential Credential, seat *Seat,
	ep *episode) (provider.Route, error) {
	route.APIKey = plainKey(instance, account, credential.APIKey)
	route.BaseURL = cmp.Or(credential.BaseURL, route.BaseURL)
	// An address from the account's own settings is shown the way they write it. An address made from the provider's address keeps the
	// provider's written form
	if credential.BaseURL != "" && credential.Address.Read != "" {
		route.Address = credential.Address
	}
	route.Auth = cmp.Or(credential.Auth, route.Auth)
	route.Account = account.Name
	route.Sign = credential.Sign
	route.Region = credential.Region
	route.Endpoint = credential.Endpoint
	route.Project = credential.Project
	// Who the credential signs in as: its own word, otherwise the principal its account's sign-in stated when it was kept
	route.Identity = cmp.Or(credential.Identity, strings.TrimSpace(account.Fields.GetString(providerconfig.Identity)))
	if len(credential.Headers) > 0 {
		headers := map[string]string{}
		for name, value := range route.Headers {
			headers[name] = value
		}
		for name, value := range credential.Headers {
			headers[name] = value
		}
		route.Headers = headers
	}
	if credential.Token != nil {
		route.Token = plainToken(instance, account, r.minting(instance, account, credential.Token))
		// A request about to go out takes its first key now, so every reader of the key has one. A view starts no command
		if ctx.Value(viewing{}) == nil {
			key, err := route.Token(ctx)
			if err != nil {
				return route, err
			}
			route.APIKey = key
		}
	}
	base := route
	if instance.Spec.Route != nil {
		route = instance.Spec.Route(route, instance.Settings)
	}
	if mode := r.mode(ctx, instance, route); mode != route.Mode {
		if instance.Spec.Route != nil {
			base.Mode = mode
			route = instance.Spec.Route(base, instance.Settings)
		} else {
			route.Mode = mode
		}
	}
	if route.BaseURL == "" {
		return route, fmt.Errorf("%s needs a server address.", instance.Label())
	}
	// The provider adds headers to every request on the route from its kind's variables and its own Headers, over the kind's headers and
	// under the credential headers. A header that can't be sent refuses the route in words
	spec := instance.Spec
	if route.Resolved != nil {
		spec = *route.Resolved
	}
	additions, err := spec.AdditionalForAuth(instance.Settings, route.BaseURL, route.Auth, credential.held(), credential.Sign != nil)
	if err != nil {
		return route, err
	}
	if added := additions.Header(); len(added) > 0 {
		headers := map[string]string{}
		put := func(name, value string) {
			for prior := range headers {
				if strings.EqualFold(prior, name) {
					delete(headers, prior)
				}
			}
			headers[name] = value
		}
		for name, value := range route.Headers {
			put(name, value)
		}
		for name, value := range added {
			put(name, value)
		}
		for name, value := range credential.Headers {
			put(name, value)
		}
		route.Headers = headers
	}
	if credential.held() {
		model, used := route.Model, route.APIKey
		route.Keeper = &provider.Keeper{
			Lifted: func() {
				r.lift(instance, account, credential, used)
			},
			Recover: func(ctx context.Context, failure *provider.APIError) (provider.Route, bool) {
				return r.recover(ctx, instance, model, account, credential, used, seat, ep, failure)
			},
			Replace: func(ctx context.Context) (string, bool) {
				return r.replace(ctx, account, used)
			},
		}
	}
	return route, nil
}

// The key a route of the account carries: the credential's key without the characters that are not plain text, which a key copied with a
// stray letter holds and no provider takes, said in the log once for the route
func plainKey(instance provider.Instance, account Account, key string) string {
	plain, changed := ASCIIKey(key)
	if changed {
		log.Warn().Str("provider", instance.ID).Str("account", account.Name).
			Msg("The API key held characters that are not plain text, likely from a copy and paste, so they were left out")
	}
	return plain
}

// The keys a key command prints for the account's route, each without the characters that are not plain text, said in the log once for
// the route
func plainToken(instance provider.Instance, account Account, token func(ctx context.Context) (string, error)) func(ctx context.Context) (string,
	error) {
	var told sync.Once
	return func(ctx context.Context) (string, error) {
		key, err := token(ctx)
		plain, changed := ASCIIKey(key)
		if changed {
			told.Do(func() {
				log.Warn().Str("provider", instance.ID).Str("account", account.Name).
					Msg("The key the account's command printed held characters that are not plain text, so they were left out")
			})
		}
		return plain, err
	}
}

// The key of a credential minted as requests go out, refused while the profile of the session runs elsewhere when the account is another
// profile's, whose own refusal its command already asks
func (r *Registry) minting(instance provider.Instance, account Account, token func(ctx context.Context) (string, error)) func(ctx context.Context) (string,
	error) {
	session := instance.Settings.Profile()
	if session == "" || session == account.Fields.Profile() {
		return token
	}
	label := account.Provider.Label()
	return func(ctx context.Context) (string, error) {
		if reason := r.pool.away(session); reason != "" {
			return "", &command.Error{Provider: label, Text: "The key command of " + label + " was not run. " + strs.Full(reason)}
		}
		return token(ctx)
	}
}

// A replacement for the key a provider just refused on a route, for a read such as account usage that must not change the account's
// state: the account's current key when another process renewed it since, otherwise a forced renewal of an account whose registrant renews
// it, or its key command printed again. Never marks the account dead or limited, and never moves to another account. false when nothing
// better exists
func (r *Registry) Replace(ctx context.Context, instance provider.Instance, route provider.Route) (string, bool) {
	return r.replace(ctx, r.Carried(instance, route), route.APIKey)
}

// The account's key in place of the key used, renewed without marking the account when nothing renewed it since
func (r *Registry) replace(ctx context.Context, account Account, used string) (string, bool) {
	if err := r.refresh(ctx, account, true, used, false); err != nil {
		if !errors.Is(err, ErrNotRenewable) {
			log.Warn().Str("provider", account.Provider.ID).Str("account", account.Name).Err(err).Msg("A refused key could not be replaced")
		}
		return "", false
	}
	credential, ok := r.Credential(account)
	if !ok {
		return "", false
	}
	key := credential.APIKey
	if credential.Token != nil {
		token, err := credential.Token(ctx)
		if err != nil {
			log.Warn().Str("provider", account.Provider.ID).Str("account", account.Name).Err(err).Msg("A refused key could not be replaced")
			return "", false
		}
		key = token
	}
	key, _ = ASCIIKey(strings.TrimSpace(key))
	refused, _ := ASCIIKey(strings.TrimSpace(used))
	return key, key != "" && key != refused
}

// Direct returns the route of a shortcut that names its own address: the provider's kind and settings at the address given, with the key
// given, otherwise with the provider's own credential when that credential's address shares the shortcut's origin, otherwise with no
// credential. With request, a credential due is renewed and a key command runs, as for a request about to go out, and the provider's
// keeper recovers a refused request on another account of the provider that shares the origin. Without request it is read as kept, as a
// view is
func (r *Registry) Direct(ctx context.Context, instance provider.Instance, model, address, key string, request bool) (provider.Route, error) {
	route := r.base(instance, model)
	if !instance.Known {
		return route, unknown(instance)
	}
	if instance.Disabled {
		return route, &provider.Disabled{ID: instance.ID, Label: instance.Label()}
	}
	written := strings.TrimRight(strings.TrimSpace(address), "/")
	read := written
	if cfg := instance.Settings.Config(); cfg != nil {
		if expanded, ok := cfg.Expanded(written).(string); ok {
			read = strings.TrimRight(strings.TrimSpace(expanded), "/")
		}
	}
	if read == "" {
		return route, fmt.Errorf("%s needs a server address.", instance.Label())
	}
	at := provider.Written{As: written, Read: read, Set: true}
	reading := ctx
	if !request {
		reading = context.WithValue(context.Background(), viewing{}, true)
	}
	account, credential := Outside(instance), Credential{}
	if key = strings.TrimSpace(key); key != "" {
		// A key an account of the provider also carries is held to the limits the pool keeps for it at the provider's own origin
		if request && httpx.SameBaseOrigin(instance.Spec.BaseURL, read) {
			if until, plan, held := r.held(instance, key, route.Model); held {
				return route, keyLimited(instance, route.Model, until, plan)
			}
		}
		credential = Credential{APIKey: key, Auth: provider.AuthAPIKey, Origin: Saved}
		redact.Got(instance.Settings.Profile(), key)
	} else {
		var err error
		if request {
			account, credential, err = r.seated(ctx, instance, route.Model, nil)
		} else {
			account, credential, err = r.choose(reading, instance, route.Model, false)
		}
		// The provider's credential goes only to the origin it is kept for
		if err != nil || !credential.held() || !httpx.SameBaseOrigin(cmp.Or(credential.BaseURL, instance.Spec.BaseURL), read) {
			account, credential = Outside(instance), Credential{}
		}
	}
	credential.BaseURL, credential.Address = read, at
	direct, err := r.routed(reading, instance, route, account, credential, nil, &episode{renewals: map[string]int{}})
	if key != "" || !request {
		direct.Keeper = nil
	}
	return addressed(direct, read, at), err
}

// The route sent to the address given, and so is every route its keeper recovers to while that route's own address shares the origin
func addressed(route provider.Route, read string, at provider.Written) provider.Route {
	route.BaseURL, route.Address = read, at
	if route.Keeper == nil {
		return route
	}
	kept := *route.Keeper
	again := kept.Recover
	kept.Recover = func(ctx context.Context, failure *provider.APIError) (provider.Route, bool) {
		next, ok := again(ctx, failure)
		if !ok || !httpx.SameBaseOrigin(next.BaseURL, read) {
			return provider.Route{}, false
		}
		return addressed(next, read, at), true
	}
	route.Keeper = &kept
	return route
}

// viewing marks a context where a route is read for a view, which fetches nothing to decide the route.
type viewing struct{}

// Mode returns the API that a request for the route's model uses on the provider. It follows the same rules a new route follows, for a
// caller that changes the model on an existing route.
func (r *Registry) Mode(ctx context.Context, instance provider.Instance, route provider.Route) provider.APIMode {
	route.Mode = instance.Spec.Mode
	return r.mode(ctx, instance, route)
}

// mode returns the API that a request for the route's model uses. A provider that is a program uses the Agent Client Protocol regardless
// of its settings. In other cases the API in the provider's settings applies while the model's facts list it or list zero APIs, then the
// first API in the model's listing, then the kind's API. A route read for a view fetches nothing, so it does not read the model's APIs.
func (r *Registry) mode(ctx context.Context, instance provider.Instance, route provider.Route) provider.APIMode {
	if instance.Spec.Mode == provider.ModeACP {
		return provider.ModeACP
	}
	var configured provider.APIMode
	if written := instance.Settings.GetString(providerconfig.APIMode); provider.KnownMode(written) {
		configured = provider.APIMode(written)
	}
	var facts provider.Facts
	if known, cfg := r.knower(), instance.Settings.Config(); ctx.Value(viewing{}) == nil && known != nil && cfg != nil && route.Model != "" {
		facts = known.Facts(ctx, cfg, route)
	}
	return facts.API(configured, route.Mode)
}

// Finds a route to send a refused request again, by the verdict of the refusal and never by its words: the account's credential renewed
// after an auth refusal or a stale credential, otherwise the next account after a limit, a spent account or a plan that leaves the model
// out, and the seat moves to that account. credential is the one the refused request went out with, and used its key. false when nothing
// would do better
func (r *Registry) recover(ctx context.Context, instance provider.Instance, model string, account Account, credential Credential, used string,
	seat *Seat, ep *episode, failure *provider.APIError) (provider.Route, bool) {
	ep.mu.Lock()
	defer ep.mu.Unlock()
	reason := verdictOf(failure)
	// A plugin's or a hook's classification decides whether the account is moved past
	if failure.Rotate != nil {
		if !*failure.Rotate {
			return provider.Route{}, false
		}
		skip := r.exhaust(instance, account, credential, used, failure, reason, false)
		return r.next(ctx, instance, model, account, skip, seat, ep)
	}
	switch {
	case reason == provider.ReasonEntitlement || r.excludes(account, failure):
		// The account's plan leaves out the model, which no renewal brings back: the model alone is set aside on it, or the whole account
		// when the request named no model
		log.Info().Str("provider", instance.ID).Int("status", failure.StatusCode).Msg("An account's plan doesn't include the model")
		if model == "" {
			skip := r.exhaust(instance, account, credential, used, failure, reason, false)
			return r.next(ctx, instance, model, account, skip, seat, ep)
		}
		skip := r.cool(instance, account, credential, used, model, failure, provider.ReasonEntitlement)
		return r.next(ctx, instance, model, account, skip, seat, ep)
	case reason == provider.ReasonAuth || reason == provider.ReasonAuthPermanent:
		// The account's registrant knows the refusal as its subscription lacking what the request asked for, which no renewal fixes
		if r.unsubscribed(account, failure) {
			log.Info().Str("provider", instance.ID).Int("status", failure.StatusCode).
				Msg("An account's subscription lacks what the request asked for, so it is set aside without renewing its sign-in")
			skip := r.exhaust(instance, account, credential, used, failure, reason, false)
			return r.next(ctx, instance, model, account, skip, seat, ep)
		}
		route, ok, renewErr := r.renewed(ctx, instance, model, account, used, seat, ep)
		if ok {
			return route, true
		}
		if kept := r.statusWith(account, credential); deadFor(kept, credential) {
			r.benched(instance, account, kept)
			return r.next(ctx, instance, model, account, []string{account.Name}, seat, ep)
		}
		// The refusal is for good when the renewal says only signing in again fixes it, or when a 401 names a reason that says the
		// credential is gone. Any other refusal, a 401 that names no reason on a key nothing renews included, benches the account until
		// its bench ends
		var authErr *AuthError
		relogin := errors.As(renewErr, &authErr) && authErr.Relogin
		if errors.Is(renewErr, errRenewalsExhausted) && !relogin {
			// Once the run's renewals ran out, the refusal's reason names the token just renewed, not the sign-in, so it is not read
			skip := r.benchKey(instance, account, credential, used, failure, reason, false)
			return r.next(ctx, instance, model, account, skip, seat, ep)
		}
		skip := r.exhaust(instance, account, credential, used, failure, reason, relogin)
		return r.next(ctx, instance, model, account, skip, seat, ep)
	case reason == provider.ReasonBilling:
		// A refusal for credit that names the output tokens the credit covers is mended by a lower output cap, which the caller asks once,
		// so the account is not benched for it the first time in the episode
		if _, ok := Affordable(failure.Message); ok && !ep.afforded {
			ep.afforded = true
			return provider.Route{}, false
		}
		skip := r.exhaust(instance, account, credential, used, failure, reason, false)
		return r.next(ctx, instance, model, account, skip, seat, ep)
	case reason == provider.ReasonRateLimit:
		// A credential already benched moves on at once. Otherwise the first rate limit tries the account once more, unless the refusal
		// says the allowance is spent, names a plan window, or lifts later than a request waits in place while another account is idle
		if r.statusWith(account, credential).State != Exhausted && !ep.retried && !r.rotatesFirst(instance, account, used, model, failure) {
			ep.retried = true
			return provider.Route{}, false
		}
		// A kind whose limits are each model's own sets that model aside on the account, which keeps serving its other models, unless a
		// plan window of the whole account refused it
		if instance.Spec.ModelLimits && model != "" && (failure.StatusCode == 429 || failure.StatusCode == 0) &&
			!slices.Contains(AccountWindows, strings.ToLower(strings.TrimSpace(failure.Window))) {
			skip := r.cool(instance, account, credential, used, model, failure, reason)
			return r.next(ctx, instance, model, account, skip, seat, ep)
		}
		skip := r.exhaust(instance, account, credential, used, failure, reason, false)
		return r.next(ctx, instance, model, account, skip, seat, ep)
	case r.Stale(account, failure):
		route, ok, _ := r.renewed(ctx, instance, model, account, used, seat, ep)
		return route, ok
	}
	// Every other refusal is no fault of the credential: a limit of an aggregator's upstream, a firewall, a region, a policy or a guardrail,
	// a workspace setting, a relayed connection failure. Nothing is benched, and the failure is left to the caller
	return provider.Route{}, false
}

// The account's route with its credential renewed, at most twice in a run of refusals
func (r *Registry) renewed(ctx context.Context, instance provider.Instance, model string, account Account, used string, seat *Seat,
	ep *episode) (provider.Route, bool, error) {
	if ep.renewals[account.Name] >= maxRenewals {
		log.Warn().Str("provider", instance.ID).Str("account", account.Name).
			Msg("A sign-in is still refused after renewing it, so the failure is left to the fallbacks")
		return provider.Route{}, false, errRenewalsExhausted
	}
	ep.renewals[account.Name]++
	if err := r.refresh(ctx, account, true, used, true); err != nil {
		if !errors.Is(err, ErrNotRenewable) {
			log.Warn().Str("provider", instance.ID).Str("account", account.Name).Err(err).Msg("A refused sign-in could not be renewed")
		}
		return provider.Route{}, false, err
	}
	credential, ok := r.Credential(account)
	if !ok {
		return provider.Route{}, false, nil
	}
	route, err := r.routed(ctx, instance, r.base(instance, model), account, credential, seat, ep)
	return route, err == nil, err
}

// Route with the next account the provider may take for the model, leaving out the one that failed and those named in skip, the accounts
// benched with it. The seat moves to it
func (r *Registry) next(ctx context.Context, instance provider.Instance, model string, failed Account, skip []string, seat *Seat,
	ep *episode) (provider.Route, bool) {
	account, credential, err := r.seated(ctx, instance, model, seat, append([]string{failed.Name}, skip...)...)
	if err != nil || account.Name == failed.Name || slices.Contains(skip, account.Name) {
		return provider.Route{}, false
	}
	log.Info().Str("provider", instance.ID).Str("from", failed.Name).Str("to", account.Name).Msg("Moved on to the next account")
	route, err := r.routed(ctx, instance, r.base(instance, model), account, credential, seat, ep)
	return route, err == nil
}

// Benches the account after a refusal, and every account of the provider that carries the same key: dead when the refusal is for good,
// held to the credential it was seen on, otherwise exhausted until its limit lifts, for as long as the kind of the bench says when the
// refusal states no end. What the refusal says is kept with every secret of the account masked. A key its command prints is never refused
// for good, as the command prints another, and a credential refused for good stays so. The names of the accounts benched
func (r *Registry) exhaust(instance provider.Instance, account Account, credential Credential, used string, failure *provider.APIError,
	reason provider.Reason, forceDead bool) []string {
	dead := forceDead || (Status{Code: failure.StatusCode, Verdict: reason}).signInRefused() && terminal[reasonOf(failure)]
	return r.benchKey(instance, account, credential, used, failure, reason, dead)
}

// Benches the account and every account of the provider that carries the same key as exhaust does, refused for good when dead says so
// and the account's key is not one a command prints. The names of the accounts benched
func (r *Registry) benchKey(instance provider.Instance, account Account, credential Credential, used string, failure *provider.APIError,
	reason provider.Reason, dead bool) []string {
	code := reasonOf(failure)
	names := []string{account.Name}
	r.benchOne(instance, account, credential, used, failure, reason, code, dead)
	for _, twin := range r.twins(instance, account, used) {
		r.benchOne(instance, twin.account, twin.credential, used, failure, reason, code, dead)
		names = append(names, twin.account.Name)
	}
	return names
}

// Benches one account that holds the credential as exhaust does, and tells the hooks
func (r *Registry) benchOne(instance provider.Instance, account Account, credential Credential, used string, failure *provider.APIError,
	reason provider.Reason, code string, dead bool) {
	dead = dead && commandLine(account) == ""
	held, seen := secrets(account, credential, used), signature(credential)
	var kept Status
	err := r.saveWith(account, credential, func(status *Status) {
		now, refused := time.Now(), deadFor(*status, credential)
		status.State, status.At, status.Code = Exhausted, now, failure.StatusCode
		status.Reason, status.Message = Masked(code, held...), Masked(failure.Message, held...)
		status.Resets, status.Seen = status.bench(failure.StatusCode, failure, reason, resets(failure, time.Time{}), now), ""
		if dead || refused {
			status.State, status.Seen = Dead, seen
		}
		kept = *status
	})
	if kept.State == Dead {
		log.Warn().Str("provider", instance.ID).Str("account", account.Name).Str("reason", kept.Reason).
			Msg("An account's sign-in was refused for good, so it is not used until it is signed in again")
	} else {
		log.Info().Str("provider", instance.ID).Str("account", account.Name).Int("status", failure.StatusCode).Str("kind", kept.Kind).
			Msg("An account reached its limit, so the next one is tried")
	}
	if err != nil {
		log.Warn().Str("account", account.Fields.Prefix()).Err(err).Msg("An account's limit could not be kept")
	}
	r.benched(instance, account, kept)
}

// Takes the hooks host. Its hooks hear when an account is benched because it reached a limit or its sign-in was refused
func (c *Credentials) Hooking(host *hooks.Hooks) {
	c.pool.told = host
}

// Tells the hooks in the account's profile, in the background, that the account was benched: the provider, the account, when it is tried
// again, why, and the provider's other accounts that are ready to step in
func (r *Registry) benched(instance provider.Instance, account Account, status Status) {
	p := r.pool
	if p == nil || p.told == nil || p.config == nil || account.Fields.Profile() == "" {
		return
	}
	cfg := p.config.In(account.Fields.Profile())
	if !p.told.Has(cfg, hooks.AccountExhausted) {
		return
	}
	// The hooks are those of the profile that keeps the account, told of its provider there: the default profile's for a borrowed one
	owner := instance
	if account.Name != "" && account.Provider.ID != "" {
		owner = account.Provider
	}
	event := hooks.Benched{Provider: owner.ID, Account: hooks.Account{ID: account.Name, Name: owner.AccountTitle(account.Name)},
		Reason: cmp.Or(status.Reason, string(status.Verdict)), Ready: []hooks.Account{}}
	sole := r.soleOnce(owner)
	if status.State == Exhausted {
		if until := status.Until(sole()); !until.IsZero() {
			at := until.Unix()
			event.Resets = &at
		}
	}
	for _, name := range owner.Accounts {
		other := Of(owner, name)
		kept := r.Status(other)
		if name != account.Name && !r.dead(other, kept) && (kept.State != Exhausted || time.Now().After(kept.Until(sole()))) {
			event.Ready = append(event.Ready, hooks.Account{ID: name, Name: owner.AccountTitle(name)})
		}
	}
	// The hooks are told in the background, for as long as the credentials live: Close ends them and waits for them
	p.mu.Lock()
	live := p.life.Err() == nil
	if live {
		p.fires.Add(1)
	}
	p.mu.Unlock()
	if !live {
		return
	}
	go func() {
		defer p.fires.Done()
		p.told.Fire(p.life, cfg, event)
	}()
}
