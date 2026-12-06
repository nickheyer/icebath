package codeassist

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

// Fields of an account of a Code Assist sign-in, below its name
const (
	AccessToken  = "access_token"
	RefreshToken = "refresh_token"
	IDToken      = "id_token"
	// When the access token stops working, as RFC 3339
	Expiry = "expiry"
	Email  = "email"
	// Code Assist project the account's requests are made for, the tier it is in and the plan it is on
	Project   = "project"
	TierField = "tier"
	Plan      = "plan"
	Scope     = "scope"
	// When the tokens were last renewed
	LastRefresh = "last_refresh"
	// Why the last setup of the account failed, and when it did, so it isn't asked again at once
	SetupProblem = "setup_problem"
	SetupAt      = "setup_at"
	// Mark of the borrowed refresh token the account's own access token was renewed with
	Renewed = "renewed_from"
)

// How long before its expiry an access token is renewed
const skew = 5 * time.Minute

// How long a setup that failed waits before it is tried again
const setupBackoff = 10 * time.Minute

// Longest a renewal of a sign-in and the setup after it take
const renewWait = 45 * time.Second

// AccountSettings are the fields an account of a Code Assist sign-in keeps
func AccountSettings() []config.Setting {
	return []config.Setting{
		{Key: AccessToken, Title: "Access token", About: "Your Google sign-in token.", Default: "", Secret: true, Internal: true},
		{Key: RefreshToken, Title: "Refresh token", About: "Your token that renews the sign-in before it expires.", Default: "", Secret: true,
			Internal: true},
		{Key: IDToken, Title: "ID token", About: "Token with the signed-in identity.", Default: "", Secret: true, Internal: true},
		{Key: Expiry, Title: "Expires", About: "When the sign-in token expires.", Default: "", Internal: true},
		{Key: Email, Title: "Email", About: "The Google account signed in.", Default: "", Internal: true},
		{Key: Project, Title: "Code Assist project", About: "Google Cloud project the account's requests are made for.", Default: "", Internal: true},
		{Key: TierField, Title: "Tier", About: "The account's Code Assist tier.", Default: "", Internal: true},
		{Key: Plan, Title: "Plan", About: "The Google plan the account is on.", Default: "", Internal: true},
		{Key: Scope, Title: "Scopes", About: "What Google let the sign-in do.", Default: "", Internal: true},
		{Key: LastRefresh, Title: "Last renewed", About: "When the sign-in tokens were last renewed.", Default: "", Internal: true},
		{Key: SetupProblem, Title: "Setup problem", About: "Why Google's last setup of the account failed.", Default: "", Internal: true},
		{Key: SetupAt, Title: "Setup tried", About: "When the last setup of the account failed.", Default: "", Internal: true},
		{Key: Renewed, Title: "Renewed from", About: "Mark of the program sign-in the account's token was renewed with.", Default: "",
			Internal: true},
	}
}

// What a provider of a Code Assist kind signs in and sets its accounts up with
type Kind struct {
	Client Client
	// Per-account OAuth client, when provider settings affect its requests
	AccountClient func(account credentials.Account) Client
	Rules         Rules
	// The API as the account's provider calls it
	API func(account credentials.Account) API
	// Project the user asks the account's requests to be made in, empty for the one Google gives
	Wanted func(account credentials.Account) string
	// Headers every request of the account carries, such as the program's user agent; nil for none
	Headers func(account credentials.Account) map[string]string
}

func (k Kind) client(account credentials.Account) Client {
	if k.AccountClient != nil {
		return k.AccountClient(account)
	}
	return k.Client
}

// Headers every request of the account carries
func (k Kind) headers(account credentials.Account) map[string]string {
	if k.Headers == nil {
		return nil
	}
	return k.Headers(account)
}

// Fields an account keeps of tokens a sign-in or a renewal gave, those it was given only
func (t Tokens) Fields() map[string]any {
	fields := map[string]any{AccessToken: t.Access, Expiry: t.Expiry.UTC().Format(time.RFC3339), LastRefresh: time.Now().UTC().Format(time.RFC3339)}
	for key, value := range map[string]string{RefreshToken: t.Refresh, IDToken: t.ID, Email: t.Email, Scope: t.Scope} {
		if value != "" {
			fields[key] = value
		}
	}
	return fields
}

// Fields an account keeps of its setup, the problem of an earlier one cleared
func (a Account) Fields() map[string]any {
	return map[string]any{Project: a.Project, TierField: a.Tier, Plan: a.Plan, SetupProblem: nil, SetupAt: nil}
}

// SignIn signs a Google account in with the client and sets up its Code Assist, giving the fields of the account it makes
func (k Kind) SignIn(p *credentials.Prompter, flow string, api API, wanted string) (credentials.Signed, error) {
	tokens, err := SignIn(p, k.Client, flow)
	if err != nil {
		return credentials.Signed{}, err
	}
	p.Say("Setting up Code Assist for the account with Google.")
	setup, err := api.Setup(p.Ctx, p.Env, tokens.Access, wanted, k.Rules)
	if err != nil {
		return credentials.Signed{}, setupError(k.Client.Spec, err)
	}
	fields := tokens.Fields()
	for key, value := range setup.Fields() {
		if value != nil {
			fields[key] = value
		}
	}
	if setup.Plan != "" {
		p.Say("Signed in on the plan %s.", setup.Plan)
	}
	return credentials.Signed{Fields: fields, Identity: tokens.Email}, nil
}

// A setup's failure as the failure of a sign-in
func setupError(spec string, err error) error {
	var setup *SetupError
	if errors.As(err, &setup) {
		return credentials.Failed(spec, "code_assist_setup", setup.Message, false, err)
	}
	return err
}

// When a field written as RFC 3339 says, zero for none
func when(fields config.View, key string) time.Time {
	at, err := time.Parse(time.RFC3339, strings.TrimSpace(fields.GetString(key)))
	if err != nil {
		return time.Time{}
	}
	return at
}

// Whether a token that expires then is to be renewed now
func expiring(expires time.Time) bool {
	return !expires.IsZero() && time.Now().Add(skew).After(expires)
}

// Whether the account has no project and its setup may be tried, not having failed a moment ago
func unset(account credentials.Account) bool {
	if strings.TrimSpace(account.Fields.GetString(Project)) != "" {
		return false
	}
	failed := when(account.Fields, SetupAt)
	return failed.IsZero() || time.Since(failed) > setupBackoff
}

// Sets the account up with Google when it has no project yet, adding what was found to the fields to write, or the problem it ran into
func (k Kind) setup(ctx context.Context, account credentials.Account, token string, fields map[string]any) error {
	if strings.TrimSpace(account.Fields.GetString(Project)) != "" {
		return nil
	}
	setup, err := k.API(account).Setup(ctx, account.Fields.Getenv, token, k.Wanted(account), k.Rules)
	if err != nil {
		var problem *SetupError
		message := err.Error()
		if errors.As(err, &problem) {
			message = problem.Message
		}
		fields[SetupProblem], fields[SetupAt] = message, time.Now().UTC().Format(time.RFC3339)
		return setupError(k.Client.Spec, err)
	}
	for key, value := range setup.Fields() {
		fields[key] = value
	}
	return nil
}

// Why an account signed in has no credential yet: its setup's problem, or that it has none yet
func (k Kind) why(account credentials.Account) string {
	if problem := strings.TrimSpace(account.Fields.GetString(SetupProblem)); problem != "" {
		return problem
	}
	return "Google hasn't given the account a Code Assist project yet. It is asked for the next time the account is used."
}

// Source gives the sign-ins of icebath's own of a Code Assist kind, renewed with their refresh tokens, each set up with Google before its
// first request
type Source struct {
	Kind Kind
}

func (s Source) mine(account credentials.Account) bool {
	return account.Spec() == s.Kind.Client.Spec && account.Name != "" && account.Program() == ""
}

func (s Source) Credential(account credentials.Account) (credentials.Credential, bool) {
	if !s.mine(account) {
		return credentials.Credential{}, false
	}
	token, project := strings.TrimSpace(account.Fields.GetString(AccessToken)), strings.TrimSpace(account.Fields.GetString(Project))
	if token == "" || project == "" {
		return credentials.Credential{}, false
	}
	return credentials.Credential{APIKey: token, Auth: provider.AuthOAuth, Origin: credentials.Saved, Expires: when(account.Fields, Expiry),
		Identity: account.Fields.GetString(Email), Project: project, Headers: s.Kind.headers(account)}, true
}

func (s Source) Due(account credentials.Account) bool {
	if !s.mine(account) || strings.TrimSpace(account.Fields.GetString(RefreshToken)) == "" {
		return false
	}
	return expiring(when(account.Fields, Expiry)) || unset(account)
}

// Renews the access token when it is about to expire and sets the account up when it has no project yet
func (s Source) Renew(ctx context.Context, account credentials.Account) (bool, error) {
	refresh := strings.TrimSpace(account.Fields.GetString(RefreshToken))
	if !s.mine(account) || refresh == "" {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, renewWait)
	defer cancel()
	fields := map[string]any{}
	token := strings.TrimSpace(account.Fields.GetString(AccessToken))
	if expiring(when(account.Fields, Expiry)) || token == "" {
		tokens, err := Refresh(ctx, account.Fields.Getenv, s.Kind.client(account), refresh, renewWait)
		if err != nil {
			return true, err
		}
		fields, token = tokens.Fields(), tokens.Access
	}
	err := s.Kind.setup(ctx, account, token, fields)
	if len(fields) > 0 {
		if written := account.Rewrite(fields); written != nil {
			return true, errors.Join(err, written)
		}
	}
	return true, err
}

func (s Source) Why(account credentials.Account) (string, bool) {
	if !s.mine(account) || strings.TrimSpace(account.Fields.GetString(AccessToken)) == "" {
		return "", false
	}
	return s.Kind.why(account), true
}

// Sign-in a program keeps on this computer
type Imported struct {
	Access, Refresh string
	Expiry          time.Time
	Email           string
	// Where it was found, as a person reads it
	Where string
}

// How the sign-in a program keeps on this computer is read
type Importer struct {
	// Program whose sign-in it is, as an account that uses it names it
	Program string
	// The sign-in, false when there is none
	Read func(getenv func(string) string) (Imported, bool)
	// Where the sign-in was looked for, for a person told none was found
	Places func(getenv func(string) string) []string
	// How the program is signed in, such as a command to run
	Login string
}

// Borrowed gives the accounts that use the sign-in of a program on this computer, renewed with its refresh token by icebath, which keeps the
// access tokens it renews in the account and never writes where the program keeps its sign-in. Google keeps a refresh token as it is when it
// renews one, so the program and icebath renew it each on their own
type Borrowed struct {
	Kind     Kind
	Importer Importer
	mu       sync.Mutex
}

// SignIn is the way to connect an account that uses the program's sign-in. The server reads the sign-in as it keeps the account, on its
// computer, so the account only names the program
func (b *Borrowed) SignIn(title, kind string) credentials.SignIn {
	program := b.Importer.Program
	return credentials.SignIn{Spec: b.Kind.Client.Spec, Title: title, Type: kind, Run: func(*credentials.Prompter) (credentials.Signed, error) {
		return credentials.Signed{Fields: map[string]any{providerconfig.Program: program}}, nil
	}}
}

func (b *Borrowed) uses(account credentials.Account) bool {
	return account.Spec() == b.Kind.Client.Spec && account.Name != "" && account.Program() == b.Importer.Program
}

// The access token to send and when it expires: the account's own, renewed from the program's present refresh token, while it outlives the
// program's own, otherwise the program's
func (b *Borrowed) token(account credentials.Account, imported Imported) (string, time.Time) {
	own, ownExpiry := strings.TrimSpace(account.Fields.GetString(AccessToken)), when(account.Fields, Expiry)
	mark := credentials.Fingerprint(imported.Refresh)
	if own != "" && mark != "" && account.Fields.GetString(Renewed) == mark && (imported.Access == "" || ownExpiry.After(imported.Expiry)) {
		return own, ownExpiry
	}
	if imported.Access != "" {
		return imported.Access, imported.Expiry
	}
	return own, ownExpiry
}

func (b *Borrowed) Credential(account credentials.Account) (credentials.Credential, bool) {
	if !b.uses(account) || account.Ignores(b.Importer.Program) {
		return credentials.Credential{}, false
	}
	imported, ok := b.Importer.Read(account.Fields.Getenv)
	project := strings.TrimSpace(account.Fields.GetString(Project))
	if !ok || project == "" {
		return credentials.Credential{}, false
	}
	token, expires := b.token(account, imported)
	if token == "" {
		return credentials.Credential{}, false
	}
	return credentials.Credential{APIKey: token, Auth: provider.AuthOAuth, Origin: credentials.External, Source: b.Importer.Program, Expires: expires,
		Identity: cmp.Or(imported.Email, account.Fields.GetString(Email)), Project: project, Headers: b.Kind.headers(account)}, true
}

func (b *Borrowed) Due(account credentials.Account) bool {
	if !b.uses(account) || account.Ignores(b.Importer.Program) {
		return false
	}
	imported, ok := b.Importer.Read(account.Fields.Getenv)
	if !ok || imported.Refresh == "" {
		return false
	}
	token, expires := b.token(account, imported)
	return token == "" || expiring(expires) || unset(account)
}

// Renews the program's sign-in into the account when its token is about to expire, and sets the account up when it has no project yet
func (b *Borrowed) Renew(ctx context.Context, account credentials.Account) (bool, error) {
	if !b.uses(account) || account.Ignores(b.Importer.Program) {
		return false, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	imported, ok := b.Importer.Read(account.Fields.Getenv)
	if !ok || imported.Refresh == "" {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, renewWait)
	defer cancel()
	fields := map[string]any{}
	token, expires := b.token(account, imported)
	if token == "" || expiring(expires) {
		tokens, err := Refresh(ctx, account.Fields.Getenv, b.Kind.client(account), imported.Refresh, renewWait)
		if err != nil {
			var failure *credentials.AuthError
			if errors.As(err, &failure) && failure.Relogin {
				failure.Message = "The sign-in of " + b.Importer.Program + " on this computer could not be renewed. " + b.Importer.Login
			}
			return true, err
		}
		token = tokens.Access
		fields = map[string]any{AccessToken: tokens.Access, Expiry: tokens.Expiry.UTC().Format(time.RFC3339),
			LastRefresh: time.Now().UTC().Format(time.RFC3339), Renewed: credentials.Fingerprint(imported.Refresh)}
	}
	if account.Fields.GetString(Email) == "" {
		email := imported.Email
		if email == "" {
			email, _ = b.Kind.client(account).Identify(ctx, account.Fields.Getenv, token)
		}
		if email != "" {
			fields[Email] = email
		}
	}
	err := b.Kind.setup(ctx, account, token, fields)
	if len(fields) > 0 {
		if written := account.Rewrite(fields); written != nil {
			return true, errors.Join(err, written)
		}
	}
	return true, err
}

// Why an account that uses the program's sign-in has none: the provider leaving the program out, no sign-in where the program keeps it, or
// the account's setup
func (b *Borrowed) Why(account credentials.Account) (string, bool) {
	if !b.uses(account) {
		return "", false
	}
	program := b.Importer.Program
	if account.Ignores(program) {
		return "It uses the sign-in of " + program + ", which " + account.Provider.Label() + " leaves out until you turn it on again.", true
	}
	if _, ok := b.Importer.Read(account.Fields.Getenv); !ok {
		places := b.Importer.Places(account.Fields.Getenv)
		where := ""
		if len(places) > 0 {
			where = " It was looked for in " + strings.Join(places, ", ") + "."
		}
		return "It uses the sign-in of " + program + ", and none was found on this computer." + where + " " + b.Importer.Login, true
	}
	return b.Kind.why(account), true
}
