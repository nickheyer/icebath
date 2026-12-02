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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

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
	// An account with nothing else to rotate to is tried again soon
	ttlSole = time.Minute
	// A model the account's plan doesn't include stays benched until its limits are reset by hand
	ttlEntitlement = 365 * 24 * time.Hour
	// Renewals of one account a run of refusals may try before its failure is left to the caller
	maxRenewals = 2
	// Longest a renewal may wait for another process renewing the same account
	renewWait = 25 * time.Second
)

// Reasons an OAuth refusal names that mean the credential is gone for good
var terminal = map[string]bool{"token_invalidated": true, "token_revoked": true, "invalid_token": true, "invalid_grant": true,
	"unauthorized_client": true, "refresh_token_reused": true}

// Codex refuses a model its ChatGPT plan doesn't include with this
const entitlementMarker = "model is not supported when using codex with a chatgpt account"

// Ways a refusal says when its limit lifts
var (
	quotaDelay    = regexp.MustCompile(`(?i)quotaResetDelay[:\s"]+(\d+(?:\.\d+)?)(ms|s)`)
	resetsIn      = regexp.MustCompile(`(?i)resets?\s+in\s+(?:(\d+(?:\.\d+)?)\s*(?:h|hr|hrs|hour|hours)\b\s*)?(?:(\d+(?:\.\d+)?)\s*(?:m|min|mins|minute|minutes)\b\s*)?(?:(\d+(?:\.\d+)?)\s*(?:s|sec|secs|second|seconds)\b)?`)
	retryAfter    = regexp.MustCompile(`(?i)retry\s+(?:after\s+)?(\d+(?:\.\d+)?)\s*(?:sec|secs|seconds|s\b)`)
	resetsSeconds = regexp.MustCompile(`(?i)resets_in_seconds\W{1,4}(\d+(?:\.\d+)?)`)
)

// Registrant whose credentials expire and that it renews, such as an OAuth sign in
type Renewer interface {
	// Whether the account's credential is close enough to expiring to be renewed before it is used
	Due(account Account) bool
	// Renews the account's credential now, keeping what it renewed in the account's fields or where the program it came from keeps it;
	// false when the account holds nothing it renews
	Renew(ctx context.Context, account Account) (bool, error)
}

// Registrant that knows refusals besides a 401 which renewing its credentials fixes, such as a Copilot token a model was moved off
type Staler interface {
	Stale(account Account, failure *provider.APIError) bool
}

// Registrant that can tell an account's limit lifted before the time it was given, such as a Codex plan whose window reset early
type Restorer interface {
	Restored(ctx context.Context, account Account) bool
}

// Registrant that can say why it has no credential for an account of a kind it keeps, such as what the token service it asked answered;
// false when it has nothing to say
type Explainer interface {
	Why(account Account) (string, bool)
}

// Why the account has no credential, as the first of its registrants with something to say says it, a registry nested in this one among
// them; false when none says
func (r *Registry) Why(account Account) (string, bool) {
	for _, registrant := range r.registrants {
		if explainer, ok := registrant.(Explainer); ok {
			if reason, ok := explainer.Why(account); ok {
				return reason, true
			}
		}
	}
	return "", false
}

// Why the account has no credential, as its registrant says; empty when none says
func (r *Registry) why(account Account) string {
	reason, _ := r.Why(account)
	return reason
}

// What the registries of one host share: the config they renew credentials under, the renewals and leases under way, and the renewals made
// behind a glance with the context they run in, which ends as the host closes
type pool struct {
	config   *config.Config
	mu       sync.Mutex
	renewing map[string]*sync.Mutex
	leases   map[string]int
	ctx      context.Context
	stop     context.CancelFunc
	behind   map[string]catchUp
	// Hooks that hear of an account benched, nil while none are handed over
	told *hooks.Hooks
}

// Renewal made behind a glance at one provider: whether it runs, and when it last ended
type catchUp struct {
	running bool
	ended   time.Time
}

func newPool() *pool {
	ctx, stop := context.WithCancel(context.Background())
	return &pool{renewing: map[string]*sync.Mutex{}, leases: map[string]int{}, ctx: ctx, stop: stop, behind: map[string]catchUp{}}
}

// Key of an account across every profile of the host: its profile, then the account, so accounts of the same name in two profiles never
// share a renewal or a count of leases
func key(account Account) string {
	if account.Name == "" {
		return account.Fields.Profile() + ":" + account.Provider.Settings.Prefix() + "#" + account.Spec()
	}
	return account.Fields.Profile() + ":" + account.Fields.Prefix()
}

// Holds the account for one renewal, in this process and across processes; the releaser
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
	folder := p.config.ProfileDir(cmp.Or(account.Fields.Profile(), p.config.Profile()))
	unlock, err := fsx.Lock(ctx, filepath.Join(folder, "locks", "credentials", hex.EncodeToString(sum[:8])+".lock"), renewWait)
	if err != nil {
		local.Unlock()
		return nil, err
	}
	return func() { unlock(); local.Unlock() }, nil
}

// What icebath last found of an account's limits
type Status struct {
	// Exhausted while it waits out a limit, Dead once its credential was refused for good, empty while nothing stands against it
	State   string
	At      time.Time
	Code    int
	Reason  string
	Message string
	// When the limit lifts, zero when the provider didn't say
	Resets time.Time
	// Models the account may not use until the time each gives, its other models unaffected
	Cooldowns map[string]time.Time
}

func millis(value any) time.Time {
	if ms := cast.ToInt64(value); ms > 0 {
		return time.UnixMilli(ms)
	}
	return time.Time{}
}

func stamp(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixMilli()
}

// Status kept in the account's fields
func StatusOf(account Account) Status {
	if account.Name == "" {
		return Status{}
	}
	stored := cast.ToStringMap(account.Fields.Get(providerconfig.Status))
	status := Status{State: cast.ToString(stored["state"]), At: millis(stored["at"]), Code: cast.ToInt(stored["code"]), Reason: cast.ToString(stored["reason"]),
		Message: cast.ToString(stored["message"]), Resets: millis(stored["resets"]), Cooldowns: map[string]time.Time{}}
	for _, row := range cast.ToSlice(stored["cooldowns"]) {
		entry := cast.ToStringMap(row)
		if model, until := cast.ToString(entry["model"]), millis(entry["until"]); model != "" && !until.IsZero() {
			status.Cooldowns[model] = until
		}
	}
	return status
}

// Keeps the status in the account's fields, none when nothing stands against it
func (s Status) save(account Account) error {
	if account.Name == "" {
		return nil
	}
	var cooldowns []any
	for model, until := range s.Cooldowns {
		if time.Now().Before(until) {
			cooldowns = append(cooldowns, map[string]any{"model": model, "until": until.UnixMilli()})
		}
	}
	if s.State == "" && len(cooldowns) == 0 {
		return account.Fields.Set(providerconfig.Status, nil)
	}
	stored := map[string]any{"state": s.State, "at": stamp(s.At), "code": s.Code, "reason": s.Reason, "message": s.Message, "resets": stamp(s.Resets)}
	if len(cooldowns) > 0 {
		stored["cooldowns"] = cooldowns
	}
	return account.Fields.Set(providerconfig.Status, stored)
}

// Wait of a limit with no end given, by what refused the account and whether it has another to rotate to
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

// When the model may be used with the account again, zero when nothing holds it back; for no model, the latest of every model held back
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
	status := StatusOf(account)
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

// Whether the provider has at most one account whose credential may still work, which then has nothing to rotate to
func (r *Registry) sole(instance provider.Instance) bool {
	live := 0
	for _, name := range instance.Accounts {
		if StatusOf(Of(instance, name)).State != Dead {
			live++
		}
	}
	return live <= 1
}

// Clears what stands against the account: its limit and its held back models, the reset another process sees too. Whether there was any
func Reset(account Account) (bool, error) {
	status := StatusOf(account)
	if status.State == "" && len(status.Cooldowns) == 0 {
		return false, nil
	}
	return true, Status{}.save(account)
}

// Accounts the profile's choice puts first, and the ones a provider held to one account moves on to when it may. The credential outside
// the accounts comes after them where every account is tried in order, and where a provider held to one account moves on to the accounts
// outside the rotation. Turning is which of the two the accounts that take turns are, 0 or 1, the rotation order picking among them; -1
// when neither is, and each is tried in its order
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

// Account a request for the model goes out with, by the profile's choice among the provider's accounts, the rotation order picking among
// the accounts that take turns, and its credential. Accounts named in skip are left out. With renew, a credential about to expire is
// renewed and a limit that lifted early is found and cleared; without, everything is read as it is kept, so a view of the provider changes
// nothing another process or program shares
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
			account = pick(instance, usable)
		}
		return account, credentials[account.Name], nil
	}
	if len(stopped) > 0 {
		return Account{}, Credential{}, refusal(instance, stopped, "")
	}
	return Account{}, Credential{}, r.unconnected(instance)
}

// Why a provider can't take a request now: whole, as a refusal of the request says it; as the first line of its page says it, the one
// thing wrong and the one thing to do; and the other way out, said in the pane of the option whose setting is named below the provider
type Unready struct {
	Text, Short string
	Instead, Of string
}

func (u *Unready) Error() string { return u.Text }

// Why none of the accounts the provider may take has a credential to use, nor the credential outside them where it may take that, and
// what to do
func (r *Registry) unconnected(instance provider.Instance) error {
	label := instance.Label()
	if !instance.Pinned {
		if instance.Rotate {
			return &Unready{Text: fmt.Sprintf("None of the accounts that %s takes turns between can sign in. Connect them again, or let others take "+
				"turns.", label), Short: "None of the accounts that take turns can sign in. Connect one again.",
				Instead: "Every account in order would also try the accounts that don't take turns.", Of: providerconfig.Account}
		}
		return &Unready{Text: fmt.Sprintf("None of the accounts of %s can sign in, and %s finds no API key or sign-in outside them. Connect an "+
			"account again.", label, label), Short: "None of the accounts can sign in. Connect one again."}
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
		return "icebath can't find the sign-in of " + program + " that " + title + " uses. Sign in to " + program + " again."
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
		return "uses the sign-in of " + cmp.Or(strings.TrimSpace(account.Fields.WrittenString(providerconfig.Program)), account.Program()) +
			" on this computer, and icebath can't find it"
	case account.Holds():
		return "keeps nothing that can sign in"
	}
	return "holds no API key or sign-in"
}

// Credential outside the accounts as a sentence names it: the key in a variable, or the sign-in another program keeps on this computer
func Words(credential Credential) string {
	switch credential.Origin {
	case Environment:
		return "the API key in " + credential.Source
	case External:
		return "the sign-in of " + credential.Source + " on this computer"
	}
	return "the credential it finds"
}

// Why the account has no credential to use now, in sentences about it, empty while it has one: the program or service it signs in with
// as its registrant says, the variable it reads its key from unset, what it keeps unusable, or nothing kept at all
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

// Whether a request can go to the provider now: nil when it can, else why not in words a person acts on. With the account it goes out
// with, the one with no name being the credential outside the accounts, and that credential, which a server of your own may do without.
// With wires given, a provider whose API is none that icebath sends is not ready either. Read from what is kept alone: nothing is renewed,
// probed or written, so the screens that show it never renew a sign-in another process or program shares, the request renewing it instead
func (r *Registry) Ready(instance provider.Instance, wires map[provider.APIMode]provider.Factory) (Account, Credential, error) {
	route := base(instance, "")
	if !instance.Known {
		return Account{}, Credential{}, unknown(instance)
	}
	if _, wired := wires[instance.Spec.Mode]; wires != nil && !wired {
		return Account{}, Credential{}, fmt.Errorf("%s takes requests in the %s format, which icebath can't send yet.", instance.Label(),
			format(instance.Spec.Mode))
	}
	account, credential, err := r.choose(context.Background(), instance, route.Model, false)
	if err != nil {
		return account, credential, err
	}
	if _, err := r.routed(instance, route, account, credential, &episode{renewals: map[string]int{}}); err != nil {
		return account, credential, err
	}
	return account, credential, nil
}

// Refusal of a provider whose kind no plugin registers
func unknown(instance provider.Instance) error {
	return fmt.Errorf("%s is a kind of provider, %s, that no plugin of icebath knows.", instance.Label(), instance.Spec.Name)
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

// Whether the account can take a request for the model now; what stops it when something does. With renew, its credential is renewed when
// due and a limit that lifted, on time or early as its registrant can tell, is cleared; without, a limit holds until the time it was given
func (r *Registry) usable(ctx context.Context, account Account, model string, sole, renew bool) (Credential, bool, *blocked) {
	if renew {
		r.renewDue(ctx, account)
	}
	credential, ok := r.Credential(account)
	if !ok || credential.APIKey == "" && credential.Sign == nil {
		return credential, false, nil
	}
	status := StatusOf(account)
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
		status.State, status.At, status.Code, status.Reason, status.Message, status.Resets = "", time.Time{}, 0, "", "", time.Time{}
		if err := status.save(account); err != nil {
			log.Warn().Str("account", account.Fields.Prefix()).Err(err).Msg("An account's lifted limit could not be cleared")
		}
	}
	return credential, true, nil
}

// One of the usable accounts by the provider's rotation strategy, in the order they are tried
func pick(instance provider.Instance, usable []Account) Account {
	switch instance.Settings.GetString(providerconfig.Strategy) {
	case providerconfig.Random:
		return usable[rand.IntN(len(usable))]
	case providerconfig.LeastUsed:
		return slices.MinFunc(usable, func(a, b Account) int {
			return cmp.Compare(a.Fields.GetInt(providerconfig.Requests), b.Fields.GetInt(providerconfig.Requests))
		})
	case providerconfig.RoundRobin:
		return slices.MinFunc(usable, func(a, b Account) int {
			return cmp.Compare(cast.ToInt64(a.Fields.Get(providerconfig.Used)), cast.ToInt64(b.Fields.Get(providerconfig.Used)))
		})
	}
	return usable[0]
}

// Error naming why no account of the provider can be used now and what to do about it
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
		return cmp.Or(b.status.Reason, b.status.Message, statusText(b.status.Code))
	}
	if len(stopped) == 1 && instance.Pinned {
		b := stopped[0]
		if b.status.State == Dead {
			return &Unready{Text: fmt.Sprintf("The account %s of %s can't sign in any more: %s. Connect it again.", b.account, label,
				strings.TrimSuffix(why(b), ".")), Short: b.account + " can't sign in any more. Connect it again."}
		}
		until := b.until.Local().Format("15:04")
		return &Unready{Text: fmt.Sprintf("The account %s of %s has reached its limit until %s: %s. Pick another account, or set When an account "+
			"runs out to Move on.", b.account, label, until, strings.TrimSuffix(why(b), ".")),
			Short:   b.account + " reached its limit until " + until + ". Pick another account to go on.",
			Instead: "Move on would go on with the next account by itself.", Of: providerconfig.OnExhausted}
	}
	var next time.Time
	for _, b := range stopped {
		if !b.until.IsZero() && (next.IsZero() || b.until.Before(next)) {
			next = b.until
		}
	}
	if next.IsZero() {
		return &Unready{Text: fmt.Sprintf("No account of %s can be used, because the sign-in of each was refused for good. Connect one of them "+
			"again.", label), Short: "The sign-in of every account was refused. Connect one again."}
	}
	until := next.Local().Format("15:04")
	return &Unready{Text: fmt.Sprintf("Every account of %s is at its limit, and the first frees up at %s. Add another account, or forget the "+
		"limit of one.", label, until), Short: "Every account reached its limit until " + until + ". Add another account."}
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
	for _, registrant := range r.registrants {
		if renewer, ok := registrant.(Renewer); ok && renewer.Due(account) {
			return true
		}
	}
	return false
}

func (r *Registry) Renew(ctx context.Context, account Account) (bool, error) {
	for _, registrant := range r.registrants {
		if renewer, ok := registrant.(Renewer); ok {
			if renewed, err := renewer.Renew(ctx, account); renewed || err != nil {
				return renewed, err
			}
		}
	}
	return false, nil
}

func (r *Registry) Stale(account Account, failure *provider.APIError) bool {
	for _, registrant := range r.registrants {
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
	for _, registrant := range r.registrants {
		if restorer, ok := registrant.(Restorer); ok && restorer.Restored(ctx, account) {
			return true
		}
	}
	return false
}

// Error of an account whose credential nothing renews
var ErrNotRenewable = errors.New("Nothing renews this account, because it is an API key or a sign-in that can't renew itself.")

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
			status := StatusOf(account)
			status.State, status.At, status.Reason, status.Message = Dead, time.Now(), cmp.Or(failure.Code, "invalid_grant"), failure.Message
			if saved := status.save(account); saved != nil {
				return errors.Join(err, saved)
			}
		}
		return err
	case !renewed:
		return ErrNotRenewable
	}
	if account.Name == "" {
		return nil
	}
	// A renewed sign-in clears the limit its old token ran into
	status := StatusOf(account)
	if status.State == Dead || status.Code == 401 {
		status.State, status.At, status.Code, status.Reason, status.Message, status.Resets = "", time.Time{}, 0, "", "", time.Time{}
		return status.save(account)
	}
	return nil
}

// What one run of requests learned of its refusals: whether a limit was already given one more try, and the renewals of each account
type episode struct {
	mu       sync.Mutex
	retried  bool
	renewals map[string]int
}

// Route of a request to the provider with the account the profile's choice and rotation give for the model, renewed when due, and a
// keeper that renews it or moves on to the next account when the provider refuses it
func (r *Registry) Route(instance provider.Instance, model string) (provider.Route, error) {
	route := base(instance, model)
	if !instance.Known {
		return route, unknown(instance)
	}
	account, credential, err := r.choose(context.Background(), instance, route.Model, true)
	if err != nil {
		return route, err
	}
	return r.routed(instance, route, account, credential, &episode{renewals: map[string]int{}})
}

// Route of a request to the provider with one account, held to it whatever the profile's choice, for a session pinned to it
func (r *Registry) RouteWith(instance provider.Instance, model, name string) (provider.Route, error) {
	route := base(instance, model)
	if !instance.Known {
		return route, unknown(instance)
	}
	if !slices.Contains(instance.Accounts, name) {
		return route, fmt.Errorf("%s has no account named %s.", instance.Label(), name)
	}
	pinned := instance
	pinned.Account, pinned.Pinned, pinned.Rotate = name, true, false
	account, credential, err := r.choose(context.Background(), pinned, route.Model, true)
	if err != nil {
		return route, err
	}
	return r.routed(pinned, route, account, credential, &episode{renewals: map[string]int{}})
}

// Route a request for the model would take now, as Route gives it but read from what is kept alone: nothing renewed, probed or written,
// and no keeper, so a screen that shows it, or a reading of the account's usage on the way to one, never renews a sign-in another process
// or program shares
func (r *Registry) Peek(instance provider.Instance, model string) (provider.Route, error) {
	route := base(instance, model)
	if !instance.Known {
		return route, unknown(instance)
	}
	account, credential, err := r.choose(context.Background(), instance, route.Model, false)
	if err != nil {
		return route, err
	}
	route, err = r.routed(instance, route, account, credential, &episode{renewals: map[string]int{}})
	route.Keeper = nil
	return route, err
}

// Fewest time between two renewals made behind a glance at one provider, and the most providers whose last one is remembered
const (
	catchUpGap   = 30 * time.Second
	catchUpLimit = 256
)

// Route a request for the model would take now, as Peek reads it, for a page that shows whether the provider can be used rather than a
// request about to go out: nothing is renewed, probed or written while the page waits. When an account the route may take has a sign-in
// due for renewal, or a limit that lifted or that its registrant may tell lifted early, what the next request would do of that is done
// behind, as that request would do it and kept where it would keep it, so the next look shows it: one at a time for each provider, at
// most once in half a minute, and ended as the host closes
func (r *Registry) Glance(instance provider.Instance, model string) (provider.Route, error) {
	route, err := r.Peek(instance, model)
	if instance.Known {
		r.catchUp(instance, base(instance, model).Model)
	}
	return route, err
}

// Starts behind the renewals and the checks of limits the next request to the provider would make, when an account it may take has one to
// make and none runs or ended a moment ago for the provider
func (r *Registry) catchUp(instance provider.Instance, model string) {
	if r.pool == nil || r.pool.ctx.Err() != nil || !r.lagging(instance) {
		return
	}
	k := key(Outside(instance))
	now := time.Now()
	r.pool.mu.Lock()
	last := r.pool.behind[k]
	if last.running || now.Sub(last.ended) < catchUpGap {
		r.pool.mu.Unlock()
		return
	}
	for other, job := range r.pool.behind {
		if !job.running && now.Sub(job.ended) >= catchUpGap {
			delete(r.pool.behind, other)
		}
	}
	if len(r.pool.behind) >= catchUpLimit {
		r.pool.mu.Unlock()
		return
	}
	r.pool.behind[k] = catchUp{running: true}
	r.pool.mu.Unlock()
	go func() {
		defer func() {
			r.pool.mu.Lock()
			r.pool.behind[k] = catchUp{ended: time.Now()}
			r.pool.mu.Unlock()
		}()
		r.choose(r.pool.ctx, instance, model, true)
	}()
}

// Whether an account the provider may take has something the next request would do before it goes out: a sign-in its registrant says is
// due for renewal, or a limit with an end, which that request clears once it passed or its registrant tells it lifted early
func (r *Registry) lagging(instance provider.Instance) bool {
	if len(instance.Accounts) == 0 {
		return r.Due(Outside(instance))
	}
	first, spare, _ := rows(instance)
	sole := r.sole(instance)
	for _, account := range slices.Concat(first, spare) {
		if r.Due(account) || !StatusOf(account).Until(sole).IsZero() {
			return true
		}
	}
	return false
}

// Route of the kind as the provider has it, before any credential, its model named as the kind names it
func base(instance provider.Instance, model string) provider.Route {
	spec := instance.Spec
	return provider.Route{Provider: instance.ID, Spec: spec.Name, Model: spec.NativeModel(cmp.Or(model, spec.DefaultModel)), BaseURL: spec.BaseURL,
		Address: instance.Address, Headers: spec.Headers, Mode: spec.Mode, Auth: spec.Auth, Local: spec.Local}
}

// The route with the account's credential and the keeper of both
func (r *Registry) routed(instance provider.Instance, route provider.Route, account Account, credential Credential, ep *episode) (provider.Route, error) {
	route.APIKey = credential.APIKey
	route.BaseURL = cmp.Or(credential.BaseURL, route.BaseURL)
	// An address the account's own settings give is shown as they write it; one made from the provider's keeps the provider's
	if credential.BaseURL != "" && credential.Address.Read != "" {
		route.Address = credential.Address
	}
	route.Auth = cmp.Or(credential.Auth, route.Auth)
	route.Account = account.Name
	route.Sign = credential.Sign
	route.Region = credential.Region
	route.Endpoint = credential.Endpoint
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
	route.Mode = mode(instance, route.Model, route.Mode)
	if instance.Spec.Route != nil {
		route = instance.Spec.Route(route, instance.Settings)
	}
	if route.BaseURL == "" {
		return route, fmt.Errorf("%s needs the address of its server.", instance.Label())
	}
	// What the provider adds to every request of the route, its kind's variables and its own Headers, over the kind's headers and under the
	// credential's; one that can't be sent refuses the route in words
	additions, err := instance.Spec.Additional(instance.Settings, route.BaseURL, credential.APIKey != "" || credential.Sign != nil, credential.Sign != nil)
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
			Sent: func() { r.sent(instance, account) },
			Lifted: func() {
				if _, err := Reset(account); err != nil {
					log.Warn().Str("account", account.Fields.Prefix()).Err(err).Msg("An account's lifted limit could not be cleared")
				}
			},
			Recover: func(ctx context.Context, failure *provider.APIError) (provider.Route, bool) {
				return r.recover(ctx, instance, model, account, credential.APIKey, ep, failure)
			},
		}
	}
	return route, nil
}

// API a request for the model takes: the Agent Client Protocol for a provider that is a program, which answers the one way its program
// does whatever a setting names; else the one the provider's settings name, unless that is Responses for a model its kind serves only
// over chat completions; else the kind's for the model, else the route's
func mode(instance provider.Instance, model string, current provider.APIMode) provider.APIMode {
	if instance.Spec.Mode == provider.ModeACP {
		return provider.ModeACP
	}
	var perModel provider.APIMode
	if instance.Spec.PerModelMode != nil && model != "" {
		perModel = instance.Spec.PerModelMode(model)
	}
	if configured := instance.Settings.GetString(providerconfig.APIMode); provider.KnownMode(configured) {
		if provider.APIMode(configured) == provider.ModeCodexResponses && perModel == provider.ModeChatCompletions {
			return provider.ModeChatCompletions
		}
		return provider.APIMode(configured)
	}
	return cmp.Or(perModel, current)
}

// Counts a request that went out with the account, for the strategies that pick by use
func (r *Registry) sent(instance provider.Instance, account Account) {
	if account.Name == "" {
		return
	}
	var err error
	switch instance.Settings.GetString(providerconfig.Strategy) {
	case providerconfig.LeastUsed:
		err = account.Fields.Set(providerconfig.Requests, account.Fields.GetInt(providerconfig.Requests)+1)
	case providerconfig.RoundRobin:
		err = account.Fields.Set(providerconfig.Used, time.Now().UnixMilli())
	}
	if err != nil {
		log.Warn().Str("account", account.Fields.Prefix()).Err(err).Msg("A request could not be counted on its account")
	}
}

// Route to send a refused request again with: the account's credential renewed after a 401 or a stale credential, else the next account
// after its limit; false when nothing would do better
func (r *Registry) recover(ctx context.Context, instance provider.Instance, model string, account Account, used string, ep *episode,
	failure *provider.APIError) (provider.Route, bool) {
	ep.mu.Lock()
	defer ep.mu.Unlock()
	text := strings.ToLower(failure.Message)
	status := failure.StatusCode
	// A plugin's classification decides whether the account is rotated past
	if failure.Rotate != nil {
		if !*failure.Rotate || account.Name == "" {
			return provider.Route{}, false
		}
		r.exhaust(instance, account, failure)
		return r.next(instance, model, account, ep)
	}
	switch {
	case status == 401 || status == 403 || failure.Kind == provider.ErrAuth:
		if entitlement(instance, status, text) {
			log.Info().Str("provider", instance.ID).Int("status", status).
				Msg("An entitlement refusal can't be fixed by renewing the sign-in")
			return provider.Route{}, false
		}
		if route, ok := r.renewed(ctx, instance, model, account, used, ep); ok {
			return route, true
		}
		if account.Name == "" {
			return provider.Route{}, false
		}
		r.exhaust(instance, account, failure)
		return r.next(instance, model, account, ep)
	case status == 402:
		if account.Name == "" {
			return provider.Route{}, false
		}
		r.exhaust(instance, account, failure)
		return r.next(instance, model, account, ep)
	case status == 400 && strings.Contains(text, entitlementMarker):
		if account.Name == "" || model == "" {
			return provider.Route{}, false
		}
		r.cool(account, model, time.Now().Add(ttlEntitlement))
		return r.next(instance, model, account, ep)
	case status == 429 || failure.Kind == provider.ErrRateLimit:
		if account.Name == "" || instance.Spec.Aggregator && (strings.Contains(text, "upstream") || strings.Contains(text, "provider_name")) {
			return provider.Route{}, false
		}
		// Anthropic limits one model of an account at a time, so only that model waits
		if instance.Spec.Mode == provider.ModeAnthropicMessages && model != "" && !strings.Contains(text, "billing") && !strings.Contains(text, "credit") {
			r.cool(account, model, resets(failure, time.Now().Add(ttl(429, "", r.sole(instance)))))
			return r.next(instance, model, account, ep)
		}
		usage := strings.Contains(text, "usage_limit_reached") || strings.Contains(text, "gousagelimit") || strings.Contains(text, "usage limit")
		if StatusOf(account).State != Exhausted && !usage && !ep.retried {
			ep.retried = true
			return provider.Route{}, false
		}
		r.exhaust(instance, account, failure)
		return r.next(instance, model, account, ep)
	case r.Stale(account, failure):
		return r.renewed(ctx, instance, model, account, used, ep)
	}
	return provider.Route{}, false
}

// The account's route with its credential renewed, at most twice in a run of refusals
func (r *Registry) renewed(ctx context.Context, instance provider.Instance, model string, account Account, used string, ep *episode) (provider.Route, bool) {
	if ep.renewals[account.Name] >= maxRenewals {
		log.Warn().Str("provider", instance.ID).Str("account", account.Name).
			Msg("A sign-in is still refused after renewing it, so the failure is left to the fallbacks")
		return provider.Route{}, false
	}
	ep.renewals[account.Name]++
	if err := r.refresh(ctx, account, true, used); err != nil {
		if !errors.Is(err, ErrNotRenewable) {
			log.Warn().Str("provider", instance.ID).Str("account", account.Name).Err(err).Msg("A refused sign-in could not be renewed")
		}
		return provider.Route{}, false
	}
	credential, ok := r.Credential(account)
	if !ok {
		return provider.Route{}, false
	}
	route, err := r.routed(instance, base(instance, model), account, credential, ep)
	return route, err == nil
}

// Route with the next account the provider may take for the model, leaving out the one that failed
func (r *Registry) next(instance provider.Instance, model string, failed Account, ep *episode) (provider.Route, bool) {
	account, credential, err := r.choose(context.Background(), instance, model, true, failed.Name)
	if err != nil || account.Name == failed.Name {
		return provider.Route{}, false
	}
	log.Info().Str("provider", instance.ID).Str("from", failed.Name).Str("to", account.Name).Msg("Moved on to the next account")
	route, err := r.routed(instance, base(instance, model), account, credential, ep)
	return route, err == nil
}

// Whether a refusal says the account lacks a subscription or permission that no renewal brings back
func entitlement(instance provider.Instance, status int, text string) bool {
	if strings.Contains(text, "[wke=unauthenticated:") || strings.Contains(text, "oauth2 access token could not be validated") {
		return false
	}
	if strings.Contains(text, "do not have an active grok subscription") || strings.Contains(text, "grok") &&
		(strings.Contains(text, "out of available resources") || strings.Contains(text, "does not have permission")) {
		return true
	}
	if status != 403 {
		return false
	}
	return strings.Contains(text, "oauth authentication is currently not allowed for this organization") ||
		instance.Spec.Mode == provider.ModeAnthropicMessages && instance.Spec.Name == "anthropic" || instance.Spec.Name == "xai-oauth"
}

// When a refusal says its limit lifts, else the fallback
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

// Benches the account after a refusal: dead when the refusal is for good, else exhausted until its limit lifts
func (r *Registry) exhaust(instance provider.Instance, account Account, failure *provider.APIError) {
	status := StatusOf(account)
	reason := reasonOf(failure)
	status.State, status.At, status.Code, status.Reason, status.Message = Exhausted, time.Now(), failure.StatusCode, reason, failure.Message
	status.Resets = resets(failure, time.Time{})
	if failure.StatusCode == 401 && terminal[reason] {
		status.State = Dead
		log.Warn().Str("provider", instance.ID).Str("account", account.Name).Str("reason", reason).
			Msg("An account's sign-in was refused for good, so it leaves the rotation until it is signed in again")
	} else {
		log.Info().Str("provider", instance.ID).Str("account", account.Name).Int("status", failure.StatusCode).
			Msg("An account reached its limit, so the next one is tried")
	}
	if err := status.save(account); err != nil {
		log.Warn().Str("account", account.Fields.Prefix()).Err(err).Msg("An account's limit could not be kept")
	}
	r.benched(instance, account, status)
}

// Hands over the hooks host, whose hooks hear of an account benched as it reached a limit or its sign-in was refused
func (c *Credentials) Hooking(host *hooks.Hooks) {
	c.pool.told = host
}

// Tells the hooks of the account's profile, in the background, that the account was benched: the provider, the account, when it is tried
// again, why, and the other accounts of the provider ready to take its place
func (r *Registry) benched(instance provider.Instance, account Account, status Status) {
	p := r.pool
	if p == nil || p.told == nil || p.config == nil {
		return
	}
	cfg := p.config.In(cmp.Or(account.Fields.Profile(), p.config.Profile()))
	if !p.told.Has(cfg, hooks.LoginExhausted) {
		return
	}
	event := hooks.Benched{Provider: instance.ID, Login: hooks.Login{ID: account.Name, Name: account.Name}, Reason: status.Reason,
		Ready: []hooks.Login{}}
	if until := status.Until(r.sole(instance)); !until.IsZero() {
		at := until.Unix()
		event.Resets = &at
	}
	for _, name := range instance.Accounts {
		other := StatusOf(Of(instance, name))
		if name != account.Name && other.State != Dead && (other.State != Exhausted || time.Now().After(other.Until(r.sole(instance)))) {
			event.Ready = append(event.Ready, hooks.Login{ID: name, Name: name})
		}
	}
	go p.told.Fire(context.Background(), cfg, event)
}

// Holds the model back on the account until the time given
func (r *Registry) cool(account Account, model string, until time.Time) {
	status := StatusOf(account)
	status.Cooldowns[model] = until
	if err := status.save(account); err != nil {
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

// Holds an account of the provider for one stream of requests, such as a delegated agent's, so that parallel ones spread across the
// accounts: the one asked for, else the usable one least held. Its route and the releaser
func (r *Registry) Lease(instance provider.Instance, model, name string) (provider.Route, func(), error) {
	if name == "" && len(instance.Accounts) > 1 && r.pool != nil {
		r.pool.mu.Lock()
		held := map[string]int{}
		for _, account := range instance.Accounts {
			held[account] = r.pool.leases[key(Of(instance, account))]
		}
		r.pool.mu.Unlock()
		order := slices.Clone(instance.Accounts)
		slices.SortStableFunc(order, func(a, b string) int { return cmp.Compare(held[a], held[b]) })
		first, spare, _ := rows(instance)
		taken := slices.Concat(first, spare)
		for _, account := range order {
			if slices.ContainsFunc(taken, func(other Account) bool { return other.Name == account }) {
				if _, ok, _ := r.usable(context.Background(), Of(instance, account), model, r.sole(instance), true); ok {
					name = account
					break
				}
			}
		}
	}
	var route provider.Route
	var err error
	if name == "" {
		route, err = r.Route(instance, model)
	} else {
		route, err = r.RouteWith(instance, model, name)
	}
	if err != nil || route.Account == "" || r.pool == nil {
		return route, func() {}, err
	}
	k := key(Of(instance, route.Account))
	r.pool.mu.Lock()
	r.pool.leases[k]++
	r.pool.mu.Unlock()
	var once sync.Once
	return route, func() {
		once.Do(func() {
			r.pool.mu.Lock()
			defer r.pool.mu.Unlock()
			if r.pool.leases[k]--; r.pool.leases[k] <= 0 {
				delete(r.pool.leases, k)
			}
		})
	}, nil
}
