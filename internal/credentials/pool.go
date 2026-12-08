package credentials

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// States an account's credential can be in, as icebath last found it
const (
	// Waiting out a limit
	Exhausted = "exhausted"
	// Refused for good, until signed in again
	Dead = "dead"
)

// How long an account waits out a limit the provider gave no end for
const (
	ttlAuth    = 5 * time.Minute
	ttlLimit   = time.Hour
	ttlDefault = time.Hour
	// An account with nothing else to move to is tried again soon
	ttlSole = time.Minute
	// A model the account's plan doesn't include stays benched until its limits are reset by hand
	ttlEntitlement = 365 * 24 * time.Hour
	// Renewals of one account a run of refusals may try before its failure is left to the caller
	maxRenewals = 2
	// Longest a renewal may wait for another process renewing the same account
	renewWait = 25 * time.Second
)

// Reasons an auth refusal names that mean the credential is gone for good
var terminal = map[string]bool{"token_invalidated": true, "token_revoked": true, "invalid_token": true, "invalid_grant": true,
	"unauthorized_client": true, "refresh_token_reused": true, "invalid_api_key": true, "authentication_error": true,
	"account_deactivated": true}

// Sentinel when a run of refusals already renewed an account maxRenewals times and the provider still refuses it
var errRenewalsExhausted = errors.New("account renewals exhausted")

// Codex refuses a model its ChatGPT plan doesn't include with this
const entitlementMarker = "model is not supported when using codex with a chatgpt account"

// Ways a refusal says when its limit lifts
var (
	quotaDelay    = regexp.MustCompile(`(?i)quotaResetDelay[:\s"]+(\d+(?:\.\d+)?)(ms|s)`)
	resetsIn      = regexp.MustCompile(`(?i)resets?\s+in\s+(?:(\d+(?:\.\d+)?)\s*(?:h|hr|hrs|hour|hours)\b\s*)?(?:(\d+(?:\.\d+)?)\s*(?:m|min|mins|minute|minutes)\b\s*)?(?:(\d+(?:\.\d+)?)\s*(?:s|sec|secs|second|seconds)\b)?`)
	retryAfter    = regexp.MustCompile(`(?i)retry\s+(?:after\s+)?(\d+(?:\.\d+)?)\s*(?:sec|secs|seconds|s\b)`)
	resetsSeconds = regexp.MustCompile(`(?i)resets_in_seconds\W{1,4}(\d+(?:\.\d+)?)`)
)

// Registrant whose credentials expire and that it renews, such as an OAuth sign-in
type Renewer interface {
	// Whether the account's credential is close enough to expiring to be renewed before it is used
	Due(account Account) bool
	// Renews the account's credential now, keeping what it renewed in the account or where the program it came from keeps it; false
	// when the account holds nothing it renews
	Renew(ctx context.Context, account Account) (bool, error)
}

// Registrant that knows refusals besides a 401 which renewing its credentials fixes, such as a Copilot token a model was moved off
type Staler interface {
	Stale(account Account, failure *provider.APIError) bool
}

// Registrant that can tell an account's limit lifted before the time it was given, such as a Codex plan whose window reset early; status
// is what icebath learned of the account
type Restorer interface {
	Restored(ctx context.Context, account Account, status Status) bool
}

// Registrant that can say why it has no credential for an account of a kind it keeps, such as what the token service it asked answered;
// false when it has nothing to say
type Explainer interface {
	Why(account Account) (string, bool)
}

// Why the account has no credential, as the first of its registrants with something to say says it. false when none says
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

// Why the account has no credential, as its registrant says. Empty when none says
func (r *Registry) why(account Account) string {
	reason, _ := r.Why(account)
	return reason
}

// What the registries of one host share: the settings they renew credentials under, the renewals under way, the locks new seats are chosen
// under, what counts the sessions on each account, the ledgers of account states as last read, and the hooks told of an account benched
type pool struct {
	config   *config.Config
	mu       sync.Mutex
	renewing map[string]*sync.Mutex
	// One choice of a new account at a time for each profile and provider, held by a send and waited for under the request's context
	picking map[string]chan struct{}
	count   Sessions
	ledgers ledgers
	told    *hooks.Hooks
	// known answers for the providers' models: the model a route takes when the caller asks for no model, and each model's served APIs
	known provider.Knower
}

func newPool() *pool {
	return &pool{renewing: map[string]*sync.Mutex{}, picking: map[string]chan struct{}{}}
}

// Key of an account across every profile of the host: its profile, then the account, so accounts of the same name in two profiles never
// share a renewal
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
	// The lock lies in the folder of the account's profile, as everything else the account keeps does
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

// Wait of a limit with no end given, by what refused the account and whether it has another to move to
func ttl(code int, reason string, sole bool) time.Duration {
	if code == 401 {
		return ttlAuth
	}
	base := ttlDefault
	if code == 429 {
		base = ttlLimit
	}
	if reason == "billing_unverified" && code != 402 {
		return min(base, ttlSole)
	}
	if sole && code != 402 && reason != "billing" {
		return min(base, ttlSole)
	}
	return base
}

// When an exhausted account is tried again, zero for one that isn't exhausted
func (s Status) Until(sole bool) time.Time {
	switch {
	case s.State != Exhausted:
		return time.Time{}
	case !s.Resets.IsZero():
		return s.Resets
	case s.At.IsZero():
		return time.Time{}
	}
	return s.At.Add(ttl(s.Code, s.Reason, sole))
}

// When the model may be used with the account again, zero when nothing holds it back. For no model, the latest of every model held back
func (s Status) Cooled(model string) time.Time {
	var latest time.Time
	for name, until := range s.Cooldowns {
		if (model == "" || name == model) && time.Now().Before(until) && until.After(latest) {
			latest = until
		}
	}
	return latest
}

// States an account lists with
const (
	Ready       = "ready"
	Limited     = "limited"
	NeedsSignIn = "needs_sign_in"
	Gone        = "dead"
	Unavailable = "unavailable"
)

// How an account lists: ready, limited until a time, waiting to be signed in again, gone for good, or without a credential to use
func (r *Registry) State(account Account) (string, time.Time) {
	credential, ok := r.Credential(account)
	if !ok || credential.APIKey == "" && credential.Sign == nil {
		return Unavailable, time.Time{}
	}
	status := r.Status(account)
	oauth := credential.Auth == provider.AuthOAuth
	if status.State == Dead {
		if oauth {
			return NeedsSignIn, time.Time{}
		}
		return Gone, time.Time{}
	}
	if until := status.Until(r.sole(account.Provider)); time.Now().Before(until) {
		if status.Code == 401 && oauth {
			return NeedsSignIn, until
		}
		return Limited, until
	}
	if until := status.Cooled(""); !until.IsZero() {
		return Limited, until
	}
	return Ready, time.Time{}
}

// Whether the provider has at most one account whose credential may still work, which then has nothing to move to
func (r *Registry) sole(instance provider.Instance) bool {
	live := 0
	for _, name := range instance.Accounts {
		if r.Status(Of(instance, name)).State != Dead {
			live++
		}
	}
	return live <= 1
}

// Accounts the provider's choice puts first, and the ones a provider held to one account moves on to when it may. The credential outside
// the accounts comes after them where every account is tried in order, and where a provider held to one account moves on to the accounts
// outside the rotation. Turning is which of the two the accounts that take turns are, 0 or 1, a new session taking the one of them with
// the fewest sessions on it; -1 when neither is, and each is tried in its order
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
}

// Account a request for the model goes out with by the provider's choice among its accounts, and its credential: the first usable account
// of the rows the choice gives, the accounts that take turns ordered by the sessions on each, fewest first. Accounts named in skip are left
// out. With renew, a credential about to expire is renewed and a limit that lifted early is found and cleared; without, everything is read
// as it is kept, so a view of the provider changes nothing another process or program shares
func (r *Registry) choose(ctx context.Context, instance provider.Instance, model string, renew bool, skip ...string) (Account, Credential, error) {
	if len(instance.Accounts) == 0 {
		account := Outside(instance)
		if renew {
			r.renewDue(ctx, account)
		}
		credential, ok := r.Credential(account)
		if !ok && !instance.Spec.Local && instance.Spec.Auth != provider.AuthNone {
			return account, credential, refusal(instance, nil, r.why(account))
		}
		return account, credential, nil
	}
	first, spare, turning := rows(instance)
	sole := r.sole(instance)
	var stopped []blocked
	for turn, accounts := range [][]Account{first, spare} {
		var usable []Account
		credentials := map[string]Credential{}
		for _, account := range accounts {
			if account.Name != "" && slices.Contains(skip, account.Name) {
				continue
			}
			credential, ok, why := r.usable(ctx, account, model, sole, renew)
			if why != nil {
				why.account = instance.AccountTitle(why.account)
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
		if turn == turning {
			account = r.fewest(ctx, instance, usable)
		}
		return account, credentials[account.Name], nil
	}
	if len(stopped) > 0 {
		return Account{}, Credential{}, refusal(instance, stopped, "")
	}
	return Account{}, Credential{}, r.unconnected(instance)
}

// The account of those given with the fewest ongoing sessions on it, the one taken longest ago among equals, then the first in order
func (r *Registry) fewest(ctx context.Context, instance provider.Instance, usable []Account) Account {
	counts := r.pool.seated(ctx, instance.Settings.Profile(), instance.ID)
	used := map[string]time.Time{}
	for _, account := range usable {
		used[account.Name] = r.Status(account).Used
	}
	ordered := slices.Clone(usable)
	slices.SortStableFunc(ordered, func(a, b Account) int {
		return cmp.Or(cmp.Compare(counts[a.Name], counts[b.Name]), used[a.Name].Compare(used[b.Name]))
	})
	return ordered[0]
}

// The held account of the provider with its credential, while the provider's choice still allows it and it can take a request for the model
func (r *Registry) holding(ctx context.Context, instance provider.Instance, model, held string, renew bool) (Account, Credential, bool) {
	// A provider with no accounts is held on the credential outside them, as choose takes it, so its requests never choose again
	if len(instance.Accounts) == 0 {
		if held != "" {
			return Account{}, Credential{}, false
		}
		account := Outside(instance)
		if instance.Spec.Local || instance.Spec.Auth == provider.AuthNone {
			credential, _ := r.Credential(account)
			return account, credential, true
		}
		// One that ran out, is cooling down for the model or was turned away is not held, so choose says why and until when
		credential, ok, _ := r.usable(ctx, account, model, true, renew)
		return account, credential, ok
	}
	first, spare, _ := rows(instance)
	at := slices.IndexFunc(slices.Concat(first, spare), func(account Account) bool { return account.Name == held })
	if at < 0 {
		return Account{}, Credential{}, false
	}
	account := slices.Concat(first, spare)[at]
	credential, ok, _ := r.usable(ctx, account, model, r.sole(instance), renew)
	return account, credential, ok
}

// Why a provider can't take a request now: whole, as a refusal of the request says it. As the first line of its page says it, the one
// thing wrong and the one thing to do. The other way out, said in the pane of the option whose setting is named below the provider; and
// when the first account it may use frees up, zero when that isn't known
type Unready struct {
	Text, Short string
	Instead, Of string
	Frees       time.Time
}

func (u *Unready) Error() string { return u.Text }

// Why none of the accounts the provider may take has a credential to use, nor the credential outside them where it may take that, and
// what to do
func (r *Registry) unconnected(instance provider.Instance) error {
	label := instance.Label()
	if !instance.Pinned {
		if instance.Rotate {
			return &Unready{Text: fmt.Sprintf("None of the accounts that %s takes turns between can sign in. Connect them again, or let others take "+
				"turns.", label), Short: "None of the accounts that take turns can sign in. Connect an account again.",
				Instead: "Every account in order would also try the accounts that don't take turns.", Of: providerconfig.Account}
		}
		return &Unready{Text: fmt.Sprintf("No %s account can sign in, and %s has no other API key or sign-in. Connect an "+
			"account again.", label, label), Short: "None of the accounts can sign in. Connect an account again."}
	}
	account, title := Of(instance, instance.Account), instance.AccountTitle(instance.Account)
	unready := &Unready{Text: fmt.Sprintf("%s always uses the account %s, which %s.", label, title, lacks(account)), Short: short(instance, account, title)}
	if reason := r.why(account); reason != "" {
		unready.Text = fmt.Sprintf("%s always uses the account %s, which can't sign in. %s", label, title, strs.Full(reason))
		unready.Short = title + " can't sign in. Connect it again."
	}
	if found, ok := r.Credential(Outside(instance)); ok && (found.APIKey != "" || found.Sign != nil) {
		unready.Text += fmt.Sprintf(" Connect that account again, or let %s try every account in order, which takes %s.", label, Words(found))
		unready.Instead, unready.Of = "Every account in order would take "+Words(found)+" instead.", providerconfig.Account
		return unready
	}
	unready.Text += " Connect that account again."
	return unready
}

// What is wrong with the one account a provider always uses and what to do, in a line short enough to stand under the page's first one,
// naming the variable and the program its settings name as they are written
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

// What an account with no credential lacks, as the end of a sentence about it, naming the variable and the program its settings name as
// they are written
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

// Credential outside the accounts as a sentence names it: the key in a variable, or the sign-in another program keeps on this computer
func Words(credential Credential) string {
	switch credential.Origin {
	case Environment:
		return "the API key in " + credential.Source
	case External:
		return "the " + credential.Source + " sign-in on this computer"
	}
	return "the credential it finds"
}

// Missing explains in sentences why the account has no usable credential now: the program or service it uses to sign in, according to its
// registrant, an unset variable for its key, an unusable stored credential, or no stored credential. It is empty when the account has a
// usable credential.
func (r *Registry) Missing(account Account) string {
	if credential, ok := r.Credential(account); ok && (credential.APIKey != "" || credential.Sign != nil) {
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

// What a request to a provider would go out with now: its route, the account and the credential, the account with no name being the
// credential outside the accounts
type Viewed struct {
	Route      provider.Route
	Account    Account
	Credential Credential
}

// What a request to the provider for the model would go out with now, read from what is kept alone: nothing is renewed, probed or written,
// so a page that shows it never renews a sign-in another process or program shares. Held is the name of the account a session is on, as its
// record keeps it, empty for none: the view keeps to it while the provider's choice allows it and it can take a request. With wires given,
// a provider whose API is none that icebath sends is not ready either. Nil while a request can go to the provider, otherwise why not in
// words a user acts on
func (r *Registry) View(instance provider.Instance, model, held string, wires map[provider.APIMode]provider.Factory) (Viewed, error) {
	route := r.base(instance, model)
	if !instance.Known {
		return Viewed{Route: route}, unknown(instance)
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

// When the first account the provider's choice allows frees up, while none can take a request for the model now. false while one can, or
// when nothing says when one frees up
func (r *Registry) Frees(instance provider.Instance, model string) (time.Time, bool) {
	_, err := r.View(instance, model, "", nil)
	if unready, ok := errors.AsType[*Unready](err); ok && !unready.Frees.IsZero() {
		return unready.Frees, true
	}
	return time.Time{}, false
}

// Refusal of a provider whose kind no plugin registers
func unknown(instance provider.Instance) error {
	return fmt.Errorf("%s has the provider type %s, which no plugin supports.", instance.Label(), instance.Spec.Name)
}

// API of requests as the Request format setting names it
func format(mode provider.APIMode) string {
	for _, option := range providerconfig.Modes() {
		if option.Value == string(mode) && option.Value != "" {
			return option.Title
		}
	}
	return strings.ReplaceAll(string(mode), "_", " ")
}

// Whether the account can take a request for the model now. What stops it when something does. With renew, its credential is renewed when
// due and a limit that lifted, on time or early as its registrant can tell, is cleared; without, a limit holds until the time it was given
func (r *Registry) usable(ctx context.Context, account Account, model string, sole, renew bool) (Credential, bool, *blocked) {
	if renew {
		r.renewDue(ctx, account)
	}
	credential, ok := r.Credential(account)
	if !ok || credential.APIKey == "" && credential.Sign == nil {
		return credential, false, nil
	}
	status := r.Status(account)
	if status.State == Dead {
		return credential, false, &blocked{account: account.Name, status: status}
	}
	if until := status.Cooled(model); model != "" && !until.IsZero() {
		return credential, false, &blocked{account: account.Name, status: status, until: until}
	}
	if until := status.Until(sole); !until.IsZero() {
		if time.Now().Before(until) && (!renew || !r.early(ctx, account)) {
			return credential, false, &blocked{account: account.Name, status: status, until: until}
		}
		if !renew {
			return credential, true, nil
		}
		if err := r.save(account, func(status *Status) {
			status.State, status.At, status.Code, status.Reason, status.Message, status.Resets = "", time.Time{}, 0, "", "", time.Time{}
		}); err != nil {
			log.Warn().Str("account", account.Fields.Prefix()).Err(err).Msg("An account's lifted limit could not be cleared")
		}
	}
	return credential, true, nil
}

// Error naming why no account of the provider can be used now and what to do about it, with when the first frees up
func refusal(instance provider.Instance, stopped []blocked, reason string) error {
	label := instance.Label()
	added := label + " is not connected. Add an account."
	if len(stopped) == 0 && reason != "" {
		return &Unready{Text: fmt.Sprintf("%s is not connected. %s", label, strs.Full(reason)), Short: added}
	}
	if len(stopped) == 0 {
		return &Unready{Text: fmt.Sprintf("%s is not connected. Add an account or an API key to it.", label), Short: added}
	}
	why := func(b blocked) string {
		return cmp.Or(b.status.Message, statusText(b.status.Code))
	}
	if len(stopped) == 1 && instance.Pinned {
		b := stopped[0]
		if b.status.State == Dead {
			return &Unready{Text: fmt.Sprintf("The %s account %s can't sign in any more: %s. Connect it again.", label, b.account,
				strings.TrimSuffix(why(b), ".")), Short: b.account + " can't sign in any more. Connect it again."}
		}
		until := b.until.Local().Format("15:04")
		return &Unready{Text: fmt.Sprintf("The %s account %s has reached its limit until %s: %s. Pick another account, or set When an account "+
			"runs out to Move on.", label, b.account, until, strings.TrimSuffix(why(b), ".")),
			Short:   b.account + " reached its limit until " + until + ". Pick another account to continue.",
			Instead: "Move on would switch to the next account automatically.", Of: providerconfig.OnExhausted, Frees: b.until}
	}
	var next time.Time
	for _, b := range stopped {
		if !b.until.IsZero() && (next.IsZero() || b.until.Before(next)) {
			next = b.until
		}
	}
	if next.IsZero() {
		return &Unready{Text: fmt.Sprintf("No %s account can be used because every sign-in was permanently refused. Connect one of them "+
			"again.", label), Short: "Every account's sign-in was refused. Connect an account again."}
	}
	until := next.Local().Format("15:04")
	return &Unready{Text: fmt.Sprintf("Every %s account is at its limit, and the first frees up at %s. Add another account, or clear "+
		"one account's limit.", label, until), Short: "Every account reached its limit until " + until + ". Add another account.", Frees: next}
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

func (r *Registry) Due(account Account) bool {
	for _, registrant := range r.root().registrants {
		if renewer, ok := registrant.(Renewer); ok && renewer.Due(account) {
			return true
		}
	}
	return false
}

func (r *Registry) Renew(ctx context.Context, account Account) (bool, error) {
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

// Whether the account's limit lifted before its time, as its registrant can tell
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

// Error of an account whose credential nothing renews
var ErrNotRenewable = errors.New("This account can't be renewed because it is an API key or a non-renewable sign-in.")

// Renews the account's credential when it is due, or now when forced, one renewal at a time across processes. What another process
// renewed meanwhile is taken instead of renewing again. A refusal that only signing in again fixes leaves the account dead
func (r *Registry) Refresh(ctx context.Context, account Account, force bool) error {
	return r.refresh(ctx, account, force, "")
}

// Refresh after a refusal of the key used, empty for none: once the lock is held the credential is read again from where it is kept, and
// a key that is no longer the one used, or no longer the one read before the lock, was renewed by another process or program meanwhile, so
// it is taken as it is rather than spending the refresh token again
func (r *Registry) refresh(ctx context.Context, account Account, force bool, used string) error {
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
	moved := after.APIKey != before.APIKey || used != "" && after.APIKey != "" && after.APIKey != used
	if !r.Due(account) && (!force || moved) {
		return nil
	}
	renewed, err := r.Renew(ctx, account)
	switch {
	case err != nil:
		if failure, ok := errors.AsType[*AuthError](err); ok && failure.Relogin && account.Name != "" {
			if saved := r.save(account, func(status *Status) {
				status.State, status.At, status.Reason, status.Message = Dead, time.Now(), cmp.Or(failure.Code, "invalid_grant"), failure.Message
			}); saved != nil {
				return errors.Join(err, saved)
			}
		}
		return err
	case !renewed:
		return ErrNotRenewable
	}
	// A renewed sign-in clears the limit its old token ran into
	if status := r.Status(account); status.State == Dead || status.Code == 401 {
		return r.save(account, func(status *Status) {
			status.State, status.At, status.Code, status.Reason, status.Message, status.Resets = "", time.Time{}, 0, "", "", time.Time{}
		})
	}
	return nil
}

// What one run of requests learned of its refusals: whether a limit was already given one more try, and the renewals of each account
type episode struct {
	mu       sync.Mutex
	retried  bool
	renewals map[string]int
}

// Route of a request to the provider for the model, renewed when due, with a keeper that renews it or moves on to the next account when the
// provider refuses it. A seat keeps the session on its account: the route goes out with the account the seat holds while the provider's
// choice allows it and it can take the request, otherwise with one chosen again, which the seat keeps on the session's record. A nil seat
// is a request of no session, which goes out with the account the choice gives now
func (r *Registry) Route(ctx context.Context, instance provider.Instance, model string, seat *Seat) (provider.Route, error) {
	route := r.base(instance, model)
	if !instance.Known {
		return route, unknown(instance)
	}
	account, credential, err := r.seated(ctx, instance, route.Model, seat)
	if err != nil {
		return route, err
	}
	return r.routed(ctx, instance, route, account, credential, seat, &episode{renewals: map[string]int{}})
}

// Account a request of the seat goes out with on the provider: the one it holds while it can take the request, otherwise one chosen again
// and kept on the seat, under the lock new seats of the provider are chosen under. Accounts named in skip are left out
func (r *Registry) seated(ctx context.Context, instance provider.Instance, model string, seat *Seat, skip ...string) (Account, Credential, error) {
	if held, holds := seat.on(instance.ID); holds && !slices.Contains(skip, held) {
		if account, credential, ok := r.holding(ctx, instance, model, held, true); ok {
			return account, credential, nil
		}
	}
	if seat == nil {
		return r.choose(ctx, instance, model, true, skip...)
	}
	release, err := r.pool.choosing(ctx, instance)
	if err != nil {
		return Account{}, Credential{}, err
	}
	unlock := sync.OnceFunc(release)
	defer unlock()
	// The seat is chosen among the accounts ready as they are kept, so sessions choosing meanwhile never wait on a renewal. Only when none
	// is ready are renewals and limits that lifted early looked for here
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
	if err := r.save(account, func(status *Status) { status.Used = time.Now() }); err != nil {
		log.Warn().Str("account", account.Fields.Prefix()).Err(err).Msg("When a session took an account could not be kept")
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
// the models host: the default model setting, then the listing's default. The model is empty when neither source gives one.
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
		Headers: spec.Headers, Mode: spec.Mode, Auth: spec.Auth, Local: spec.Local, Resolved: &spec}
}

// The route with the account's credential and the keeper of both
func (r *Registry) routed(ctx context.Context, instance provider.Instance, route provider.Route, account Account, credential Credential, seat *Seat,
	ep *episode) (provider.Route, error) {
	route.APIKey = credential.APIKey
	route.BaseURL = cmp.Or(credential.BaseURL, route.BaseURL)
	// An address the account's own settings give is shown as they write it. One made from the provider's keeps the provider's
	if credential.BaseURL != "" && credential.Address.Read != "" {
		route.Address = credential.Address
	}
	route.Auth = cmp.Or(credential.Auth, route.Auth)
	route.Account = account.Name
	route.Sign = credential.Sign
	route.Region = credential.Region
	route.Endpoint = credential.Endpoint
	route.Project = credential.Project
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
	// What the provider adds to every request of the route, its kind's variables and its own Headers, over the kind's headers and under the
	// credential's. One that can't be sent refuses the route in words
	spec := instance.Spec
	if route.Resolved != nil {
		spec = *route.Resolved
	}
	additions, err := spec.AdditionalForAuth(instance.Settings, route.BaseURL, route.Auth, credential.APIKey != "" || credential.Sign != nil, credential.Sign != nil)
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
	if credential.APIKey != "" || credential.Sign != nil {
		model := route.Model
		route.Keeper = &provider.Keeper{
			Lifted: func() {
				if _, err := r.Reset(account); err != nil {
					log.Warn().Str("account", account.Fields.Prefix()).Err(err).Msg("An account's lifted limit could not be cleared")
				}
			},
			Recover: func(ctx context.Context, failure *provider.APIError) (provider.Route, bool) {
				return r.recover(ctx, instance, model, account, credential.APIKey, seat, ep, failure)
			},
		}
	}
	return route, nil
}

// viewing marks the context of a route read for a view, which fetches nothing to decide the route.
type viewing struct{}

// Mode returns the API that a request for the route's model uses on the provider. It follows the rules of a new route, for a caller that
// changes the model of an existing route.
func (r *Registry) Mode(ctx context.Context, instance provider.Instance, route provider.Route) provider.APIMode {
	route.Mode = instance.Spec.Mode
	return r.mode(ctx, instance, route)
}

// mode returns the API that a request for the route's model uses. A provider that is a program uses the Agent Client Protocol regardless
// of its settings. Otherwise the API in the provider's settings applies while the model's facts list it or list no API, then the first API
// the model's listing gives, then the kind's API. A route read for a view fetches nothing, so it does not read the model's APIs.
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

// Route to send a refused request again with: the account's credential renewed after a 401 or a stale credential, otherwise the next
// account after its limit, which the seat moves to. false when nothing would do better
func (r *Registry) recover(ctx context.Context, instance provider.Instance, model string, account Account, used string, seat *Seat, ep *episode,
	failure *provider.APIError) (provider.Route, bool) {
	ep.mu.Lock()
	defer ep.mu.Unlock()
	text := strings.ToLower(failure.Message)
	status := failure.StatusCode
	// A plugin's classification decides whether the account is moved past
	if failure.Rotate != nil {
		if !*failure.Rotate || account.Name == "" {
			return provider.Route{}, false
		}
		r.exhaust(instance, account, failure, false)
		return r.next(ctx, instance, model, account, seat, ep)
	}
	switch {
	case status == 401 || status == 403 || failure.Kind == provider.ErrAuth:
		if entitlement(instance, status, text) {
			log.Info().Str("provider", instance.ID).Int("status", status).
				Msg("An entitlement refusal can't be fixed by renewing the sign-in")
			if account.Name != "" {
				if nextRoute, moved := r.next(ctx, instance, model, account, seat, ep); moved {
					if model != "" && !accountWideEntitlement(text) {
						r.cool(account, model, time.Now().Add(ttlEntitlement))
					} else {
						r.exhaust(instance, account, failure, false)
					}
					return nextRoute, true
				}
			}
			return provider.Route{}, false
		}
		route, ok, renewErr := r.renewed(ctx, instance, model, account, used, seat, ep)
		if ok {
			return route, true
		}
		if account.Name == "" {
			return provider.Route{}, false
		}
		if kept := r.Status(account); kept.State == Dead {
			r.benched(instance, account, kept)
			return r.next(ctx, instance, model, account, seat, ep)
		}
		var authErr *AuthError
		relogin := errors.As(renewErr, &authErr) && authErr.Relogin
		dead := status == 401 && (errors.Is(renewErr, ErrNotRenewable) || errors.Is(renewErr, errRenewalsExhausted) || relogin)
		r.exhaust(instance, account, failure, dead)
		return r.next(ctx, instance, model, account, seat, ep)
	case status == 402:
		if account.Name == "" {
			return provider.Route{}, false
		}
		r.exhaust(instance, account, failure, false)
		return r.next(ctx, instance, model, account, seat, ep)
	case status == 400 && strings.Contains(text, entitlementMarker):
		if account.Name == "" || model == "" {
			return provider.Route{}, false
		}
		r.cool(account, model, time.Now().Add(ttlEntitlement))
		return r.next(ctx, instance, model, account, seat, ep)
	case status == 429 || failure.Kind == provider.ErrRateLimit:
		if account.Name == "" || instance.Spec.Aggregator && (strings.Contains(text, "upstream") || strings.Contains(text, "provider_name")) {
			return provider.Route{}, false
		}
		// A kind whose limits are each model's own sets that model aside on the account until it resets, a quota spent at once and a rate
		// limit once it was given one more try, and the account goes on serving its other models
		if instance.Spec.ModelLimits && model != "" {
			if failure.Kind != provider.ErrQuota && !ep.retried {
				ep.retried = true
				return provider.Route{}, false
			}
			r.cool(account, model, resets(failure, time.Now().Add(ttl(429, "", r.sole(instance)))))
			return r.next(ctx, instance, model, account, seat, ep)
		}
		// Anthropic limits one model of an account at a time, so only that model waits
		if instance.Spec.Mode == provider.ModeAnthropicMessages && model != "" && !strings.Contains(text, "billing") && !strings.Contains(text, "credit") {
			r.cool(account, model, resets(failure, time.Now().Add(ttl(429, "", r.sole(instance)))))
			return r.next(ctx, instance, model, account, seat, ep)
		}
		usage := strings.Contains(text, "usage_limit_reached") || strings.Contains(text, "gousagelimit") || strings.Contains(text, "usage limit")
		if r.Status(account).State != Exhausted && !usage && !ep.retried {
			ep.retried = true
			return provider.Route{}, false
		}
		r.exhaust(instance, account, failure, false)
		return r.next(ctx, instance, model, account, seat, ep)
	case r.Stale(account, failure):
		route, ok, _ := r.renewed(ctx, instance, model, account, used, seat, ep)
		return route, ok
	}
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
	if err := r.refresh(ctx, account, true, used); err != nil {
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

// Route with the next account the provider may take for the model, leaving out the one that failed. The seat moves to it
func (r *Registry) next(ctx context.Context, instance provider.Instance, model string, failed Account, seat *Seat, ep *episode) (provider.Route, bool) {
	account, credential, err := r.seated(ctx, instance, model, seat, failed.Name)
	if err != nil || account.Name == failed.Name {
		return provider.Route{}, false
	}
	log.Info().Str("provider", instance.ID).Str("from", failed.Name).Str("to", account.Name).Msg("Moved on to the next account")
	route, err := r.routed(ctx, instance, r.base(instance, model), account, credential, seat, ep)
	return route, err == nil
}

// subscribed lists the kinds that refuse for lack of resources or permission because of the account's subscription, which no renewal
// restores.
var subscribed = []string{"xai"}

// Whether a refusal says the account lacks a subscription or permission that no renewal brings back
func entitlement(instance provider.Instance, status int, text string) bool {
	if strings.Contains(text, "[wke=unauthenticated:") || strings.Contains(text, "oauth2 access token could not be validated") {
		return false
	}
	if strings.Contains(text, "do not have an active") && strings.Contains(text, "subscription") || slices.Contains(subscribed, instance.Spec.Name) &&
		(strings.Contains(text, "out of available resources") || strings.Contains(text, "does not have permission")) {
		return true
	}
	if (status == 401 || status == 403) && (strings.Contains(text, "missing scopes:") || strings.Contains(text, "insufficient permissions")) {
		return true
	}
	if status != 403 {
		return false
	}
	return strings.Contains(text, "oauth authentication is currently not allowed for this organization") ||
		strings.Contains(text, "not allowed for this organization") ||
		strings.Contains(text, "organization has been disabled") ||
		strings.Contains(text, "insufficient_scope") ||
		strings.Contains(text, "entitlement") ||
		strings.Contains(text, "policy") && (strings.Contains(text, "denied") || strings.Contains(text, "blocked") || strings.Contains(text, "violation")) ||
		strings.Contains(text, "subscription") && (strings.Contains(text, "required") || strings.Contains(text, "does not include"))
}

// accountWideEntitlement reports whether an entitlement refusal disables the whole account or organization rather than just the requested model.
func accountWideEntitlement(text string) bool {
	return strings.Contains(text, "organization has been disabled") ||
		strings.Contains(text, "oauth authentication is currently not allowed for this organization") ||
		strings.Contains(text, "not allowed for this organization") ||
		strings.Contains(text, "do not have an active") && strings.Contains(text, "subscription")
}

// When a refusal says its limit lifts, otherwise the fallback
func resets(failure *provider.APIError, fallback time.Time) time.Time {
	if failure.RetryAfter > 0 {
		return time.Now().Add(failure.RetryAfter)
	}
	if delay, ok := Delay(failure.Message); ok {
		return time.Now().Add(delay)
	}
	return fallback
}

// Wait a refusal's text names before its limit lifts, false when it names none
func Delay(message string) (time.Duration, bool) {
	seconds := func(text string) float64 { n, _ := strconv.ParseFloat(text, 64); return n }
	if m := quotaDelay.FindStringSubmatch(message); m != nil {
		v := seconds(m[1])
		if strings.EqualFold(m[2], "ms") {
			v /= 1000
		}
		return time.Duration(v * float64(time.Second)), true
	}
	if m := retryAfter.FindStringSubmatch(message); m != nil {
		return time.Duration(seconds(m[1]) * float64(time.Second)), true
	}
	if m := resetsSeconds.FindStringSubmatch(message); m != nil {
		return time.Duration(seconds(m[1]) * float64(time.Second)), true
	}
	if m := resetsIn.FindStringSubmatch(message); m != nil && (m[1] != "" || m[2] != "" || m[3] != "") {
		return time.Duration((seconds(m[1])*3600 + seconds(m[2])*60 + seconds(m[3])) * float64(time.Second)), true
	}
	return 0, false
}

// Benches the account after a refusal: dead when the refusal is for good, otherwise exhausted until its limit lifts
func (r *Registry) exhaust(instance provider.Instance, account Account, failure *provider.APIError, forceDead bool) {
	reason := reasonOf(failure)
	dead := forceDead || failure.StatusCode == 401 && terminal[reason]
	var kept Status
	err := r.save(account, func(status *Status) {
		status.State, status.At, status.Code, status.Reason, status.Message = Exhausted, time.Now(), failure.StatusCode, reason, failure.Message
		status.Resets = resets(failure, time.Time{})
		if dead {
			status.State = Dead
		}
		kept = *status
	})
	if dead {
		log.Warn().Str("provider", instance.ID).Str("account", account.Name).Str("reason", reason).
			Msg("An account's sign-in was refused for good, so it is not used until it is signed in again")
	} else {
		log.Info().Str("provider", instance.ID).Str("account", account.Name).Int("status", failure.StatusCode).
			Msg("An account reached its limit, so the next one is tried")
	}
	if err != nil {
		log.Warn().Str("account", account.Fields.Prefix()).Err(err).Msg("An account's limit could not be kept")
	}
	r.benched(instance, account, kept)
}

// Hands over the hooks host, whose hooks hear of an account benched as it reached a limit or its sign-in was refused
func (c *Credentials) Hooking(host *hooks.Hooks) {
	c.pool.told = host
}

// Tells the hooks of the account's profile, in the background, that the account was benched: the provider, the account, when it is tried
// again, why, and the other accounts of the provider ready to take its place
func (r *Registry) benched(instance provider.Instance, account Account, status Status) {
	p := r.pool
	if p == nil || p.told == nil || p.config == nil || account.Fields.Profile() == "" {
		return
	}
	cfg := p.config.In(account.Fields.Profile())
	if !p.told.Has(cfg, hooks.AccountExhausted) {
		return
	}
	event := hooks.Benched{Provider: instance.ID, Account: hooks.Account{ID: account.Name, Name: instance.AccountTitle(account.Name)},
		Reason: status.Reason, Ready: []hooks.Account{}}
	if until := status.Until(r.sole(instance)); !until.IsZero() {
		at := until.Unix()
		event.Resets = &at
	}
	for _, name := range instance.Accounts {
		other := r.Status(Of(instance, name))
		if name != account.Name && other.State != Dead && (other.State != Exhausted || time.Now().After(other.Until(r.sole(instance)))) {
			event.Ready = append(event.Ready, hooks.Account{ID: name, Name: instance.AccountTitle(name)})
		}
	}
	go p.told.Fire(context.Background(), cfg, event)
}

// Holds the model back on the account until the time given
func (r *Registry) cool(account Account, model string, until time.Time) {
	if err := r.save(account, func(status *Status) { status.Cooldowns[model] = until }); err != nil {
		log.Warn().Str("account", account.Fields.Prefix()).Err(err).Msg("A model's limit could not be kept on its account")
	}
}

// Error code a refusal names in its body, such as invalid_grant or rate_limit_exceeded
var codeField = regexp.MustCompile(`"(?:code|type|error)"\s*:\s*"([a-z_]+)"`)

func reasonOf(failure *provider.APIError) string {
	if m := codeField.FindStringSubmatch(failure.Message); m != nil {
		return m[1]
	}
	if failure.StatusCode == 402 {
		return "billing"
	}
	return string(failure.Kind)
}
