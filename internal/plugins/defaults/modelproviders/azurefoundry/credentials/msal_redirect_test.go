package credentials

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// trusting returns an environment trusting server's TLS cert with AZURE_AUTHORITY_HOST set to its URL.
func trusting(t *testing.T, server *httptest.Server) environment {
	t.Helper()
	roots := written(t, "roots.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})))
	return envOf(map[string]string{"AZURE_AUTHORITY_HOST": server.URL, "SSL_CERT_FILE": roots})
}

// hidden reports whether err omits all given substrings.
func hidden(err error, words ...string) bool {
	for _, word := range words {
		if strings.Contains(err.Error(), word) {
			return false
		}
	}
	return true
}

// certified writes a temporary PEM file containing a generated RSA key and self-signed certificate.
func certified(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "client-a"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return written(t, "client.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))+
		string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))
}

// served starts a test rig with a TLS home server that serves adfs OpenID configuration and redirects all other requests to other.
func served(t *testing.T, status int) *rig {
	t.Helper()
	r := &rig{}
	r.other = httptest.NewServer(r.far.handler(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"access_token":"token-b","expires_in":3600}`)
	}))
	t.Cleanup(r.other.Close)
	r.home = httptest.NewUnstartedServer(r.near.handler(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && req.URL.Path == "/adfs/.well-known/openid-configuration" {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]string{"token_endpoint": r.home.URL + "/adfs/oauth2/token"})
			return
		}
		w.Header().Set("Location", r.other.URL+req.URL.RequestURI())
		w.WriteHeader(status)
	}))
	r.home.StartTLS()
	t.Cleanup(r.home.Close)
	return r
}

// TestSendRefusesRedirects verifies that send refuses redirects on the first hop without leaking path or query.
func TestSendRefusesRedirects(t *testing.T) {
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect} {
		r := newRig(t, status, false)
		got, raw, err := send(context.Background(), envOf(nil), http.MethodPost, r.home.URL+"/tenant-a/oauth2/v2.0/token?code=code-a",
			map[string]string{"Authorization": "Bearer token-a"}, url.Values{"client_secret": {"secret-a"}}, true)
		if !refused(err, status) || got != status || raw != nil {
			t.Fatalf("%d: send returned %d and %q with %v", status, got, raw, err)
		}
		if !hidden(err, "tenant-a", "code-a", "secret-a", "token-a") || !strings.Contains(err.Error(), r.home.URL+" returned a redirect") {
			t.Errorf("%d: unexpected error: %v", status, err)
		}
		hop := r.only(t, strconv.Itoa(status))
		if hop.method != http.MethodPost || hop.header.Get("Authorization") != "Bearer token-a" || hop.body != "client_secret=secret-a" {
			t.Errorf("%d: unexpected request on home server: %+v", status, hop)
		}
	}
}

// TestConfidentialStaysOnItsAddress verifies that client-secret and certificate requests do not follow redirects.
func TestConfidentialStaysOnItsAddress(t *testing.T) {
	ctx := context.Background()
	file := certified(t)
	for _, c := range []struct {
		name string
		// build constructs the credential for env.
		build func(env environment) (entra, error)
		// proven reports whether the token request form proves the client to the home token endpoint.
		proven func(form url.Values, home string) bool
	}{{
		name:  "client secret",
		build: func(env environment) (entra, error) { return secretPrincipal(env, "adfs", "client-a", "secret-a") },
		proven: func(form url.Values, _ string) bool {
			return form.Get("client_secret") == "secret-a" && form.Get("client_id") == "client-a"
		},
	}, {
		name: "certificate",
		build: func(env environment) (entra, error) {
			return certificatePrincipal(env, "adfs", "client-a", file, "", false)
		},
		proven: func(form url.Values, home string) bool {
			return form.Get("client_assertion_type") == assertionType &&
				idClaims(form.Get("client_assertion"))["aud"] == home+"/adfs/oauth2/token"
		},
	}} {
		for _, status := range redirects {
			r := served(t, status)
			credential, err := c.build(trusting(t, r.home))
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if _, err := credential.token(ctx, tokenScopes); !refused(err, status) || !hidden(err, "/adfs", "secret-a", "client_assertion") {
				t.Errorf("%s %d: unexpected error: %v", c.name, status, err)
			}
			asked := r.taken(t, c.name)
			if len(asked) != 2 || asked[0].method != http.MethodGet || asked[0].path != "/adfs/.well-known/openid-configuration" ||
				asked[1].method != http.MethodPost || asked[1].path != "/adfs/oauth2/token" {
				t.Fatalf("%s %d: unexpected requests on home server: %+v", c.name, status, asked)
			}
			if form, err := url.ParseQuery(asked[1].body); err != nil || !c.proven(form, r.home.URL) {
				t.Errorf("%s %d: unexpected token request body: %q", c.name, status, asked[1].body)
			}
		}
	}
}

// TestConfidentialAnswersNeverShowTheToken verifies that confidential error messages omit unreadable token bodies and secrets.
func TestConfidentialAnswersNeverShowTheToken(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"a token answer that starts with a byte order mark", http.StatusOK, byteOrderMark + `{"access_token":"` + secretToken +
			`","expires_in":3600}`, "Microsoft Entra ID rejected the sign-in: Response is not a JSON object and is omitted."},
		{"a token answer cut short", http.StatusOK, `{"access_token":"` + secretToken, "Response is not a JSON object and is omitted."},
		{"a token answer with bytes after it", http.StatusOK, `{"access_token":"` + secretToken + `","expires_in":3600} {}`,
			"Response is not a JSON object and is omitted."},
		{"a token in a list", http.StatusOK, `[{"access_token":"` + secretToken + `","expires_in":3600}]`,
			"Response is not a JSON object and is omitted."},
		{"a token that is not text", http.StatusOK, `{"access_token":["` + secretToken + `"],"expires_in":3600}`,
			"Microsoft Entra ID rejected the sign-in: no reason given."},
		{"a refusal", http.StatusUnauthorized, `{"error":"invalid_client","error_description":"AADSTS7000215: Invalid client secret."}`,
			"Microsoft Entra ID rejected the sign-in: AADSTS7000215: Invalid client secret."},
		{"a refusal that is not JSON", http.StatusBadRequest, "The request was refused", "rejected the sign-in: The request was refused"},
	} {
		l := &listener{}
		var server *httptest.Server
		server = httptest.NewUnstartedServer(l.handler(func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if req.Method == http.MethodGet && req.URL.Path == "/adfs/.well-known/openid-configuration" {
				json.NewEncoder(w).Encode(map[string]string{"token_endpoint": server.URL + "/adfs/oauth2/token"})
				return
			}
			w.WriteHeader(c.status)
			io.WriteString(w, c.body)
		}))
		server.StartTLS()
		t.Cleanup(server.Close)
		app, err := newConfidential(trusting(t, server), "adfs", "client-a", func(context.Context, string) (url.Values, error) {
			return url.Values{"client_secret": {"secret-a"}}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = app.token(context.Background(), tokenScopes)
		if err == nil || leaks(err) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: unexpected error: %v", c.name, err)
		}
		if asked := l.taken(); len(asked) != 2 || asked[1].method != http.MethodPost || asked[1].path != "/adfs/oauth2/token" {
			t.Errorf("%s: unexpected requests on server: %+v", c.name, asked)
		}
	}
}

// TestDiscoveryStaysOnItsAddress verifies that a redirected OpenID discovery request stops before calling the token proof callback.
func TestDiscoveryStaysOnItsAddress(t *testing.T) {
	for _, status := range redirects {
		r := newRig(t, status, true)
		asked := false
		app, err := newConfidential(trusting(t, r.home), "adfs", "client-a", func(context.Context, string) (url.Values, error) {
			asked = true
			return url.Values{"client_secret": {"secret-a"}}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := app.token(context.Background(), tokenScopes); !refused(err, status) || !hidden(err, "/adfs") {
			t.Errorf("%d: unexpected error: %v", status, err)
		}
		if hop := r.only(t, "discovery"); asked || hop.method != http.MethodGet || hop.path != "/adfs/.well-known/openid-configuration" {
			t.Errorf("%d: unexpected request on home server: %+v (proof called: %t)", status, hop, asked)
		}
	}
}
