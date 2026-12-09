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

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// cliClient is the Azure CLI client ID, which the browser sign-in and the shared cache use
	cliClient        = "04b07795-8ddb-461a-bbee-02f9e1bf7b46"
	defaultAuthority = "login.microsoftonline.com"
	// refreshOffset is the time before its expiry, in seconds, when a token is minted again. minRefresh is the shortest time, in seconds,
	// between two early renewals
	refreshOffset   = 300
	minRefresh      = 30
	assertionType   = "urn:ietf:params:oauth:client-assertion-type:jwt-bearer"
	imdsEndpoint    = "http://169.254.169.254/metadata/identity/oauth2/token"
	troubleshoot    = "\nMicrosoft's guide to fixing this: https://aka.ms/azsdk/python/identity/defaultazurecredential/troubleshoot"
	envUnavailable  = "The AZURE_ variables are not all set. Microsoft's guide: https://aka.ms/azsdk/python/identity/environmentcredential/troubleshoot"
	imdsUnavailable = "No managed identity answered, because the instance metadata service did not respond."
	invalidTenant   = "That tenant ID can't be right. Find yours as https://learn.microsoft.com/partner-center/find-ids-and-domain-names shows."
	azdNotFound     = "The Azure Developer CLI is not installed. Install it from https://aka.ms/azure-dev, then sign in with `azd auth login`."
	probeHint       = "Azure's sign-in is slow when its token service can't be reached or your az login is old. Run `az login`, or set AZURE_CLIENT_ID, AZURE_TENANT_ID and AZURE_CLIENT_SECRET."
)

var tenantName = regexp.MustCompile(`^[0-9A-Za-z.-]+$`)

// token is a token that Entra minted, with its expiry and its renewal time in Unix seconds
type token struct {
	value     string
	expiresOn int64
	refreshOn int64
}

// entra is a source for one kind of Entra token
type entra interface {
	token(ctx context.Context, scopes []string) (token, error)
	name() string
}

// forgetter is a source that keeps its tokens. forget drops them for a forced renewal
type forgetter interface{ forget() }

// unavailable is the error from a chain member that does not apply here. The chain then tries the next member
type unavailable struct{ message string }

func (e *unavailable) Error() string { return e.message }

// cache keeps a token for each set of scopes and renews it like MSAL: once near its expiry, and early after refresh_on at most every 30
// seconds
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

// forget drops the kept tokens, so the next request mints a token again
func (c *cache) forget() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tokens = nil
}

// environment looks up the variables that the chain reads in the profile environment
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
	if !tenantName.MatchString(tenant) {
		return errors.New(invalidTenant)
	}
	return nil
}

// callWait is the time limit for a call to the Microsoft sign-in service or to a managed identity endpoint
const callWait = 30 * time.Second

// client returns a client for calls in the environment, through its proxy and with the authorities it trusts. Each call ends within the
// timeout. The client never follows a redirect, because every call in this package carries a credential or asks for a token: a client
// secret, a signed assertion, a refresh token, a password, an authorization code or a managed identity secret. The sign-in service and
// the managed identity endpoints answer at the requested address, so a redirect answer comes back unchanged
func (e environment) client(timeout time.Duration) *http.Client {
	client := httpx.Client(e.get, timeout)
	client.CheckRedirect = refuse
	return client
}

// refuse is the redirect check for every client in this package. It never follows a redirect, so a token request, its body and its
// headers reach only the address in the request
func refuse(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// redirected returns an error when the answer is a redirect, and returns nil otherwise. The error shows the scheme and the host from the
// request address, and never the path or the query
func redirected(resp *http.Response) error {
	if resp.StatusCode < 300 || resp.StatusCode > 399 {
		return nil
	}
	return fmt.Errorf("%s://%s answered with a redirect, HTTP %d. icebath does not follow it, because the request carries a credential or "+
		"asks for a token.", resp.Request.URL.Scheme, resp.Request.URL.Host, resp.StatusCode)
}

// reply is one answer that exchange read: its status, its headers and its body
type reply struct {
	status int
	header http.Header
	body   []byte
}

// refusal returns the reason that an answer without a token gives, as a sentence for an error text. A JSON object gives the
// error_description or error text that explained reads, otherwise the message that httpx.Message finds, where the App Service and
// Service Fabric identity endpoints put their reason. A body that is not a JSON object shows on one line only with an error status,
// because the body of any other answer may be a token answer that can't be read. No other field of the answer reaches the text, so a
// token in the answer never does
func refusal(answer reply) string {
	var body map[string]any
	if json.Unmarshal(answer.body, &body) != nil {
		if answer.status < 400 {
			return "The answer is not a JSON object, so it is not shown."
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

// parse returns the token in an AAD v2 answer. Its renewal time comes from refresh_in, otherwise from half the lifetime when the token
// lives two hours or more. An answer with a status other than 200 or without a token fails with the reason that refusal gives, and a
// token without an expiry time fails with a text that has nothing from the answer, so no error shows a token
func parse(answer reply, requested int64) (token, error) {
	var data map[string]any
	if json.Unmarshal(answer.body, &data) != nil {
		// A body that is not a JSON object reads as an answer without a token
		data = nil
	}
	value, _ := data["access_token"].(string)
	if answer.status != http.StatusOK || value == "" {
		return token{}, fmt.Errorf("Microsoft Entra ID answered with HTTP status %d and without a token: %s", answer.status, refusal(answer))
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
		return token{}, errors.New("Microsoft Entra ID gave a token without an expiry time, so icebath did not use it.")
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

// request posts an AAD v2 token request to the tenant token endpoint through exchange, and reads the token from the answer with parse
func request(ctx context.Context, env environment, tenant string, form url.Values) (token, error) {
	requested := time.Now().Unix()
	answer, err := exchange(ctx, env.client(callWait), http.MethodPost, env.authority()+"/"+tenant+"/oauth2/v2.0/token",
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, strings.NewReader(form.Encode()))
	if err != nil {
		return token{}, err
	}
	return parse(answer, requested)
}

// principal is a service principal that proves itself with a client secret or a signed assertion. It signs in through the confidential
// client in app when app is set, otherwise straight at the tenant token endpoint
type principal struct {
	label, tenant, client string
	env                   environment
	// proof returns the fields that prove the client, with an assertion signed for the token endpoint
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

// certificatePrincipal returns a service principal that signs an RS256 assertion with the certificate thumbprint, and sends the
// certificate chain when sendChain is set
func certificatePrincipal(env environment, tenant, client, path, password string, sendChain bool) (*principal, error) {
	if err := validTenant(tenant); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("The certificate file %s can't be read: %w.", path, err)
	}
	key, certs, err := certificate(raw, password)
	if err != nil {
		if strings.HasPrefix(err.Error(), "The certificate") {
			return nil, err
		}
		return nil, fmt.Errorf("The certificate file %s can't be used, because its password is wrong or the file is damaged. The detail: %w.", path, err)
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

// sign returns an RS256 compact JWS with the given header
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

// certificate reads the RSA key and the certificate chain in PEM text or a PFX archive, with the key certificate first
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
		return nil, nil, errors.New("The certificate file must hold its private key too.")
	}
	for i, c := range certs {
		if public, ok := c.PublicKey.(*rsa.PublicKey); ok && public.Equal(&rsaKey.PublicKey) {
			certs[0], certs[i] = certs[i], certs[0]
			break
		}
	}
	return rsaKey, certs, nil
}

// workloadIdentity returns a service principal that sends the federated token file as its assertion, and reads the file again at most
// every ten minutes
func workloadIdentity(env environment, tenant, client, file string) (*principal, error) {
	switch {
	case tenant == "":
		return nil, errors.New("Workload identity needs a tenant ID. Set Tenant ID or AZURE_TENANT_ID.")
	case client == "":
		return nil, errors.New("Workload identity needs a client ID. Set Client ID or AZURE_CLIENT_ID.")
	case file == "":
		return nil, errors.New("Workload identity needs a federated token file. Set AZURE_FEDERATED_TOKEN_FILE.")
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

// password is the resource owner password grant for a public client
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

// fromEnvironment is the service principal that the AZURE_ variables set: a client secret, otherwise a certificate, otherwise a user name
// and password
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

// resource returns the resource for a managed identity request: the only scope, without /.default
func resource(scopes []string) (string, error) {
	if len(scopes) != 1 {
		return "", errors.New("This Azure sign-in takes exactly one scope for each token.")
	}
	return strings.TrimSuffix(scopes[0], "/.default"), nil
}

// managed is the managed identity on the platform that the variables identify, otherwise the instance metadata service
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
		return token{}, &unavailable{"No managed identity is available here."}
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

// request sends one token request in the platform format, and adds the platform secret header when the platform uses a secret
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
		// The Service Fabric endpoint serves its own certificate, and IDENTITY_SERVER_THUMBPRINT identifies that certificate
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
			return token{}, errors.New("Cloud Shell does not take user-assigned managed identities.")
		}
		method, endpoint, headers["Metadata"] = http.MethodPost, m.env.get("MSI_ENDPOINT"), "true"
		body, q = strings.NewReader(url.Values{"resource": {res}}.Encode()), url.Values{}
		headers["Content-Type"] = "application/x-www-form-urlencoded"
	case "azure_arc":
		if m.client != "" {
			return token{}, errors.New("Azure Arc does not take user-assigned managed identities.")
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

// pinned returns the TLS settings for the Service Fabric identity endpoint at host. A certificate passes when it chains to an authority in
// roots and matches host, or when its SHA-1 thumbprint matches thumbprint, the way MSAL for .NET checks the endpoint. Any other
// certificate stops the handshake, so the identity secret never reaches a server that only claims the endpoint address. A handshake
// error reaches the user inside the sentence that unanswered builds, so each one is a clause without a closing period
func pinned(roots *x509.CertPool, host, thumbprint string) *tls.Config {
	want := strings.ToLower(strings.NewReplacer(" ", "", ":", "").Replace(strings.TrimSpace(thumbprint)))
	return &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true, VerifyConnection: func(state tls.ConnectionState) error {
		if len(state.PeerCertificates) == 0 {
			return errors.New("the Service Fabric identity endpoint did not send a certificate, so icebath did not send the identity " +
				"secret")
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
			return errors.New("the Service Fabric identity endpoint sent a certificate with a thumbprint other than " +
				"IDENTITY_SERVER_THUMBPRINT, and no trusted authority signed it for the endpoint host, so icebath did not send the " +
				"identity secret")
		}
		return nil
	}}
}

// arc answers the Azure Arc challenge in the headers of a 401 answer with the key file that the agent names there, reads the key only
// from the agent folder, and returns the answer to the request that carries the key
func (m *managed) arc(ctx context.Context, with *http.Client, target string, challenge http.Header) (reply, error) {
	header := challenge.Get("WWW-Authenticate")
	_, keyPath, ok := strings.Cut(header, "=")
	if !ok {
		return reply{}, fmt.Errorf("Azure Arc asked for its key file without naming the file. Its WWW-Authenticate header was %q.", header)
	}
	keyPath = strings.TrimSpace(keyPath)
	expected := "/var/opt/azcmagent/tokens"
	if runtime.GOOS == "windows" {
		expected = filepath.Join(os.Getenv("ProgramData"), "AzureConnectedMachineAgent", "Tokens")
	}
	if filepath.Dir(keyPath) != expected || filepath.Ext(keyPath) != ".key" {
		return reply{}, fmt.Errorf("Azure Arc named the key file %q outside its own folder, so icebath refused it.", keyPath)
	}
	if info, err := os.Stat(keyPath); err != nil || info.Size() > 4096 {
		return reply{}, fmt.Errorf("The Azure Arc key file %q can't be used, because it can't be read or is larger than 4096 bytes.", keyPath)
	}
	key, err := os.ReadFile(keyPath)
	if err != nil {
		return reply{}, fmt.Errorf("The Azure Arc key file can't be read: %w.", err)
	}
	return exchange(ctx, with, http.MethodGet, target, map[string]string{"Metadata": "true", "Authorization": "Basic " + string(key)}, nil)
}

// imds returns a token from the instance metadata service. In a chain it first checks within a second that the service answers, and then
// it tries again while the answers may pass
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
		message := "No managed identity is assigned to this computer."
		if m.client != "" {
			message = "The managed identity asked for is not assigned to this computer."
		}
		return token{}, &unavailable{message + " Azure said: " + refusal(answer)}
	case answer.status == http.StatusForbidden && bytes.Contains(answer.body, []byte("unreachable")):
		return token{}, &unavailable{"No managed identity answered, because a gateway in between failed: " + refusal(answer)}
	}
	return parse(answer, time.Now().Unix())
}

// exchange sends one request with the headers and returns the answer, with its body read up to 4 MiB. A request that fails before its
// answer is read gives the error from unanswered, which shows the scheme and the host of target and never its path or query, and a
// cancelled request gives credentials.ErrCancelled with the context error. A redirect answer fails with the error from redirected, because
// the clients in this package never follow a redirect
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

// call sends a JSON request through exchange and returns the status and the decoded object body. A body that is not a JSON object gives
// an object whose error field holds the reason that refusal gives, so a caller that checks the field sees a failed answer, and a body
// that refusal keeps back never reaches an error text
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

// toolVariables lists the variables that an Azure developer tool reads beside the machine variables: where it keeps its sign-in and
// extensions, its PowerShell modules, the proxy and the authorities it trusts
var toolVariables = []string{"AZURE_CONFIG_DIR", "AZD_CONFIG_DIR", "AZURE_EXTENSION_DIR", "PSModulePath", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY",
	"http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "SSL_CERT_FILE", "SSL_CERT_DIR"}

// tooling returns the environment for the developer tools in a chain that reads its variables one at a time, as in a sign-in: the
// machine environment, plus the toolVariables values that the environment sets
func tooling(env environment) map[string]string {
	out := proc.Machine()
	for _, name := range toolVariables {
		if value, ok := env(name); ok {
			out[name] = value
		}
	}
	return out
}

// safeDir returns the folder where a tool runs, never the caller folder
func safeDir() string {
	if runtime.GOOS == "windows" {
		return cmp.Or(os.Getenv("SYSTEMROOT"), `C:\`)
	}
	return "/bin"
}

// tokenFields finds a token in the output of a developer tool: a JSON field with a name that ends in token, such as accessToken from az
// and token from azd, up to its closing quote or the end of the output, and the azsdk line that the Azure PowerShell script writes
var tokenFields = regexp.MustCompile(`(?i)"\w*token"\s*:\s*"[^"]*"?|azsdk%\S*`)

// sanitize returns a tool output with each token that tokenFields finds replaced by ****, so a tool answer can go into an error text
func sanitize(out string) string { return tokenFields.ReplaceAllString(out, "****") }

// run runs a tool within the timeout with the environment that vars returns, and finds the tool on that search path. It returns the tool
// output, its error output and its exit code, or -1 with an error when the tool cannot start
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

// toolFailure returns the error for a failed tool. The error lets a chain try its next member only when the tool runs in a chain
func toolFailure(inChain bool, message string) error {
	if inChain {
		return &unavailable{message}
	}
	return errors.New(message)
}

// azureCLI is the Azure CLI sign-in. It runs az account get-access-token with the profile environment that vars returns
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
		return token{}, &unavailable{"The Azure CLI is not installed, or not on your PATH."}
	case errors.Is(err, context.DeadlineExceeded):
		return token{}, &unavailable{"The Azure CLI took too long to answer."}
	case err != nil:
		return token{}, &unavailable{"The Azure CLI could not be run."}
	case code != 0 && (strings.Contains(stderr, "az login") || strings.Contains(stderr, "az account set")):
		return token{}, &unavailable{"The Azure CLI is not signed in. Run `az login`."}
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
	return token{}, toolFailure(c.inChain, fmt.Sprintf("The Azure CLI answered without a token: %s\nMicrosoft's guide to fixing this: "+
		"https://aka.ms/azsdk/python/identity/azclicredential/troubleshoot", sanitize(out)))
}

// azd is the Azure Developer CLI sign-in. It runs azd auth token with the profile environment that vars returns
type azd struct {
	tenant  string
	inChain bool
	vars    func() map[string]string
}

func (c *azd) name() string { return "AzureDeveloperCliCredential" }

func (c *azd) token(ctx context.Context, scopes []string) (token, error) {
	if len(scopes) == 0 {
		return token{}, errors.New("The request for a token has no scope.\nMicrosoft's guide to fixing this: " +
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
		return token{}, &unavailable{"The Azure Developer CLI took too long to answer."}
	case err != nil:
		return token{}, &unavailable{"The Azure Developer CLI could not be run."}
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
	return token{}, toolFailure(c.inChain, fmt.Sprintf("The Azure Developer CLI answered without a token: %s\nMicrosoft's guide to "+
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

// powershell is the Azure PowerShell sign-in. It runs Get-AzAccessToken in a pwsh that never prompts, with the profile environment that
// vars returns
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
		return token{}, &unavailable{"Azure PowerShell needs the Az.Account module, version 2.2.0 or later, which is not installed."}
	case code != 0 && strings.Contains(stderr, "Run Connect-AzAccount to login"):
		return token{}, &unavailable{"Azure PowerShell is not signed in. Run `Connect-AzAccount`."}
	case code != 0 && strings.Contains(stderr, "AuthorizationManager check failed"):
		return token{}, &unavailable{"PowerShell's execution policy stopped Azure PowerShell from running."}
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
	return token{}, toolFailure(c.inChain, fmt.Sprintf("Azure PowerShell answered without a token: %s", sanitize(out)))
}

// shared is the sign-in that the Microsoft developer tools keep in the shared MSAL token cache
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
		return none("The shared Azure sign-in cache has no account with that user name and tenant.")
	case len(accounts) > 1:
		return none("The shared Azure sign-in cache has several accounts. Set AZURE_USERNAME and AZURE_TENANT_ID to choose the account.")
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
		return token{}, fmt.Errorf("No token could be had for %v. Sign in again with a tool that uses Azure single sign-on, such as `az login`.", account["username"])
	})
}

// browser is the sign-in in the browser on this computer, with an authorization code and PKCE on a loopback redirect
type browser struct {
	tenant string
	env    environment
	cache  cache
	open   func(link string) error
}

func (c *browser) name() string { return "InteractiveBrowserCredential" }

func (c *browser) forget() { c.cache.forget() }

func (c *browser) token(ctx context.Context, scopes []string) (token, error) {
	return c.cache.get(ctx, scopes, func(ctx context.Context) (token, error) {
		callback, err := credentials.Listen("localhost", 0, "/", "Microsoft Entra ID", "entra_bind_failed")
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
			return token{}, errors.New("A browser could not be opened to sign in to Azure.")
		}
		code, err := callback.Wait(ctx, 300*time.Second, state, "azure-foundry")
		if err != nil {
			if failure, ok := errors.AsType[*credentials.AuthError](err); ok && failure.Code == "callback_timeout" {
				return token{}, errors.New("The Azure sign-in in the browser did not finish within 5 minutes.")
			}
			return token{}, err
		}
		return request(ctx, c.env, c.tenant, url.Values{"client_id": {cliClient}, "grant_type": {"authorization_code"}, "code": {code},
			"redirect_uri": {redirect}, "code_verifier": {verifier}, "scope": {scope}})
	})
}

// members lists the chain members, each with the AZURE_TOKEN_CREDENTIALS name that picks only that member
var members = []struct{ key, picks string }{
	{"environmentcredential", "environmentcredential"}, {"workloadidentitycredential", "workloadidentitycredential"},
	{"managedidentitycredential", "managedidentitycredential"}, {"sharedtokencachecredential", ""},
	{"visualstudiocodecredential", "visualstudiocodecredential"}, {"azureclicredential", "azureclicredential"},
	{"azuredeveloperclicredential", "azuredeveloperclicredential"}, {"azurepowershellcredential", "azurepowershellcredential"},
	{"interactivebrowsercredential", "interactivebrowsercredential"}, {"brokercredential", ""},
}

// included returns the members that AZURE_TOKEN_CREDENTIALS and the browser opt-in keep in the chain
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
			return nil, fmt.Errorf("AZURE_TOKEN_CREDENTIALS can't be %s. Set it to one of %s.", picked, strings.Join(append([]string{"dev", "prod"}, valid...), ", "))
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

// chain is the DefaultAzureCredential chain. It keeps the first member that answers
type chain struct {
	members []entra
	mu      sync.Mutex
	winner  entra
}

// machine has what the chain members run and load for one profile: the environment for the programs they run, and the sign-in broker
// library, which is unset when no package host exists
type machine struct {
	vars    func() map[string]string
	library msal
}

// defaultChain returns the chain that AZURE_TOKEN_CREDENTIALS picks, without the members that the provider ignores. It fails when the
// provider ignores the whole chain. on gives the programs that the chain runs and the library that it loads
func defaultChain(env environment, on machine, browserIncluded bool, open func(string) error, ignores func(name string) bool) (*chain, error) {
	// Until a member answers, a credential gives the whole chain as its source, so the provider can leave out the whole chain too
	if whole := sourceOf("DefaultAzureCredential"); ignores(whole) {
		return nil, fmt.Errorf("Azure Foundry leaves out %s. Turn them on again in /providers, or add an API key there.", whole)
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
		all = append(all, &browser{tenant: cmp.Or(env.get("AZURE_TENANT_ID"), "organizations"), env: env, open: open})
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
	message := "No Azure sign-in on this computer gave a token."
	if attempts.Len() > 0 {
		message += "\nErrors by sign-in method:" + attempts.String()
	}
	return token{}, errors.New(message + troubleshoot)
}

// interactive reports whether the chain has the browser sign-in, which waits for the user
func (c *chain) interactive() bool {
	for _, member := range c.members {
		if _, ok := member.(*browser); ok {
			return true
		}
	}
	return false
}

// answered returns the name for the member that answered, or the chain name until a member answers
func (c *chain) answered() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.winner != nil {
		return c.winner.name()
	}
	return c.name()
}

// own returns the credential that the account service principal sets: its secret, otherwise its certificate, otherwise the federated
// token file in the variables, otherwise only the user-assigned managed identity for its client ID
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
	return nil, errors.New("The account's service principal needs a tenant ID, a client ID, and a client secret or a certificate. " +
		"With only a client ID, the account uses a user-assigned managed identity.")
}

// sources returns labels for the profile variables that pick a chain credential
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

// SignedInBy returns the words that the user reads for the Azure sign-in with the name
func SignedInBy(name string) string {
	words := map[string]string{"VisualStudioCodeCredential": "the VS Code sign-in", "BrokerCredential": "the Windows sign-in broker",
		"InteractiveBrowserBrokerCredential": "the sign-in broker in a browser", "ClientSecretCredential": "a client secret",
		"CertificateCredential": "a certificate", "WorkloadIdentityCredential": "a workload identity", "UsernamePasswordCredential": "a user name and password",
		"EnvironmentCredential": "the AZURE_ variables", "ManagedIdentityCredential": "a managed identity", "AzureCliCredential": "az login",
		"AzureDeveloperCliCredential": "azd auth login", "AzurePowerShellCredential": "Azure PowerShell", "SharedTokenCacheCredential": "the shared sign-in cache",
		"InteractiveBrowserCredential": "a browser sign-in", "DefaultAzureCredential": "the usual Azure sign-ins"}
	return cmp.Or(words[name], name)
}
