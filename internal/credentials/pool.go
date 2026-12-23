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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials/command"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Persisted account credential states.
const (
	// Waiting out a rate limit or cooldown.
	Exhausted = "exhausted"
	// Permanently refused until re-authenticated.
	Dead = "dead"
)

// Default cooldown durations and renewal retry bounds when the provider omits Retry-After.
const (
	ttlAuth    = 5 * time.Minute
	ttlLimit   = time.Hour
	ttlDefault = time.Hour
	// Shortened cooldown when no alternate account is available.
	ttlSole = time.Minute
	// Maximum renewal attempts during one recovery episode before returning the error.
	maxRenewals = 2
	// Maximum time to wait for another process renewing the same account.
	renewWait = 25 * time.Second
)

// terminal lists error codes indicating permanent credential revocation or invalidity.
var terminal = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"token_invalidated": true, "token_revoked": true, "invalid_token": true, "invalid_grant": true,
		"unauthorized_client": true, "refresh_token_reused": true, "invalid_api_key": true, "account_deactivated": true}
})

// errRenewalsExhausted is returned when maxRenewals attempts fail to resolve an auth error.
var errRenewalsExhausted = errors.New("account renewals exhausted")

// Renewer is implemented by registrants with expiring, refreshable credentials.
type Renewer interface {
	// Due reports whether the account's credential should be refreshed before use.
	Due(account Account) bool
	// Renew refreshes and persists the credential, returning false if non-renewable.
	Renew(ctx context.Context, account Account) (bool, error)
}

// Staler identifies errors besides HTTP 401 that refreshing the credential can resolve.
type Staler interface {
	Stale(account Account, failure *provider.APIError) bool
}

// Subscriber identifies auth errors caused by missing subscription permissions rather than stale tokens.
type Subscriber interface {
	Lacks(account Account, failure *provider.APIError) bool
}

// unsubscribed reports whether any registrant classifies failure as a subscription/permission error.
func (r *Registry) unsubscribed(account Account, failure *provider.APIError) bool {
	for _, registrant := range r.root().registrants {
		if subscriber, ok := registrant.(Subscriber); ok && subscriber.Lacks(account, failure) {
			return true
		}
	}
	return false
}

// Planned identifies errors where the account's plan excludes the requested model.
type Planned interface {
	Excludes(account Account, failure *provider.APIError) bool
}

// excludes reports whether any registrant classifies failure as a plan-excluded model error.
func (r *Registry) excludes(account Account, failure *provider.APIError) bool {
	for _, registrant := range r.root().registrants {
		if planned, ok := registrant.(Planned); ok && planned.Excludes(account, failure) {
			return true
		}
	}
	return false
}

// Restorer detects when an exhausted account's limit has reset early.
type Restorer interface {
	Restored(ctx context.Context, account Account, status Status) bool
}

// Explainer provides a custom reason explaining why an account has no credential.
type Explainer interface {
	Why(account Account) (string, bool)
}

// Why returns the first registrant-provided explanation for a missing credential.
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

// why returns the registrant explanation for a missing credential, or "" if none applies.
func (r *Registry) why(account Account) string {
	reason, _ := r.Why(account)
	return reason
}

// pool stores shared runtime state across all registries on a host.
type pool struct {
	config   *config.Config
	mu       sync.Mutex
	renewing map[string]*sync.Mutex
	// Per-provider selection lock acquired while assigning a new session seat.
	picking map[string]chan struct{}
	count   Sessions
	ledgers ledgers
	pending pendingCache
	told    *hooks.Hooks
	// Model metadata provider used for default models and API mode selection.
	known provider.Knower
	// Cross-profile provider registry used to borrow default-profile accounts, nil before Lend.
	providers *provider.Registry
	// Logs once when external program sign-ins are disabled by configuration.
	unadopted sync.Once
	// Cached key-command token sources keyed by account key.
	commands map[string]*minted
	// Returns a reason string when a profile runs remotely, blocking local key commands.
	elsewhere func(profile string) string
	// Context and wait group for background exhaustion hook dispatches, canceled in Close.
	life  context.Context
	end   context.CancelFunc
	fires sync.WaitGroup
}

func newPool() *pool {
	life, end := context.WithCancel(context.Background())
	return &pool{renewing: map[string]*sync.Mutex{}, picking: map[string]chan struct{}{}, commands: map[string]*minted{}, life: life, end: end}
}

// away returns the remote-execution reason blocking key commands for profile, or "".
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

// key returns a unique host-wide identifier for account scoped by profile.
func key(account Account) string {
	if account.Name == "" {
		return account.Fields.Profile() + ":" + account.Provider.Settings.Prefix() + "#" + account.Spec()
	}
	return account.Fields.Profile() + ":" + account.Fields.Prefix()
}

// hold acquires an in-process and cross-process lock for renewing account.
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
	// Place the lock file inside the profile directory alongside account state.
	sum := sha256.Sum256([]byte(k))
	profile := account.Fields.Profile()
	if profile == "" {
		local.Unlock()
		return nil, errors.New("Account does not belong to a profile, so its sign-in cannot be renewed.")
	}
	folder := p.config.ProfileDir(profile)
	unlock, err := fsx.Lock(ctx, filepath.Join(folder, "locks", "credentials", hex.EncodeToString(sum[:8])+".lock"), renewWait)
	if err != nil {
		local.Unlock()
		return nil, err
	}
	return func() { unlock(); local.Unlock() }, nil
}

// Until returns when an exhausted account becomes eligible for retry, or zero if not exhausted.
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

// Account status strings returned by State.
const (
	Ready       = "ready"
	AtLimit     = "limited"
	NeedsSignIn = "needs_sign_in"
	Gone        = "dead"
	Unavailable = "unavailable"
)

// State returns the account's current status label and cooldown expiration time.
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
	if cooldown, ok := status.limited(); ok {
		until := cooldown.Until
		if !cooldown.Resets.IsZero() {
			until = cooldown.Resets
		}
		return AtLimit, until
	}
	return Ready, time.Time{}
}

// signature returns a fingerprint identifying the credential for tracking permanent refusals.
func signature(credential Credential) string {
	return Fingerprint(credential.APIKey + "\x00" + credential.Identity)
}

// dead reports whether status marks the account's current credential as permanently refused.
func (r *Registry) dead(account Account, status Status) bool {
	if status.State != Dead {
		return false
	}
	credential, ok := r.Credential(account)
	return !ok || !credential.held() || deadFor(status, credential)
}

// deadFor reports whether status marks credential as permanently refused.
func deadFor(status Status, credential Credential) bool {
	return status.State == Dead && status.Seen == signature(credential)
}

// sole reports whether instance has at most one usable non-dead credential.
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

// Rotates reports whether instance has another usable credential to rotate to when one hits a limit.
func (r *Registry) Rotates(instance provider.Instance) bool {
	if r.sole(instance) {
		return false
	}
	_, _, err := r.choose(context.Background(), instance, "", false)
	return err == nil
}

// candidates returns eligible accounts for instance in configured priority order.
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

// every returns all accounts and outside credentials associated with instance, including borrowed accounts.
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

// keyOf returns the normalized API key or last minted key-command token for account.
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

// identity returns a deduplication key for account's credential based on its API key or account key.
func (r *Registry) identity(account Account, credential Credential) string {
	if carried := r.keyOf(account, credential); carried != "" {
		return "key\x00" + carried
	}
	return "account\x00" + key(account)
}

// twin pairs a sibling account with its resolved credential.
type twin struct {
	account    Account
	credential Credential
}

// twins returns other accounts of instance sharing the same API key, which share rate limits and refusals.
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

// accountsOf returns the lender provider when instance borrows default-profile accounts, or instance itself.
func (r *Registry) accountsOf(instance provider.Instance) provider.Instance {
	if len(instance.Accounts) > 0 {
		return instance
	}
	if lender, ok := r.Lender(instance); ok && len(lender.Accounts) > 0 {
		return lender
	}
	return instance
}

// picking returns the configured account selection strategy (round-robin, random, or ordered).
func picking(instance provider.Instance) string {
	switch choice := instance.Settings.GetString(providerconfig.Account); choice {
	case providerconfig.RoundRobin, providerconfig.Random:
		return choice
	}
	return ""
}

// turns reports whether new sessions balance across accounts by session count or round-robin order.
func turns(instance provider.Instance) bool {
	return instance.Rotate || picking(instance) == providerconfig.RoundRobin
}

// rows partitions instance accounts into primary and fallback slices and reports which slice uses session balancing.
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

// blocked describes why an account cannot currently handle a request.
type blocked struct {
	account string
	status  Status
	until   time.Time
	// Provider-reported reset time for a model cooldown, or zero if unspecified.
	resets time.Time
	// HTTP status code of the refusal or model cooldown.
	code int
	// True when only the requested model is in cooldown rather than the whole account.
	cooled  bool
	kind    string
	message string
	// Configured BaseURL disallowed for this credential, or empty if blocked by refusal.
	away string
	// Description of an outside credential when blocked by URL restriction or refusal.
	words string
}

// dead reports whether the account is permanently refused.
func (b blocked) dead() bool {
	return b.until.IsZero() && b.away == ""
}

// plan reports whether the account is blocked because its plan excludes the model.
func (b blocked) plan() bool {
	return b.cooled && b.kind == CooldownEntitlement
}

// throttled reports whether the block is due to a rate limit rather than another failure.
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

// billing reports whether the account is blocked due to exhausted credit or spend limits.
func (b blocked) billing() bool {
	return !b.cooled && b.status.State == Exhausted &&
		(b.status.Code == 402 || b.status.Verdict == provider.ReasonBilling && !b.status.Unverified)
}

// choose selects an eligible account and credential for instance and model, excluding skip.
// When renew is true, due credentials are refreshed and early-reset checks run; otherwise state is read-only.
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
			// Outside credentials are subject to the same cooldown and refusal tracking as named accounts.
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
		// Never lend the default profile's own outside credential.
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

// named filters accounts to exclude the outside credential entry.
func named(accounts []Account) []Account {
	return slices.DeleteFunc(slices.Clone(accounts), func(account Account) bool { return account.Name == "" })
}

// fewest selects the usable account with the fewest active sessions, breaking ties by oldest Used timestamp.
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
	// Outside credentials do not track Used timestamps.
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

// oldest selects the named account used longest ago (or unused first).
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

// pickAny selects a random named account from usable.
func pickAny(usable []Account) Account {
	accounts := named(usable)
	if len(accounts) == 0 {
		return usable[0]
	}
	return accounts[rand.IntN(len(accounts))]
}

// holding returns the pinned seat account if it is still allowed and usable for model.
func (r *Registry) holding(ctx context.Context, instance provider.Instance, model, held string, renew bool) (Account, Credential, bool) {
	owner := r.accountsOf(instance)
	// Providers without named accounts always use the outside credential without re-selection.
	if len(owner.Accounts) == 0 {
		if held != "" {
			return Account{}, Credential{}, false
		}
		account := Outside(instance)
		if instance.Spec.Local || instance.Spec.Auth == provider.AuthNone {
			credential, _ := r.Credential(account)
			return account, credential, true
		}
		// Skip holding if exhausted, cooling down for model, or refused so choose reports the block reason.
		credential, ok, _ := r.usable(ctx, instance, account, model, true, renew)
		return account, credential, ok
	}
	// Borrowing providers stay on their own outside credential while it remains usable.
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

// soleOnce lazily evaluates r.sole(instance) once per selection call.
func (r *Registry) soleOnce(instance provider.Instance) func() bool {
	return sync.OnceValue(func() bool { return r.sole(instance) })
}

// Unready explains why a provider cannot currently serve requests and suggests remediation.
type Unready struct {
	Text, Short string
	Instead, Of string
	Frees       time.Time
	// Category of block.
	Stop Stop
	// True when all candidate accounts are waiting on HTTP 429 rate limits.
	throttled bool
}

func (u *Unready) Error() string { return u.Text }

// RateLimited reports whether the provider is blocked solely by rate limits.
func (u *Unready) RateLimited() bool {
	return u.Stop == StopWaiting && u.throttled
}

// unconnected returns an Unready error when no candidate account has a usable credential.
func (r *Registry) unconnected(instance provider.Instance) error {
	label := instance.Label()
	if !instance.Pinned {
		if instance.Rotate {
			return &Unready{Text: fmt.Sprintf("None of the accounts configured for rotation in %s can sign in. Reconnect them, or allow "+
				"non-rotating accounts.", label), Short: "No rotating account can sign in. Reconnect an account.",
				Instead: "Trying every account in order would also use non-rotating accounts.", Of: providerconfig.Account, Stop: StopUnset}
		}
		return &Unready{Text: fmt.Sprintf("No %s account can sign in, and no fallback API key or sign-in is configured. Reconnect an "+
			"account.", label), Short: "No account can sign in. Reconnect an account.", Stop: StopUnset}
	}
	account, title := Of(instance, instance.Account), instance.AccountTitle(instance.Account)
	unready := &Unready{Text: fmt.Sprintf("%s is pinned to account %s, which %s.", label, title, lacks(account)), Short: short(instance, account, title),
		Stop: StopUnset}
	if reason := r.why(account); reason != "" {
		unready.Text = fmt.Sprintf("%s is pinned to account %s, which cannot sign in. %s", label, title, strs.Full(reason))
		unready.Short = title + " cannot sign in. Reconnect it."
	}
	if found, ok := r.Credential(Outside(instance)); ok && found.held() {
		unready.Text += fmt.Sprintf(" Reconnect that account, or allow %s to try every account in order (using %s).", label, Words(found))
		unready.Instead, unready.Of = "Trying every account in order would use "+Words(found)+" instead.", providerconfig.Account
		return unready
	}
	unready.Text += " Reconnect that account."
	return unready
}

// short formats a one-line summary explaining why a pinned account is missing a credential.
func short(instance provider.Instance, account Account, title string) string {
	linked := strings.TrimSpace(account.Fields.GetString(providerconfig.KeyEnv))
	shown := strings.TrimSpace(account.Fields.WrittenString(providerconfig.KeyEnv))
	program := cmp.Or(strings.TrimSpace(account.Fields.WrittenString(providerconfig.Program)), account.Program())
	switch {
	case linked != "" && shown != linked:
		return title + " reads its API key from the variable " + shown + ", which is not set. Set that variable."
	case linked != "":
		return title + " reads its API key from " + linked + ", which is not set. Set " + linked + "."
	case account.Program() != "":
		return "icebath cannot find the " + program + " sign-in used by " + title + ". Sign in to " + program + " again."
	case account.Holds():
		return title + " does not have a usable sign-in credential. Reconnect it."
	case instance.Spec.SignIn:
		return title + " is not signed in. Sign in again."
	}
	return title + " is not connected. Reconnect it."
}

// lacks formats a clause describing why account has no usable credential.
func lacks(account Account) string {
	linked := strings.TrimSpace(account.Fields.GetString(providerconfig.KeyEnv))
	shown := strings.TrimSpace(account.Fields.WrittenString(providerconfig.KeyEnv))
	switch {
	case linked != "" && shown != linked:
		return "reads its API key from the variable " + shown + ", which is not set"
	case linked != "":
		return "reads its API key from " + linked + ", which is not set"
	case account.Program() != "":
		return "uses the " + cmp.Or(strings.TrimSpace(account.Fields.WrittenString(providerconfig.Program)), account.Program()) +
			" sign-in on this computer, which icebath cannot find"
	case account.Holds():
		return "does not have a usable sign-in credential"
	}
	return "is missing an API key or sign-in"
}

// Words returns a human-readable phrase describing an outside credential's source.
func Words(credential Credential) string {
	switch credential.Origin {
	case Environment:
		return "the API key in " + credential.Source
	case External:
		return "the " + credential.Source + " sign-in on this computer"
	case Command:
		return "the key printed by its command"
	}
	return "the detected credential"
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
	return "It " + lacks(account) + ". It was never connected, or its credentials were removed."
}

// Viewed holds the resolved route, account, and credential for a read-only View call.
type Viewed struct {
	Route      provider.Route
	Account    Account
	Credential Credential
}

// View inspects the route, account, and credential that would be used for instance and model without renewing or writing state.
func (r *Registry) View(instance provider.Instance, model, held string, wires map[provider.APIMode]provider.Factory) (Viewed, error) {
	route := r.base(instance, model)
	if !instance.Known {
		return Viewed{Route: route}, unknown(instance)
	}
	if instance.Disabled {
		return Viewed{Route: route}, &provider.Disabled{ID: instance.ID, Label: instance.Label()}
	}
	if _, wired := wires[instance.Spec.Mode]; wires != nil && !wired {
		return Viewed{Route: route}, fmt.Errorf("%s requires the %s request format, which icebath does not support yet.", instance.Label(),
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
	if err == nil && wires != nil {
		if _, wired := wires[viewed.Mode]; !wired {
			return Viewed{Route: viewed, Account: account, Credential: credential}, fmt.Errorf("%s requires the %s request format, which icebath does not support yet.", instance.Label(),
				format(viewed.Mode))
		}
	}
	return Viewed{Route: viewed, Account: account, Credential: credential}, err
}

// Frees returns when the next blocked account for instance and model becomes available, or false if ready or unknown.
func (r *Registry) Frees(instance provider.Instance, model string) (time.Time, bool) {
	_, err := r.View(instance, model, "", nil)
	if unready, ok := errors.AsType[*Unready](err); ok && !unready.Frees.IsZero() {
		return unready.Frees, true
	}
	return time.Time{}, false
}

// unknown returns an error for a provider type not registered by any plugin.
func unknown(instance provider.Instance) error {
	return fmt.Errorf("%s uses provider type %s, which no registered plugin supports.", instance.Label(), instance.Spec.Name)
}

// format returns the display title for mode from providerconfig.Modes.
func format(mode provider.APIMode) string {
	for _, option := range providerconfig.Modes() {
		if option.Value == string(mode) && option.Value != "" {
			return option.Title
		}
	}
	return strings.ReplaceAll(string(mode), "_", " ")
}

// usable reports whether account can serve model now, optionally refreshing due credentials and checking early resets.
func (r *Registry) usable(ctx context.Context, instance provider.Instance, account Account, model string, sole, renew bool) (Credential, bool,
	*blocked) {
	return r.takes(ctx, instance, account, model, func() bool { return sole }, renew)
}

// takes resolves account's credential and checks eligibility, calling sole lazily only when needed.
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

// vet checks URL binding, permanent refusals, model cooldowns, and account exhaustion for credential.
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
		// Clear stale permanent refusal once the account's credential has changed, preserving any active cooldowns.
		if renew {
			if err := r.saveWith(account, credential, func(status *Status) {
				if status.State == Dead && status.Seen != mark {
					status.clear()
				}
			}); err != nil {
				log.Warn().Str("account", account.Fields.Prefix()).Err(err).Msg("Failed to clear stale permanent refusal for replaced credential")
			}
		}
		status.clear()
	}
	if model != "" {
		if cooldown, cooling := status.cooling(model); cooling {
			return false, &blocked{account: account.Name, status: status, until: cooldown.Until, resets: cooldown.Resets,
				code: cooldown.Code, cooled: true, kind: cooldown.Kind, message: cooldown.Message, words: words}
		}
	} else if cooldown, limited := status.limited(); limited {
		return false, &blocked{account: account.Name, status: status, until: cooldown.Until, resets: cooldown.Resets,
			code: cooldown.Code, cooled: true, kind: cooldown.Kind, message: cooldown.Message, words: words}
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
			log.Warn().Str("account", account.Fields.Prefix()).Err(err).Msg("Failed to clear expired limit on account")
		}
	}
	return true, nil
}

// bound returns instance's BaseURL if credential is restricted from being sent to a non-standard address, or "".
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

// signedIn reports whether credential is an account sign-in token rather than a user-supplied API key.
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

// owns reports whether address belongs to instance's registered provider spec or its BaseURLEnv override.
func (r *Registry) owns(instance provider.Instance, address string) bool {
	kind := r.registered(instance)
	if kind.BaseURLEnv != "" {
		if set, ok := instance.Settings.LookupEnv(kind.BaseURLEnv); ok && strings.TrimRight(strings.TrimSpace(set), "/") == address {
			return true
		}
	}
	return kind.Owns(address)
}

// registered returns the plugin-registered Spec for instance with its default BaseURL.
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

// refusal constructs an Unready error summarizing why no account can handle a request, ordered by severity.
func refusal(instance provider.Instance, model string, stopped []blocked, reason string) error {
	label := instance.Label()
	if len(stopped) == 0 {
		return unconnectedKind(instance, reason)
	}
	why := func(b blocked) string {
		if b.cooled {
			text := strings.TrimSuffix(cmp.Or(strings.TrimSpace(b.message), statusText(b.code)), ".")
			if !b.resets.IsZero() {
				text += ". The provider says the limit resets at " + Resets(b.resets)
			}
			return text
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
	// Single blocked outside credential uses tailored phrasing with its source description.
	if len(stopped) == 1 && stopped[0].account == "" && stopped[0].away == "" && stopped[0].words != "" {
		return outsideRefusal(instance, model, stopped[0], scope, why)
	}
	if len(live) == 0 && len(plans) == 0 && len(aways) == 0 {
		if pinned {
			b := stopped[0]
			return &Unready{Text: fmt.Sprintf("Account %s (%s) can no longer sign in: %s. Reconnect it.", label, b.account, why(b)),
				Short: b.account + " can no longer sign in. Reconnect it.", Stop: StopSignIn}
		}
		return &Unready{Text: fmt.Sprintf("No %s account can be used because every sign-in was permanently refused. Reconnect an account.",
			label), Short: "Every account's sign-in was refused. Reconnect an account.", Stop: StopSignIn}
	}
	if i := slices.IndexFunc(live, blocked.billing); i >= 0 {
		b := live[i]
		refused := statusText(b.status.Code)
		if message := strings.TrimSuffix(strings.TrimSpace(b.status.Message), "."); message != "" {
			refused += ": " + message
		}
		if pinned {
			return &Unready{Text: fmt.Sprintf("Account %s (%s) is out of credit%s (%s). Add credit or update billing "+
				"with %s, then try again, or pick another account.", label, b.account, scope, refused, label),
				Short:   b.account + " is out of credit. Add credit, or pick another account.",
				Instead: "Move on switches to the next account automatically.", Of: providerconfig.OnExhausted, Stop: StopBilling}
		}
		return &Unready{Text: fmt.Sprintf("Every %s account is out of credit%s (%s). Add credit or update billing "+
			"with %s, then try again, or pick another provider in /providers.", label, scope, refused, label),
			Short: "Every account is out of credit. Add credit, or pick another provider.", Stop: StopBilling}
	}
	if len(live) == 0 && len(plans) > 0 {
		if pinned {
			b := plans[0]
			return &Unready{Text: fmt.Sprintf("Account %s (%s) has a plan that does not include %s (%s). Pick another model, or another account.",
				label, b.account, cmp.Or(model, "this model"), why(b)),
				Short: b.account + "'s plan excludes " + cmp.Or(model, "this model") + ". Pick another model.", Stop: StopUnset}
		}
		return &Unready{Text: fmt.Sprintf("No %s account has a plan that includes %s. Pick another model, or add an account with a plan that includes "+
			"it.", label, cmp.Or(model, "this model")), Short: "No account's plan includes " + cmp.Or(model, "this model") + ". Pick another model.",
			Stop: StopUnset}
	}
	if len(live) == 0 {
		b := aways[0]
		address := instance.Address.Put(b.away)
		what := b.words
		if b.account != "" {
			what = "the sign-in for account " + b.account
		}
		return &Unready{Text: fmt.Sprintf("%s sends requests to %s, which is not a recognized provider address, so icebath will not send %s "+
			"there. Add an API-key account for that address in /providers, or restore the default address.", label, address, what),
			Short: "Sign-in is restricted from " + address + ". Add an API key for that address.", Stop: StopUnset}
	}
	var next, reported time.Time
	throttled, models := true, true
	for _, b := range live {
		if next.IsZero() || b.until.Before(next) {
			next = b.until
		}
		if b.cooled && !b.resets.IsZero() && (reported.IsZero() || b.resets.Before(reported)) {
			reported = b.resets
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
		return &Unready{Text: fmt.Sprintf("Account %s (%s) reached its limit%s until %s: %s. Pick another account, or set When an "+
			"account runs out to Move on.", label, b.account, scope, until, why(b)),
			Short:   b.account + " reached its limit until " + until + ". Pick another account.",
			Instead: "Move on switches to the next account automatically.", Of: providerconfig.OnExhausted, Frees: next, Stop: StopWaiting,
			throttled: throttled}
	}
	note := ""
	if models && !reported.IsZero() {
		note = " The provider says the limit resets at " + Resets(reported) + "."
	}
	return &Unready{Text: fmt.Sprintf("Every %s account is at its limit%s; the first resets at %s.%s Add another account, or clear "+
		"an account's limit.", label, scope, until, note), Short: "Every account reached its limit until " + until + ". Add another account.",
		Frees: next, Stop: StopWaiting, throttled: throttled}
}

// outsideRefusal formats an Unready error for a blocked outside credential (env var or external sign-in).
func outsideRefusal(instance provider.Instance, model string, b blocked, scope string, why func(blocked) string) error {
	label, what := instance.Label(), b.words
	switch {
	case b.dead():
		return &Unready{Text: fmt.Sprintf("%s permanently refused %s: %s. Set a new key, sign in again, or add an account in /providers.",
			label, what, why(b)), Short: "Sign-in was permanently refused. Set a new key, or add an account.", Stop: StopSignIn}
	case b.billing():
		refused := statusText(b.status.Code)
		if message := strings.TrimSuffix(strings.TrimSpace(b.status.Message), "."); message != "" {
			refused += ": " + message
		}
		return &Unready{Text: fmt.Sprintf("%s reports %s is out of credit%s (%s). Add credit or update billing with %s, "+
			"then try again, or add an account in /providers.", label, what, scope, refused, label),
			Short: "Key is out of credit. Add credit, or add an account.", Stop: StopBilling}
	case b.plan():
		return &Unready{Text: fmt.Sprintf("The plan for %s does not include %s (%s). Pick another model, or add an account with a plan that "+
			"includes it.", what, cmp.Or(model, "this model"), why(b)), Short: "Plan excludes " + cmp.Or(model, "this model") +
			". Pick another model.", Stop: StopUnset}
	}
	if !b.cooled {
		scope = ""
	}
	until := Resets(b.until)
	return &Unready{Text: fmt.Sprintf("%s reached its limit%s with %s until %s: %s. Wait until then, or add an account in /providers.",
		label, scope, what, until, why(b)), Short: "Key reached its limit until " + until + ". Add an account.", Frees: b.until,
		Stop: StopWaiting, throttled: b.throttled()}
}

// keyLimited formats an Unready error when a directly supplied key is blocked by an account limit or plan exclusion.
func keyLimited(instance provider.Instance, model string, until time.Time, plan bool) error {
	if plan {
		return &Unready{Text: fmt.Sprintf("The plan for the key provided for %s does not include %s, per the last provider refusal. "+
			"Pick another model, or use another key.", instance.Label(), model), Short: "Plan excludes " + model +
			". Pick another model.", Stop: StopUnset}
	}
	scope := ""
	if model != "" {
		scope = " for " + model
	}
	at := Resets(until)
	return &Unready{Text: fmt.Sprintf("The key provided for %s reached its limit%s until %s, per the last provider refusal. Wait "+
		"until then, or use another key.", instance.Label(), scope, at), Short: "Key reached its limit until " + at + ". Use another key.",
		Frees: until, Stop: StopWaiting, throttled: true}
}

// unconnectedKind returns an Unready error for a provider with no configured accounts or outside credentials.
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
		return "the provider refused the request"
	}
	return "HTTP status " + strconv.Itoa(code)
}

// renewDue refreshes account's credential when Due reports it is near expiration.
func (r *Registry) renewDue(ctx context.Context, account Account) {
	if !r.Due(account) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, renewWait)
	defer cancel()
	if err := r.Refresh(ctx, account, false); err != nil {
		log.Warn().Str("provider", account.Provider.ID).Str("account", account.Name).Err(err).Msg("Failed to renew sign-in")
	}
}

// Due reports whether account's credential is due for renewal before use (always false for key commands).
func (r *Registry) Due(account Account) bool {
	if commandLine(account) != "" {
		return false
	}
	account = r.withPending(account)
	for _, registrant := range r.root().registrants {
		if renewer, ok := registrant.(Renewer); ok && renewer.Due(account) {
			return true
		}
	}
	return false
}

// Renew refreshes account's credential immediately via its key command or registrant Renewer.
func (r *Registry) Renew(ctx context.Context, account Account) (bool, error) {
	if minter, ok := r.minter(account); ok {
		return minter.renew(ctx)
	}
	bound := r.withPending(account)
	bound.pool = r.root().pool
	bound.rotates = r.RenewsOnce(bound)
	if bound.base == nil {
		base := account.targetFields()
		bound.base = &base
	}
	for _, registrant := range r.root().registrants {
		if renewer, ok := registrant.(Renewer); ok {
			if renewed, err := renewer.Renew(ctx, bound); renewed || err != nil {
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

// early checks whether account's limit has reset before its recorded expiration.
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

// ErrNotRenewable is returned when attempting to renew a static API key or non-renewable credential.
var ErrNotRenewable = errors.New("This account cannot be renewed because it uses an API key or a non-renewable sign-in.")

// Refresh renews account's credential under a cross-process lock, marking permanent failures on the account ledger.
func (r *Registry) Refresh(ctx context.Context, account Account, force bool) error {
	return r.refresh(ctx, account, force, "", true)
}

// refresh renews account's credential after checking whether another goroutine or process already rotated used.
// When mark is false, permanent renewal failures do not update account state.
func (r *Registry) refresh(ctx context.Context, account Account, force bool, used string, mark bool) error {
	before, _ := r.Credential(account)
	release, err := r.pool.hold(ctx, account)
	if err != nil {
		return err
	}
	defer release()
	if r.pool != nil && r.pool.config != nil {
		if err := r.pool.config.Load(); err != nil {
			return err
		}
	}
	r.flushPending(account)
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
			// Record permanent failure only against this credential's fingerprint, with secrets masked.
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
	// Clear any prior dead or auth-refusal state after a successful renewal.
	if status := r.statusWith(account, after); status.State == Dead || status.signInRefused() {
		return r.saveWith(account, after, func(status *Status) {
			if status.State == Dead || status.signInRefused() {
				status.clear()
			}
		})
	}
	return nil
}

// episode tracks retry and renewal limits across recovery attempts for a single request.
type episode struct {
	mu       sync.Mutex
	retried  bool
	renewals map[string]int
	// Set after returning a credit-cap error once so the caller can retry with a lower max_tokens.
	afforded bool
}

// Route returns a ready route for instance and model, keeping seat on its current account while eligible or selecting a new one.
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

// seated returns seat's held account if usable, or selects and records a new account under the provider selection lock.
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
	// Lock the account owner so borrowing profiles synchronize seat selection with the default profile.
	release, err := r.pool.choosing(ctx, owner)
	if err != nil {
		return Account{}, Credential{}, err
	}
	unlock := sync.OnceFunc(release)
	defer unlock()
	// Prefer accounts already ready before triggering renewals or early-reset probes while holding the selection lock.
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
	// Only named accounts track last-used timestamps for round-robin balancing.
	if account.Name != "" {
		if err := r.save(account, func(status *Status) { status.Used = time.Now() }); err != nil {
			log.Warn().Str("account", account.Fields.Prefix()).Err(err).Msg("Failed to save account last-used timestamp")
		}
	}
	unlock()
	// Renew due credentials after releasing the seat lock.
	if r.Due(account) {
		r.renewDue(ctx, account)
		if renewed, ok := r.Credential(account); ok {
			credential = renewed
		}
	}
	return account, credential, nil
}

// base returns the provider's route before any credential. Its model is the requested model, otherwise the provider's default model from
// the models host: the default model setting, then the listing's default. The model is empty when neither source provides a model.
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

// routed populates route with account credentials, custom headers, and a recovery Keeper.
func (r *Registry) routed(ctx context.Context, instance provider.Instance, route provider.Route, account Account, credential Credential, seat *Seat,
	ep *episode) (provider.Route, error) {
	route.APIKey = plainKey(instance, account, credential.APIKey)
	route.BaseURL = cmp.Or(credential.BaseURL, route.BaseURL)
	// Preserve the account's unexpanded URL expression when available.
	if credential.BaseURL != "" && credential.Address.Read != "" {
		route.Address = credential.Address
	}
	route.Auth = cmp.Or(credential.Auth, route.Auth)
	route.Account = account.Name
	route.Sign = credential.Sign
	route.Region = credential.Region
	route.Endpoint = credential.Endpoint
	route.Project = credential.Project
	// Fall back to the identity stored when the account signed in.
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
		// Eagerly mint the first key for active requests, but skip executing key commands during read-only views.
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
		return route, fmt.Errorf("%s requires a server address.", instance.Label())
	}
	// Apply provider-configured headers between route headers and credential headers.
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

// plainKey strips non-ASCII characters from key and logs a warning if any were removed.
func plainKey(instance provider.Instance, account Account, key string) string {
	plain, changed := ASCIIKey(key)
	if changed {
		log.Warn().Str("provider", instance.ID).Str("account", account.Name).
			Msg("Stripped non-ASCII characters from API key")
	}
	return plain
}

// plainToken wraps token to strip non-ASCII characters and log once per route if any are removed.
func plainToken(instance provider.Instance, account Account, token func(ctx context.Context) (string, error)) func(ctx context.Context) (string,
	error) {
	var told sync.Once
	return func(ctx context.Context) (string, error) {
		key, err := token(ctx)
		plain, changed := ASCIIKey(key)
		if changed {
			told.Do(func() {
				log.Warn().Str("provider", instance.ID).Str("account", account.Name).
					Msg("Stripped non-ASCII characters from key command output")
			})
		}
		return plain, err
	}
}

// minting blocks key command execution when the session's profile runs remotely.
func (r *Registry) minting(instance provider.Instance, account Account, token func(ctx context.Context) (string, error)) func(ctx context.Context) (string,
	error) {
	session := instance.Settings.Profile()
	if session == "" || session == account.Fields.Profile() {
		return token
	}
	label := account.Provider.Label()
	return func(ctx context.Context) (string, error) {
		if reason := r.pool.away(session); reason != "" {
			return "", &command.Error{Provider: label, Text: "Key command for " + label + " was not run. " + strs.Full(reason)}
		}
		return token(ctx)
	}
}

// Replace attempts to obtain a fresh key after a rejected request without mutating account cooldown or dead state.
func (r *Registry) Replace(ctx context.Context, instance provider.Instance, route provider.Route) (string, bool) {
	return r.replace(ctx, r.Carried(instance, route), route.APIKey)
}

// replace refreshes account's credential without marking state and returns the new key if it differs from used.
func (r *Registry) replace(ctx context.Context, account Account, used string) (string, bool) {
	if err := r.refresh(ctx, account, true, used, false); err != nil {
		if !errors.Is(err, ErrNotRenewable) {
			log.Warn().Str("provider", account.Provider.ID).Str("account", account.Name).Err(err).Msg("Failed to replace refused key")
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
			log.Warn().Str("provider", account.Provider.ID).Str("account", account.Name).Err(err).Msg("Failed to replace refused key")
			return "", false
		}
		key = token
	}
	key, _ = ASCIIKey(strings.TrimSpace(key))
	refused, _ := ASCIIKey(strings.TrimSpace(used))
	return key, key != "" && key != refused
}

// Direct resolves a route targeting an explicit base address and optional API key.
// When request is true, due credentials renew and failed requests rotate across matching-origin accounts.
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
		return route, fmt.Errorf("%s requires a server address.", instance.Label())
	}
	at := provider.Written{As: written, Read: read, Set: true}
	reading := ctx
	if !request {
		reading = context.WithValue(context.Background(), viewing{}, true)
	}
	account, credential := Outside(instance), Credential{}
	if key = strings.TrimSpace(key); key != "" {
		// Enforce pool limits when the caller passes a key matching one of the provider's accounts at the same origin.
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
		// Only send the provider's credential to its matching origin.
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

// addressed pins route and any recovered routes sharing its origin to the explicit address.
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

// Mode returns the API mode used by a request for the route's model, applying the same rules when a caller changes the model on an existing route.
func (r *Registry) Mode(ctx context.Context, instance provider.Instance, route provider.Route) provider.APIMode {
	route.Mode = instance.Spec.Mode
	if instance.Spec.Route != nil {
		route = instance.Spec.Route(route, instance.Settings)
	}
	return r.mode(ctx, instance, route)
}

// mode returns the API that a request for the route's model uses. A provider that is a program, or a routed account backed by a process
// program, uses the Agent Client Protocol regardless of settings. In other cases the API in the provider's settings applies while the
// model's facts list it or list zero APIs, then the first API in the model's listing, then the kind's API. A route read for a view fetches
// nothing, so it does not read the model's APIs.
func (r *Registry) mode(ctx context.Context, instance provider.Instance, route provider.Route) provider.APIMode {
	if instance.Spec.Mode == provider.ModeACP || r.programACP(instance, route) {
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

// programACP reports whether the routed account runs a local ACP process rather than borrowing an HTTP sign-in from another program.
func (r *Registry) programACP(instance provider.Instance, route provider.Route) bool {
	account := r.Carried(instance, route)
	if account.Program() == "" {
		return false
	}
	if instance.Spec.ProcessCommand != "" || len(instance.Spec.ProcessCommandEnvVars) > 0 ||
		strings.TrimSpace(instance.Settings.GetString(providerconfig.Command)) != "" || route.Command != "" {
		return true
	}
	if cred, ok := r.Credential(account); ok && cred.Program {
		return true
	}
	return false
}

// recover attempts to resolve a failed request by renewing credentials, cooling a model, or rotating accounts.
func (r *Registry) recover(ctx context.Context, instance provider.Instance, model string, account Account, credential Credential, used string,
	seat *Seat, ep *episode, failure *provider.APIError) (provider.Route, bool) {
	ep.mu.Lock()
	defer ep.mu.Unlock()
	reason := verdictOf(failure)
	// Explicit plugin or hook rotation overrides decide whether to rotate away from this account.
	if failure.Rotate != nil {
		if !*failure.Rotate {
			return provider.Route{}, false
		}
		skip := r.exhaust(instance, account, credential, used, failure, reason, false)
		return r.next(ctx, instance, model, account, skip, seat, ep)
	}
	switch {
	case reason == provider.ReasonEntitlement || r.excludes(account, failure):
		// Plan exclusions cannot be fixed by renewal; cool only the model when specified, or bench the account.
		log.Info().Str("provider", instance.ID).Int("status", failure.StatusCode).Msg("Account plan excludes requested model")
		if model == "" {
			skip := r.exhaust(instance, account, credential, used, failure, reason, false)
			return r.next(ctx, instance, model, account, skip, seat, ep)
		}
		skip := r.cool(instance, account, credential, used, model, failure, provider.ReasonEntitlement)
		return r.next(ctx, instance, model, account, skip, seat, ep)
	case reason == provider.ReasonAuth || reason == provider.ReasonAuthPermanent:
		// Subscription/permission failures cannot be fixed by refreshing the sign-in.
		if r.unsubscribed(account, failure) {
			log.Info().Str("provider", instance.ID).Int("status", failure.StatusCode).
				Msg("Account subscription does not include required access; rotating without renewing sign-in")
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
		// Mark dead only on explicit relogin errors or terminal auth codes; other 401s enter temporary cooldown.
		var authErr *AuthError
		relogin := errors.As(renewErr, &authErr) && authErr.Relogin
		if errors.Is(renewErr, errRenewalsExhausted) && !relogin {
			// Skip terminal code checks after max renewals since the error reflects the refreshed token rather than the login.
			skip := r.benchKey(instance, account, credential, used, failure, reason, false)
			return r.next(ctx, instance, model, account, skip, seat, ep)
		}
		skip := r.exhaust(instance, account, credential, used, failure, reason, relogin)
		return r.next(ctx, instance, model, account, skip, seat, ep)
	case reason == provider.ReasonBilling:
		// Return once to let the caller retry with a lowered output token cap if affordable.
		if _, ok := Affordable(failure.Message); ok && !ep.afforded {
			ep.afforded = true
			return provider.Route{}, false
		}
		if instance.Spec.ModelLimits && model != "" && !accountWideBilling(failure) {
			skip := r.cool(instance, account, credential, used, model, failure, provider.ReasonBilling)
			return r.next(ctx, instance, model, account, skip, seat, ep)
		}
		skip := r.exhaust(instance, account, credential, used, failure, reason, false)
		return r.next(ctx, instance, model, account, skip, seat, ep)
	case reason == provider.ReasonRateLimit:
		// Retry once on the same account unless already exhausted, quota-spent, window-limited, or waiting longer than liveWait.
		if r.statusWith(account, credential).State != Exhausted && !ep.retried && !r.rotatesFirst(instance, account, used, model, failure) {
			ep.retried = true
			return provider.Route{}, false
		}
		// Per-model rate-limit providers cool only the model unless an account-wide plan window failed.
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
	// Non-credential failures (upstream limits, firewalls, region/policy blocks, network errors) are returned directly.
	return provider.Route{}, false
}

// renewed refreshes account's credential and builds a new route, up to maxRenewals times per episode.
func (r *Registry) renewed(ctx context.Context, instance provider.Instance, model string, account Account, used string, seat *Seat,
	ep *episode) (provider.Route, bool, error) {
	if ep.renewals[account.Name] >= maxRenewals {
		log.Warn().Str("provider", instance.ID).Str("account", account.Name).
			Msg("Sign-in still refused after renewal; leaving error to fallbacks")
		return provider.Route{}, false, errRenewalsExhausted
	}
	ep.renewals[account.Name]++
	if err := r.refresh(ctx, account, true, used, true); err != nil {
		if !errors.Is(err, ErrNotRenewable) {
			log.Warn().Str("provider", instance.ID).Str("account", account.Name).Err(err).Msg("Failed to renew refused sign-in")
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

// next selects another usable account for instance and model, updating seat to the new account.
func (r *Registry) next(ctx context.Context, instance provider.Instance, model string, failed Account, skip []string, seat *Seat,
	ep *episode) (provider.Route, bool) {
	account, credential, err := r.seated(ctx, instance, model, seat, append([]string{failed.Name}, skip...)...)
	if err != nil || account.Name == failed.Name || slices.Contains(skip, account.Name) {
		return provider.Route{}, false
	}
	log.Info().Str("provider", instance.ID).Str("from", failed.Name).Str("to", account.Name).Msg("Rotated to next account")
	route, err := r.routed(ctx, instance, r.base(instance, model), account, credential, seat, ep)
	return route, err == nil
}

// exhaust places account and any sibling accounts sharing used key into cooldown or permanent Dead state.
func (r *Registry) exhaust(instance provider.Instance, account Account, credential Credential, used string, failure *provider.APIError,
	reason provider.Reason, forceDead bool) []string {
	dead := forceDead || (Status{Code: failure.StatusCode, Verdict: reason}).signInRefused() && terminal()[reasonOf(failure)]
	return r.benchKey(instance, account, credential, used, failure, reason, dead)
}

// benchKey updates ledger status across account and all sibling accounts sharing used key.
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

// benchOne persists cooldown or dead state for one account and dispatches exhaustion hooks.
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
			Msg("Account sign-in permanently refused; disabled until re-authentication")
	} else {
		log.Info().Str("provider", instance.ID).Str("account", account.Name).Int("status", failure.StatusCode).Str("kind", kept.Kind).
			Msg("Account reached limit; trying next account")
	}
	if err != nil {
		log.Warn().Str("account", account.Fields.Prefix()).Err(err).Msg("Failed to persist account limit state")
	}
	r.benched(instance, account, kept)
}

// Hooking registers the hook dispatcher notified when an account reaches a limit or auth refusal.
func (c *Credentials) Hooking(host *hooks.Hooks) {
	c.pool.told = host
}

// benched asynchronously fires AccountExhausted hooks for account's profile.
func (r *Registry) benched(instance provider.Instance, account Account, status Status) {
	p := r.pool
	if p == nil || p.told == nil || p.config == nil || account.Fields.Profile() == "" {
		return
	}
	cfg := p.config.In(account.Fields.Profile())
	if !p.told.Has(cfg, hooks.AccountExhausted) {
		return
	}
	// Resolve hooks against the profile and provider that own the account (default profile for borrowed accounts).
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
	r.dispatchBenched(cfg, event)
}

// benchedModel asynchronously fires AccountExhausted hooks when a single model enters cooldown on account.
func (r *Registry) benchedModel(instance provider.Instance, account Account, model string, cooldown Cooldown, reason provider.Reason) {
	p := r.pool
	if p == nil || p.told == nil || p.config == nil || account.Fields.Profile() == "" {
		return
	}
	cfg := p.config.In(account.Fields.Profile())
	if !p.told.Has(cfg, hooks.AccountExhausted) {
		return
	}
	owner := instance
	if account.Name != "" && account.Provider.ID != "" {
		owner = account.Provider
	}
	why := cmp.Or(string(reason), cooldown.Kind)
	event := hooks.Benched{Provider: owner.ID, Account: hooks.Account{ID: account.Name, Name: owner.AccountTitle(account.Name)},
		Model: model, Reason: why, Ready: []hooks.Account{}}
	at := cooldown.Resets
	if at.IsZero() {
		at = cooldown.Until
	}
	if !at.IsZero() {
		unix := at.Unix()
		event.Resets = &unix
	}
	sole := r.soleOnce(owner)
	for _, name := range owner.Accounts {
		other := Of(owner, name)
		kept := r.Status(other)
		if name != account.Name && !r.dead(other, kept) && (kept.State != Exhausted || time.Now().After(kept.Until(sole()))) &&
			kept.Cooled(model).IsZero() {
			event.Ready = append(event.Ready, hooks.Account{ID: name, Name: owner.AccountTitle(name)})
		}
	}
	r.dispatchBenched(cfg, event)
}

// dispatchBenched fires event asynchronously while the registry is active. Close waits for completion.
func (r *Registry) dispatchBenched(cfg *config.Config, event hooks.Benched) {
	p := r.pool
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
