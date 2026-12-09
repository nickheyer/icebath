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

// trusting returns an environment that trusts the TLS test server's certificate and sets AZURE_AUTHORITY_HOST to the server address
func trusting(t *testing.T, server *httptest.Server) environment {
	t.Helper()
	roots := written(t, "roots.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})))
	return envOf(map[string]string{"AZURE_AUTHORITY_HOST": server.URL, "SSL_CERT_FILE": roots})
}

// hidden reports whether the error text shows none of the words
func hidden(err error, words ...string) bool {
	for _, word := range words {
		if strings.Contains(err.Error(), word) {
			return false
		}
	}
	return true
}

// certified writes a PEM file with a new RSA key and a certificate for that key, and returns the file path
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

// served starts a rig with a TLS home server that answers the OpenID configuration for the adfs tenant with its own token endpoint, and
// answers every other request with a redirect to the same path on the other origin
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

// TestSendRefusesRedirects checks that send gives the request, its headers and its form only to the first address, ends every redirect
// status with the error from redirected after one request, and keeps the address path and query out of the error text
func TestSendRefusesRedirects(t *testing.T) {
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect} {
		r := newRig(t, status, false)
		got, raw, err := send(context.Background(), envOf(nil), http.MethodPost, r.home.URL+"/tenant-a/oauth2/v2.0/token?code=code-a",
			map[string]string{"Authorization": "Bearer token-a"}, url.Values{"client_secret": {"secret-a"}}, true)
		if !refused(err, status) || got != status || raw != nil {
			t.Fatalf("%d: send answered %d and %q with %v", status, got, raw, err)
		}
		if !hidden(err, "tenant-a", "code-a", "secret-a", "token-a") || !strings.Contains(err.Error(), r.home.URL+" answered") {
			t.Errorf("%d: the error says %v", status, err)
		}
		hop := r.only(t, strconv.Itoa(status))
		if hop.method != http.MethodPost || hop.header.Get("Authorization") != "Bearer token-a" || hop.body != "client_secret=secret-a" {
			t.Errorf("%d: the first server took %+v", status, hop)
		}
	}
}

// TestConfidentialStaysOnItsAddress checks the client secret and the certificate sign-ins: the OpenID configuration read and the token
// request reach the first address, the token request carries the secret or an assertion signed for that address, a redirected token
// request ends the sign-in with the redirect error, and the server on the other origin never gets a request
func TestConfidentialStaysOnItsAddress(t *testing.T) {
	ctx := context.Background()
	file := certified(t)
	for _, c := range []struct {
		name string
		// build returns the sign-in with the environment
		build func(env environment) (entra, error)
		// proven reports whether the token request form proves the client to the token endpoint at home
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
				t.Errorf("%s %d: the sign-in ended with %v", c.name, status, err)
			}
			asked := r.taken(t, c.name)
			if len(asked) != 2 || asked[0].method != http.MethodGet || asked[0].path != "/adfs/.well-known/openid-configuration" ||
				asked[1].method != http.MethodPost || asked[1].path != "/adfs/oauth2/token" {
				t.Fatalf("%s %d: the first server took %+v", c.name, status, asked)
			}
			if form, err := url.ParseQuery(asked[1].body); err != nil || !c.proven(form, r.home.URL) {
				t.Errorf("%s %d: the token request sent %q", c.name, status, asked[1].body)
			}
		}
	}
}

// TestConfidentialAnswersNeverShowTheToken checks the error text of the client credentials token request for an answer without a usable
// token: a body that is not a JSON object shows only with an error status, so a token answer that can't be decoded never reaches the
// text, and a refusal gives the reason it states
func TestConfidentialAnswersNeverShowTheToken(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"a token answer that starts with a byte order mark", http.StatusOK, byteOrderMark + `{"access_token":"` + secretToken +
			`","expires_in":3600}`, "Microsoft Entra ID refused the sign-in: The answer is not a JSON object, so it is not shown."},
		{"a token answer cut short", http.StatusOK, `{"access_token":"` + secretToken, "The answer is not a JSON object, so it is not shown."},
		{"a token answer with bytes after it", http.StatusOK, `{"access_token":"` + secretToken + `","expires_in":3600} {}`,
			"The answer is not a JSON object, so it is not shown."},
		{"a token in a list", http.StatusOK, `[{"access_token":"` + secretToken + `","expires_in":3600}]`,
			"The answer is not a JSON object, so it is not shown."},
		{"a token that is not text", http.StatusOK, `{"access_token":["` + secretToken + `"],"expires_in":3600}`,
			"Microsoft Entra ID refused the sign-in: no reason given."},
		{"a refusal", http.StatusUnauthorized, `{"error":"invalid_client","error_description":"AADSTS7000215: Invalid client secret."}`,
			"Microsoft Entra ID refused the sign-in: AADSTS7000215: Invalid client secret."},
		{"a refusal that is not JSON", http.StatusBadRequest, "The request was refused", "refused the sign-in: The request was refused"},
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
			t.Errorf("%s: the sign-in ended with %v", c.name, err)
		}
		if asked := l.taken(); len(asked) != 2 || asked[1].method != http.MethodPost || asked[1].path != "/adfs/oauth2/token" {
			t.Errorf("%s: the server took %+v", c.name, asked)
		}
	}
}

// TestDiscoveryStaysOnItsAddress checks that a redirected OpenID configuration read ends the sign-in after one request to the first
// address, before any token request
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
			t.Errorf("%d: the sign-in ended with %v", status, err)
		}
		if hop := r.only(t, "discovery"); asked || hop.method != http.MethodGet || hop.path != "/adfs/.well-known/openid-configuration" {
			t.Errorf("%d: the first server took %+v, and the proof was asked for: %t", status, hop, asked)
		}
	}
}
