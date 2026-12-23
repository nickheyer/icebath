package credentials

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// knownAuthorities lists Microsoft's published authority hosts that skip instance discovery, built on first use.
var knownAuthorities = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"login.microsoftonline.com": true, "login.microsoft.com": true, "login.windows.net": true,
		"sts.windows.net": true, "login.chinacloudapi.cn": true, "login.partner.microsoftonline.cn": true, "login.microsoftonline.de": true,
		"login-us.microsoftonline.com": true, "login.microsoftonline.us": true, "login.usgovcloudapi.net": true, "login.sovcloud-identity.fr": true,
		"login.sovcloud-identity.de": true, "login.sovcloud-identity.sg": true}
})

// b2cHosts lists B2C and CIAM authority hosts that skip instance discovery.
var b2cHosts = []string{"b2clogin.com", "b2clogin.cn", "b2clogin.us", "b2clogin.de", "ciamlogin.com"}

// strictAuthority returns the https origin for AZURE_AUTHORITY_HOST or the default authority, rejecting non-https schemes.
func (e environment) strictAuthority() (string, error) {
	authority, ok := e("AZURE_AUTHORITY_HOST")
	if !ok {
		authority = defaultAuthority
	}
	parsed, err := url.Parse(strings.TrimSpace(authority))
	if err != nil {
		return "", fmt.Errorf("AZURE_AUTHORITY_HOST cannot be parsed as a URL. Set it to a host name such as %s.", defaultAuthority)
	}
	if parsed.Scheme == "" || parsed.Host == "" && !strings.Contains(authority, "://") {
		return "https://" + strings.TrimRight(strings.TrimSpace(authority), " /"), nil
	}
	if parsed.Scheme != "https" {
		return "", fmt.Errorf("The sign-in URL %s://%s cannot be used because it does not use https.", parsed.Scheme, parsed.Host)
	}
	return strings.TrimRight(strings.TrimSpace(authority), " /"), nil
}

// retryable reports whether an HTTP status warrants retrying (408, 429, 500, 502, 503, 504, or 506-998).
func retryable(status int) bool {
	switch status {
	case 408, 429, 500, 502, 503, 504:
		return true
	}
	return status >= 506 && status < 999
}

// send issues an HTTP request with retries and exponential backoff, using environment.client so redirects are never followed.
func send(ctx context.Context, env environment, method, target string, headers map[string]string, form url.Values, retryPOST bool) (int, []byte,
	error) {
	headers = mergeHeaders(headers, map[string]string{"x-ms-client-request-id": uuid.NewString()})
	body := form.Encode()
	total, connects, reads, statuses, history := 10, 3, 3, 3, 0
	client := env.client(300 * time.Second)
	for {
		var reader io.Reader
		if form != nil {
			reader = strings.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, target, reader)
		if err != nil {
			return 0, nil, unanswered(target, err)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return 0, nil, errors.Join(credentials.ErrCancelled, ctx.Err())
			}
			if op, ok := errors.AsType[*net.OpError](err); ok && op.Op == "dial" {
				connects--
			} else if method == http.MethodPost && !retryPOST {
				return 0, nil, unanswered(target, err)
			} else {
				reads--
			}
			total, history = total-1, history+1
			if total < 0 || connects < 0 || reads < 0 {
				return 0, nil, unanswered(target, err)
			}
			if err := backoff(ctx, history, 0); err != nil {
				return 0, nil, err
			}
			continue
		}
		if err := redirected(resp); err != nil {
			resp.Body.Close()
			return resp.StatusCode, nil, err
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if err != nil {
			return 0, nil, unanswered(target, err)
		}
		after, hasAfter := httpx.RetryAfter(resp.Header.Get("Retry-After"))
		retry := false
		if resp.StatusCode >= 400 {
			methodOK := method != http.MethodPost && method != http.MethodPatch || retryPOST || resp.StatusCode == 500 || resp.StatusCode == 503 || resp.StatusCode == 504
			retry = hasAfter || methodOK && total > 0 && retryable(resp.StatusCode)
		}
		if !retry {
			return resp.StatusCode, raw, nil
		}
		total, statuses, history = total-1, statuses-1, history+1
		if total < 0 || statuses < 0 {
			return resp.StatusCode, raw, nil
		}
		if err := backoff(ctx, history, after); err != nil {
			return 0, nil, err
		}
	}
}

// unanswered returns an error for a request to target that failed before receiving a response, showing only scheme and host.
func unanswered(target string, err error) error {
	return fmt.Errorf("Request to Microsoft Entra ID at %s failed: %w.", origin(target), httpx.Unaddressed(err))
}

// origin returns scheme://host for address, omitting userinfo, path, and query to avoid leaking credentials.
func origin(address string) string {
	if parsed, err := url.Parse(address); err == nil && parsed.Host != "" {
		return parsed.Scheme + "://" + parsed.Host
	}
	return "an address without a host"
}

// explained extracts a safe error message from a refusal body (error_description or error in JSON, or a single-line non-JSON fallback).
func explained(raw []byte) string {
	var body map[string]any
	if json.Unmarshal(raw, &body) != nil {
		return strs.Sentence(cmp.Or(strs.Line(string(raw)), "no reason given"))
	}
	reason, _ := firstNonEmpty(body["error_description"], body["error"]).(string)
	return strs.Sentence(cmp.Or(strs.Line(reason), "no reason given"))
}

// mergeHeaders combines header maps with later values overriding earlier ones.
func mergeHeaders(maps ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range maps {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

// backoff sleeps for asked if positive, or uses exponential backoff from 0.8s up to 2 minutes after the first failure.
func backoff(ctx context.Context, history int, asked time.Duration) error {
	wait := asked
	if wait <= 0 && history > 1 {
		wait = time.Duration(math.Min(120, 0.8*math.Pow(2, float64(history-1))) * float64(time.Second))
	}
	if wait <= 0 {
		return nil
	}
	return credentials.Sleep(ctx, wait)
}

// confidential is a confidential OAuth client for a service principal with endpoint discovery and token caching.
type confidential struct {
	mu sync.Mutex
	// env provides profile environment variables and HTTP proxy settings.
	env    environment
	client string
	// authority is the authority URL including the tenant path.
	authority string
	// proof returns form parameters proving client identity (secret or signed assertion).
	proof func(ctx context.Context, endpoint string) (url.Values, error)
	// endpoint is the discovered token endpoint URL.
	endpoint string
	// tokens caches acquired tokens keyed by space-joined scopes.
	tokens map[string]token
}

// newConfidential constructs a confidential client using strictAuthority.
func newConfidential(env environment, tenant, client string, proof func(ctx context.Context, endpoint string) (url.Values, error)) (*confidential, error) {
	authority, err := env.strictAuthority()
	if err != nil {
		return nil, err
	}
	return &confidential{env: env, client: client, authority: authority + "/" + tenant, proof: proof, tokens: map[string]token{}}, nil
}

// discover resolves the tenant's token endpoint from its OpenID configuration, running instance discovery for unlisted hosts.
func (a *confidential) discover(ctx context.Context) error {
	if a.endpoint != "" {
		return nil
	}
	u, err := url.Parse(a.authority)
	if err != nil {
		return fmt.Errorf("The Microsoft Entra ID authority URL cannot be parsed. Set AZURE_AUTHORITY_HOST to a host name such as %s.",
			defaultAuthority)
	}
	instance := strings.ToLower(u.Host)
	parts := strings.Split(u.Path, "/")
	tenant := ""
	if len(parts) > 1 {
		tenant = parts[1]
	}
	adfs := strings.EqualFold(tenant, "adfs") && !strings.HasSuffix(instance, ".ciamlogin.com")
	vouched := adfs || len(parts) == 3 && strings.HasPrefix(strings.ToLower(parts[2]), "b2c_")
	for _, host := range b2cHosts {
		vouched = vouched || strings.HasSuffix(instance, "."+host)
	}
	version := "/v2.0"
	if adfs {
		version = ""
	}
	discovery := *u
	discovery.Path = u.Path + version + "/.well-known/openid-configuration"
	endpoint := discovery.String()
	if !knownAuthorities()[instance] && !vouched {
		authorize := "https://" + instance + u.Path + "/oauth2/v2.0/authorize"
		status, raw, err := send(ctx, a.env, http.MethodGet, "https://"+defaultAuthority+"/common/discovery/instance?"+
			url.Values{"authorization_endpoint": {authorize}, "api-version": {"1.0"}}.Encode(), nil, nil, false)
		if err != nil {
			return err
		}
		var payload map[string]any
		if json.Unmarshal(raw, &payload) != nil {
			return fmt.Errorf("Microsoft instance discovery returned HTTP %d with an unreadable body.", status)
		}
		if payload["error"] == "invalid_instance" {
			return fmt.Errorf("Microsoft does not recognize the sign-in host %s. If trusted, set AZURE_AUTHORITY_HOST to a Microsoft-listed host.", origin(a.authority))
		}
		next, ok := payload["tenant_discovery_endpoint"].(string)
		if !ok {
			return fmt.Errorf("Azure tenant discovery returned HTTP %d without a tenant_discovery_endpoint.", status)
		}
		endpoint = next
	}
	status, raw, err := send(ctx, a.env, http.MethodGet, endpoint, nil, nil, false)
	if err != nil {
		return err
	}
	if status >= 400 && status < 500 {
		return fmt.Errorf("Azure sign-in service at %s returned HTTP %d: %s", origin(endpoint), status, explained(raw))
	}
	if status != http.StatusOK {
		return fmt.Errorf("Azure sign-in service at %s failed with HTTP %d. Try again later.", origin(endpoint), status)
	}
	var configuration map[string]any
	if json.Unmarshal(raw, &configuration) != nil {
		return fmt.Errorf("Azure sign-in service at %s returned an unreadable OpenID configuration.", origin(endpoint))
	}
	tokenEndpoint, _ := configuration["token_endpoint"].(string)
	if tokenEndpoint == "" {
		return errors.New("Azure sign-in service OpenID configuration is missing token_endpoint.")
	}
	a.endpoint = tokenEndpoint
	return nil
}

// token returns a cached token if fresh, or requests a new one (falling back to an aging token on refresh failure).
func (a *confidential) token(ctx context.Context, scopes []string) (token, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.discover(ctx); err != nil {
		return token{}, err
	}
	key := strings.Join(scopes, " ")
	now := time.Now().Unix()
	cached, ok := a.tokens[key]
	aging := ok && cached.expiresOn-now >= refreshOffset && cached.refreshOn != 0 && cached.refreshOn < now
	if ok && cached.expiresOn-now >= refreshOffset && !aging {
		return cached, nil
	}
	fresh, err := a.request(ctx, scopes)
	if err != nil && aging {
		return cached, nil
	}
	return fresh, err
}

// forget clears all cached tokens.
func (a *confidential) forget() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tokens = map[string]token{}
}

// request acquires a client-credentials token from the token endpoint and caches it.
func (a *confidential) request(ctx context.Context, scopes []string) (token, error) {
	form, err := a.proof(ctx, a.endpoint)
	if err != nil {
		return token{}, err
	}
	form.Set("client_id", a.client)
	form.Set("grant_type", "client_credentials")
	form.Set("client_info", "1")
	if scope := strings.Join(scopes, " "); scope != "" {
		form.Set("scope", scope)
	}
	headers := map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Accept": "application/json", "client-request-id": uuid.NewString(),
		"x-ms-lib-capability": "retry-after, h429"}
	requested := time.Now().Unix()
	status, raw, err := send(ctx, a.env, http.MethodPost, a.endpoint, headers, form, true)
	if err != nil {
		return token{}, err
	}
	if status >= 500 {
		return token{}, fmt.Errorf("Microsoft Entra ID failed with HTTP %d. Try again later.", status)
	}
	// Only expose non-JSON bodies on error responses via refusal so unreadable token payloads never leak.
	var result map[string]any
	if json.Unmarshal(raw, &result) != nil {
		return token{}, fmt.Errorf("Microsoft Entra ID rejected the sign-in: %s", refusal(reply{status: status, body: raw}))
	}
	value, ok := result["access_token"].(string)
	if !ok {
		return token{}, fmt.Errorf("Microsoft Entra ID rejected the sign-in: %s", refusal(reply{status: status, body: raw}))
	}
	expiresIn, ok := config.Whole(result["expires_in"])
	if !ok {
		expiresIn = 600
		if on, has := config.Whole(result["expires_on"]); has {
			expiresIn = on - int(requested)
		}
	}
	fresh := token{value: value, expiresOn: requested + int64(expiresIn)}
	if in, ok := config.Whole(result["refresh_in"]); ok {
		fresh.refreshOn = requested + int64(in)
	}
	a.tokens[strings.Join(scopes, " ")] = fresh
	return fresh, nil
}
