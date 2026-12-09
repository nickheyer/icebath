package credentials

import (
	"bytes"
	"cmp"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/credentials/aws"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	tokenEndpoint   = "https://oauth2.googleapis.com/token"
	defaultUniverse = "googleapis.com"
	jwtGrant        = "urn:ietf:params:oauth:grant-type:jwt-bearer"
	tokenLifetime   = time.Hour
	// refreshThreshold is the time before its expiry when icebath mints a token again
	refreshThreshold = 3*time.Minute + 45*time.Second
	// cloudSDKClient is the client ID for the gcloud sign-in. Its credentials have no quota project until the user sets a quota project
	cloudSDKClient = "764086051850-6qr4p6gpi6hn506pt8ejuq83di341hur.apps.googleusercontent.com"
	iamScope       = "https://www.googleapis.com/auth/iam"
	cloudPlatform  = "https://www.googleapis.com/auth/cloud-platform"
	stsGrant       = "urn:ietf:params:oauth:grant-type:token-exchange"
	accessType     = "urn:ietf:params:oauth:token-type:access_token"
	awsSubjectType = "urn:ietf:params:aws:token-type:aws4_request"
	awsVerify      = "https://sts.{region}.amazonaws.com?Action=GetCallerIdentity&Version=2011-06-15"
	generateToken  = "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/%s:generateAccessToken"
	missingADC     = "No Google sign-in was found on this computer. Run `gcloud auth application-default login`, or see " +
		"https://cloud.google.com/docs/authentication/external/set-up-adc."
	quotaWarning = "Your application has authenticated using end user credentials from Google Cloud SDK without a quota project. You might " +
		"receive a \"quota exceeded\" or \"API not enabled\" error. See the following page for troubleshooting: " +
		"https://cloud.google.com/docs/authentication/adc-troubleshooting/user-creds. "
)

var (
	types             = []string{"authorized_user", "service_account", "external_account", "external_account_authorized_user", "impersonated_service_account", "gdch_service_account"}
	workforceAudience = regexp.MustCompile(`^//iam\.googleapis\.com/locations/[^/]+/workforcePools/`)
	awsEnvironment    = regexp.MustCompile(`^aws(\d+)$`)
)

// environment reads the variables for Google credentials and for the programs they run, from the profile that loads the credentials
type environment struct {
	lookup func(name string) (string, bool)
	all    func() map[string]string
}

func (e environment) get(name string) string {
	value, _ := e.lookup(name)
	return value
}

// list returns the variables for a program, each in the form NAME=value, with the extra variables after them
func (e environment) list(extra ...string) []string {
	return append(proc.Environ(e.all()), extra...)
}

// client returns a client for requests in the environment, through its proxy and with the authorities it trusts. Each request ends within
// the timeout. The client never follows a redirect, because each request in this file carries a credential or asks for a token, and none
// of these Google and AWS addresses answers with a redirect. A redirect answer comes back unchanged
func (e environment) client(timeout time.Duration) *http.Client {
	client := httpx.Client(e.get, timeout)
	client.CheckRedirect = refuse
	return client
}

// refuse is the redirect check for every client in this file. It never follows a redirect, so a token request, its body and its headers
// reach only the address in the request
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

// google is one Google credential: the function that mints its tokens, the last token it minted, and its project. Reading a credential
// never asks a Google service or gcloud for anything. The first request looks up the project when no file on this computer sets a
// project, and checks whether this machine runs on Compute Engine
type google struct {
	kind string
	// title is the sign-in behind Application Default Credentials in messages: gcloud or Compute Engine
	title   string
	project string
	quota   string
	scopes  []string
	mu      sync.Mutex
	token   string
	expiry  time.Time
	mint    func(ctx context.Context) (string, time.Time, error)
	// lookup finds the project once
	lookup func(ctx context.Context) (string, error)
	looked bool
	// probe reports once whether this machine runs on Compute Engine. absent is true after the probe found that it does not
	probe          func(ctx context.Context) bool
	probed, absent bool
}

// pending reports whether the credential still needs a fact from a Google service or a program before it serves the named project
func (g *google) pending(project string) bool {
	return g.probe != nil && !g.probed || project == "" && g.lookup != nil && !g.looked
}

// expired reports whether the token expires within the refresh threshold
func (g *google) expired() bool {
	return !g.expiry.IsZero() && !time.Now().Before(g.expiry.Add(-refreshThreshold))
}

// refresh mints a token now and keeps it with its expiry
func (g *google) refresh(ctx context.Context) error {
	token, expiry, err := g.mint(ctx)
	if err != nil {
		return err
	}
	g.token, g.expiry = token, expiry
	return nil
}

// authorize sets the bearer token and the quota project on the request headers, and mints a token first when the kept token is not valid
func (g *google) authorize(ctx context.Context, header http.Header) error {
	if g.token == "" || g.expired() {
		if err := g.refresh(ctx); err != nil {
			return err
		}
	}
	header.Set("Authorization", "Bearer "+g.token)
	if g.quota != "" {
		header.Set("x-goog-user-project", g.quota)
	}
	return nil
}

func text(info map[string]any, key string) string {
	v, _ := info[key].(string)
	return v
}

func missing(info map[string]any, keys ...string) []string {
	var out []string
	for _, k := range keys {
		if _, ok := info[k]; !ok {
			out = append(out, k)
		}
	}
	return out
}

// refusal is a refused token request with the endpoint answer, and whether the request may pass when it is sent again
type refusal struct {
	message   string
	retryable bool
}

func (e *refusal) Error() string { return e.message }

func signerOf(pemText string) (crypto.Signer, error) {
	block, _ := pem.Decode([]byte(pemText))
	if block == nil {
		return nil, errors.New("No Google key was found.")
	}
	switch block.Type {
	case "RSA PRIVATE KEY":
		return x509.ParsePKCS1PrivateKey(block.Bytes)
	case "EC PRIVATE KEY":
		return x509.ParseECPrivateKey(block.Bytes)
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	signer, ok := key.(crypto.Signer)
	if !ok {
		return nil, errors.New("No Google key was found.")
	}
	return signer, nil
}

// jwt signs the claims as a compact JWS with the key ID, RS256 for an RSA key and ES256 for an EC key
func jwt(signer crypto.Signer, keyID string, claims map[string]any) (string, error) {
	header := map[string]any{"typ": "JWT", "alg": "RS256"}
	if _, ok := signer.(*ecdsa.PrivateKey); ok {
		header["alg"] = "ES256"
	}
	if keyID != "" {
		header["kid"] = keyID
	}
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
	var signature []byte
	switch key := signer.(type) {
	case *rsa.PrivateKey:
		signature, err = rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	case *ecdsa.PrivateKey:
		r, s, e := ecdsa.Sign(rand.Reader, key, digest[:])
		err = e
		if err == nil {
			signature = make([]byte, 64)
			r.FillBytes(signature[:32])
			s.FillBytes(signature[32:])
		}
	default:
		signature, err = signer.Sign(rand.Reader, digest[:], crypto.SHA256)
	}
	if err != nil {
		return "", err
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

// tokenWait is the time limit for a request for a token, an identity or a project
const tokenWait = 120 * time.Second

// post sends a form to a token endpoint, or JSON when body is set. It tries up to three times in all while the endpoint refuses with an
// error that may pass, with a growing backoff. It uses the given client, or the environment client when with is nil
func post(ctx context.Context, e environment, endpoint string, form url.Values, body map[string]any, with *http.Client) (map[string]any, error) {
	payload, kind := []byte(form.Encode()), "application/x-www-form-urlencoded"
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		payload, kind = encoded, "application/json"
	}
	if with == nil {
		with = e.client(tokenWait)
	}
	wait := time.Second
	var last any
	retryable := false
	for attempt := 1; attempt <= 3; attempt++ {
		if attempt > 1 {
			jitter := 1 + mrand.Float64()*0.2 - 0.1
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(float64(wait) * jitter)):
			}
			wait *= 2
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", kind)
		resp, err := with.Do(req)
		if err != nil {
			return nil, err
		}
		if err := redirected(resp); err != nil {
			resp.Body.Close()
			return nil, err
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		var parsed any
		if json.Unmarshal(raw, &parsed) != nil {
			parsed = string(raw)
		}
		if resp.StatusCode == http.StatusOK {
			if m, ok := parsed.(map[string]any); ok {
				return m, nil
			}
			return nil, &refusal{message: details(parsed)}
		}
		last, retryable = parsed, canRetry(resp.StatusCode, parsed)
		if !retryable {
			break
		}
	}
	return nil, &refusal{message: details(last), retryable: retryable}
}

func canRetry(status int, data any) bool {
	switch status {
	case http.StatusInternalServerError, http.StatusServiceUnavailable, http.StatusRequestTimeout, http.StatusTooManyRequests:
		return true
	}
	m, _ := data.(map[string]any)
	for _, v := range []string{text(m, "error"), text(m, "error_description")} {
		if v == "internal_failure" || v == "server_error" || v == "temporarily_unavailable" {
			return true
		}
	}
	return false
}

// details returns the text for an OAuth error answer, or the whole answer when it has no error code
func details(data any) string {
	if m, ok := data.(map[string]any); ok {
		if code, ok := m["error"]; ok {
			if desc, ok := m["error_description"]; ok && desc != nil {
				return fmt.Sprintf("%v: %v", code, desc)
			}
			return fmt.Sprintf("%v: None", code)
		}
	}
	encoded, _ := json.Marshal(data)
	return string(encoded)
}

// expiryOf returns the expiry from the expires_in field, a number or a text
func expiryOf(data map[string]any, now time.Time) (time.Time, error) {
	switch v := data["expires_in"].(type) {
	case nil:
		return time.Time{}, nil
	case float64:
		return now.Add(time.Duration(v * float64(time.Second))), nil
	case string:
		n, err := strconv.Atoi(v)
		if err != nil {
			return time.Time{}, err
		}
		return now.Add(time.Duration(n) * time.Second), nil
	}
	return time.Time{}, fmt.Errorf("Google gave a token whose lifetime %v can't be read.", data["expires_in"])
}

// minted returns the access token in an answer and its expiry
func minted(data map[string]any) (string, time.Time, error) {
	token, ok := data["access_token"].(string)
	if !ok {
		return "", time.Time{}, &refusal{message: "No access token in response."}
	}
	expiry, err := expiryOf(data, time.Now().UTC())
	return token, expiry, err
}

// serviceAccount reads a service account key. It mints a token with a JWT grant at the key token_uri, or signs its own JWT outside the
// default Google universe
func serviceAccount(e environment, info map[string]any, scopes []string) (*google, error) {
	if m := missing(info, "client_email", "token_uri"); len(m) > 0 {
		return nil, fmt.Errorf("The service account key lacks %s.", strings.Join(m, ", "))
	}
	pk, ok := info["private_key"].(string)
	if !ok {
		return nil, errors.New("The service account key lacks private_key.")
	}
	signer, err := signerOf(pk)
	if err != nil {
		return nil, err
	}
	email, tokenURI, keyID := text(info, "client_email"), text(info, "token_uri"), text(info, "private_key_id")
	universe := cmp.Or(text(info, "universe_domain"), defaultUniverse)
	g := &google{kind: "service_account", project: text(info, "project_id"), quota: text(info, "quota_project_id"), scopes: scopes}
	g.mint = func(ctx context.Context) (string, time.Time, error) {
		now := time.Now().UTC()
		expiry := now.Add(tokenLifetime)
		if universe != defaultUniverse {
			claims := map[string]any{"iss": email, "sub": email, "iat": now.Unix(), "exp": expiry.Unix()}
			if len(scopes) > 0 {
				claims["scope"] = strings.Join(scopes, " ")
			}
			token, err := jwt(signer, keyID, claims)
			return token, expiry, err
		}
		assertion, err := jwt(signer, keyID, map[string]any{"iat": now.Unix(), "exp": expiry.Unix(), "iss": email, "aud": tokenEndpoint,
			"scope": strings.Join(scopes, " ")})
		if err != nil {
			return "", time.Time{}, err
		}
		data, err := post(ctx, e, tokenURI, url.Values{"assertion": {assertion}, "grant_type": {jwtGrant}}, nil, nil)
		if err != nil {
			return "", time.Time{}, err
		}
		return minted(data)
	}
	return g, nil
}

// authorizedUser reads end user credentials. It renews them with their refresh token and requires the server to grant every requested
// scope
func authorizedUser(e environment, info map[string]any, scopes []string) (*google, error) {
	if m := missing(info, "refresh_token", "client_id", "client_secret"); len(m) > 0 {
		return nil, fmt.Errorf("The Google user credentials lack %s.", strings.Join(m, ", "))
	}
	tokenURI := cmp.Or(text(info, "token_uri"), tokenEndpoint)
	id, secret, refresh, rapt := text(info, "client_id"), text(info, "client_secret"), text(info, "refresh_token"), text(info, "rapt_token")
	g := &google{kind: "authorized_user", quota: text(info, "quota_project_id"), scopes: scopes}
	if id == cloudSDKClient && g.quota == "" {
		log.Warn().Msg(quotaWarning)
	}
	g.mint = func(ctx context.Context) (string, time.Time, error) {
		if refresh == "" || tokenURI == "" || id == "" || secret == "" {
			return "", time.Time{}, &refusal{message: "The credentials do not contain the necessary fields need to refresh the access token. " +
				"You must specify refresh_token, token_uri, client_id, and client_secret."}
		}
		form := url.Values{"grant_type": {"refresh_token"}, "client_id": {id}, "client_secret": {secret}, "refresh_token": {refresh}}
		if len(scopes) > 0 {
			form.Set("scope", strings.Join(scopes, " "))
		}
		if rapt != "" {
			form.Set("rapt", rapt)
		}
		data, err := post(ctx, e, tokenURI, form, nil, nil)
		if err != nil {
			return "", time.Time{}, err
		}
		if rotated := text(data, "refresh_token"); rotated != "" {
			refresh = rotated
		}
		token, expiry, err := minted(data)
		if err != nil {
			return "", time.Time{}, err
		}
		if granted, ok := data["scope"].(string); ok && len(scopes) > 0 {
			have := map[string]bool{}
			for _, s := range strings.Fields(granted) {
				have[s] = true
			}
			var lacking []string
			for _, s := range scopes {
				if !have[s] {
					lacking = append(lacking, s)
				}
			}
			if len(lacking) > 0 {
				return "", time.Time{}, &refusal{message: fmt.Sprintf("Not all requested scopes were granted by the authorization server, missing scopes %s.", strings.Join(lacking, ", "))}
			}
		}
		return token, expiry, nil
	}
	return g, nil
}

// metadataRoot returns the metadata server address: GCE_METADATA_HOST, otherwise GCE_METADATA_ROOT, otherwise the Google host name
func metadataRoot(e environment) string {
	return "http://" + cmp.Or(e.get("GCE_METADATA_HOST"), e.get("GCE_METADATA_ROOT"), "metadata.google.internal") + "/computeMetadata/v1/"
}

// metadataWait is the time limit for one request to the metadata server
const metadataWait = 3 * time.Second

// gceResident reports whether this machine shows that it runs on Compute Engine without a network request: its DMI product name starts
// with Google, or the profile sets its own metadata server
func gceResident(e environment) bool {
	return e.get("GCE_METADATA_HOST") != "" || e.get("GCE_METADATA_ROOT") != "" || googleDMI()
}

// googleDMI reports whether the DMI product name on this Linux machine starts with Google, like the name on every Compute Engine machine
func googleDMI() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	name, err := os.ReadFile("/sys/class/dmi/id/product_name")
	return err == nil && strings.HasPrefix(strings.TrimSpace(string(name)), "Google")
}

// onGCE reports whether this machine runs on Compute Engine: its metadata server answers with the Google metadata flavor, or its DMI
// product name starts with Google
func onGCE(ctx context.Context, e environment) bool {
	wait := time.Second
	for attempt := 1; attempt <= 3; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(wait):
			}
			wait *= 2
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+cmp.Or(e.get("GCE_METADATA_IP"), "169.254.169.254"), nil)
		if err != nil {
			return false
		}
		req.Header.Set("metadata-flavor", "Google")
		resp, err := e.client(metadataWait).Do(req)
		if err != nil {
			log.Warn().Msgf("Compute Engine Metadata server unavailable on attempt %d of 3. Reason: %v", attempt, err)
			continue
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK && resp.Header.Get("metadata-flavor") == "Google"
	}
	return googleDMI()
}

// metadata reads one metadata path, decoded from JSON when the server sends JSON, and tries up to five times while the answers may pass.
// A redirect answer fails with its status
func metadata(ctx context.Context, e environment, path string, params url.Values) (any, error) {
	target := metadataRoot(e) + path
	if len(params) > 0 {
		target += "?" + params.Encode()
	}
	wait := time.Second
	failure := ""
	for attempt := 1; attempt <= 5; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait):
			}
			wait *= 2
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("metadata-flavor", "Google")
		resp, err := e.client(metadataWait).Do(req)
		if err != nil {
			failure = err.Error()
			continue
		}
		if err := redirected(resp); err != nil {
			resp.Body.Close()
			return nil, err
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusInternalServerError, http.StatusServiceUnavailable, http.StatusRequestTimeout, http.StatusTooManyRequests:
			failure = string(body)
			continue
		case http.StatusOK:
		default:
			return nil, fmt.Errorf("The Google Compute Engine metadata service did not give %s, and answered with HTTP status %d:\n%s", target, resp.StatusCode, body)
		}
		if kind, _, _ := mime.ParseMediaType(resp.Header.Get("content-type")); kind == "application/json" {
			var out any
			if err := json.Unmarshal(body, &out); err != nil {
				return nil, fmt.Errorf("The Google Compute Engine metadata service gave an answer that can't be read: %.20s", body)
			}
			return out, nil
		}
		return string(body), nil
	}
	return nil, fmt.Errorf("The Google Compute Engine metadata service could not be reached for %s: %s", target, failure)
}

// computeEngine returns the default service account on the Compute Engine machine. The metadata server gives its tokens and its project.
// The first request probes the metadata server to check that this machine runs on Compute Engine, unless gceResident already reports it
func computeEngine(e environment, scopes []string) *google {
	g := &google{kind: "compute_engine", title: "Compute Engine", scopes: scopes, probed: gceResident(e)}
	g.probe = func(ctx context.Context) bool { return onGCE(ctx, e) }
	g.lookup = func(ctx context.Context) (string, error) {
		v, err := metadata(ctx, e, "project/project-id", nil)
		if err != nil {
			return "", err
		}
		project, _ := v.(string)
		return strings.TrimSpace(project), nil
	}
	g.mint = func(ctx context.Context) (string, time.Time, error) {
		info, err := metadata(ctx, e, "instance/service-accounts/default/", url.Values{"recursive": {"true"}})
		if err != nil {
			return "", time.Time{}, err
		}
		if m, ok := info.(map[string]any); ok && g.scopes == nil {
			for _, s := range anySlice(m["scopes"]) {
				if str, ok := s.(string); ok {
					g.scopes = append(g.scopes, str)
				}
			}
		}
		params := url.Values{}
		if len(g.scopes) > 0 {
			params.Set("scopes", strings.Join(g.scopes, ","))
		}
		answer, err := metadata(ctx, e, "instance/service-accounts/default/token", params)
		if err != nil {
			return "", time.Time{}, err
		}
		m, _ := answer.(map[string]any)
		seconds, _ := m["expires_in"].(float64)
		return text(m, "access_token"), time.Now().UTC().Add(time.Duration(seconds * float64(time.Second))), nil
	}
	return g
}

func anySlice(v any) []any {
	s, _ := v.([]any)
	return s
}

// cloudSDK returns the gcloud configuration folder, or CLOUDSDK_CONFIG when it is set
func cloudSDK(e environment) string {
	if v, ok := e.lookup("CLOUDSDK_CONFIG"); ok {
		return v
	}
	if runtime.GOOS != "windows" {
		return fsx.ExpandHome(filepath.Join("~", ".config", "gcloud"))
	}
	if v, ok := e.lookup("APPDATA"); ok {
		return filepath.Join(v, "gcloud")
	}
	return filepath.Join(cmp.Or(e.get("SystemDrive"), "C:"), `\`, "gcloud")
}

func adcFile(e environment) string {
	return filepath.Join(cloudSDK(e), "application_default_credentials.json")
}

// gcloudConfigured returns the project that the gcloud files set, without running gcloud: CLOUDSDK_CORE_PROJECT, otherwise the project in
// the core section for the active gcloud configuration. It returns an empty string when neither sets a project
func gcloudConfigured(e environment) string {
	if project := strings.TrimSpace(e.get("CLOUDSDK_CORE_PROJECT")); project != "" {
		return project
	}
	name := strings.TrimSpace(e.get("CLOUDSDK_ACTIVE_CONFIG_NAME"))
	if name == "" {
		if raw, err := os.ReadFile(filepath.Join(cloudSDK(e), "active_config")); err == nil {
			name = strings.TrimSpace(string(raw))
		}
	}
	raw, err := os.ReadFile(filepath.Join(cloudSDK(e), "configurations", "config_"+cmp.Or(name, "default")))
	if err != nil {
		return ""
	}
	sections, err := aws.Sections(string(raw))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(sections["core"]["project"])
}

// gcloudProject returns the project that gcloud reports, or an empty string when gcloud is missing or has no project set. It runs gcloud,
// so only a request calls it, and only once
func gcloudProject(ctx context.Context, e environment) string {
	name := "gcloud"
	if runtime.GOOS == "windows" {
		name = "gcloud.cmd"
	}
	var out bytes.Buffer
	vars := e.all()
	cmd := exec.CommandContext(ctx, packages.Lookup(name, vars), "config", "get", "project")
	cmd.Env, cmd.Stdout = proc.Environ(vars), &out
	proc.HideWindow(cmd)
	if cmd.Run() != nil {
		return ""
	}
	return strings.TrimSpace(out.String())
}

// fromFile reads Google credentials from the JSON in a file, for any credential type, with the project that the file sets
func fromFile(e environment, path string, raw []byte, scopes []string) (*google, string, error) {
	var info map[string]any
	if json.Unmarshal(raw, &info) != nil || info == nil {
		return nil, "", fmt.Errorf("File %s is not valid JSON.", path)
	}
	return fromInfo(e, info, path, scopes)
}

// fromInfo reads Google credentials from the fields in a credentials file, for any credential type, with the project that the file sets.
// The lookup for an external account finds its project when the first request needs it
func fromInfo(e environment, info map[string]any, source string, scopes []string) (*google, string, error) {
	wrap := func(kind string, err error) error {
		return fmt.Errorf("The %s credentials in %s can't be used: %v", kind, source, err)
	}
	switch kind := text(info, "type"); kind {
	case "authorized_user":
		g, err := authorizedUser(e, info, scopes)
		if err != nil {
			return nil, "", wrap("authorized user", err)
		}
		return g, "", nil
	case "service_account":
		g, err := serviceAccount(e, info, scopes)
		if err != nil {
			return nil, "", wrap("service account", err)
		}
		return g, g.project, nil
	case "external_account":
		g, err := externalAccount(e, info, scopes)
		if err != nil {
			return nil, "", wrap("external account", err)
		}
		return g, "", nil
	case "external_account_authorized_user":
		g, err := externalUser(e, info, scopes)
		if err != nil {
			return nil, "", wrap("external account authorized user", err)
		}
		return g, "", nil
	case "impersonated_service_account":
		g, err := impersonatedFrom(e, info, scopes)
		if err != nil {
			return nil, "", wrap("impersonated service account", err)
		}
		return g, "", nil
	case "gdch_service_account":
		g, err := gdch(e, info)
		if err != nil {
			return nil, "", wrap("GDCH service account", err)
		}
		return g, text(info, "project"), nil
	default:
		return nil, "", fmt.Errorf("The file %s has the type %s, but it must be one of %s.", source, kind, strings.Join(types, ", "))
	}
}

// adcPath returns the file for Application Default Credentials in the Google order: GOOGLE_APPLICATION_CREDENTIALS, otherwise the gcloud
// file when it exists. It returns an empty string when neither exists, which leaves the Compute Engine machine
func adcPath(e environment) string {
	if path, ok := e.lookup("GOOGLE_APPLICATION_CREDENTIALS"); ok {
		return path
	}
	if file := adcFile(e); fsx.IsFile(file) {
		return file
	}
	return ""
}

// adc returns Application Default Credentials in the Google order: the credentials in the adcPath file, otherwise the default service
// account on the Compute Engine machine. The project is GOOGLE_CLOUD_PROJECT, otherwise the project in the file, otherwise for the
// gcloud file the gcloud project setting. A fact that only gcloud or a Google service knows waits for the credential lookup and probe,
// which the first request runs
func adc(e environment, path string, raw []byte, scopes []string) (*google, string, error) {
	explicit, ok := e.lookup("GOOGLE_CLOUD_PROJECT")
	if !ok {
		explicit = e.get("GCLOUD_PROJECT")
	}
	if path == "" {
		return computeEngine(e, scopes), explicit, nil
	}
	g, project, err := fromFile(e, path, raw, scopes)
	if err != nil {
		return nil, "", err
	}
	if path != adcFile(e) {
		g.title = "GOOGLE_APPLICATION_CREDENTIALS"
		return g, cmp.Or(explicit, project), nil
	}
	g.title = "gcloud"
	project = cmp.Or(explicit, project, gcloudConfigured(e))
	if own := g.lookup; project == "" {
		g.lookup = func(ctx context.Context) (string, error) {
			if found := gcloudProject(ctx, e); found != "" || own == nil {
				return found, nil
			}
			return own(ctx)
		}
	}
	return g, project, nil
}

// impersonated returns credentials for the target service account. The IAM generateAccessToken method mints its tokens with the source
// credential in the environment
func impersonated(e environment, source *google, target string, delegates, scopes []string, lifetime time.Duration, endpoint string) *google {
	endpoint = cmp.Or(endpoint, fmt.Sprintf(generateToken, target))
	if lifetime <= 0 {
		lifetime = tokenLifetime
	}
	g := &google{kind: "impersonated_service_account", scopes: scopes}
	g.mint = func(ctx context.Context) (string, time.Time, error) {
		body := map[string]any{"delegates": delegates, "scope": scopes, "lifetime": strconv.Itoa(int(lifetime/time.Second)) + "s"}
		encoded, _ := json.Marshal(body)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(encoded))
		if err != nil {
			return "", time.Time{}, err
		}
		req.Header.Set("Content-Type", "application/json")
		if err := source.authorize(ctx, req.Header); err != nil {
			return "", time.Time{}, err
		}
		resp, err := e.client(tokenWait).Do(req)
		if err != nil {
			return "", time.Time{}, err
		}
		if err := redirected(resp); err != nil {
			resp.Body.Close()
			return "", time.Time{}, err
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		var out map[string]any
		if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &out) != nil {
			return "", time.Time{}, &refusal{message: "Unable to acquire impersonated credentials: " + string(raw)}
		}
		expiry, err := time.Parse("2006-01-02T15:04:05Z", text(out, "expireTime"))
		if err != nil {
			return "", time.Time{}, &refusal{message: "Unable to acquire impersonated credentials: " + string(raw)}
		}
		return text(out, "accessToken"), expiry, nil
	}
	return g
}

// principal returns the service account in an impersonation URL, between its last slash and :generateAccessToken
func principal(endpoint string) (string, bool) {
	start, end := strings.LastIndex(endpoint, "/"), strings.Index(endpoint, ":generateAccessToken")
	if start == -1 || end == -1 || end <= start {
		return "", false
	}
	return endpoint[start+1 : end], true
}

func impersonatedFrom(e environment, info map[string]any, scopes []string) (*google, error) {
	endpoint := text(info, "service_account_impersonation_url")
	source, ok := info["source_credentials"].(map[string]any)
	if endpoint == "" || !ok {
		return nil, errors.New("The credentials file lacks source_credentials or service_account_impersonation_url.")
	}
	var base *google
	var err error
	switch kind := text(source, "type"); kind {
	case "authorized_user":
		base, err = authorizedUser(e, source, nil)
	case "service_account":
		base, err = serviceAccount(e, source, []string{iamScope})
	case "external_account":
		base, err = externalAccount(e, source, []string{cloudPlatform})
	case "external_account_authorized_user":
		base, err = externalUser(e, source, nil)
	default:
		return nil, fmt.Errorf("Source credentials with the type %s are not supported.", kind)
	}
	if err != nil {
		return nil, err
	}
	target, ok := principal(endpoint)
	if !ok {
		return nil, fmt.Errorf("The service account to act as can't be read from %s.", endpoint)
	}
	var delegates []string
	for _, d := range anySlice(info["delegates"]) {
		if s, ok := d.(string); ok {
			delegates = append(delegates, s)
		}
	}
	g := impersonated(e, base, target, delegates, scopes, tokenLifetime, endpoint)
	g.quota = text(info, "quota_project_id")
	return g, nil
}

// gdch reads a Google Distributed Cloud Hosted service account. It exchanges an ES256 self-signed JWT at the token_uri in the file. When
// the file sets ca_cert_path, the exchange trusts only the authority in that certificate file
func gdch(e environment, info map[string]any) (*google, error) {
	if text(info, "format_version") != "1" {
		return nil, errors.New("Only version 1 of this file format is supported.")
	}
	if m := missing(info, "project", "private_key_id", "private_key", "name", "token_uri"); len(m) > 0 {
		return nil, fmt.Errorf("The service account key lacks %s.", strings.Join(m, ", "))
	}
	signer, err := signerOf(text(info, "private_key"))
	if err != nil {
		return nil, err
	}
	tokenURI, ca := text(info, "token_uri"), text(info, "ca_cert_path")
	issuer := fmt.Sprintf("system:serviceaccount:%s:%s", text(info, "project"), text(info, "name"))
	g := &google{kind: "gdch_service_account", project: text(info, "project")}
	g.mint = func(ctx context.Context) (string, time.Time, error) {
		now := time.Now().UTC()
		assertion, err := jwt(signer, text(info, "private_key_id"), map[string]any{"iss": issuer, "sub": issuer, "aud": tokenURI, "iat": now.Unix(),
			"exp": now.Add(tokenLifetime).Unix()})
		if err != nil {
			return "", time.Time{}, err
		}
		with := e.client(tokenWait)
		if ca != "" {
			pemCA, err := os.ReadFile(ca)
			if err != nil {
				return "", time.Time{}, err
			}
			pool := x509.NewCertPool()
			pool.AppendCertsFromPEM(pemCA)
			transport := httpx.Transport(e.get).Clone()
			transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
			with.Transport = transport
		}
		data, err := post(ctx, e, tokenURI, nil, map[string]any{"grant_type": stsGrant, "audience": nil, "requested_token_type": accessType,
			"subject_token": assertion, "subject_token_type": "urn:k8s:params:oauth:token-type:serviceaccount"}, with)
		if err != nil {
			return "", time.Time{}, err
		}
		return minted(data)
	}
	return g, nil
}

// stsDetails returns the error text in an STS answer
func stsDetails(body string) string {
	var data map[string]any
	if json.Unmarshal([]byte(body), &data) != nil {
		return body
	}
	code, ok := data["error"]
	if !ok {
		return body
	}
	out := fmt.Sprintf("Error code %v", code)
	if d, ok := data["error_description"]; ok {
		out += fmt.Sprintf(": %v", d)
	}
	if u, ok := data["error_uri"]; ok {
		out += fmt.Sprintf(". See %v", u)
	}
	return out
}

// stsPost posts an STS form, with basic client authentication when the client has a secret. It uses the given client, or the environment
// client when with is nil
func stsPost(ctx context.Context, e environment, endpoint string, form url.Values, id, secret string, with *http.Client) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if id != "" && secret != "" {
		req.SetBasicAuth(id, secret)
	}
	if with == nil {
		with = e.client(tokenWait)
	}
	resp, err := with.Do(req)
	if err != nil {
		return nil, err
	}
	if err := redirected(resp); err != nil {
		resp.Body.Close()
		return nil, err
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	resp.Body.Close()
	var out map[string]any
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &out) != nil {
		return nil, &refusal{message: stsDetails(string(raw))}
	}
	return out, nil
}

// externalAccount reads a federated credential. It reads a subject token from a file, an address, a certificate, AWS or a program,
// exchanges the subject token at STS, and can use the STS token to impersonate a service account
func externalAccount(e environment, info map[string]any, scopes []string) (*google, error) {
	audience, subjectType := text(info, "audience"), text(info, "subject_token_type")
	source, _ := info["credential_source"].(map[string]any)
	if audience == "" || subjectType == "" || source == nil {
		return nil, errors.New("The external account file lacks audience, subject_token_type or credential_source.")
	}
	universe := cmp.Or(text(info, "universe_domain"), defaultUniverse)
	tokenURL := cmp.Or(text(info, "token_url"), "https://sts."+universe+"/v1/token")
	workforceProject := text(info, "workforce_pool_user_project")
	if workforceProject != "" && !workforceAudience.MatchString(audience) {
		return nil, errors.New("workforce_pool_user_project is set, but these credentials do not belong to a workforce pool. Remove it.")
	}
	id, secret := text(info, "client_id"), text(info, "client_secret")
	impersonation := text(info, "service_account_impersonation_url")
	lifetime := tokenLifetime
	if imp, ok := info["service_account_impersonation"].(map[string]any); ok {
		if seconds, ok := imp["token_lifetime_seconds"].(float64); ok {
			lifetime = time.Duration(seconds) * time.Second
		}
	}
	var subject func(ctx context.Context) (string, error)
	var sts *http.Client
	var err error
	_, executable := source["executable"]
	switch {
	case subjectType == awsSubjectType:
		subject, err = awsSubject(e, source, audience)
	case executable:
		subject, err = programSubject(e, source, audience, subjectType, impersonation)
	default:
		subject, sts, err = poolSubject(e, source)
		if err == nil && sts != nil && text(info, "token_url") == "" {
			tokenURL = "https://sts.mtls." + universe + "/v1/token"
		}
	}
	if err != nil {
		return nil, err
	}
	exchange := func(ctx context.Context, scopes []string) (string, time.Time, error) {
		now := time.Now().UTC()
		token, err := subject(ctx)
		if err != nil {
			return "", time.Time{}, err
		}
		form := url.Values{"grant_type": {stsGrant}, "audience": {audience}, "requested_token_type": {accessType}, "subject_token": {token},
			"subject_token_type": {subjectType}}
		if len(scopes) > 0 {
			form.Set("scope", strings.Join(scopes, " "))
		}
		if workforceProject != "" && id == "" {
			options, _ := json.Marshal(map[string]string{"userProject": workforceProject})
			form.Set("options", string(options))
		}
		data, err := stsPost(ctx, e, tokenURL, form, id, secret, sts)
		if err != nil {
			return "", time.Time{}, err
		}
		expiry, err := expiryOf(data, now)
		return text(data, "access_token"), expiry, err
	}
	g := &google{kind: "external_account", quota: text(info, "quota_project_id"), scopes: scopes}
	if impersonation != "" {
		target, ok := principal(impersonation)
		if !ok {
			return nil, errors.New("The service account to act as can't be read from service_account_impersonation_url.")
		}
		base := &google{kind: "external_account", scopes: []string{cloudPlatform}}
		base.mint = func(ctx context.Context) (string, time.Time, error) { return exchange(ctx, base.scopes) }
		g.mint = impersonated(e, base, target, nil, scopes, lifetime, impersonation).mint
	} else {
		g.mint = func(ctx context.Context) (string, time.Time, error) { return exchange(ctx, g.scopes) }
	}
	number := projectNumber(audience)
	if number == "" {
		number = workforceProject
	}
	g.lookup = func(ctx context.Context) (string, error) {
		if g.project != "" || number == "" || len(g.scopes) == 0 {
			return g.project, nil
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://cloudresourcemanager."+universe+"/v1/projects/"+number, nil)
		if err != nil {
			return "", err
		}
		if err := g.authorize(ctx, req.Header); err != nil {
			return "", err
		}
		resp, err := e.client(tokenWait).Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		var out map[string]any
		if json.NewDecoder(resp.Body).Decode(&out) == nil && resp.StatusCode == http.StatusOK {
			g.project = text(out, "projectId")
		}
		return g.project, nil
	}
	return g, nil
}

// projectNumber returns the project number in an audience such as //iam.googleapis.com/projects/N/locations/...
func projectNumber(audience string) string {
	parts := strings.Split(audience, "/")
	for i, p := range parts {
		if p == "projects" && i+1 < len(parts) {
			return parts[i+1]
		}
	}
	return ""
}

// subjectOf returns the subject token in a text or JSON payload, in the format that the source sets
func subjectOf(payload []byte, format map[string]any, where string) (string, error) {
	if kind := text(format, "type"); kind == "" || kind == "text" {
		if len(payload) == 0 {
			return "", &refusal{message: "Missing subject_token in the credential_source file"}
		}
		return string(payload), nil
	}
	field := text(format, "subject_token_field_name")
	var data map[string]any
	token := ""
	if json.Unmarshal(payload, &data) == nil {
		token, _ = data[field].(string)
	}
	if _, ok := data[field].(string); !ok {
		return "", &refusal{message: fmt.Sprintf("Unable to parse subject_token from JSON file '%s' using key '%s'", where, field)}
	}
	if token == "" {
		return "", &refusal{message: "Missing subject_token in the credential_source file"}
	}
	return token, nil
}

// poolSubject returns the identity pool subject token from a file, an address or an X.509 workload certificate. For a certificate it also
// returns the mTLS STS client. The address request carries the headers that the source sets, so its client never follows a redirect
func poolSubject(e environment, source map[string]any) (func(context.Context) (string, error), *http.Client, error) {
	if _, ok := source["environment_id"]; ok {
		return nil, nil, errors.New("The credential_source of an identity pool can't hold environment_id.")
	}
	path, address := text(source, "file"), text(source, "url")
	certificate, hasCertificate := source["certificate"].(map[string]any)
	count := 0
	for _, set := range []bool{path != "", address != "", hasCertificate} {
		if set {
			count++
		}
	}
	switch {
	case count > 1:
		return nil, nil, errors.New("The credential_source sets more than one of file, url and certificate. Keep only one.")
	case count == 0:
		return nil, nil, errors.New("The credential_source needs file, url or certificate.")
	}
	format, _ := source["format"].(map[string]any)
	if kind := text(format, "type"); kind != "" && kind != "text" && kind != "json" {
		return nil, nil, fmt.Errorf("The credential_source format %q is not one Google knows.", kind)
	}
	if text(format, "type") == "json" && text(format, "subject_token_field_name") == "" {
		return nil, nil, errors.New("A JSON credential_source needs subject_token_field_name.")
	}
	switch {
	case path != "":
		return func(context.Context) (string, error) {
			raw, err := os.ReadFile(path)
			if err != nil {
				return "", &refusal{message: fmt.Sprintf("File '%s' was not found.", path)}
			}
			return subjectOf(raw, format, path)
		}, nil, nil
	case address != "":
		headers, _ := source["headers"].(map[string]any)
		return func(ctx context.Context) (string, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
			if err != nil {
				return "", err
			}
			for k, v := range headers {
				req.Header.Set(k, fmt.Sprint(v))
			}
			resp, err := e.client(tokenWait).Do(req)
			if err != nil {
				return "", err
			}
			if err := redirected(resp); err != nil {
				resp.Body.Close()
				return "", err
			}
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return "", &refusal{message: "Unable to retrieve Identity Pool subject token: " + string(raw)}
			}
			return subjectOf(raw, format, address)
		}, nil, nil
	}
	return certificateSubject(e, certificate)
}

// certificateSubject returns the workload certificate chain as the subject token, and an STS client that presents the certificate. The
// STS client is the environment client on a transport with the certificate, so it never follows a redirect either
func certificateSubject(e environment, certificate map[string]any) (func(context.Context) (string, error), *http.Client, error) {
	useDefault, _ := certificate["use_default_certificate_config"].(bool)
	location := text(certificate, "certificate_config_location")
	switch {
	case useDefault && location != "":
		return nil, nil, errors.New("certificate_config_location can't be set when use_default_certificate_config is true.")
	case !useDefault && location == "":
		return nil, nil, errors.New("Set use_default_certificate_config to true, or set certificate_config_location.")
	}
	location = cmp.Or(location, e.get("GOOGLE_API_CERTIFICATE_CONFIG"), filepath.Join(cloudSDK(e), "certificate_config.json"))
	raw, err := os.ReadFile(location)
	if err != nil {
		return nil, nil, fmt.Errorf("Certificate config file %s was not found.", location)
	}
	var config struct {
		Configs struct {
			Workload struct {
				Cert string `json:"cert_path"`
				Key  string `json:"key_path"`
			} `json:"workload"`
		} `json:"cert_configs"`
	}
	if err := json.Unmarshal(raw, &config); err != nil || config.Configs.Workload.Cert == "" || config.Configs.Workload.Key == "" {
		return nil, nil, fmt.Errorf("The certificate config file %s lacks a workload cert_path and key_path.", location)
	}
	pair, err := tls.LoadX509KeyPair(config.Configs.Workload.Cert, config.Configs.Workload.Key)
	if err != nil {
		return nil, nil, err
	}
	chain := []string{base64.StdEncoding.EncodeToString(pair.Certificate[0])}
	if trust := text(certificate, "trust_chain_path"); trust != "" {
		pemChain, err := os.ReadFile(trust)
		if err != nil {
			return nil, nil, fmt.Errorf("The trust chain file %s was not found.", trust)
		}
		for i := 0; ; i++ {
			var block *pem.Block
			if block, pemChain = pem.Decode(pemChain); block == nil {
				break
			}
			if bytes.Equal(block.Bytes, pair.Certificate[0]) {
				if i != 0 {
					return nil, nil, errors.New("The leaf certificate must come first in the trust chain file.")
				}
				continue
			}
			chain = append(chain, base64.StdEncoding.EncodeToString(block.Bytes))
		}
	}
	token, _ := json.Marshal(chain)
	transport := httpx.Transport(e.get).Clone()
	transport.TLSClientConfig = &tls.Config{Certificates: []tls.Certificate{pair}, RootCAs: httpx.Roots(e.get), MinVersion: tls.VersionTLS12}
	mtls := e.client(tokenWait)
	mtls.Transport = transport
	return func(context.Context) (string, error) { return string(token), nil }, mtls, nil
}

// awsSubject returns the subject token: an AWS GetCallerIdentity request, signed with the AWS keys in the environment or the keys from
// the EC2 instance metadata, then serialized
func awsSubject(e environment, source map[string]any, audience string) (func(context.Context) (string, error), error) {
	m := awsEnvironment.FindStringSubmatch(text(source, "environment_id"))
	if m == nil {
		return nil, errors.New("The AWS credential_source is missing or can't be read.")
	}
	if m[1] != "1" {
		return nil, fmt.Errorf("Version %s of AWS credentials is not supported.", m[1])
	}
	regionURL, keysURL, sessionURL := text(source, "region_url"), text(source, "url"), text(source, "imdsv2_session_token_url")
	verify := cmp.Or(text(source, "regional_cred_verification_url"), awsVerify)
	return func(ctx context.Context) (string, error) {
		region := cmp.Or(e.get("AWS_REGION"), e.get("AWS_DEFAULT_REGION"))
		keys := aws.Keys{AccessKeyID: e.get("AWS_ACCESS_KEY_ID"), SecretAccessKey: e.get("AWS_SECRET_ACCESS_KEY"), SessionToken: e.get("AWS_SESSION_TOKEN")}
		header := http.Header{}
		if sessionURL != "" && (region == "" || !keys.Valid()) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURL, nil)
			if err != nil {
				return "", err
			}
			req.Header.Set("X-aws-ec2-metadata-token-ttl-seconds", "300")
			body, status := do(e, req)
			if status != http.StatusOK {
				return "", &refusal{message: "Unable to retrieve AWS Session Token: " + body}
			}
			header.Set("X-aws-ec2-metadata-token", body)
		}
		get := func(target string, extra map[string]string) (string, int) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
			if err != nil {
				return err.Error(), 0
			}
			for k, vs := range header {
				req.Header[k] = vs
			}
			for k, v := range extra {
				req.Header.Set(k, v)
			}
			return do(e, req)
		}
		if region == "" {
			if regionURL == "" {
				return "", &refusal{message: "Unable to determine AWS region"}
			}
			body, status := get(regionURL, nil)
			if status != http.StatusOK {
				return "", &refusal{message: "Unable to retrieve AWS region: " + body}
			}
			if body != "" {
				region = body[:len(body)-1]
			}
		}
		if !keys.Valid() {
			if keysURL == "" {
				return "", &refusal{message: "Unable to determine the AWS metadata server security credentials endpoint"}
			}
			role, status := get(keysURL, nil)
			if status != http.StatusOK {
				return "", &refusal{message: "Unable to retrieve AWS role name " + role}
			}
			body, status := get(keysURL+"/"+role, map[string]string{"Content-Type": "application/json"})
			var out map[string]any
			if status != http.StatusOK || json.Unmarshal([]byte(body), &out) != nil {
				return "", &refusal{message: "Unable to retrieve AWS security credentials " + body}
			}
			keys = aws.Keys{AccessKeyID: text(out, "AccessKeyId"), SecretAccessKey: text(out, "SecretAccessKey"), SessionToken: text(out, "Token")}
		}
		target := strings.ReplaceAll(verify, "{region}", region)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("x-goog-cloud-target-resource", audience)
		if err := aws.Sign(req, nil, keys, "sts", region, time.Now()); err != nil {
			return "", err
		}
		headers := []map[string]string{{"key": "Authorization", "value": req.Header.Get("Authorization")}, {"key": "host", "value": req.URL.Host},
			{"key": "x-amz-date", "value": req.Header.Get("X-Amz-Date")}}
		if keys.SessionToken != "" {
			headers = append(headers, map[string]string{"key": "x-amz-security-token", "value": keys.SessionToken})
		}
		headers = append(headers, map[string]string{"key": "x-goog-cloud-target-resource", "value": audience})
		signed, _ := json.Marshal(map[string]any{"headers": headers, "method": "POST", "url": target})
		return url.QueryEscape(string(signed)), nil
	}, nil
}

// do sends the request in the environment and returns the body and the status. Without an answer, or with a redirect answer, the body
// is the error text and the status is zero
func do(e environment, req *http.Request) (string, int) {
	resp, err := e.client(tokenWait).Do(req)
	if err != nil {
		return err.Error(), 0
	}
	if err := redirected(resp); err != nil {
		resp.Body.Close()
		return err.Error(), 0
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	resp.Body.Close()
	return string(raw), resp.StatusCode
}

// programSubject returns the subject token from an allowed program, and reuses the cached output file while its token is unexpired
func programSubject(e environment, source map[string]any, audience, subjectType, impersonation string) (func(context.Context) (string, error), error) {
	program, _ := source["executable"].(map[string]any)
	command := text(program, "command")
	if command == "" {
		return nil, errors.New("The credential program is not named. Set its command.")
	}
	timeout := 30 * time.Second
	if ms, ok := program["timeout_millis"].(float64); ok {
		if ms < 5000 || ms > 120000 {
			return nil, errors.New("The credential program time limit must be from 5 to 120 seconds.")
		}
		timeout = time.Duration(ms) * time.Millisecond
	}
	output := text(program, "output_file")
	return func(ctx context.Context) (string, error) {
		if e.get("GOOGLE_EXTERNAL_ACCOUNT_ALLOW_EXECUTABLES") != "1" {
			return "", errors.New("A credential program may run only when GOOGLE_EXTERNAL_ACCOUNT_ALLOW_EXECUTABLES is set to 1. Set it to allow it.")
		}
		if output != "" {
			if raw, err := os.ReadFile(output); err == nil {
				var cached map[string]any
				if json.Unmarshal(raw, &cached) == nil {
					token, err := programToken(cached)
					_, refused := errors.AsType[*refusal](err)
					switch {
					case err == nil && cached["expiration_time"] != nil:
						return token, nil
					case err != nil && !refused:
						return "", err
					}
				}
			}
		}
		argv, err := strs.Shell(command)
		if err != nil || len(argv) == 0 {
			return "", errors.New("The credential program is not named. Set its command.")
		}
		run, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		cmd := exec.CommandContext(run, packages.Lookup(argv[0], e.all()), argv[1:]...)
		env := e.list("GOOGLE_EXTERNAL_ACCOUNT_AUDIENCE="+audience, "GOOGLE_EXTERNAL_ACCOUNT_TOKEN_TYPE="+subjectType,
			"GOOGLE_EXTERNAL_ACCOUNT_INTERACTIVE=0")
		if target, ok := principal(impersonation); ok {
			env = append(env, "GOOGLE_EXTERNAL_ACCOUNT_IMPERSONATED_EMAIL="+target)
		}
		if output != "" {
			env = append(env, "GOOGLE_EXTERNAL_ACCOUNT_OUTPUT_FILE="+output)
		}
		cmd.Env = env
		proc.HideWindow(cmd)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil {
			if exit, ok := errors.AsType[*exec.ExitError](err); ok && run.Err() == nil {
				return "", &refusal{message: fmt.Sprintf("Executable exited with non-zero return code %d. Error: %s", proc.ExitCode(exit.ProcessState),
					out.String())}
			}
			return "", err
		}
		var response map[string]any
		if err := json.Unmarshal(out.Bytes(), &response); err != nil {
			return "", fmt.Errorf("The credential program's answer can't be read: %s", out.String())
		}
		token, err := programToken(response)
		if err != nil {
			return "", err
		}
		if output != "" && response["expiration_time"] == nil {
			return "", errors.New("The executable response must contain an expiration_time for successful responses when an output_file has been specified in the configuration.")
		}
		return token, nil
	}, nil
}

// programToken returns the subject token in a version 1 program answer
func programToken(response map[string]any) (string, error) {
	version, ok := response["version"].(float64)
	if !ok {
		return "", errors.New("The executable response is missing the version field.")
	}
	if version > 1 {
		return "", &refusal{message: fmt.Sprintf("Executable returned unsupported version %v.", version)}
	}
	success, ok := response["success"].(bool)
	if !ok {
		return "", errors.New("The executable response is missing the success field.")
	}
	if !success {
		code, hasCode := response["code"]
		message, hasMessage := response["message"]
		if !hasCode || !hasMessage {
			return "", errors.New("The credential program failed without giving its code and message.")
		}
		return "", &refusal{message: fmt.Sprintf("Executable returned unsuccessful response: code: %v, message: %v.", code, message)}
	}
	if expires, ok := response["expiration_time"].(float64); ok && expires < float64(time.Now().Unix()) {
		return "", &refusal{message: "The token returned by the executable is expired."}
	}
	kind, ok := response["token_type"].(string)
	if !ok {
		return "", errors.New("The executable response is missing the token_type field.")
	}
	switch kind {
	case "urn:ietf:params:oauth:token-type:jwt", "urn:ietf:params:oauth:token-type:id_token":
		return text(response, "id_token"), nil
	case "urn:ietf:params:oauth:token-type:saml2":
		return text(response, "saml_response"), nil
	}
	return "", &refusal{message: "Executable returned unsupported token type."}
}

// externalUser reads a workforce identity end user. It renews the token at the token_url in the file with basic client authentication
func externalUser(e environment, info map[string]any, scopes []string) (*google, error) {
	if len(missing(info, "audience", "refresh_token", "token_url", "client_id", "client_secret")) == 5 {
		return nil, errors.New("The credentials need token and expiry, or refresh_token, token_url, client_id and client_secret to renew.")
	}
	refresh, tokenURL, id, secret := text(info, "refresh_token"), text(info, "token_url"), text(info, "client_id"), text(info, "client_secret")
	g := &google{kind: "external_account_authorized_user", quota: text(info, "quota_project_id"), scopes: scopes}
	g.mint = func(ctx context.Context) (string, time.Time, error) {
		if refresh == "" || tokenURL == "" || id == "" || secret == "" {
			return "", time.Time{}, &refusal{message: "The credentials do not contain the necessary fields need to refresh the access token. " +
				"You must specify refresh_token, token_url, client_id, and client_secret."}
		}
		now := time.Now().UTC()
		data, err := stsPost(ctx, e, tokenURL, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}}, id, secret, nil)
		if err != nil {
			return "", time.Time{}, err
		}
		if rotated, ok := data["refresh_token"].(string); ok {
			refresh = rotated
		}
		expiry, err := expiryOf(data, now)
		return text(data, "access_token"), expiry, err
	}
	return g, nil
}
