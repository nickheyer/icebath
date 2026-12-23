package credentials

import (
	"bytes"
	"cmp"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

const (
	// cliClient is the Azure CLI client ID shared by browser sign-in and the shared token cache.
	cliClient        = "04b07795-8ddb-461a-bbee-02f9e1bf7b46"
	defaultAuthority = "login.microsoftonline.com"
	// refreshOffset is the seconds before expiry to trigger renewal; minRefresh is the minimum interval between early renewals.
	refreshOffset   = 300
	minRefresh      = 30
	assertionType   = "urn:ietf:params:oauth:client-assertion-type:jwt-bearer"
	imdsEndpoint    = "http://169.254.169.254/metadata/identity/oauth2/token"
	troubleshoot    = "\nMicrosoft's guide to fixing this: https://aka.ms/azsdk/python/identity/defaultazurecredential/troubleshoot"
	envUnavailable  = "The AZURE_ variables are not all set. Microsoft's guide: https://aka.ms/azsdk/python/identity/environmentcredential/troubleshoot"
	imdsUnavailable = "No managed identity responded because the instance metadata service did not answer."
	invalidTenant   = "Invalid tenant ID. Find yours at https://learn.microsoft.com/partner-center/find-ids-and-domain-names."
	azdNotFound     = "The Azure Developer CLI is not installed. Install it from https://aka.ms/azure-dev, then sign in with `azd auth login`."
	probeHint       = "Azure sign-in is slow when the token service is unreachable or az login is stale. Run az login on the computer " +
		"icebath runs on, or set AZURE_CLIENT_ID, AZURE_TENANT_ID, and AZURE_CLIENT_SECRET."
)

// tenantName matches a valid Entra tenant name or ID, compiled on first use.
var tenantName = lazyRegexp(`^[0-9A-Za-z.-]+$`)

// token stores an Entra access token and its expiration and refresh timestamps in Unix seconds.
type token struct {
	value     string
	expiresOn int64
	refreshOn int64
}

// entra is a credential provider for one Microsoft Entra ID auth method.
type entra interface {
	token(ctx context.Context, scopes []string) (token, error)
	name() string
}

// forgetter is implemented by credentials that cache tokens and can clear them on forced renewal.
type forgetter interface{ forget() }

// unavailable marks an error from a chain member that does not apply, allowing the next member to run.
type unavailable struct{ message string }

func (e *unavailable) Error() string { return e.message }

// cache caches tokens per scope set and refreshes near expiry or after refreshOn (throttled to minRefresh).
type cache struct {
	mu     sync.Mutex
	tokens map[string]token
	last   int64
}

func (c *cache) get(ctx context.Context, scopes []string, request func(ctx context.Context) (token, error)) (token, error) {
	key := strings.Join(scopes, " ")
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tokens == nil {
		c.tokens = map[string]token{}
	}
	now := time.Now().Unix()
	cached, ok := c.tokens[key]
	if !ok || cached.expiresOn-now <= refreshOffset {
		c.last = now
		fresh, err := request(ctx)
		if err != nil {
			return token{}, err
		}
		c.tokens[key] = fresh
		return fresh, nil
	}
	if cached.refreshOn != 0 && now >= cached.refreshOn && now-c.last >= minRefresh {
		c.last = now
		if fresh, err := request(ctx); err == nil {
			c.tokens[key] = fresh
			return fresh, nil
		}
	}
	return cached, nil
}

// forget clears cached tokens so the next call acquires a fresh token.
func (c *cache) forget() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tokens = nil
}

// environment resolves variables from the profile environment.
type environment func(name string) (string, bool)

func (e environment) get(name string) string {
	v, _ := e(name)
	return v
}

func (e environment) has(names ...string) bool {
	for _, name := range names {
		if _, ok := e(name); !ok {
			return false
		}
	}
	return true
}

func (e environment) authority() string {
	host := strings.TrimSpace(e.get("AZURE_AUTHORITY_HOST"))
	if host == "" {
		host = defaultAuthority
	}
	if !strings.Contains(host, "://") {
		host = "https://" + host
	}
	return strings.TrimRight(host, "/")
}

func validTenant(tenant string) error {
	if !tenantName().MatchString(tenant) {
		return errors.New(invalidTenant)
	}
	return nil
}

// callWait is the timeout for calls to the Microsoft sign-in service or managed identity endpoints.
const callWait = 30 * time.Second

// client returns an HTTP client configured with proxy and CA settings that never follows redirects.
func (e environment) client(timeout time.Duration) *http.Client {
	client := httpx.Client(e.get, timeout)
	client.CheckRedirect = refuse
	return client
}

// refuse disables HTTP redirects so credentials and token requests stay on the target origin.
func refuse(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// redirected returns an error if resp is an HTTP redirect, exposing only scheme and host.
func redirected(resp *http.Response) error {
	if resp.StatusCode < 300 || resp.StatusCode > 399 {
		return nil
	}
	return fmt.Errorf("%s://%s returned a redirect (HTTP %d), because icebath refuses redirects on credential and token requests.",
		resp.Request.URL.Scheme, resp.Request.URL.Host, resp.StatusCode)
}

// reply stores the HTTP status, headers, and body read by exchange.
type reply struct {
	status int
	header http.Header
	body   []byte
}

// refusal extracts a safe error message from a response without leaking access tokens.
func refusal(answer reply) string {
	var body map[string]any
	if json.Unmarshal(answer.body, &body) != nil {
		if answer.status < 400 {
			return "Response is not a JSON object and is omitted."
		}
		return explained(answer.body)
	}
	if _, stated := firstNonEmpty(body["error_description"], body["error"]).(string); !stated {
		if message := strs.Line(httpx.Message(body)); message != "" {
			return strs.Sentence(message)
		}
	}
	return explained(answer.body)
}

// parse extracts a token from an AAD v2 response and computes its refreshOn timestamp.
func parse(answer reply, requested int64) (token, error) {
	var data map[string]any
	if json.Unmarshal(answer.body, &data) != nil {
		// Treat non-JSON bodies as responses without a token.
		data = nil
	}
	value, _ := data["access_token"].(string)
	if answer.status != http.StatusOK || value == "" {
		return token{}, fmt.Errorf("Microsoft Entra ID returned HTTP %d without a token: %s", answer.status, refusal(answer))
	}
	number := func(v any) (int64, bool) {
		switch x := v.(type) {
		case float64:
			return int64(x), true
		case string:
			n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
			return n, err == nil
		}
		return 0, false
	}
	out := token{value: value}
	if on, ok := number(data["expires_on"]); ok {
		out.expiresOn = on
	} else if in, ok := number(data["expires_in"]); ok {
		out.expiresOn = requested + in
	} else {
		return token{}, errors.New("Microsoft Entra ID returned a token without an expiration time; ignoring it.")
	}
	if in, ok := number(data["refresh_in"]); ok {
		out.refreshOn = requested + in
	} else if out.expiresOn-requested >= 7200 {
		out.refreshOn = requested + (out.expiresOn-requested)/2
	}
	return out, nil
}

func firstNonEmpty(values ...any) any {
	for _, v := range values {
		if v != nil && v != "" {
			return v
		}
	}
	return nil
}

// request posts an AAD v2 token request to the tenant token endpoint and parses the response.
func request(ctx context.Context, env environment, tenant string, form url.Values) (token, error) {
	requested := time.Now().Unix()
	answer, err := exchange(ctx, env.client(callWait), http.MethodPost, env.authority()+"/"+tenant+"/oauth2/v2.0/token",
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, strings.NewReader(form.Encode()))
	if err != nil {
		return token{}, err
	}
	return parse(answer, requested)
}

// principal authenticates a service principal using a client secret or signed assertion.
type principal struct {
	label, tenant, client string
	env                   environment
	// proof builds client authentication parameters, signing assertions for endpoint if needed.
	proof func(ctx context.Context, endpoint string) (url.Values, error)
	app   *confidential
	cache cache
}

func (p *principal) name() string { return p.label }

func (p *principal) token(ctx context.Context, scopes []string) (token, error) {
	if p.app != nil {
		return p.app.token(ctx, scopes)
	}
	return p.cache.get(ctx, scopes, func(ctx context.Context) (token, error) {
		form, err := p.proof(ctx, p.env.authority()+"/"+p.tenant+"/oauth2/v2.0/token")
		if err != nil {
			return token{}, err
		}
		form.Set("client_id", p.client)
		form.Set("grant_type", "client_credentials")
		form.Set("scope", strings.Join(scopes, " "))
		return request(ctx, p.env, p.tenant, form)
	})
}

func (p *principal) forget() {
	if p.app != nil {
		p.app.forget()
	}
	p.cache.forget()
}

func secretPrincipal(env environment, tenant, client, secret string) (*principal, error) {
	if err := validTenant(tenant); err != nil {
		return nil, err
	}
	proof := func(context.Context, string) (url.Values, error) { return url.Values{"client_secret": {secret}}, nil }
	app, err := newConfidential(env, tenant, client, proof)
	if err != nil {
		return nil, err
	}
	return &principal{label: "ClientSecretCredential", tenant: tenant, client: client, env: env, proof: proof, app: app}, nil
}

// certificatePrincipal builds a service principal that signs RS256 assertions using a PEM or PFX certificate.
func certificatePrincipal(env environment, tenant, client, path, password string, sendChain bool) (*principal, error) {
	if err := validTenant(tenant); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("The certificate file %s cannot be read: %w.", path, err)
	}
	key, certs, err := certificate(raw, password)
	if err != nil {
		if strings.HasPrefix(err.Error(), "The certificate") {
			return nil, err
		}
		return nil, fmt.Errorf("The certificate file %s cannot be used (wrong password or corrupted file): %w.", path, err)
	}
	thumb := sha1.Sum(certs[0].Raw)
	var chain []string
	for _, c := range certs {
		chain = append(chain, base64.StdEncoding.EncodeToString(c.Raw))
	}
	proof := func(_ context.Context, endpoint string) (url.Values, error) {
		now := time.Now().Unix()
		header := map[string]any{"alg": "RS256", "typ": "JWT", "x5t": base64.RawURLEncoding.EncodeToString(thumb[:])}
		if sendChain {
			header["x5c"] = chain
		}
		signed, err := sign(key, header, map[string]any{"aud": endpoint, "iss": client, "sub": client, "jti": uuid.NewString(), "nbf": now, "iat": now, "exp": now + 600})
		if err != nil {
			return nil, err
		}
		return url.Values{"client_assertion": {signed}, "client_assertion_type": {assertionType}}, nil
	}
	app, err := newConfidential(env, tenant, client, proof)
	if err != nil {
		return nil, err
	}
	return &principal{label: "CertificateCredential", tenant: tenant, client: client, env: env, proof: proof, app: app}, nil
}

// sign creates an RS256 compact JWS.
func sign(key *rsa.PrivateKey, header, claims map[string]any) (string, error) {
	h, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	c, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signing := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(c)
	digest := sha256.Sum256([]byte(signing))
	signature, err := rsa.SignPKCS1v15(nil, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

// certificate extracts the RSA private key and certificate chain from PEM or PFX bytes, placing the matching leaf cert first.
func certificate(raw []byte, password string) (*rsa.PrivateKey, []*x509.Certificate, error) {
	var key any
	var certs []*x509.Certificate
	if bytes.Contains(raw, []byte("-----BEGIN")) {
		for rest := raw; ; {
			var block *pem.Block
			if block, rest = pem.Decode(rest); block == nil {
				break
			}
			switch {
			case block.Type == "CERTIFICATE":
				c, err := x509.ParseCertificate(block.Bytes)
				if err != nil {
					return nil, nil, err
				}
				certs = append(certs, c)
			case strings.HasSuffix(block.Type, "PRIVATE KEY"):
				der := block.Bytes
				if block.Type == "ENCRYPTED PRIVATE KEY" {
					var err error
					if der, err = unshroud(der, password); err != nil {
						return nil, nil, err
					}
				}
				k, err := x509.ParsePKCS8PrivateKey(der)
				if err != nil {
					k, err = x509.ParsePKCS1PrivateKey(der)
				}
				if err != nil {
					return nil, nil, err
				}
				key = k
			}
		}
	} else {
		var err error
		if key, certs, err = pkcs12(raw, password); err != nil {
			return nil, nil, err
		}
	}
	rsaKey, ok := key.(*rsa.PrivateKey)
	if !ok || len(certs) == 0 {
		return nil, nil, errors.New("The certificate file must also contain its private key.")
	}
	for i, c := range certs {
		if public, ok := c.PublicKey.(*rsa.PublicKey); ok && public.Equal(&rsaKey.PublicKey) {
			certs[0], certs[i] = certs[i], certs[0]
			break
		}
	}
	return rsaKey, certs, nil
}

// workloadIdentity builds a service principal using a federated token file, re-reading it at most every 10 minutes.
func workloadIdentity(env environment, tenant, client, file string) (*principal, error) {
	switch {
	case tenant == "":
		return nil, errors.New("Workload identity requires a tenant ID. Set Tenant ID or AZURE_TENANT_ID.")
	case client == "":
		return nil, errors.New("Workload identity requires a client ID. Set Client ID or AZURE_CLIENT_ID.")
	case file == "":
		return nil, errors.New("Workload identity requires a federated token file. Set AZURE_FEDERATED_TOKEN_FILE.")
	}
	if err := validTenant(tenant); err != nil {
		return nil, err
	}
	var mu sync.Mutex
	var jwt string
	var read int64
	return &principal{label: "WorkloadIdentityCredential", tenant: tenant, client: client, env: env, proof: func(context.Context, string) (url.Values, error) {
		mu.Lock()
		defer mu.Unlock()
		if now := time.Now().Unix(); now-read > 600 {
			data, err := os.ReadFile(file)
			if err != nil {
				return nil, err
			}
			jwt, read = string(data), now
		}
		return url.Values{"client_assertion": {jwt}, "client_assertion_type": {assertionType}}, nil
	}}, nil
}

// password authenticates using the OAuth2 resource owner password grant.
type password struct {
	tenant, client, username, secret string
	env                              environment
	cache                            cache
}

func (p *password) name() string { return "UsernamePasswordCredential" }

func (p *password) forget() { p.cache.forget() }

func (p *password) token(ctx context.Context, scopes []string) (token, error) {
	return p.cache.get(ctx, scopes, func(ctx context.Context) (token, error) {
		return request(ctx, p.env, p.tenant, url.Values{"client_id": {p.client}, "grant_type": {"password"}, "username": {p.username}, "password": {p.secret},
			"scope": {strings.Join(append(append([]string{}, scopes...), "offline_access", "openid", "profile"), " ")}})
	})
}

// fromEnvironment selects an Entra credential from AZURE_* environment variables.
type fromEnvironment struct{ inner entra }

func environmentCredential(env environment) (*fromEnvironment, error) {
	var inner entra
	var err error
	switch {
	case env.has("AZURE_CLIENT_ID", "AZURE_CLIENT_SECRET", "AZURE_TENANT_ID"):
		inner, err = secretPrincipal(env, env.get("AZURE_TENANT_ID"), env.get("AZURE_CLIENT_ID"), env.get("AZURE_CLIENT_SECRET"))
	case env.has("AZURE_CLIENT_ID", "AZURE_CLIENT_CERTIFICATE_PATH", "AZURE_TENANT_ID"):
		inner, err = certificatePrincipal(env, env.get("AZURE_TENANT_ID"), env.get("AZURE_CLIENT_ID"), env.get("AZURE_CLIENT_CERTIFICATE_PATH"),
			env.get("AZURE_CLIENT_CERTIFICATE_PASSWORD"), env.get("AZURE_CLIENT_SEND_CERTIFICATE_CHAIN") != "")
	case env.has("AZURE_CLIENT_ID", "AZURE_USERNAME", "AZURE_PASSWORD"):
		inner = &password{tenant: cmp.Or(env.get("AZURE_TENANT_ID"), "organizations"), client: env.get("AZURE_CLIENT_ID"), username: env.get("AZURE_USERNAME"),
			secret: env.get("AZURE_PASSWORD"), env: env}
	}
	if err != nil {
		return nil, err
	}
	if inner != nil {
		log.Info().Msg("Environment is configured for " + inner.name())
	}
	return &fromEnvironment{inner: inner}, nil
}

func (c *fromEnvironment) name() string { return "EnvironmentCredential" }

func (c *fromEnvironment) forget() {
	if f, ok := c.inner.(forgetter); ok {
		f.forget()
	}
}

func (c *fromEnvironment) token(ctx context.Context, scopes []string) (token, error) {
	if c.inner == nil {
		return token{}, &unavailable{envUnavailable}
	}
	return c.inner.token(ctx, scopes)
}

// resource converts a single scope to a resource string by trimming /.default.
func resource(scopes []string) (string, error) {
	if len(scopes) != 1 {
		return "", errors.New("This Azure sign-in requires exactly one scope per token.")
	}
	return strings.TrimSuffix(scopes[0], "/.default"), nil
}

// managed acquires tokens from a platform managed identity endpoint or IMDS.
type managed struct {
	client, kind string
	env          environment
	workload     entra
	inChain      bool
	cache        cache
	mu           sync.Mutex
	alive        bool
}

func managedIdentity(env environment, client string, noWorkload, inChain bool) *managed {
	m := &managed{client: client, env: env, inChain: inChain}
	switch {
	case env.get("IDENTITY_ENDPOINT") != "" && env.get("IDENTITY_HEADER") != "" && env.get("IDENTITY_SERVER_THUMBPRINT") != "":
		m.kind = "service_fabric"
	case env.get("IDENTITY_ENDPOINT") != "" && env.get("IDENTITY_HEADER") != "":
		m.kind = "app_service"
	case env.get("IDENTITY_ENDPOINT") != "" && env.get("IMDS_ENDPOINT") != "":
		m.kind = "azure_arc"
	case env.get("IDENTITY_ENDPOINT") != "":
	case env.get("MSI_ENDPOINT") != "" && env.get("MSI_SECRET") != "":
		m.kind = "azure_ml"
	case env.get("MSI_ENDPOINT") != "":
		m.kind = "cloud_shell"
	case env.get("AZURE_TENANT_ID") != "" && env.get("AZURE_FEDERATED_TOKEN_FILE") != "" && env.get("AZURE_AUTHORITY_HOST") != "" && !noWorkload:
		if w, err := workloadIdentity(env, env.get("AZURE_TENANT_ID"), cmp.Or(client, env.get("AZURE_CLIENT_ID")), env.get("AZURE_FEDERATED_TOKEN_FILE")); err == nil {
			m.kind, m.workload = "workload_identity", w
		} else {
			m.kind = "imds"
		}
	default:
		m.kind = "imds"
	}
	if m.kind != "" {
		log.Info().Msg("ManagedIdentityCredential will use " + strings.ReplaceAll(m.kind, "_", " "))
	}
	return m
}

func (m *managed) name() string { return "ManagedIdentityCredential" }

func (m *managed) forget() {
	if f, ok := m.workload.(forgetter); ok {
		f.forget()
	}
	m.cache.forget()
}

func (m *managed) token(ctx context.Context, scopes []string) (token, error) {
	if m.kind == "" {
		return token{}, &unavailable{"No managed identity is available in this environment."}
	}
	if m.workload != nil {
		return m.workload.token(ctx, scopes)
	}
	res, err := resource(scopes)
	if err != nil {
		return token{}, err
	}
	return m.cache.get(ctx, scopes, func(ctx context.Context) (token, error) { return m.request(ctx, res) })
}

// request issues a managed identity token request using the platform's protocol and secret headers.
func (m *managed) request(ctx context.Context, res string) (token, error) {
	q := url.Values{"resource": {res}}
	headers := map[string]string{}
	method, endpoint := http.MethodGet, ""
	var body io.Reader
	with := m.env.client(callWait)
	switch m.kind {
	case "app_service":
		endpoint, headers["X-IDENTITY-HEADER"] = m.env.get("IDENTITY_ENDPOINT"), m.env.get("IDENTITY_HEADER")
		q.Set("api-version", "2019-08-01")
		if m.client != "" {
			q.Set("client_id", m.client)
		}
	case "service_fabric":
		endpoint, headers["Secret"] = m.env.get("IDENTITY_ENDPOINT"), m.env.get("IDENTITY_HEADER")
		q.Set("api-version", "2019-07-01-preview")
		if m.client != "" {
			q.Set("client_id", m.client)
		}
		// Pin the Service Fabric identity endpoint certificate using IDENTITY_SERVER_THUMBPRINT.
		host := ""
		if address, err := url.Parse(endpoint); err == nil {
			host = address.Hostname()
		}
		transport := httpx.Transport(m.env.get).Clone()
		transport.TLSClientConfig = pinned(httpx.Roots(m.env.get), host, m.env.get("IDENTITY_SERVER_THUMBPRINT"))
		with.Transport = transport
	case "azure_ml":
		endpoint, headers["secret"] = m.env.get("MSI_ENDPOINT"), m.env.get("MSI_SECRET")
		q.Set("api-version", "2017-09-01")
		q.Set("clientid", cmp.Or(m.client, m.env.get("DEFAULT_IDENTITY_CLIENT_ID")))
	case "cloud_shell":
		if m.client != "" {
			return token{}, errors.New("Cloud Shell does not support user-assigned managed identities.")
		}
		method, endpoint, headers["Metadata"] = http.MethodPost, m.env.get("MSI_ENDPOINT"), "true"
		body, q = strings.NewReader(url.Values{"resource": {res}}.Encode()), url.Values{}
		headers["Content-Type"] = "application/x-www-form-urlencoded"
	case "azure_arc":
		if m.client != "" {
			return token{}, errors.New("Azure Arc does not support user-assigned managed identities.")
		}
		endpoint, headers["Metadata"] = m.env.get("IDENTITY_ENDPOINT"), "true"
		q.Set("api-version", "2020-06-01")
	default:
		endpoint = imdsEndpoint
		if host := strings.TrimSpace(m.env.get("AZURE_POD_IDENTITY_AUTHORITY_HOST")); host != "" {
			endpoint = strings.TrimRight(host, "/") + "/metadata/identity/oauth2/token"
		}
		headers["Metadata"] = "true"
		q.Set("api-version", "2018-02-01")
		if m.client != "" {
			q.Set("client_id", m.client)
		}
		return m.imds(ctx, endpoint+"?"+q.Encode(), headers)
	}
	target := endpoint
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	answer, err := exchange(ctx, with, method, target, headers, body)
	if err != nil {
		return token{}, err
	}
	if m.kind == "azure_arc" && answer.status == http.StatusUnauthorized {
		if answer, err = m.arc(ctx, with, target, answer.header); err != nil {
			return token{}, err
		}
	}
	return parse(answer, time.Now().Unix())
}

// pinned configures TLS verification for the Service Fabric endpoint via trusted roots or SHA-1 thumbprint.
func pinned(roots *x509.CertPool, host, thumbprint string) *tls.Config {
	want := strings.ToLower(strings.NewReplacer(" ", "", ":", "").Replace(strings.TrimSpace(thumbprint)))
	return &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true, VerifyConnection: func(state tls.ConnectionState) error {
		if len(state.PeerCertificates) == 0 {
			return errors.New("the Service Fabric identity endpoint did not send a certificate, so icebath withheld the identity secret")
		}
		leaf := state.PeerCertificates[0]
		if sum := sha1.Sum(leaf.Raw); want != "" && hex.EncodeToString(sum[:]) == want {
			return nil
		}
		chain := x509.NewCertPool()
		for _, c := range state.PeerCertificates[1:] {
			chain.AddCert(c)
		}
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: chain, DNSName: host}); host == "" || err != nil {
			return errors.New("the Service Fabric identity endpoint certificate did not match IDENTITY_SERVER_THUMBPRINT " +
				"or a trusted authority for the host, so icebath withheld the identity secret")
		}
		return nil
	}}
}

// arc responds to an Azure Arc 401 challenge using a local key file from the agent directory.
func (m *managed) arc(ctx context.Context, with *http.Client, target string, challenge http.Header) (reply, error) {
	header := challenge.Get("WWW-Authenticate")
	_, keyPath, ok := strings.Cut(header, "=")
	if !ok {
		return reply{}, fmt.Errorf("Azure Arc requested a key file without specifying its path in WWW-Authenticate: %q.", header)
	}
	keyPath = strings.TrimSpace(keyPath)
	expected := "/var/opt/azcmagent/tokens"
	if runtime.GOOS == "windows" {
		expected = filepath.Join(os.Getenv("ProgramData"), "AzureConnectedMachineAgent", "Tokens")
	}
	if filepath.Dir(keyPath) != expected || filepath.Ext(keyPath) != ".key" {
		return reply{}, fmt.Errorf("Azure Arc specified key file %q outside its agent directory, so icebath rejected it.", keyPath)
	}
	if info, err := os.Stat(keyPath); err != nil || info.Size() > 4096 {
		return reply{}, fmt.Errorf("The Azure Arc key file %q cannot be read or exceeds 4096 bytes.", keyPath)
	}
	key, err := os.ReadFile(keyPath)
	if err != nil {
		return reply{}, fmt.Errorf("The Azure Arc key file cannot be read: %w.", err)
	}
	return exchange(ctx, with, http.MethodGet, target, map[string]string{"Metadata": "true", "Authorization": "Basic " + string(key)}, nil)
}

// imds acquires a token from the instance metadata service with quick reachability probing and exponential retries.
func (m *managed) imds(ctx context.Context, target string, headers map[string]string) (token, error) {
	m.mu.Lock()
	alive := m.alive
	m.mu.Unlock()
	if m.inChain && !alive {
		if _, err := exchange(ctx, m.env.client(time.Second), http.MethodGet, target, headers, nil); err != nil {
			return token{}, &unavailable{imdsUnavailable}
		}
		m.mu.Lock()
		m.alive = true
		m.mu.Unlock()
	}
	wait := 800 * time.Millisecond
	var answer reply
	var err error
	for attempt := 0; attempt <= 5; attempt++ {
		if attempt > 0 {
			if err := credentials.Sleep(ctx, wait); err != nil {
				return token{}, err
			}
			wait *= 2
		}
		if answer, err = exchange(ctx, m.env.client(callWait), http.MethodGet, target, headers, nil); err != nil {
			if m.inChain {
				return token{}, &unavailable{imdsUnavailable}
			}
			return token{}, err
		}
		if status := answer.status; status != http.StatusNotFound && status != http.StatusGone && status != http.StatusTooManyRequests && status < 500 {
			break
		}
	}
	switch {
	case answer.status == http.StatusBadRequest:
		message := "No managed identity is assigned to the computer icebath runs on."
		if m.client != "" {
			message = "The requested managed identity is not assigned to the computer icebath runs on."
		}
		return token{}, &unavailable{message + " Azure error: " + refusal(answer)}
	case answer.status == http.StatusForbidden && bytes.Contains(answer.body, []byte("unreachable")):
		return token{}, &unavailable{"No managed identity responded due to an intermediate gateway failure: " + refusal(answer)}
	}
	return parse(answer, time.Now().Unix())
}

// exchange executes an HTTP request (4 MiB body limit) without following redirects, masking paths/queries on failure.
func exchange(ctx context.Context, with *http.Client, method, target string, headers map[string]string, body io.Reader) (reply, error) {
	failed := func(err error) error {
		if ctx.Err() != nil {
			return errors.Join(credentials.ErrCancelled, ctx.Err())
		}
		return unanswered(target, err)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return reply{}, unanswered(target, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := with.Do(req)
	if err != nil {
		return reply{}, failed(err)
	}
	defer resp.Body.Close()
	if err := redirected(resp); err != nil {
		return reply{status: resp.StatusCode}, err
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return reply{}, failed(err)
	}
	return reply{status: resp.StatusCode, header: resp.Header, body: raw}, nil
}

// call sends an HTTP request and decodes the JSON object response, storing refusal text in "error" on non-JSON bodies.
func call(ctx context.Context, with *http.Client, method, target string, headers map[string]string, body io.Reader) (int, map[string]any, error) {
	answer, err := exchange(ctx, with, method, target, headers, body)
	if err != nil {
		return answer.status, nil, err
	}
	var data map[string]any
	if json.Unmarshal(answer.body, &data) != nil {
		data = map[string]any{"error": refusal(answer)}
	}
	return answer.status, data, nil
}

// toolVariables lists environment variables forwarded to Azure CLI, azd, and PowerShell.
var toolVariables = []string{"AZURE_CONFIG_DIR", "AZD_CONFIG_DIR", "AZURE_EXTENSION_DIR", "PSModulePath", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY",
	"http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "SSL_CERT_FILE", "SSL_CERT_DIR"}

// tooling builds the subprocess environment from machine defaults and toolVariables.
func tooling(env environment) map[string]string {
	out := proc.Machine()
	for _, name := range toolVariables {
		if value, ok := env(name); ok {
			out[name] = value
		}
	}
	return out
}

// safeDir returns a neutral working directory for running external tools.
func safeDir() string {
	if runtime.GOOS == "windows" {
		return cmp.Or(os.Getenv("SYSTEMROOT"), `C:\`)
	}
	return "/bin"
}

// tokenFields matches access tokens in CLI tool output for redaction, compiled on first use.
var tokenFields = lazyRegexp(`(?i)"\w*token"\s*:\s*"[^"]*"?|azsdk%\S*`)

// sanitize masks tokens matched by tokenFields with ****.
func sanitize(out string) string { return tokenFields().ReplaceAllString(out, "****") }

// run executes an external tool in safeDir within timeout.
func run(ctx context.Context, timeout time.Duration, vars func() map[string]string, name string, args ...string) (string, string, int, error) {
	environ := maps.Clone(vars())
	path := packages.Lookup(name, environ)
	if path == name {
		return "", "", -1, exec.ErrNotFound
	}
	capped, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(capped, path, args...)
	cmd.Dir = safeDir()
	environ["AZURE_CORE_NO_COLOR"] = "true"
	cmd.Env = proc.Environ(environ)
	proc.HideWindow(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	code := 0
	if cmd.ProcessState != nil {
		code = proc.ExitCode(cmd.ProcessState)
	}
	if capped.Err() != nil {
		return stdout.String(), stderr.String(), code, capped.Err()
	}
	if _, exited := errors.AsType[*exec.ExitError](err); err != nil && !exited {
		return stdout.String(), stderr.String(), code, err
	}
	return stdout.String(), stderr.String(), code, nil
}

// toolFailure returns an unavailable error when running in a chain, or a standard error otherwise.
func toolFailure(inChain bool, message string) error {
	if inChain {
		return &unavailable{message}
	}
	return errors.New(message)
}

// azureCLI acquires tokens via `az account get-access-token`.
type azureCLI struct {
	tenant  string
	inChain bool
	vars    func() map[string]string
}

func (c *azureCLI) name() string { return "AzureCliCredential" }

func (c *azureCLI) token(ctx context.Context, scopes []string) (token, error) {
	res, err := resource(scopes)
	if err != nil {
		return token{}, err
	}
	args := []string{"account", "get-access-token", "--output", "json", "--resource", res}
	if c.tenant != "" {
		args = append(args, "--tenant", c.tenant)
	}
	out, stderr, code, err := run(ctx, 10*time.Second, c.vars, "az", args...)
	switch {
	case code == -1 && err != nil, code == 127, strings.HasPrefix(stderr, "'az' is not recognized"):
		return token{}, &unavailable{"The Azure CLI is not installed or not on PATH."}
	case errors.Is(err, context.DeadlineExceeded):
		return token{}, &unavailable{"The Azure CLI timed out."}
	case err != nil:
		return token{}, &unavailable{"Failed to run the Azure CLI."}
	case code != 0 && (strings.Contains(stderr, "az login") || strings.Contains(stderr, "az account set")):
		return token{}, &unavailable{"The Azure CLI is not signed in. Run az login on the computer icebath runs on."}
	case code != 0:
		return token{}, toolFailure(c.inChain, cmp.Or(sanitize(stderr), "The Azure CLI failed."))
	}
	var data map[string]any
	if json.Unmarshal([]byte(out), &data) == nil {
		if value, ok := data["accessToken"].(string); ok {
			switch on := data["expires_on"].(type) {
			case float64:
				return token{value: value, expiresOn: int64(on)}, nil
			case string:
				if n, err := strconv.ParseInt(on, 10, 64); err == nil {
					return token{value: value, expiresOn: n}, nil
				}
			}
			if s, ok := data["expiresOn"].(string); ok {
				if t, err := time.ParseInLocation("2006-01-02 15:04:05.999999", s, time.Local); err == nil {
					return token{value: value, expiresOn: t.Unix()}, nil
				}
			}
		}
	}
	return token{}, toolFailure(c.inChain, fmt.Sprintf("The Azure CLI returned no token: %s\nMicrosoft's guide to fixing this: "+
		"https://aka.ms/azsdk/python/identity/azclicredential/troubleshoot", sanitize(out)))
}

// azd acquires tokens via `azd auth token`.
type azd struct {
	tenant  string
	inChain bool
	vars    func() map[string]string
}

func (c *azd) name() string { return "AzureDeveloperCliCredential" }

func (c *azd) token(ctx context.Context, scopes []string) (token, error) {
	if len(scopes) == 0 {
		return token{}, errors.New("Token request has no scope.\nMicrosoft's guide to fixing this: " +
			"https://aka.ms/azsdk/python/identity/azdevclicredential/troubleshoot")
	}
	args := []string{"auth", "token", "--output", "json", "--no-prompt"}
	for _, s := range scopes {
		args = append(args, "--scope", s)
	}
	if c.tenant != "" {
		args = append(args, "--tenant-id", c.tenant)
	}
	out, stderr, code, err := run(ctx, 10*time.Second, c.vars, "azd", args...)
	switch {
	case code == -1 && err != nil, code == 127, strings.HasPrefix(stderr, "'azd' is not recognized"):
		return token{}, &unavailable{azdNotFound}
	case errors.Is(err, context.DeadlineExceeded):
		return token{}, &unavailable{"The Azure Developer CLI timed out."}
	case err != nil:
		return token{}, &unavailable{"Failed to run the Azure Developer CLI."}
	case code != 0 && (strings.Contains(stderr, "azd auth login") || strings.Contains(stderr, "not logged in")):
		return token{}, &unavailable{"The Azure Developer CLI is not signed in. Run `azd auth login`."}
	case code != 0:
		return token{}, toolFailure(c.inChain, cmp.Or(sanitize(stderr), "The Azure Developer CLI failed."))
	}
	var data map[string]any
	if json.Unmarshal([]byte(out), &data) == nil {
		value, _ := data["token"].(string)
		if expires, _ := data["expiresOn"].(string); len(expires) >= 19 && value != "" {
			if t, err := time.Parse("2006-01-02T15:04:05", expires[:19]); err == nil {
				return token{value: value, expiresOn: t.Unix()}, nil
			}
		}
	}
	return token{}, toolFailure(c.inChain, fmt.Sprintf("The Azure Developer CLI returned no token: %s\nMicrosoft's guide to "+
		"fixing this: https://aka.ms/azsdk/python/identity/azdevclicredential/troubleshoot", sanitize(out)))
}

const powershellScript = `$ErrorActionPreference = 'Stop'
[version]$minimumVersion = '2.2.0'
$m = Import-Module Az.Accounts -MinimumVersion $minimumVersion -PassThru -ErrorAction SilentlyContinue
if (! $m) {
    Write-Output NO_AZ_ACCOUNT_MODULE
    exit
}
$params = @{ 'ResourceUrl' = '%s'; 'WarningAction' = 'Ignore' }
%s
$useSecureString = $m.Version -ge [version]'2.17.0' -and $m.Version -lt [version]'5.0.0'
if ($useSecureString) { $params['AsSecureString'] = $true }
$token = Get-AzAccessToken @params
$plain = $token.Token
if ($plain -is [System.Security.SecureString]) {
    $plain = [System.Net.NetworkCredential]::new('', $plain).Password
}
Write-Output "` + "`" + `nazsdk%%$($plain)%%$($token.ExpiresOn.ToUnixTimeSeconds())` + "`" + `n"
`

// powershell acquires tokens via Get-AzAccessToken in non-interactive pwsh.
type powershell struct {
	tenant  string
	inChain bool
	vars    func() map[string]string
}

func (c *powershell) name() string { return "AzurePowerShellCredential" }

func (c *powershell) token(ctx context.Context, scopes []string) (token, error) {
	res, err := resource(scopes)
	if err != nil {
		return token{}, err
	}
	tenantLine := ""
	if c.tenant != "" {
		tenantLine = "$params['TenantId'] = '" + c.tenant + "'"
	}
	units := utf16.Encode([]rune(fmt.Sprintf(powershellScript, res, tenantLine)))
	encoded := make([]byte, 0, len(units)*2)
	for _, u := range units {
		encoded = append(encoded, byte(u), byte(u>>8))
	}
	shell := "pwsh"
	if packages.Lookup(shell, c.vars()) == shell && runtime.GOOS == "windows" {
		shell = "powershell"
	}
	out, stderr, code, err := run(ctx, 10*time.Second, c.vars, shell, "-NoProfile", "-NonInteractive", "-EncodedCommand", base64.StdEncoding.EncodeToString(encoded))
	failure := "PowerShell could not be run.\nMicrosoft's guide to fixing this: https://aka.ms/azsdk/python/identity/powershellcredential/troubleshoot"
	switch {
	case code == -1 && err != nil, code == 127, strings.HasPrefix(stderr, "'pwsh' is not recognized"):
		return token{}, &unavailable{"PowerShell is not installed."}
	case err != nil:
		return token{}, toolFailure(c.inChain, failure)
	case strings.Contains(out, "NO_AZ_ACCOUNT_MODULE"):
		return token{}, &unavailable{"Azure PowerShell requires the Az.Account module, version 2.2.0 or later."}
	case code != 0 && strings.Contains(stderr, "Run Connect-AzAccount to login"):
		return token{}, &unavailable{"Azure PowerShell is not signed in. Run `Connect-AzAccount`."}
	case code != 0 && strings.Contains(stderr, "AuthorizationManager check failed"):
		return token{}, &unavailable{"PowerShell execution policy blocked Azure PowerShell."}
	case code != 0:
		return token{}, toolFailure(c.inChain, failure)
	}
	for _, line := range strings.Split(out, "\n") {
		if parts := strings.Split(strings.TrimSpace(line), "%"); len(parts) == 3 && parts[0] == "azsdk" {
			if n, err := strconv.ParseInt(parts[2], 10, 64); err == nil {
				return token{value: parts[1], expiresOn: n}, nil
			}
		}
	}
	return token{}, toolFailure(c.inChain, fmt.Sprintf("Azure PowerShell returned no token: %s", sanitize(out)))
}

// shared reads tokens from the shared MSAL token cache.
type shared struct {
	username, tenant string
	env              environment
	cache            cache
}

func (c *shared) name() string { return "SharedTokenCacheCredential" }

func (c *shared) forget() { c.cache.forget() }

func sharedCache() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(os.Getenv("LOCALAPPDATA"), ".IdentityService", "msal.cache")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".IdentityService", "msal.cache")
}

func (c *shared) token(ctx context.Context, scopes []string) (token, error) {
	none := func(message string) (token, error) {
		return token{}, &unavailable{message}
	}
	raw, _ := os.ReadFile(sharedCache())
	var store map[string]map[string]map[string]any
	json.Unmarshal(raw, &store)
	var accounts []map[string]any
	for _, account := range store["Account"] {
		if account["authority_type"] != "MSSTS" {
			continue
		}
		realm, _ := account["realm"].(string)
		home, _ := account["home_account_id"].(string)
		if c.username != "" && !strings.EqualFold(fmt.Sprint(account["username"]), c.username) {
			continue
		}
		if c.tenant != "" && realm != c.tenant && !strings.HasSuffix(home, "."+c.tenant) {
			continue
		}
		accounts = append(accounts, account)
	}
	switch {
	case len(accounts) == 0 && len(store["Account"]) == 0:
		return none("The shared Azure sign-in cache has no accounts.")
	case len(accounts) == 0:
		return none("The shared Azure sign-in cache has no matching account for that username and tenant.")
	case len(accounts) > 1:
		return none("The shared Azure sign-in cache has multiple accounts. Set AZURE_USERNAME and AZURE_TENANT_ID to select an account.")
	}
	account := accounts[0]
	home, realm := fmt.Sprint(account["home_account_id"]), fmt.Sprint(account["realm"])
	return c.cache.get(ctx, scopes, func(ctx context.Context) (token, error) {
		now := time.Now().Unix()
		for _, at := range store["AccessToken"] {
			target := " " + strings.ToLower(fmt.Sprint(at["target"])) + " "
			covered := at["home_account_id"] == home && at["realm"] == realm
			for _, s := range scopes {
				covered = covered && strings.Contains(target, " "+strings.ToLower(s)+" ")
			}
			expires, _ := strconv.ParseInt(fmt.Sprint(at["expires_on"]), 10, 64)
			if covered && expires-now > refreshOffset {
				return token{value: fmt.Sprint(at["secret"]), expiresOn: expires}, nil
			}
		}
		for _, rt := range store["RefreshToken"] {
			if rt["home_account_id"] != home || rt["client_id"] != cliClient && rt["family_id"] != "1" {
				continue
			}
			if fresh, err := request(ctx, c.env, realm, url.Values{"client_id": {cliClient}, "grant_type": {"refresh_token"}, "refresh_token": {fmt.Sprint(rt["secret"])},
				"scope": {strings.Join(append(append([]string{}, scopes...), "offline_access", "openid", "profile"), " ")}}); err == nil {
				return fresh, nil
			}
		}
		return token{}, fmt.Errorf("Failed to acquire a token for %v. Sign in again with an Azure SSO tool such as `az login`.", account["username"])
	})
}

// listenFunc opens a loopback callback listener, as credentials.Listen does.
type listenFunc func(host string, port int, path, name, busy string) (*credentials.Callback, error)

// browser performs interactive OAuth2 PKCE sign-in via a local loopback redirect.
type browser struct {
	tenant string
	env    environment
	cache  cache
	open   func(link string) error
	// listen opens the callback listener: through the sign-in's prompter during a sign-in, so that an address the user pastes reaches
	// it, and credentials.Listen otherwise.
	listen listenFunc
	// wait is how long the browser has to come back: the wait a sign-in's client asked for, or callbackWait.
	wait time.Duration
}

func (c *browser) name() string { return "InteractiveBrowserCredential" }

func (c *browser) forget() { c.cache.forget() }

func (c *browser) token(ctx context.Context, scopes []string) (token, error) {
	return c.cache.get(ctx, scopes, func(ctx context.Context) (token, error) {
		listen := c.listen
		if listen == nil {
			listen = credentials.Listen
		}
		callback, err := listen("localhost", 0, "/", "Microsoft Entra ID", "entra_bind_failed")
		if err != nil {
			return token{}, err
		}
		redirect := strings.TrimSuffix(callback.Redirect, "/")
		verifier, challenge := credentials.PKCE(32)
		state := uuid.NewString()
		scope := strings.Join(append(append([]string{}, scopes...), "offline_access", "openid", "profile"), " ")
		link := c.env.authority() + "/" + c.tenant + "/oauth2/v2.0/authorize?" + url.Values{"client_id": {cliClient}, "response_type": {"code"},
			"redirect_uri": {redirect}, "scope": {scope}, "state": {state}, "prompt": {"select_account"}, "code_challenge": {challenge},
			"code_challenge_method": {"S256"}}.Encode()
		if c.open == nil || c.open(link) != nil {
			callback.Close()
			return token{}, errors.New("Could not open a browser on the computer icebath runs on to sign in to Azure. Use an Azure " +
				"credential there that needs no browser, such as az login, or a service principal through the Microsoft Entra ID way in " +
				"/providers.")
		}
		wait := cmp.Or(c.wait, callbackWait)
		code, err := callback.Wait(ctx, wait, state, "azure-foundry")
		if err != nil {
			if failure, ok := errors.AsType[*credentials.AuthError](err); ok && failure.Code == "callback_timeout" {
				return token{}, errors.New("Browser sign-in timed out after " + strs.Span(max(wait, 5*time.Second)) + ".")
			}
			return token{}, err
		}
		return request(ctx, c.env, c.tenant, url.Values{"client_id": {cliClient}, "grant_type": {"authorization_code"}, "code": {code},
			"redirect_uri": {redirect}, "code_verifier": {verifier}, "scope": {scope}})
	})
}

// members lists DefaultAzureCredential members and their AZURE_TOKEN_CREDENTIALS selectors.
var members = []struct{ key, picks string }{
	{"environmentcredential", "environmentcredential"}, {"workloadidentitycredential", "workloadidentitycredential"},
	{"managedidentitycredential", "managedidentitycredential"}, {"sharedtokencachecredential", ""},
	{"visualstudiocodecredential", "visualstudiocodecredential"}, {"azureclicredential", "azureclicredential"},
	{"azuredeveloperclicredential", "azuredeveloperclicredential"}, {"azurepowershellcredential", "azurepowershellcredential"},
	{"interactivebrowsercredential", "interactivebrowsercredential"}, {"brokercredential", ""},
}

// included determines active chain members from AZURE_TOKEN_CREDENTIALS and the browser flag.
func included(env environment, browser bool) (map[string]bool, error) {
	include := map[string]bool{}
	for _, m := range members {
		include[m.key] = m.key != "interactivebrowsercredential"
	}
	dev := map[string]bool{"visualstudiocodecredential": true, "azureclicredential": true, "azuredeveloperclicredential": true,
		"azurepowershellcredential": true, "sharedtokencachecredential": true, "brokercredential": true}
	prod := map[string]bool{"environmentcredential": true, "workloadidentitycredential": true, "managedidentitycredential": true}
	switch picked := strings.ToLower(strings.TrimSpace(env.get("AZURE_TOKEN_CREDENTIALS"))); picked {
	case "":
	case "dev", "prod":
		keep := dev
		if picked == "prod" {
			keep = prod
		}
		for k := range include {
			include[k] = keep[k]
		}
	default:
		var valid []string
		chosen := ""
		for _, m := range members {
			if m.picks != "" {
				valid = append(valid, m.picks)
			}
			if m.picks == picked {
				chosen = m.key
			}
		}
		if chosen == "" {
			sort.Strings(valid)
			return nil, fmt.Errorf("Invalid AZURE_TOKEN_CREDENTIALS value %s. Must be one of %s.", picked, strings.Join(append([]string{"dev", "prod"}, valid...), ", "))
		}
		for k := range include {
			include[k] = k == chosen
		}
	}
	if browser {
		include["interactivebrowsercredential"] = true
	}
	return include, nil
}

// chain tries DefaultAzureCredential members in order and caches the winning member.
type chain struct {
	members []entra
	mu      sync.Mutex
	winner  entra
}

// machine provides subprocess environment and optional msalruntime loader for chain members.
type machine struct {
	vars    func() map[string]string
	library msal
}

// defaultChain builds the DefaultAzureCredential chain from AZURE_TOKEN_CREDENTIALS and provider ignore rules. open and listen are what
// the interactive browser member opens its link and its callback listener with, and wait how long it waits for the browser to come back.
func defaultChain(env environment, on machine, browserIncluded bool, open func(string) error, listen listenFunc, wait time.Duration,
	ignores func(name string) bool) (*chain, error) {
	// Check if the entire chain is ignored before any member succeeds.
	if whole := sourceOf("DefaultAzureCredential"); ignores(whole) {
		return nil, fmt.Errorf("Azure Foundry excludes %s. Re-enable them in /providers or add an API key.", whole)
	}
	include, err := included(env, browserIncluded)
	if err != nil {
		return nil, err
	}
	var all []entra
	if include["environmentcredential"] {
		e, err := environmentCredential(env)
		if err != nil {
			return nil, err
		}
		all = append(all, e)
	}
	if include["workloadidentitycredential"] && env.get("AZURE_AUTHORITY_HOST") != "" && env.get("AZURE_TENANT_ID") != "" && env.get("AZURE_FEDERATED_TOKEN_FILE") != "" {
		w, err := workloadIdentity(env, env.get("AZURE_TENANT_ID"), env.get("AZURE_CLIENT_ID"), env.get("AZURE_FEDERATED_TOKEN_FILE"))
		if err != nil {
			return nil, err
		}
		all = append(all, w)
	}
	if include["managedidentitycredential"] {
		all = append(all, managedIdentity(env, env.get("AZURE_CLIENT_ID"), !include["workloadidentitycredential"], true))
	}
	if include["sharedtokencachecredential"] {
		all = append(all, &shared{username: env.get("AZURE_USERNAME"), tenant: env.get("AZURE_TENANT_ID"), env: env})
	}
	if include["visualstudiocodecredential"] {
		v, err := vscodeCredential(env, on.library)
		if err != nil {
			return nil, err
		}
		all = append(all, v)
	}
	if include["azureclicredential"] {
		all = append(all, &azureCLI{inChain: true, vars: on.vars})
	}
	if include["azurepowershellcredential"] {
		all = append(all, &powershell{inChain: true, vars: on.vars})
	}
	if include["azuredeveloperclicredential"] {
		all = append(all, &azd{inChain: true, vars: on.vars})
	}
	if include["interactivebrowsercredential"] {
		all = append(all, &browser{tenant: cmp.Or(env.get("AZURE_TENANT_ID"), "organizations"), env: env, open: open, listen: listen,
			wait: wait})
	}
	if include["brokercredential"] {
		all = append(all, &defaultBroker{env: env, library: on.library, tenant: env.get("AZURE_TENANT_ID")})
	}
	var kept []entra
	for _, member := range all {
		if !ignores(sourceOf(member.name())) {
			kept = append(kept, member)
		}
	}
	return &chain{members: kept}, nil
}

func (c *chain) name() string { return "DefaultAzureCredential" }

func (c *chain) forget() {
	for _, member := range c.members {
		if f, ok := member.(forgetter); ok {
			f.forget()
		}
	}
}

func (c *chain) token(ctx context.Context, scopes []string) (token, error) {
	c.mu.Lock()
	winner := c.winner
	c.mu.Unlock()
	if winner != nil {
		return winner.token(ctx, scopes)
	}
	var attempts strings.Builder
	for _, member := range c.members {
		t, err := member.token(ctx, scopes)
		if err == nil {
			log.Info().Msg("DefaultAzureCredential acquired a token from " + member.name())
			c.mu.Lock()
			c.winner = member
			c.mu.Unlock()
			return t, nil
		}
		fmt.Fprintf(&attempts, "\n  %s: %s", SignedInBy(member.name()), err.Error())
		if _, ok := errors.AsType[*unavailable](err); !ok {
			break
		}
	}
	message := "No Azure credential of the icebath computer returned a token."
	if attempts.Len() > 0 {
		message += "\nErrors by sign-in method:" + attempts.String()
	}
	return token{}, errors.New(message + troubleshoot)
}

// interactive reports whether the chain includes interactive browser sign-in.
func (c *chain) interactive() bool {
	for _, member := range c.members {
		if _, ok := member.(*browser); ok {
			return true
		}
	}
	return false
}

// answered returns the name of the winning credential, or DefaultAzureCredential if none has succeeded yet.
func (c *chain) answered() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.winner != nil {
		return c.winner.name()
	}
	return c.name()
}

// own builds a credential from the account's service principal or user-assigned managed identity.
func own(env environment) (entra, error) {
	tenant, client := env.get("AZURE_TENANT_ID"), env.get("AZURE_CLIENT_ID")
	secret, certificate, file := env.get("AZURE_CLIENT_SECRET"), env.get("AZURE_CLIENT_CERTIFICATE_PATH"), env.get("AZURE_FEDERATED_TOKEN_FILE")
	switch {
	case tenant != "" && client != "" && secret != "":
		return secretPrincipal(env, tenant, client, secret)
	case tenant != "" && client != "" && certificate != "":
		return certificatePrincipal(env, tenant, client, certificate, env.get("AZURE_CLIENT_CERTIFICATE_PASSWORD"), env.get("AZURE_CLIENT_SEND_CERTIFICATE_CHAIN") != "")
	case tenant != "" && client != "" && file != "":
		return workloadIdentity(env, tenant, client, file)
	case client != "" && tenant == "":
		return managedIdentity(env, client, false, false), nil
	}
	return nil, errors.New("A service principal requires a tenant ID, client ID, and client secret or certificate. " +
		"With only a client ID, the account uses a user-assigned managed identity.")
}

// sources returns descriptions for configured profile environment credential sources.
func sources(env environment) []string {
	var out []string
	if strings.TrimSpace(env.get("AZURE_FEDERATED_TOKEN_FILE")) != "" {
		out = append(out, "a workload identity from AZURE_FEDERATED_TOKEN_FILE")
	}
	if env.get("AZURE_CLIENT_ID") != "" && env.get("AZURE_CLIENT_SECRET") != "" && env.get("AZURE_TENANT_ID") != "" {
		out = append(out, "a client secret from AZURE_ variables")
	}
	if strings.TrimSpace(env.get("IDENTITY_ENDPOINT")) != "" || strings.TrimSpace(env.get("MSI_ENDPOINT")) != "" {
		out = append(out, "a managed identity")
	}
	return out
}

// SignedInBy returns the display label for an Entra credential name.
func SignedInBy(name string) string {
	words := map[string]string{"VisualStudioCodeCredential": "the VS Code sign-in", "BrokerCredential": "the Windows sign-in broker",
		"InteractiveBrowserBrokerCredential": "the sign-in broker in a browser", "ClientSecretCredential": "a client secret",
		"CertificateCredential": "a certificate", "WorkloadIdentityCredential": "a workload identity", "UsernamePasswordCredential": "a user name and password",
		"EnvironmentCredential": "the AZURE_ variables", "ManagedIdentityCredential": "a managed identity", "AzureCliCredential": "az login",
		"AzureDeveloperCliCredential": "azd auth login", "AzurePowerShellCredential": "Azure PowerShell", "SharedTokenCacheCredential": "the shared sign-in cache",
		"InteractiveBrowserCredential": "a browser sign-in", "DefaultAzureCredential": "the Azure credentials of the icebath computer"}
	return cmp.Or(words[name], name)
}
