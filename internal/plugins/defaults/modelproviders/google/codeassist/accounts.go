package codeassist

import (
	"cmp"
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

// Account field keys for a Code Assist sign-in.
const (
	AccessToken  = "access_token"
	RefreshToken = "refresh_token"
	IDToken      = "id_token"
	// Access token expiration timestamp in RFC 3339 format.
	Expiry = "expiry"
	Email  = "email"
	// Code Assist project, tier, and plan associated with the account.
	Project   = "project"
	TierField = "tier"
	Plan      = "plan"
	Scope     = "scope"
	// Timestamp of the last token refresh.
	LastRefresh = "last_refresh"
	// Last setup failure reason and timestamp, used to back off retries.
	SetupProblem = "setup_problem"
	SetupAt      = "setup_at"
	// Fingerprint of the external refresh token used to refresh this account's access token.
	Renewed = "renewed_from"
)

// Lead time before expiry to refresh an access token.
const skew = 5 * time.Minute

// Cooldown period before retrying a failed setup.
const setupBackoff = 10 * time.Minute

// Timeout for refreshing credentials and completing setup.
const renewWait = 45 * time.Second

// AccountSettings returns the configuration fields stored for a Code Assist account.
func AccountSettings() []config.Setting {
	return []config.Setting{
		{Key: AccessToken, Title: "Access token", About: "Google OAuth access token.", Default: "", Secret: true, Internal: true},
		{Key: RefreshToken, Title: "Refresh token", About: "OAuth refresh token used to renew the session.", Default: "", Secret: true,
			Internal: true},
		{Key: IDToken, Title: "ID token", About: "OpenID Connect token containing the signed-in identity.", Default: "", Secret: true, Internal: true},
		{Key: Expiry, Title: "Expires", About: "Access token expiration timestamp.", Default: "", Internal: true},
		{Key: Email, Title: "Email", About: "Signed-in Google account email.", Default: "", Internal: true},
		{Key: Project, Title: "Code Assist project", About: "Google Cloud project used for Code Assist requests.", Default: "", Internal: true},
		{Key: TierField, Title: "Tier", About: "Account Code Assist tier.", Default: "", Internal: true},
		{Key: Plan, Title: "Plan", About: "Account Google subscription plan.", Default: "", Internal: true},
		{Key: Scope, Title: "Scopes", About: "OAuth scopes granted to the sign-in.", Default: "", Internal: true},
		{Key: LastRefresh, Title: "Last renewed", About: "Timestamp of the last token refresh.", Default: "", Internal: true},
		{Key: SetupProblem, Title: "Setup problem", About: "Reason the previous Code Assist setup failed.", Default: "", Internal: true},
		{Key: SetupAt, Title: "Setup tried", About: "Timestamp of the previous failed setup attempt.", Default: "", Internal: true},
		{Key: Renewed, Title: "Renewed from", About: "Fingerprint of the external refresh token used for renewal.", Default: "",
			Internal: true},
	}
}

// Kind configures OAuth sign-in and Code Assist account setup for a provider.
type Kind struct {
	Client Client
	// Optional per-account OAuth client resolver when provider settings affect requests.
	AccountClient func(account credentials.Account) Client
	Rules         Rules
	// API resolver for an account.
	API func(account credentials.Account) API
	// Optional user-configured Google Cloud project ID; empty uses the Google-assigned project.
	Wanted func(account credentials.Account) string
	// Extra HTTP headers sent on every request for the account.
	Headers func(account credentials.Account) map[string]string
	// ForSignIn resolves the OAuth client, Code Assist API, and requested project from a sign-in prompter's settings; nil uses Kind defaults.
	ForSignIn func(p *credentials.Prompter) (Client, API, string)
	// Match restricts which named accounts under Client.Spec belong to this Kind when a provider supports several account types.
	Match func(account credentials.Account) bool
	// BaseURL resolves the Code Assist API base URL returned on credentials from this Kind.
	BaseURL func(account credentials.Account) string
}

func (k Kind) client(account credentials.Account) Client {
	if k.AccountClient != nil {
		return k.AccountClient(account)
	}
	return k.Client
}

// headers returns the extra HTTP headers for the account.
func (k Kind) headers(account credentials.Account) map[string]string {
	if k.Headers == nil {
		return nil
	}
	return k.Headers(account)
}

// Fields converts non-empty token fields into an account field map.
func (t Tokens) Fields() map[string]any {
	fields := map[string]any{AccessToken: t.Access, Expiry: t.Expiry.UTC().Format(time.RFC3339), LastRefresh: time.Now().UTC().Format(time.RFC3339)}
	for key, value := range map[string]string{RefreshToken: t.Refresh, IDToken: t.ID, Email: t.Email, Scope: t.Scope} {
		if value != "" {
			fields[key] = value
		}
	}
	return fields
}

// Fields converts setup results into an account field map and clears prior setup errors.
func (a Account) Fields() map[string]any {
	return map[string]any{Project: a.Project, TierField: a.Tier, Plan: a.Plan, SetupProblem: nil, SetupAt: nil}
}

// SignIn authenticates a Google account and initializes Code Assist, returning the resulting account fields.
func (k Kind) SignIn(p *credentials.Prompter, flow string, api API, wanted string) (credentials.Signed, error) {
	tokens, err := SignIn(p, k.Client, flow)
	if err != nil {
		return credentials.Signed{}, err
	}
	p.Say("Setting up Code Assist with Google.")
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
		p.Say("Signed in on plan %s.", setup.Plan)
	}
	return credentials.Signed{Fields: fields, Identity: tokens.Email}, nil
}

// setupError converts a SetupError into a credentials.AuthError.
func setupError(spec string, err error) error {
	var setup *SetupError
	if errors.As(err, &setup) {
		return credentials.Failed(spec, "code_assist_setup", setup.Message, false, err)
	}
	return err
}

// when parses an RFC 3339 timestamp from fields, returning the zero time if missing or invalid.
func when(fields config.View, key string) time.Time {
	at, err := time.Parse(time.RFC3339, strings.TrimSpace(fields.GetString(key)))
	if err != nil {
		return time.Time{}
	}
	return at
}

// expiring reports whether a token with the given expiry needs to be refreshed.
func expiring(expires time.Time) bool {
	return !expires.IsZero() && time.Now().Add(skew).After(expires)
}

// unset reports whether the account is missing a project and is past the setup failure backoff.
func unset(account credentials.Account) bool {
	if strings.TrimSpace(account.Fields.GetString(Project)) != "" {
		return false
	}
	failed := when(account.Fields, SetupAt)
	return failed.IsZero() || time.Since(failed) > setupBackoff
}

// setup provisions Code Assist for an account without a project and records the result or error in fields.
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

// why explains why an account has no usable credential yet.
func (k Kind) why(account credentials.Account) string {
	if problem := strings.TrimSpace(account.Fields.GetString(SetupProblem)); problem != "" {
		return problem
	}
	return "This account does not have a Code Assist project yet. It will be requested on next use."
}

// Source provides credentials for icebath-managed Code Assist accounts, refreshing tokens and running setup as needed.
type Source struct {
	Kind Kind
}

func (s Source) mine(account credentials.Account) bool {
	if account.Spec() != s.Kind.Client.Spec || account.Name == "" || account.Program() != "" {
		return false
	}
	return s.Kind.Match == nil || s.Kind.Match(account)
}

func (s Source) Credential(account credentials.Account) (credentials.Credential, bool) {
	if !s.mine(account) {
		return credentials.Credential{}, false
	}
	token, project := strings.TrimSpace(account.Fields.GetString(AccessToken)), strings.TrimSpace(account.Fields.GetString(Project))
	if token == "" || project == "" {
		return credentials.Credential{}, false
	}
	cred := credentials.Credential{APIKey: token, Auth: provider.AuthOAuth, Origin: credentials.Saved, Expires: when(account.Fields, Expiry),
		Identity: account.Fields.GetString(Email), Project: project, Headers: s.Kind.headers(account)}
	if s.Kind.BaseURL != nil {
		cred.BaseURL = s.Kind.BaseURL(account)
	}
	return cred, true
}

func (s Source) Due(account credentials.Account) bool {
	if !s.mine(account) || strings.TrimSpace(account.Fields.GetString(RefreshToken)) == "" {
		return false
	}
	return expiring(when(account.Fields, Expiry)) || unset(account)
}

// Renew refreshes the access token when expiring or already provisioned, and runs setup if the account has no project.
func (s Source) Renew(ctx context.Context, account credentials.Account) (bool, error) {
	refresh := strings.TrimSpace(account.Fields.GetString(RefreshToken))
	if !s.mine(account) || refresh == "" {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, renewWait)
	defer cancel()
	fields := map[string]any{}
	token := strings.TrimSpace(account.Fields.GetString(AccessToken))
	project := strings.TrimSpace(account.Fields.GetString(Project))
	refreshed := false
	if expiring(when(account.Fields, Expiry)) || token == "" || project != "" {
		tokens, err := Refresh(ctx, account.Fields.Getenv, s.Kind.client(account), refresh, renewWait)
		if err != nil {
			return true, err
		}
		fields, token, refreshed = tokens.Fields(), tokens.Access, true
	}
	err := s.Kind.setup(ctx, account, token, fields)
	if err != nil && !refreshed {
		var refusal *Refusal
		if errors.As(err, &refusal) && refusal.Status == 401 {
			if tokens, refreshErr := Refresh(ctx, account.Fields.Getenv, s.Kind.client(account), refresh, renewWait); refreshErr == nil {
				delete(fields, SetupProblem)
				delete(fields, SetupAt)
				for key, value := range tokens.Fields() {
					fields[key] = value
				}
				token = tokens.Access
				err = s.Kind.setup(ctx, account, token, fields)
			} else {
				return true, refreshErr
			}
		}
	}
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

// Imported represents an external CLI sign-in found on the local machine.
type Imported struct {
	Access, Refresh string
	Expiry          time.Time
	Email           string
	// Human-readable location where the credentials were found.
	Where string
}

// Importer reads local credentials managed by an external program.
type Importer struct {
	// External program name matching the account's program field.
	Program string
	// Read loads the external program's current tokens; returns false if unavailable.
	Read func(getenv func(string) string) (Imported, bool)
	// Places returns the paths searched when reporting missing credentials.
	Places func(getenv func(string) string) []string
	// Instructions for signing in with the external program.
	Login string
}

// Borrowed provides credentials imported from an external program's local sign-in.
// Refreshed access tokens are stored on the icebath account without modifying the external program's files.
type Borrowed struct {
	Kind     Kind
	Importer Importer
	mu       sync.Mutex
}

// SignIn imports the credentials an external program keeps on the computer icebath runs on and resolves its Code Assist project.
func (b *Borrowed) SignIn(title, kind string) credentials.SignIn {
	program := b.Importer.Program
	return credentials.SignIn{Spec: b.Kind.Client.Spec, Title: title, Type: kind, Local: true, Run: func(p *credentials.Prompter) (credentials.Signed, error) {
		ctx := context.Background()
		getenv := os.Getenv
		say := func(format string, args ...any) {}
		if p != nil {
			if p.Ctx != nil {
				ctx = p.Ctx
			}
			if p.Env != nil {
				getenv = p.Env
			}
			if p.Out != nil {
				say = p.Say
			}
		}
		imported, ok := b.Importer.Read(getenv)
		if !ok {
			places := b.Importer.Places(getenv)
			where := ""
			if len(places) > 0 {
				where = " Checked: " + strings.Join(places, ", ") + "."
			}
			return credentials.Signed{}, credentials.Failed(b.Kind.Client.Spec, "borrowed_not_found",
				"No "+program+" sign-in found on the computer icebath runs on."+where+" "+b.Importer.Login, false, nil)
		}
		client := b.Kind.Client
		var api API
		if b.Kind.API != nil {
			api = b.Kind.API(credentials.Account{})
		}
		wanted := ""
		if b.Kind.ForSignIn != nil && p != nil {
			client, api, wanted = b.Kind.ForSignIn(p)
		}
		ctx, cancel := context.WithTimeout(ctx, renewWait)
		defer cancel()
		fields := map[string]any{providerconfig.Program: program}
		token := strings.TrimSpace(imported.Access)
		refreshed := false
		refreshToken := func() error {
			tokens, err := Refresh(ctx, getenv, client, imported.Refresh, renewWait)
			if err != nil {
				var failure *credentials.AuthError
				if errors.As(err, &failure) && failure.Relogin {
					failure.Message = "Could not refresh the " + program + " sign-in on the computer icebath runs on. " + b.Importer.Login
				}
				return err
			}
			token, refreshed = tokens.Access, true
			fields[AccessToken] = tokens.Access
			fields[Expiry] = tokens.Expiry.UTC().Format(time.RFC3339)
			fields[LastRefresh] = time.Now().UTC().Format(time.RFC3339)
			fields[Renewed] = credentials.Fingerprint(imported.Refresh)
			return nil
		}
		if token == "" || expiring(imported.Expiry) {
			if err := refreshToken(); err != nil {
				return credentials.Signed{}, err
			}
		}
		say("Setting up Code Assist for %s with Google.", program)
		setup, err := api.Setup(ctx, getenv, token, wanted, b.Kind.Rules)
		if err != nil && !refreshed && imported.Refresh != "" {
			var refusal *Refusal
			if errors.As(err, &refusal) && refusal.Status == 401 {
				if refreshErr := refreshToken(); refreshErr != nil {
					return credentials.Signed{}, refreshErr
				}
				setup, err = api.Setup(ctx, getenv, token, wanted, b.Kind.Rules)
			}
		}
		if err != nil {
			return credentials.Signed{}, setupError(client.Spec, err)
		}
		for key, value := range setup.Fields() {
			if value != nil {
				fields[key] = value
			}
		}
		email := strings.TrimSpace(imported.Email)
		if email == "" {
			email, _ = client.Identify(ctx, getenv, token)
		}
		if email != "" {
			fields[Email] = email
		}
		if setup.Plan != "" {
			say("Signed in on plan %s.", setup.Plan)
		}
		return credentials.Signed{Fields: fields, Identity: email}, nil
	}}
}

func (b *Borrowed) uses(account credentials.Account) bool {
	return account.Spec() == b.Kind.Client.Spec && account.Name != "" && account.Program() == b.Importer.Program
}

// token selects the fresher access token between the account's refreshed copy and the external program's token.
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
	cred := credentials.Credential{APIKey: token, Auth: provider.AuthOAuth, Origin: credentials.External, Source: b.Importer.Program, Expires: expires,
		Identity: cmp.Or(imported.Email, account.Fields.GetString(Email)), Project: project, Headers: b.Kind.headers(account)}
	if b.Kind.BaseURL != nil {
		cred.BaseURL = b.Kind.BaseURL(account)
	}
	return cred, true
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

// Renew refreshes the borrowed sign-in when expiring or already provisioned, and runs setup if the account has no project.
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
	project := strings.TrimSpace(account.Fields.GetString(Project))
	refreshed := false
	refreshToken := func() error {
		tokens, err := Refresh(ctx, account.Fields.Getenv, b.Kind.client(account), imported.Refresh, renewWait)
		if err != nil {
			var failure *credentials.AuthError
			if errors.As(err, &failure) && failure.Relogin {
				failure.Message = "Could not refresh the " + b.Importer.Program + " sign-in on the computer icebath runs on. " + b.Importer.Login
			}
			return err
		}
		token, refreshed = tokens.Access, true
		fields[AccessToken] = tokens.Access
		fields[Expiry] = tokens.Expiry.UTC().Format(time.RFC3339)
		fields[LastRefresh] = time.Now().UTC().Format(time.RFC3339)
		fields[Renewed] = credentials.Fingerprint(imported.Refresh)
		return nil
	}
	if token == "" || expiring(expires) || project != "" {
		if err := refreshToken(); err != nil {
			return true, err
		}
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
	if err != nil && !refreshed {
		var refusal *Refusal
		if errors.As(err, &refusal) && refusal.Status == 401 {
			if refreshErr := refreshToken(); refreshErr != nil {
				return true, refreshErr
			}
			delete(fields, SetupProblem)
			delete(fields, SetupAt)
			err = b.Kind.setup(ctx, account, token, fields)
		}
	}
	if len(fields) > 0 {
		if written := account.Rewrite(fields); written != nil {
			return true, errors.Join(err, written)
		}
	}
	return true, err
}

// Why explains why an imported account currently has no usable credential.
func (b *Borrowed) Why(account credentials.Account) (string, bool) {
	if !b.uses(account) {
		return "", false
	}
	program := b.Importer.Program
	if account.Ignores(program) {
		return "This account uses " + program + ", which is disabled in " + account.Provider.Label() + ". Re-enable it to continue.", true
	}
	if _, ok := b.Importer.Read(account.Fields.Getenv); !ok {
		places := b.Importer.Places(account.Fields.Getenv)
		where := ""
		if len(places) > 0 {
			where = " Checked: " + strings.Join(places, ", ") + "."
		}
		return "No " + program + " sign-in found on the computer icebath runs on." + where + " " + b.Importer.Login, true
	}
	return b.Kind.why(account), true
}
