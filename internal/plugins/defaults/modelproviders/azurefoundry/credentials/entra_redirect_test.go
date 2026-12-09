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

	"github.com/nickheyer/icebath/v2/internal/credentials"
)

// heard is one request that a loopback test server took: the method, the path, the headers and the body
type heard struct {
	method, path string
	header       http.Header
	body         string
}

// listener records the requests that a loopback test server takes
type listener struct {
	mu    sync.Mutex
	heard []heard
}

// handler records each request and then answers it with answer
func (l *listener) handler(answer func(w http.ResponseWriter, r *http.Request)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		l.mu.Lock()
		l.heard = append(l.heard, heard{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), body: string(body)})
		l.mu.Unlock()
		answer(w, r)
	})
}

// taken returns the recorded requests
func (l *listener) taken() []heard {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]heard(nil), l.heard...)
}

// rig is a pair of loopback servers on two origins: home answers every request with a redirect to the same path on other, and other
// answers every request with a token
type rig struct {
	home, other *httptest.Server
	near, far   listener
}

// newRig starts a rig with the redirect status. A secure rig serves the home server over TLS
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

// taken returns the requests that the home server took, and fails the test when the other server took any request
func (r *rig) taken(t *testing.T, name string) []heard {
	t.Helper()
	if leaked := r.far.taken(); len(leaked) != 0 {
		t.Errorf("%s: the server on the other origin took %+v", name, leaked)
	}
	return r.near.taken()
}

// only returns the one request that the home server took
func (r *rig) only(t *testing.T, name string) heard {
	t.Helper()
	asked := r.taken(t, name)
	if len(asked) != 1 {
		t.Fatalf("%s: the first server took %d requests", name, len(asked))
	}
	return asked[0]
}

// envOf returns an environment that has only the values
func envOf(values map[string]string) environment {
	return func(name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	}
}

// written writes the text to a new file in the test folder and returns its path
func written(t *testing.T, name, text string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// redirects lists the statuses that each case meets: one that sends the body again and one that turns the request into a GET
var redirects = []int{http.StatusTemporaryRedirect, http.StatusFound}

// refused reports whether the error says that the address answered with the redirect status
func refused(err error, status int) bool {
	return err != nil && strings.Contains(err.Error(), "answered with a redirect, HTTP "+strconv.Itoa(status)+".")
}

// tokenScopes is the single scope in every test request
var tokenScopes = []string{"https://cognitive.example.test/.default"}

// TestClientRefusesRedirects checks that the environment client sends the credential to the first address and answers every redirect
// status with the redirect itself, so the server on the other origin never gets a request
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
			t.Errorf("%d: the client answered %d", status, resp.StatusCode)
		}
		hop := r.only(t, strconv.Itoa(status))
		if hop.header.Get("Authorization") != "Bearer token-a" || hop.body != "client_secret=secret-a" {
			t.Errorf("%d: the first server took %+v", status, hop)
		}
	}
}

// TestTokenRequestsStayOnTheirAddress checks every token request in this file: the first address gets the credential, a redirect ends
// the request with an error that gives the status, and the other origin never gets a request
func TestTokenRequestsStayOnTheirAddress(t *testing.T) {
	ctx := context.Background()
	assertion := written(t, "token.jwt", "assertion-a")
	for _, c := range []struct {
		name string
		// call asks the home address for a token through the client in the environment
		call func(home string) error
		// kept reports whether the first address got the credential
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
				t.Errorf("%s %d: the request ended with %v", c.name, status, err)
			}
			if hop := r.only(t, c.name); !c.kept(hop) {
				t.Errorf("%s %d: the first server took %+v", c.name, status, hop)
			}
		}
	}
}

// TestServiceFabricPinsItsCertificate checks that the Service Fabric request sends its secret only to a server with the certificate
// that IDENTITY_SERVER_THUMBPRINT identifies, or with a certificate that a trusted authority signed for the endpoint host, and that it
// never follows a redirect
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
			t.Errorf("%d: a certificate with another thumbprint ended with %v", status, err)
		}
		if asked := r.taken(t, "another thumbprint"); len(asked) != 0 {
			t.Errorf("%d: a server with another thumbprint took %+v", status, asked)
		}
		for name, c := range map[string]struct{ thumbprint, authorities string }{
			"the thumbprint":      {strings.ToUpper(hex.EncodeToString(sum[:])), ""},
			"a trusted authority": {other, roots},
		} {
			if err := ask(c.thumbprint, c.authorities); !refused(err, status) {
				t.Errorf("%d, %s: the request ended with %v", status, name, err)
			}
		}
		asked := r.taken(t, "pinned")
		if len(asked) != 2 {
			t.Fatalf("%d: the pinned server took %d requests", status, len(asked))
		}
		for _, hop := range asked {
			if hop.header.Get("Secret") != "secret-a" {
				t.Errorf("%d: the pinned server took %+v", status, hop)
			}
		}
	}
}

// secretToken is the synthetic access token in the answers of the text tests. No error text may show it
const secretToken = "token-value-a"

// byteOrderMark is the UTF-8 byte order mark. A JSON answer that starts with it can't be decoded
var byteOrderMark = string([]byte{0xef, 0xbb, 0xbf})

// answering starts a loopback server that answers every request with the status, the headers and the body, and records each request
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

// leaks reports whether an error text shows the synthetic access token, the client secret or the identity header
func leaks(err error) bool {
	return err != nil && (strings.Contains(err.Error(), secretToken) || strings.Contains(err.Error(), "secret-a") ||
		strings.Contains(err.Error(), "header-a"))
}

// TestTokenAnswersNeverShowTheToken checks the error text of every token request in this file for an answer that has no usable token:
// the text gives the reason the answer states and never the access token, the client secret, the identity header or a body that may
// hold a token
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
		// ask sends the token request to the home address
		ask  func(home string) error
		want string
	}{
		{"a token without an expiry time", http.StatusOK, `{"access_token":"` + secretToken + `","token_type":"Bearer"}`, viaSecret,
			"Microsoft Entra ID gave a token without an expiry time, so icebath did not use it."},
		{"a refusal beside a token", http.StatusBadRequest, `{"error":"invalid_client","error_description":"AADSTS7000215: Invalid client ` +
			`secret.","access_token":"` + secretToken + `"}`, viaSecret,
			"Microsoft Entra ID answered with HTTP status 400 and without a token: AADSTS7000215: Invalid client secret."},
		{"a refusal without a reason", http.StatusUnauthorized, `{"access_token":"` + secretToken + `"}`, viaSecret,
			"HTTP status 401 and without a token: no reason given."},
		{"a token answer that starts with a byte order mark", http.StatusOK, byteOrderMark + "{\"access_token\":\"" + secretToken +
			"\",\"expires_in\":3600}", viaSecret, "HTTP status 200 and without a token: The answer is not a JSON object, so it is not shown."},
		{"a token answer cut short", http.StatusOK, `{"access_token":"` + secretToken, viaSecret, "The answer is not a JSON object"},
		{"a token in a list", http.StatusOK, `[{"access_token":"` + secretToken + `","expires_in":3600}]`, viaSecret,
			"The answer is not a JSON object"},
		{"a gateway page", http.StatusBadGateway, "The gateway failed", viaSecret,
			"HTTP status 502 and without a token: The gateway failed."},
		{"an App Service failure", http.StatusInternalServerError, `{"statusCode":500,"message":"The identity service is down.",` +
			`"access_token":"` + secretToken + `"}`, viaAppService, "HTTP status 500 and without a token: The identity service is down."},
		{"a Service Fabric refusal", http.StatusBadRequest, `{"error":{"code":"SecretHeaderNotFound","message":"Secret is not found in ` +
			`the request headers."}}`, viaAppService, "HTTP status 400 and without a token: Secret is not found in the request headers."},
		{"an App Service token without an expiry time", http.StatusOK, `{"access_token":"` + secretToken + `"}`, viaAppService,
			"without an expiry time"},
		{"an instance metadata refusal", http.StatusBadRequest, `{"error":"invalid_request","error_description":"Identity not found",` +
			`"access_token":"` + secretToken + `"}`, viaIMDS, "No managed identity is assigned to this computer. Azure said: Identity not found."},
		{"a gateway in between", http.StatusForbidden, "A socket operation was attempted to an unreachable network.", viaIMDS,
			"a gateway in between failed: A socket operation was attempted to an unreachable network."},
		{"an instance metadata token without an expiry time", http.StatusOK, `{"access_token":"` + secretToken + `"}`, viaIMDS,
			"without an expiry time"},
		{"an instance metadata answer that can't be read", http.StatusOK, byteOrderMark + "{\"access_token\":\"" + secretToken + "\"}", viaIMDS,
			"The answer is not a JSON object"},
	} {
		server, heardBy := answering(t, c.status, nil, c.body)
		err := c.ask(server.URL)
		if err == nil || leaks(err) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: the request ended with %v", c.name, err)
		}
		if asked := heardBy.taken(); len(asked) != 1 {
			t.Errorf("%s: the server took %d requests", c.name, len(asked))
		}
	}
}

// TestCallKeepsUnreadableAnswersOutOfItsFields checks that call, which the broker sign-in reads, puts a note in the error field of an
// answer that is not a JSON object: the body itself only for an error status, and never the body of a successful answer
func TestCallKeepsUnreadableAnswersOutOfItsFields(t *testing.T) {
	for _, c := range []struct {
		status     int
		body, want string
	}{
		{http.StatusOK, byteOrderMark + "{\"access_token\":\"" + secretToken + "\",\"expires_in\":3600}",
			"The answer is not a JSON object, so it is not shown."},
		{http.StatusBadGateway, "The gateway failed", "The gateway failed."},
	} {
		server, _ := answering(t, c.status, nil, c.body)
		status, data, err := call(context.Background(), envOf(nil).client(10*time.Second), http.MethodPost, server.URL+"/token",
			map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, strings.NewReader("refresh_token=secret-a"))
		if err != nil || status != c.status {
			t.Fatalf("%d: the call ended with %d and %v", c.status, status, err)
		}
		if len(data) != 1 || data["error"] != c.want {
			t.Errorf("%d: the call read %v", c.status, data)
		}
	}
}

// TestArcReadsTheChallengeOfTheFirstAnswer checks that the Azure Arc sign-in reads the key file name from the 401 answer to its first
// request, sends no second request without the key, and refuses a challenge without a file name or with a file outside the agent folder
func TestArcReadsTheChallengeOfTheFirstAnswer(t *testing.T) {
	for challenge, want := range map[string]string{
		"Basic":                        `Azure Arc asked for its key file without naming the file. Its WWW-Authenticate header was "Basic".`,
		"Basic realm=/tmp/outside.key": `Azure Arc named the key file "/tmp/outside.key" outside its own folder, so icebath refused it.`,
	} {
		server, heardBy := answering(t, http.StatusUnauthorized, http.Header{"Www-Authenticate": {challenge}}, "")
		_, err := managedIdentity(envOf(map[string]string{"IDENTITY_ENDPOINT": server.URL + "/metadata/identity/oauth2/token",
			"IMDS_ENDPOINT": server.URL}), "", false, false).token(context.Background(), tokenScopes)
		if err == nil || err.Error() != want {
			t.Errorf("%s: the sign-in ended with %v", challenge, err)
		}
		if asked := heardBy.taken(); len(asked) != 1 || asked[0].header.Get("Metadata") != "true" || asked[0].header.Get("Authorization") != "" {
			t.Errorf("%s: the server took %+v", challenge, asked)
		}
	}
}

// TestFailedTokenRequestsShowOnlyTheOrigin checks that a token request that gets no answer names the scheme and the host of the token
// endpoint and never its path, and that a cancelled request reports the cancellation
func TestFailedTokenRequestsShowOnlyTheOrigin(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	home := closed.URL
	closed.Close()
	_, err := request(context.Background(), envOf(map[string]string{"AZURE_AUTHORITY_HOST": home}), "tenant-a",
		url.Values{"client_id": {"client-a"}, "client_secret": {"secret-a"}})
	if err == nil || leaks(err) || !strings.Contains(err.Error(), "The request to Microsoft Entra ID at "+home+" failed: ") ||
		strings.Contains(err.Error(), "tenant-a") || strings.Contains(err.Error(), "oauth2") {
		t.Errorf("a request to a closed port ended with %v", err)
	}
	server, heardBy := answering(t, http.StatusOK, nil, `{"access_token":"`+secretToken+`","expires_in":3600}`)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := request(ctx, envOf(map[string]string{"AZURE_AUTHORITY_HOST": server.URL}), "tenant-a", url.Values{"client_id": {"client-a"}}); !errors.Is(err, credentials.ErrCancelled) || leaks(err) {
		t.Errorf("a cancelled request ended with %v", err)
	}
	if asked := heardBy.taken(); len(asked) != 0 {
		t.Errorf("a cancelled request reached the server: %+v", asked)
	}
}

// TestSanitizeHidesToolTokens checks that a tool output loses the token in the az accessToken field, the azd token field, a field cut
// short and the azsdk line from the Azure PowerShell script, and keeps the rest of the output
func TestSanitizeHidesToolTokens(t *testing.T) {
	for _, out := range []string{
		"{\n  \"accessToken\": \"" + secretToken + "\",\n  \"expiresOn\": \"2026-12-08 10:00:00.000000\"\n}",
		`{"token":"` + secretToken + `","expiresOn":"2026-12-08T10:00:00Z"}`,
		"{\n  \"Token\" : \"" + secretToken,
		"WARNING: the module is old\nazsdk%" + secretToken + "%\n",
	} {
		got := sanitize(out)
		if strings.Contains(got, secretToken) || !strings.Contains(got, "****") {
			t.Errorf("%q became %q", out, got)
		}
	}
	if got := sanitize(`{"expiresOn": "2026-12-08T10:00:00Z"}`); got != `{"expiresOn": "2026-12-08T10:00:00Z"}` {
		t.Errorf("an output without a token became %q", got)
	}
}
