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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// knownAuthorities lists the authority hosts that Microsoft publishes. They do not need instance discovery
var knownAuthorities = map[string]bool{"login.microsoftonline.com": true, "login.microsoft.com": true, "login.windows.net": true,
	"sts.windows.net": true, "login.chinacloudapi.cn": true, "login.partner.microsoftonline.cn": true, "login.microsoftonline.de": true,
	"login-us.microsoftonline.com": true, "login.microsoftonline.us": true, "login.usgovcloudapi.net": true, "login.sovcloud-identity.fr": true,
	"login.sovcloud-identity.de": true, "login.sovcloud-identity.sg": true}

// b2cHosts lists the B2C and CIAM authority hosts. An authority under one of these hosts skips instance discovery, because the developer
// vouches for it
var b2cHosts = []string{"b2clogin.com", "b2clogin.cn", "b2clogin.us", "b2clogin.de", "ciamlogin.com"}

// strictAuthority returns the https origin that AZURE_AUTHORITY_HOST names, or the Microsoft authority when the variable is not set. A host
// without a scheme gets https, and an address with any other scheme is refused
func (e environment) strictAuthority() (string, error) {
	authority, ok := e("AZURE_AUTHORITY_HOST")
	if !ok {
		authority = defaultAuthority
	}
	parsed, err := url.Parse(strings.TrimSpace(authority))
	if err != nil {
		return "", fmt.Errorf("AZURE_AUTHORITY_HOST can't be read as an address. Set it to a host name, such as %s.", defaultAuthority)
	}
	if parsed.Scheme == "" || parsed.Host == "" && !strings.Contains(authority, "://") {
		return "https://" + strings.TrimRight(strings.TrimSpace(authority), " /"), nil
	}
	if parsed.Scheme != "https" {
		return "", fmt.Errorf("The sign-in address %s://%s can't be used, because it does not start with https.", parsed.Scheme, parsed.Host)
	}
	return strings.TrimRight(strings.TrimSpace(authority), " /"), nil
}

// retryable reports whether the token service may give another answer to a request that got the status: 408, 429, 500, 502, 503, 504, and
// every status from 506 to 998
func retryable(status int) bool {
	switch status {
	case 408, 429, 500, 502, 503, 504:
		return true
	}
	return status >= 506 && status < 999
}

// send sends one request to the token service and returns the status and the body. It tries again after a failed connection and after a
// status that retryable accepts: at most ten tries, three for each kind of failure, each after the wait that Retry-After asks or after 0.8
// seconds doubled for each earlier failure, at most two minutes. A POST without retryPOST tries again only after a failed connection, an
// error answer with Retry-After, or a 500, 503 or 504. Every request goes through the proxy that the environment sets, on the client from
// environment.client, which never follows a redirect. A redirect answer fails with the error from redirected, which shows the scheme and
// the host and never the path or the query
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

// unanswered returns the error for a request to target that failed before its answer was read. The text shows the scheme and the host of
// target and says what went wrong, without the address the network error repeats, so the path and the query never show
func unanswered(target string, err error) error {
	return fmt.Errorf("The request to Microsoft Entra ID at %s failed: %w.", origin(target), httpx.Unaddressed(err))
}

// origin returns the scheme and the host in an address for an error text. The user info, the path and the query stay out, because they
// may carry a credential
func origin(address string) string {
	if parsed, err := url.Parse(address); err == nil && parsed.Host != "" {
		return parsed.Scheme + "://" + parsed.Host
	}
	return "an address without a host"
}

// explained returns the reason in a refusal body as a sentence for an error text: the error_description or error field in a JSON body, a
// body that is not JSON on one line, or a note that no reason was given. A JSON body without either field never shows, so no other field
// value reaches the text
func explained(raw []byte) string {
	var body map[string]any
	if json.Unmarshal(raw, &body) != nil {
		return strs.Sentence(cmp.Or(strs.Line(string(raw)), "no reason given"))
	}
	reason, _ := firstNonEmpty(body["error_description"], body["error"]).(string)
	return strs.Sentence(cmp.Or(strs.Line(reason), "no reason given"))
}

// mergeHeaders returns the entries from every map in one map. A key in a later map replaces the same key from an earlier map
func mergeHeaders(maps ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range maps {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

// backoff waits for asked when the service asked for a wait. Otherwise it waits 0.8 seconds doubled for each failure after the first, at
// most two minutes, and not at all after the first failure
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

// confidential is a confidential client for one service principal. It keeps the token endpoint named in the tenant's OpenID configuration
// and the tokens it got for each set of scopes
type confidential struct {
	mu sync.Mutex
	// env looks up the profile variables, and every call goes through the proxy they set
	env    environment
	client string
	// authority is the authority address with the tenant as its path
	authority string
	// proof returns the form fields that prove the client to the token endpoint: its secret, or an assertion signed for the endpoint
	proof func(ctx context.Context, endpoint string) (url.Values, error)
	// endpoint is the token endpoint, empty until discover finds it
	endpoint string
	// tokens keeps a token for each set of scopes, keyed by the scopes joined with spaces
	tokens map[string]token
}

// newConfidential returns a confidential client for the tenant and the client ID, which signs in at the authority that strictAuthority
// returns
func newConfidential(env environment, tenant, client string, proof func(ctx context.Context, endpoint string) (url.Values, error)) (*confidential, error) {
	authority, err := env.strictAuthority()
	if err != nil {
		return nil, err
	}
	return &confidential{env: env, client: client, authority: authority + "/" + tenant, proof: proof, tokens: map[string]token{}}, nil
}

// discover finds the token endpoint in the OpenID configuration for the tenant, once. An authority host that Microsoft does not publish goes
// through instance discovery first, unless the developer vouches for the authority: an ADFS authority, or a B2C authority by its host or by
// its policy path
func (a *confidential) discover(ctx context.Context) error {
	if a.endpoint != "" {
		return nil
	}
	u, err := url.Parse(a.authority)
	if err != nil {
		return fmt.Errorf("The Microsoft Entra ID authority address can't be read. Set AZURE_AUTHORITY_HOST to a host name, such as %s.",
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
	if !knownAuthorities[instance] && !vouched {
		authorize := "https://" + instance + u.Path + "/oauth2/v2.0/authorize"
		status, raw, err := send(ctx, a.env, http.MethodGet, "https://"+defaultAuthority+"/common/discovery/instance?"+
			url.Values{"authorization_endpoint": {authorize}, "api-version": {"1.0"}}.Encode(), nil, nil, false)
		if err != nil {
			return err
		}
		var payload map[string]any
		if json.Unmarshal(raw, &payload) != nil {
			return fmt.Errorf("Microsoft's instance discovery answered with HTTP status %d and a body that can't be read.", status)
		}
		if payload["error"] == "invalid_instance" {
			return fmt.Errorf("Microsoft does not know the sign-in address %s. If you trust it, set AZURE_AUTHORITY_HOST to a host Microsoft "+
				"lists.", origin(a.authority))
		}
		next, ok := payload["tenant_discovery_endpoint"].(string)
		if !ok {
			return fmt.Errorf("Azure's answer about the tenant, with HTTP status %d, did not say where to sign in.", status)
		}
		endpoint = next
	}
	status, raw, err := send(ctx, a.env, http.MethodGet, endpoint, nil, nil, false)
	if err != nil {
		return err
	}
	if status >= 400 && status < 500 {
		return fmt.Errorf("Azure's sign-in service at %s answered with HTTP status %d: %s", origin(endpoint), status, explained(raw))
	}
	if status != http.StatusOK {
		return fmt.Errorf("Azure's sign-in service at %s failed with HTTP status %d. Try again later.", origin(endpoint), status)
	}
	var configuration map[string]any
	if json.Unmarshal(raw, &configuration) != nil {
		return fmt.Errorf("Azure's sign-in service at %s gave an OpenID configuration that can't be read.", origin(endpoint))
	}
	tokenEndpoint, _ := configuration["token_endpoint"].(string)
	if tokenEndpoint == "" {
		return errors.New("Azure's sign-in service did not say where to get tokens.")
	}
	a.endpoint = tokenEndpoint
	return nil
}

// token returns the client credentials token for the scopes: the kept token while it is fresh, otherwise a new one. A kept token past its
// refresh_on stays in use when its renewal fails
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

// forget drops the kept tokens, so the next call mints a new token
func (a *confidential) forget() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tokens = map[string]token{}
}

// request asks the token endpoint for a client credentials token for the scopes and keeps the token it gets. send tries the request again
// when the token service asks for a wait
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
		return token{}, fmt.Errorf("Microsoft Entra ID failed with HTTP status %d. Try again later.", status)
	}
	// The reason comes from refusal, which never shows a body that is not a JSON object unless the status is an error, as such a body may
	// be a token answer that can't be decoded
	var result map[string]any
	if json.Unmarshal(raw, &result) != nil {
		return token{}, fmt.Errorf("Microsoft Entra ID refused the sign-in: %s", refusal(reply{status: status, body: raw}))
	}
	value, ok := result["access_token"].(string)
	if !ok {
		return token{}, fmt.Errorf("Microsoft Entra ID refused the sign-in: %s", refusal(reply{status: status, body: raw}))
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
