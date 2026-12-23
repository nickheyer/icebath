package credentials

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
)

// heard records an HTTP request received by a test server.
type heard struct {
	method, path string
	header       http.Header
	body         string
}

// listener records requests received by a test server.
type listener struct {
	mu    sync.Mutex
	heard []heard
}

// handler records each request and delegates to answer.
func (l *listener) handler(answer func(w http.ResponseWriter, r *http.Request)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		l.mu.Lock()
		l.heard = append(l.heard, heard{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), body: string(body)})
		l.mu.Unlock()
		answer(w, r)
	})
}

// taken returns recorded requests.
func (l *listener) taken() []heard {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]heard(nil), l.heard...)
}

// rig pairs a home server that redirects to other with an other server that returns a token.
type rig struct {
	home, other *httptest.Server
	near, far   listener
}

// newRig starts a test rig with the given redirect status, using TLS on home when secure is true.
func newRig(t *testing.T, status int, secure bool) *rig {
	t.Helper()
	r := &rig{}
	r.other = httptest.NewServer(r.far.handler(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"access_token":"token-b","expires_in":3600}`)
	}))
	t.Cleanup(r.other.Close)
	r.home = httptest.NewUnstartedServer(r.near.handler(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Location", r.other.URL+req.URL.RequestURI())
		w.WriteHeader(status)
	}))
	if secure {
		r.home.StartTLS()
	} else {
		r.home.Start()
	}
	t.Cleanup(r.home.Close)
	return r
}

// taken returns requests sent to home and fails if other received any request.
func (r *rig) taken(t *testing.T, name string) []heard {
	t.Helper()
	if leaked := r.far.taken(); len(leaked) != 0 {
		t.Errorf("%s: unexpected request on cross-origin server: %+v", name, leaked)
	}
	return r.near.taken()
}

// only asserts and returns the single request received by home.
func (r *rig) only(t *testing.T, name string) heard {
	t.Helper()
	asked := r.taken(t, name)
	if len(asked) != 1 {
		t.Fatalf("%s: expected 1 request on home server, got %d", name, len(asked))
	}
	return asked[0]
}

// envOf returns an environment backed by values.
func envOf(values map[string]string) environment {
	return func(name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	}
}

// written writes text to a temporary file and returns its path.
func written(t *testing.T, name, text string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// redirects covers a body-preserving redirect (307) and a method-changing redirect (302).
var redirects = []int{http.StatusTemporaryRedirect, http.StatusFound}

// refused reports whether err indicates a refused HTTP redirect with status.
func refused(err error, status int) bool {
	return err != nil && strings.Contains(err.Error(), "returned a redirect (HTTP "+strconv.Itoa(status)+")")
}

// tokenScopes is the scope used in test token requests.
var tokenScopes = []string{"https://cognitive.example.test/.default"}

// TestClientRefusesRedirects verifies that environment.client never follows redirects.
func TestClientRefusesRedirects(t *testing.T) {
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect} {
		r := newRig(t, status, false)
		req, err := http.NewRequest(http.MethodPost, r.home.URL+"/tenant-a/oauth2/v2.0/token", strings.NewReader("client_secret=secret-a"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer token-a")
		resp, err := envOf(nil).client(10 * time.Second).Do(req)
		if err != nil {
			t.Fatalf("%d: %v", status, err)
		}
		resp.Body.Close()
		if resp.StatusCode != status {
			t.Errorf("%d: unexpected status %d", status, resp.StatusCode)
		}
		hop := r.only(t, strconv.Itoa(status))
		if hop.header.Get("Authorization") != "Bearer token-a" || hop.body != "client_secret=secret-a" {
			t.Errorf("%d: unexpected request on home server: %+v", status, hop)
		}
	}
}

// TestTokenRequestsStayOnTheirAddress verifies that token requests stop on redirect without contacting the target origin.
func TestTokenRequestsStayOnTheirAddress(t *testing.T) {
	ctx := context.Background()
	assertion := written(t, "token.jwt", "assertion-a")
	for _, c := range []struct {
		name string
		// call sends a token request to home.
		call func(home string) error
		// kept reports whether the home server received the credential.
		kept func(hop heard) bool
	}{{
		name: "client secret",
		call: func(home string) error {
			_, err := request(ctx, envOf(map[string]string{"AZURE_AUTHORITY_HOST": home}), "tenant-a", url.Values{"client_id": {"client-a"},
				"client_secret": {"secret-a"}, "grant_type": {"client_credentials"}})
			return err
		},
		kept: func(hop heard) bool {
			return hop.path == "/tenant-a/oauth2/v2.0/token" && strings.Contains(hop.body, "client_secret=secret-a")
		},
	}, {
		name: "workload identity",
		call: func(home string) error {
			p, err := workloadIdentity(envOf(map[string]string{"AZURE_AUTHORITY_HOST": home}), "tenant-a", "client-a", assertion)
			if err != nil {
				return err
			}
			_, err = p.token(ctx, tokenScopes)
			return err
		},
		kept: func(hop heard) bool { return strings.Contains(hop.body, "client_assertion=assertion-a") },
	}, {
		name: "user name and password",
		call: func(home string) error {
			_, err := (&password{tenant: "tenant-a", client: "client-a", username: "user-a", secret: "password-a",
				env: envOf(map[string]string{"AZURE_AUTHORITY_HOST": home})}).token(ctx, tokenScopes)
			return err
		},
		kept: func(hop heard) bool { return strings.Contains(hop.body, "password=password-a") },
	}, {
		name: "App Service",
		call: func(home string) error {
			_, err := managedIdentity(envOf(map[string]string{"IDENTITY_ENDPOINT": home + "/msi/token", "IDENTITY_HEADER": "header-a"}), "",
				false, false).token(ctx, tokenScopes)
			return err
		},
		kept: func(hop heard) bool { return hop.header.Get("X-Identity-Header") == "header-a" },
	}, {
		name: "Azure Machine Learning",
		call: func(home string) error {
			_, err := managedIdentity(envOf(map[string]string{"MSI_ENDPOINT": home + "/msi/token", "MSI_SECRET": "secret-a"}), "", false,
				false).token(ctx, tokenScopes)
			return err
		},
		kept: func(hop heard) bool { return hop.header.Get("Secret") == "secret-a" },
	}, {
		name: "Cloud Shell",
		call: func(home string) error {
			m := managedIdentity(envOf(map[string]string{"MSI_ENDPOINT": home + "/msi/token"}), "", false, false)
			_, err := m.token(ctx, tokenScopes)
			return err
		},
		kept: func(hop heard) bool {
			return hop.method == http.MethodPost && hop.header.Get("Metadata") == "true" && strings.Contains(hop.body, "resource=")
		},
	}, {
		name: "Azure Arc",
		call: func(home string) error {
			_, err := managedIdentity(envOf(map[string]string{"IDENTITY_ENDPOINT": home + "/metadata/identity/oauth2/token",
				"IMDS_ENDPOINT": home}), "", false, false).token(ctx, tokenScopes)
			return err
		},
		kept: func(hop heard) bool { return hop.header.Get("Metadata") == "true" },
	}, {
		name: "instance metadata service",
		call: func(home string) error {
			m := managedIdentity(envOf(map[string]string{"AZURE_POD_IDENTITY_AUTHORITY_HOST": home}), "", false, false)
			_, err := m.token(ctx, tokenScopes)
			return err
		},
		kept: func(hop heard) bool {
			return hop.path == "/metadata/identity/oauth2/token" && hop.header.Get("Metadata") == "true"
		},
	}} {
		for _, status := range redirects {
			r := newRig(t, status, false)
			if err := c.call(r.home.URL); !refused(err, status) {
				t.Errorf("%s %d: unexpected error: %v", c.name, status, err)
			}
			if hop := r.only(t, c.name); !c.kept(hop) {
				t.Errorf("%s %d: unexpected request on home server: %+v", c.name, status, hop)
			}
		}
	}
}

// TestServiceFabricPinsItsCertificate verifies Service Fabric TLS pinning via thumbprint or trusted roots and redirect refusal.
func TestServiceFabricPinsItsCertificate(t *testing.T) {
	ctx := context.Background()
	for _, status := range redirects {
		r := newRig(t, status, true)
		sum := sha1.Sum(r.home.Certificate().Raw)
		roots := written(t, "roots.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: r.home.Certificate().Raw})))
		ask := func(thumbprint, authorities string) error {
			values := map[string]string{"IDENTITY_ENDPOINT": r.home.URL + "/msi/token", "IDENTITY_HEADER": "secret-a",
				"IDENTITY_SERVER_THUMBPRINT": thumbprint}
			if authorities != "" {
				values["SSL_CERT_FILE"] = authorities
			}
			_, err := managedIdentity(envOf(values), "", false, false).token(ctx, tokenScopes)
			return err
		}
		other := strings.Repeat("00", sha1.Size)
		if err := ask(other, ""); err == nil || !strings.Contains(err.Error(), "IDENTITY_SERVER_THUMBPRINT") {
			t.Errorf("%d: mismatched thumbprint unexpected error: %v", status, err)
		}
		if asked := r.taken(t, "another thumbprint"); len(asked) != 0 {
			t.Errorf("%d: mismatched thumbprint sent %+v", status, asked)
		}
		for name, c := range map[string]struct{ thumbprint, authorities string }{
			"the thumbprint":      {strings.ToUpper(hex.EncodeToString(sum[:])), ""},
			"a trusted authority": {other, roots},
		} {
			if err := ask(c.thumbprint, c.authorities); !refused(err, status) {
				t.Errorf("%d, %s: unexpected error: %v", status, name, err)
			}
		}
		asked := r.taken(t, "pinned")
		if len(asked) != 2 {
			t.Fatalf("%d: expected 2 requests on pinned server, got %d", status, len(asked))
		}
		for _, hop := range asked {
			if hop.header.Get("Secret") != "secret-a" {
				t.Errorf("%d: unexpected request on pinned server: %+v", status, hop)
			}
		}
	}
}

// secretToken is the synthetic access token used in test responses; it must never appear in error messages.
const secretToken = "token-value-a"

// byteOrderMark is the UTF-8 BOM used to test malformed JSON responses.
var byteOrderMark = string([]byte{0xef, 0xbb, 0xbf})

// answering starts a test server returning status, header, and body while recording requests.
func answering(t *testing.T, status int, header http.Header, body string) (*httptest.Server, *listener) {
	t.Helper()
	l := &listener{}
	server := httptest.NewServer(l.handler(func(w http.ResponseWriter, _ *http.Request) {
		for name, values := range header {
			w.Header()[name] = values
		}
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server, l
}

// leaks reports whether err exposes the synthetic access token, client secret, or identity header.
func leaks(err error) bool {
	return err != nil && (strings.Contains(err.Error(), secretToken) || strings.Contains(err.Error(), "secret-a") ||
		strings.Contains(err.Error(), "header-a"))
}

// TestTokenAnswersNeverShowTheToken verifies that error responses never leak access tokens, secrets, or unreadable bodies.
func TestTokenAnswersNeverShowTheToken(t *testing.T) {
	ctx := context.Background()
	viaSecret := func(home string) error {
		_, err := request(ctx, envOf(map[string]string{"AZURE_AUTHORITY_HOST": home}), "tenant-a", url.Values{"client_id": {"client-a"},
			"client_secret": {"secret-a"}, "grant_type": {"client_credentials"}})
		return err
	}
	viaAppService := func(home string) error {
		_, err := managedIdentity(envOf(map[string]string{"IDENTITY_ENDPOINT": home + "/msi/token", "IDENTITY_HEADER": "header-a"}), "",
			false, false).token(ctx, tokenScopes)
		return err
	}
	viaIMDS := func(home string) error {
		_, err := managedIdentity(envOf(map[string]string{"AZURE_POD_IDENTITY_AUTHORITY_HOST": home}), "", false, false).token(ctx, tokenScopes)
		return err
	}
	for _, c := range []struct {
		name   string
		status int
		body   string
		// ask sends the token request to home.
		ask  func(home string) error
		want string
	}{
		{"a token without an expiry time", http.StatusOK, `{"access_token":"` + secretToken + `","token_type":"Bearer"}`, viaSecret,
			"Microsoft Entra ID returned a token without an expiration time; ignoring it."},
		{"a refusal beside a token", http.StatusBadRequest, `{"error":"invalid_client","error_description":"AADSTS7000215: Invalid client ` +
			`secret.","access_token":"` + secretToken + `"}`, viaSecret,
			"Microsoft Entra ID returned HTTP 400 without a token: AADSTS7000215: Invalid client secret."},
		{"a refusal without a reason", http.StatusUnauthorized, `{"access_token":"` + secretToken + `"}`, viaSecret,
			"HTTP 401 without a token: no reason given."},
		{"a token answer that starts with a byte order mark", http.StatusOK, byteOrderMark + "{\"access_token\":\"" + secretToken +
			"\",\"expires_in\":3600}", viaSecret, "HTTP 200 without a token: Response is not a JSON object and is omitted."},
		{"a token answer cut short", http.StatusOK, `{"access_token":"` + secretToken, viaSecret, "Response is not a JSON object and is omitted."},
		{"a token in a list", http.StatusOK, `[{"access_token":"` + secretToken + `","expires_in":3600}]`, viaSecret,
			"Response is not a JSON object and is omitted."},
		{"a gateway page", http.StatusBadGateway, "The gateway failed", viaSecret,
			"HTTP 502 without a token: The gateway failed."},
		{"an App Service failure", http.StatusInternalServerError, `{"statusCode":500,"message":"The identity service is down.",` +
			`"access_token":"` + secretToken + `"}`, viaAppService, "HTTP 500 without a token: The identity service is down."},
		{"a Service Fabric refusal", http.StatusBadRequest, `{"error":{"code":"SecretHeaderNotFound","message":"Secret is not found in ` +
			`the request headers."}}`, viaAppService, "HTTP 400 without a token: Secret is not found in the request headers."},
		{"an App Service token without an expiry time", http.StatusOK, `{"access_token":"` + secretToken + `"}`, viaAppService,
			"without an expiration time"},
		{"an instance metadata refusal", http.StatusBadRequest, `{"error":"invalid_request","error_description":"Identity not found",` +
			`"access_token":"` + secretToken + `"}`, viaIMDS,
			"No managed identity is assigned to the computer icebath runs on. Azure error: Identity not found."},
		{"a gateway in between", http.StatusForbidden, "A socket operation was attempted to an unreachable network.", viaIMDS,
			"intermediate gateway failure: A socket operation was attempted to an unreachable network."},
		{"an instance metadata token without an expiry time", http.StatusOK, `{"access_token":"` + secretToken + `"}`, viaIMDS,
			"without an expiration time"},
		{"an instance metadata answer that can't be read", http.StatusOK, byteOrderMark + "{\"access_token\":\"" + secretToken + "\"}", viaIMDS,
			"Response is not a JSON object and is omitted."},
	} {
		server, heardBy := answering(t, c.status, nil, c.body)
		err := c.ask(server.URL)
		if err == nil || leaks(err) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: unexpected error: %v", c.name, err)
		}
		if asked := heardBy.taken(); len(asked) != 1 {
			t.Errorf("%s: expected 1 request, got %d", c.name, len(asked))
		}
	}
}

// TestCallKeepsUnreadableAnswersOutOfItsFields verifies call redacts non-JSON bodies on non-error statuses.
func TestCallKeepsUnreadableAnswersOutOfItsFields(t *testing.T) {
	for _, c := range []struct {
		status     int
		body, want string
	}{
		{http.StatusOK, byteOrderMark + "{\"access_token\":\"" + secretToken + "\",\"expires_in\":3600}",
			"Response is not a JSON object and is omitted."},
		{http.StatusBadGateway, "The gateway failed", "The gateway failed."},
	} {
		server, _ := answering(t, c.status, nil, c.body)
		status, data, err := call(context.Background(), envOf(nil).client(10*time.Second), http.MethodPost, server.URL+"/token",
			map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, strings.NewReader("refresh_token=secret-a"))
		if err != nil || status != c.status {
			t.Fatalf("%d: call returned %d and %v", c.status, status, err)
		}
		if len(data) != 1 || data["error"] != c.want {
			t.Errorf("%d: unexpected call response: %v", c.status, data)
		}
	}
}

// TestArcReadsTheChallengeOfTheFirstAnswer verifies Azure Arc 401 challenge validation and key path restrictions.
func TestArcReadsTheChallengeOfTheFirstAnswer(t *testing.T) {
	for challenge, want := range map[string]string{
		"Basic":                        `Azure Arc requested a key file without specifying its path in WWW-Authenticate: "Basic".`,
		"Basic realm=/tmp/outside.key": `Azure Arc specified key file "/tmp/outside.key" outside its agent directory, so icebath rejected it.`,
	} {
		server, heardBy := answering(t, http.StatusUnauthorized, http.Header{"Www-Authenticate": {challenge}}, "")
		_, err := managedIdentity(envOf(map[string]string{"IDENTITY_ENDPOINT": server.URL + "/metadata/identity/oauth2/token",
			"IMDS_ENDPOINT": server.URL}), "", false, false).token(context.Background(), tokenScopes)
		if err == nil || err.Error() != want {
			t.Errorf("%s: unexpected error: %v", challenge, err)
		}
		if asked := heardBy.taken(); len(asked) != 1 || asked[0].header.Get("Metadata") != "true" || asked[0].header.Get("Authorization") != "" {
			t.Errorf("%s: unexpected server requests: %+v", challenge, asked)
		}
	}
}

// TestFailedTokenRequestsShowOnlyTheOrigin verifies network errors omit path/query and cancellations report ErrCancelled.
func TestFailedTokenRequestsShowOnlyTheOrigin(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	home := closed.URL
	closed.Close()
	_, err := request(context.Background(), envOf(map[string]string{"AZURE_AUTHORITY_HOST": home}), "tenant-a",
		url.Values{"client_id": {"client-a"}, "client_secret": {"secret-a"}})
	if err == nil || leaks(err) || !strings.Contains(err.Error(), "Request to Microsoft Entra ID at "+home+" failed: ") ||
		strings.Contains(err.Error(), "tenant-a") || strings.Contains(err.Error(), "oauth2") {
		t.Errorf("closed port request unexpected error: %v", err)
	}
	server, heardBy := answering(t, http.StatusOK, nil, `{"access_token":"`+secretToken+`","expires_in":3600}`)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := request(ctx, envOf(map[string]string{"AZURE_AUTHORITY_HOST": server.URL}), "tenant-a", url.Values{"client_id": {"client-a"}}); !errors.Is(err, credentials.ErrCancelled) || leaks(err) {
		t.Errorf("canceled request unexpected error: %v", err)
	}
	if asked := heardBy.taken(); len(asked) != 0 {
		t.Errorf("canceled request unexpectedly reached server: %+v", asked)
	}
}

// TestSanitizeHidesToolTokens verifies sanitize redacts tokens in az, azd, and PowerShell outputs while preserving other fields.
func TestSanitizeHidesToolTokens(t *testing.T) {
	for _, out := range []string{
		"{\n  \"accessToken\": \"" + secretToken + "\",\n  \"expiresOn\": \"2026-12-08 10:00:00.000000\"\n}",
		`{"token":"` + secretToken + `","expiresOn":"2026-12-08T10:00:00Z"}`,
		"{\n  \"Token\" : \"" + secretToken,
		"WARNING: the module is old\nazsdk%" + secretToken + "%\n",
	} {
		got := sanitize(out)
		if strings.Contains(got, secretToken) || !strings.Contains(got, "****") {
			t.Errorf("sanitize(%q) = %q", out, got)
		}
	}
	if got := sanitize(`{"expiresOn": "2026-12-08T10:00:00Z"}`); got != `{"expiresOn": "2026-12-08T10:00:00Z"}` {
		t.Errorf("unexpected modification of non-token output: %q", got)
	}
}
