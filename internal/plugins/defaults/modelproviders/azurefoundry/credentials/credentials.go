package credentials

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	azurefoundryconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/config"
	azurefoundrypackages "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/packages"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	browserutil "github.com/lotekrelay/icebath/v2/pkg/browser"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Token acquisition and status probe timeouts.
	mintWait  = 30 * time.Second
	probeWait = 10 * time.Second
	// callbackWait is how long the interactive browser member waits for the browser to come back, unless a sign-in's client asks for
	// another wait, and exchangeWait how much longer a wait for its token lasts, for the token request that follows the browser's return.
	// browserWait is the whole wait for a token from a browser sign-in.
	callbackWait = 5 * time.Minute
	exchangeWait = time.Minute
	browserWait  = callbackWait + exchangeWait
	// failedFor is the cooldown before rebuilding a failed credential.
	failedFor = time.Minute
	// entraHint suggests next steps when the credential chain cannot mint a token.
	entraHint = "Run az login on the computer icebath runs on, give that virtual machine a managed identity, or set AZURE_TENANT_ID, " +
		"AZURE_CLIENT_ID and AZURE_CLIENT_SECRET."
)

// variables lists the environment variables read by Azure credentials.
var variables = []string{"AZURE_TENANT_ID", "AZURE_CLIENT_ID", "AZURE_CLIENT_SECRET", "AZURE_CLIENT_CERTIFICATE_PATH", "AZURE_CLIENT_CERTIFICATE_PASSWORD",
	"AZURE_CLIENT_SEND_CERTIFICATE_CHAIN", "AZURE_USERNAME", "AZURE_PASSWORD", "AZURE_FEDERATED_TOKEN_FILE", "AZURE_AUTHORITY_HOST", "AZURE_TOKEN_CREDENTIALS",
	"AZURE_POD_IDENTITY_AUTHORITY_HOST", "IDENTITY_ENDPOINT", "IDENTITY_HEADER", "IDENTITY_SERVER_THUMBPRINT", "IMDS_ENDPOINT", "MSI_ENDPOINT", "MSI_SECRET",
	"DEFAULT_IDENTITY_CLIENT_ID"}

// overlay maps Azure environment variables to account config fields, built on first use.
var overlay = sync.OnceValue(func() map[string]string {
	return map[string]string{"AZURE_TENANT_ID": azurefoundryconfig.TenantID, "AZURE_CLIENT_ID": azurefoundryconfig.ClientID,
		"AZURE_CLIENT_SECRET": azurefoundryconfig.ClientSecret, "AZURE_CLIENT_CERTIFICATE_PATH": azurefoundryconfig.CertificatePath,
		"AZURE_CLIENT_CERTIFICATE_PASSWORD": azurefoundryconfig.CertificatePassword}
})

// secretOf returns the user-facing source description of a secret-based credential type name, or an empty string for any other.
func secretOf(name string) string {
	switch name {
	case "EnvironmentCredential":
		return "the AZURE_ variables"
	case "ClientSecretCredential":
		return "AZURE_CLIENT_SECRET"
	case "CertificateCredential":
		return "AZURE_CLIENT_CERTIFICATE_PATH"
	case "WorkloadIdentityCredential":
		return "AZURE_FEDERATED_TOKEN_FILE"
	case "UsernamePasswordCredential":
		return "AZURE_PASSWORD"
	}
	return ""
}

// sourceOf returns the display source name for an Entra credential type.
func sourceOf(name string) string {
	return cmp.Or(secretOf(name), SignedInBy(name))
}

// Source provides Azure Foundry credentials (API key or Microsoft Entra ID tokens).
type Source struct {
	config   *config.Config
	packages *packages.Registry
	mu       sync.Mutex
	// minters caches Entra minters keyed by profile, provider, and account.
	minters map[string]*minter
}

// minter manages an Entra credential and its last cached token or error.
type minter struct {
	mu sync.Mutex
	// key hashes the inputs used to build credential; changes trigger a rebuild.
	key        string
	credential entra
	// failed records a credential build error and its timestamp.
	failed error
	at     time.Time
	scope  string
	// own indicates an account-specific service principal.
	own     bool
	current token
	// err records the last token acquisition error and its timestamp.
	err   error
	errAt time.Time
}

// kept returns a valid cached token or a recent error without waiting for an active mint.
func (m *minter) kept() (token, error, bool) {
	if !m.mu.TryLock() {
		return token{}, nil, false
	}
	defer m.mu.Unlock()
	if m.current.value != "" && m.current.expiresOn > time.Now().Unix() {
		return m.current, nil, true
	}
	if m.err != nil && time.Since(m.errAt) < failedFor {
		return token{}, m.err, true
	}
	return token{}, nil, true
}

// Register adds the Azure Foundry credential source and returns it for the plugin's other facets.
func Register(registry *credentials.Registry, cfg *config.Config, pk *packages.Registry) *Source {
	// Microsoft's identity libraries keep their shared token cache in these home folders (sharedCache).
	cfg.Register(config.Credentials{Home: []string{".IdentityService", "AppData/Local/.IdentityService"}})
	source := &Source{config: cfg, packages: pk, minters: map[string]*minter{}}
	registry.Register(source)
	return source
}

// library returns an msal loader that installs the msalruntime package on demand.
func (s *Source) library(account credentials.Account) msal {
	return func(ctx context.Context) (string, error) {
		cfg, err := s.config.Of(account.Fields.Profile())
		if err != nil {
			return "", err
		}
		return s.packages.Host().Stored(ctx, cfg, azurefoundrypackages.MSALRuntime, true)
	}
}

// Mode returns the effective auth mode from the account, provider, or default API key.
func Mode(account credentials.Account) string {
	for _, mode := range []string{account.Fields.GetString(azurefoundryconfig.AuthMode), account.Provider.Settings.GetString(azurefoundryconfig.AuthMode)} {
		if mode = strings.ToLower(strings.TrimSpace(mode)); mode != "" {
			return mode
		}
	}
	return azurefoundryconfig.APIKey
}

// scopeOf returns the configured Entra token scope or the Azure Foundry default.
func scopeOf(setting string) string {
	return cmp.Or(strings.TrimSpace(setting), azurefoundryconfig.DefaultScope)
}

// env resolves Azure environment variables with account fields taking precedence over ignored or process vars,
// and reports whether own service principal fields are set.
func env(account credentials.Account) (environment, bool) {
	owned := false
	fields := overlay()
	if account.Name != "" {
		for _, field := range fields {
			owned = owned || strings.TrimSpace(account.Fields.GetString(field)) != ""
		}
	}
	return func(name string) (string, bool) {
		if field, ok := fields[name]; ok && account.Name != "" {
			if value := strings.TrimSpace(account.Fields.GetString(field)); value != "" {
				return value, true
			}
		}
		if account.Ignores(name) {
			return "", false
		}
		return account.Fields.LookupEnv(name)
	}, owned
}

// open launches the browser of the computer icebath runs on for the interactive browser credential of a request, which a user chooses
// with AZURE_TOKEN_CREDENTIALS. A sign-in flow never uses it: it sends its link to the user's browser through its client.
func open(link string) error {
	return browserutil.Open(context.Background(), link)
}

// minter returns a cached minter for account, rebuilding it if inputs changed or the build failure cooldown expired.
func (s *Source) minter(account credentials.Account) *minter {
	e, owned := env(account)
	entraScope := scopeOf(account.Provider.Settings.GetString(azurefoundryconfig.EntraScope))
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%t\x00%s", entraScope, owned, strings.Join(account.Provider.Settings.GetStringSlice(providerconfig.Ignored), "\x00"))
	for _, name := range variables {
		value, ok := e(name)
		fmt.Fprintf(h, "\x00%s=%t:%s", name, ok, value)
	}
	key := hex.EncodeToString(h.Sum(nil))
	// Key by profile, provider ID, and account name to isolate minters per profile.
	id := account.Fields.Profile() + "\x00" + account.Provider.ID + "\x00" + account.Name
	s.mu.Lock()
	defer s.mu.Unlock()
	if m, ok := s.minters[id]; ok && m.key == key && (m.failed == nil || time.Since(m.at) < failedFor) {
		return m
	}
	m := &minter{key: key, scope: entraScope, own: owned, at: time.Now()}
	if owned {
		m.credential, m.failed = own(e)
	} else {
		var built *chain
		if built, m.failed = defaultChain(e, machine{vars: account.Fields.Environ, library: s.library(account)}, false, open, credentials.Listen,
			callbackWait, account.Ignores); m.failed == nil {
			m.credential = built
		}
	}
	s.minters[id] = m
	return m
}

// get returns a cached Entra token if valid, or mints a fresh one.
func (m *minter) get(ctx context.Context, force bool) (token, error) {
	if m.failed != nil {
		return token{}, m.failed
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().Unix()
	if !force && m.current.value != "" && (m.current.refreshOn == 0 || m.current.refreshOn > now) && m.current.expiresOn-now >= refreshOffset {
		return m.current, nil
	}
	if f, ok := m.credential.(forgetter); ok && force {
		f.forget()
	}
	fresh, err := m.credential.token(ctx, []string{m.scope})
	if err != nil {
		m.err, m.errAt = err, time.Now()
		return token{}, err
	}
	m.current, m.err = fresh, nil
	return fresh, nil
}

// wait returns the timeout for minting a token.
func (m *minter) wait() time.Duration {
	if c, ok := m.credential.(*chain); ok && c.interactive() {
		return browserWait
	}
	return mintWait
}

// answered returns the name of the credential that succeeded, or the chain name.
func (m *minter) answered() string {
	if c, ok := m.credential.(*chain); ok {
		return c.answered()
	}
	if m.credential == nil {
		return ""
	}
	return m.credential.name()
}

// probe attempts to acquire a token within timeout, canceling its child context on timeout so any active browser callback listener closes
// before returning late=true.
func probe(ctx context.Context, m *minter, timeout time.Duration) (token, bool, error) {
	type result struct {
		t   token
		err error
	}
	probeCtx, cancel := context.WithTimeout(ctx, max(timeout, 10*time.Millisecond))
	defer cancel()
	done := make(chan result, 1)
	go func() {
		t, err := m.get(probeCtx, false)
		done <- result{t, err}
	}()
	select {
	case r := <-done:
		if r.err != nil && probeCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
			return token{}, true, nil
		}
		return r.t, false, r.err
	case <-ctx.Done():
		cancel()
		return token{}, false, ctx.Err()
	case <-probeCtx.Done():
		cancel()
		// Give m.get a brief window to close its callback listener cleanly before returning.
		select {
		case <-done:
		case <-time.After(250 * time.Millisecond):
		}
		return token{}, true, nil
	}
}

// identity extracts the user or application ID from a JWT access token.
func identity(value string) string {
	claims := credentials.Claims(value)
	return cmp.Or(credentials.Identity(value), credentials.Text(claims["appid"]), credentials.Text(claims["azp"]))
}

func (s *Source) Credential(account credentials.Account) (credentials.Credential, bool) {
	if account.Spec() != azurefoundryconfig.Name {
		return credentials.Credential{}, false
	}
	if Mode(account) != azurefoundryconfig.EntraID {
		credential, ok := account.Lookup(providerconfig.APIKeyField, azurefoundryconfig.APIKeyEnv)
		credential.Auth = provider.AuthAPIKey
		return credential, ok
	}
	m := s.minter(account)
	if m.failed != nil {
		return credentials.Credential{}, false
	}
	t, failed, _ := m.kept()
	if failed != nil {
		return credentials.Credential{}, false
	}
	credential := credentials.Credential{APIKey: t.value, Auth: provider.AuthOAuth, Identity: identity(t.value)}
	if t.value == "" {
		// Do not mint during passive lookups; attach a lazy signer for outbound requests.
		credential.Sign = s.signer(m)
	} else {
		credential.Expires = time.Unix(t.expiresOn, 0)
	}
	switch name := m.answered(); {
	case m.own:
		credential.Origin = credentials.Saved
	case secretOf(name) != "":
		credential.Origin, credential.Source = credentials.Environment, sourceOf(name)
	default:
		credential.Origin, credential.Source = credentials.External, sourceOf(cmp.Or(name, "DefaultAzureCredential"))
	}
	return credential, true
}

// signer returns an HTTP request signer that acquires an Entra token on demand.
func (s *Source) signer(m *minter) func(request *http.Request, body []byte) error {
	return func(request *http.Request, _ []byte) error {
		ctx, cancel := context.WithTimeout(request.Context(), m.wait())
		defer cancel()
		t, err := m.get(ctx, false)
		if err != nil {
			return err
		}
		request.Header.Set("Authorization", "Bearer "+t.value)
		return nil
	}
}

// Due reports whether a proactive token refresh is needed before sending a request.
func (s *Source) Due(account credentials.Account) bool {
	if account.Spec() != azurefoundryconfig.Name || Mode(account) != azurefoundryconfig.EntraID {
		return false
	}
	m := s.minter(account)
	if m.failed != nil || !m.mu.TryLock() {
		return false
	}
	defer m.mu.Unlock()
	if m.err != nil && time.Since(m.errAt) < failedFor {
		return false
	}
	now := time.Now().Unix()
	return m.current.value == "" || m.current.refreshOn != 0 && m.current.refreshOn <= now || m.current.expiresOn-now < refreshOffset
}

// Renew forces a fresh Entra token acquisition after an authentication failure.
func (s *Source) Renew(ctx context.Context, account credentials.Account) (bool, error) {
	if account.Spec() != azurefoundryconfig.Name || Mode(account) != azurefoundryconfig.EntraID {
		return false, nil
	}
	m := s.minter(account)
	mint, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.wait())
	defer cancel()
	_, err := m.get(mint, true)
	return true, err
}

// Why returns a human-readable explanation when account has no active credential.
func (s *Source) Why(account credentials.Account) (string, bool) {
	if account.Spec() != azurefoundryconfig.Name {
		return "", false
	}
	if Mode(account) != azurefoundryconfig.EntraID {
		return fmt.Sprintf("Azure Foundry needs an API key, or %s set to one. To sign in with Microsoft Entra ID instead, connect it that way.",
			azurefoundryconfig.APIKeyEnv), true
	}
	m := s.minter(account)
	if m.failed != nil {
		return m.failed.Error(), true
	}
	if !m.mu.TryLock() {
		return "Microsoft Entra ID is still acquiring a token. Try again in a moment.", true
	}
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err.Error() + "\n" + entraHint, true
	}
	return "", false
}

// Report returns Entra credential status details, probing live acquisition when checks are enabled.
func (s *Source) Report(ctx context.Context, account credentials.Account) ([]credentials.Detail, bool) {
	if account.Spec() != azurefoundryconfig.Name || Mode(account) != azurefoundryconfig.EntraID {
		return nil, false
	}
	m := s.minter(account)
	e, _ := env(account)
	details := []credentials.Detail{{Name: "Signs in with", Value: "Microsoft Entra ID"},
		{Name: "Address", Value: strings.TrimSpace(account.Provider.Settings.WrittenString(providerconfig.BaseURL))},
		{Name: "Scope", Value: m.scope}}
	if tenant := strings.TrimSpace(e.get("AZURE_TENANT_ID")); tenant != "" {
		details = append(details, credentials.Detail{Name: "Tenant", Value: tenant})
	}
	if m.failed != nil {
		return append(details, credentials.Detail{Name: "State", Value: m.failed.Error()}), true
	}
	var t token
	var late bool
	var err error
	if credentials.Checks(ctx) {
		t, late, err = probe(ctx, m, probeWait)
	} else if t, err, _ = m.kept(); err == nil && t.value == "" {
		return details, true
	}
	switch {
	case late:
		return append(details, credentials.Detail{Name: "State", Value: "Microsoft Entra ID did not return a token within " + strs.Span(probeWait) + "."},
			credentials.Detail{Name: "Fix", Value: probeHint}), true
	case err != nil:
		return append(details, credentials.Detail{Name: "State", Value: err.Error()}), true
	}
	via := "the Azure credentials of the icebath computer"
	if found := sources(e); len(found) > 0 {
		via = strings.Join(found, ", ")
	}
	if m.own {
		via = "the account's service principal"
	}
	details = append(details, credentials.Detail{Name: "State", Value: "Acquires tokens via " + via},
		credentials.Detail{Name: "Credential", Value: SignedInBy(m.answered())},
		credentials.Detail{Name: "Expires", Value: time.Unix(t.expiresOn, 0).Local().Format("2006-01-02 15:04")})
	if who := identity(t.value); who != "" {
		details = append(details, credentials.Detail{Name: "Identity", Value: who})
	}
	return details, true
}

// Entra acquires a token for account through the same Microsoft Entra ID credential chain requests use, bounded by wait, and returns the
// credential that answered and the scope the token was asked for.
func (s *Source) Entra(ctx context.Context, account credentials.Account, wait time.Duration) (answered, scope string, err error) {
	m := s.minter(account)
	if m.failed != nil {
		return "", m.scope, m.failed
	}
	_, late, err := probe(ctx, m, wait)
	switch {
	case late:
		return "", m.scope, fmt.Errorf("Microsoft Entra ID did not return a token within %s.", strs.Span(wait))
	case err != nil:
		return "", m.scope, err
	}
	return SignedInBy(m.answered()), m.scope, nil
}

// SignIns returns the sign-in flows for Azure Foundry accounts.
func (*Source) SignIns() []credentials.SignIn {
	return []credentials.SignIn{Entra}
}
