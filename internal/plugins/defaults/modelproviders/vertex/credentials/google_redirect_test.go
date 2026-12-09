package credentials

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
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
)

// heard is one request that a loopback test server took: the method, the path, the headers, the body, and whether the client showed a
// certificate
type heard struct {
	method, path string
	header       http.Header
	body         string
	certified    bool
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
		l.heard = append(l.heard, heard{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), body: string(body),
			certified: r.TLS != nil && len(r.TLS.PeerCertificates) > 0})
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

// newRig starts a rig with the redirect status. start starts the home server, and a nil start serves plain HTTP
func newRig(t *testing.T, status int, start func(s *httptest.Server)) *rig {
	t.Helper()
	r := &rig{}
	r.other = httptest.NewServer(r.far.handler(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Metadata-Flavor", "Google")
		io.WriteString(w, `{"access_token":"token-b","expires_in":3600,"accessToken":"token-b","expireTime":"2030-01-01T00:00:00Z"}`)
	}))
	t.Cleanup(r.other.Close)
	r.home = httptest.NewUnstartedServer(r.near.handler(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Location", r.other.URL+req.URL.RequestURI())
		w.WriteHeader(status)
	}))
	if start == nil {
		r.home.Start()
	} else {
		start(r.home)
	}
	t.Cleanup(r.home.Close)
	return r
}

// only returns the one request that the home server took, and fails the test when the other server took any request
func (r *rig) only(t *testing.T, name string) heard {
	t.Helper()
	if leaked := r.far.taken(); len(leaked) != 0 {
		t.Errorf("%s: the server on the other origin took %+v", name, leaked)
	}
	asked := r.near.taken()
	if len(asked) != 1 {
		t.Fatalf("%s: the first server took %d requests", name, len(asked))
	}
	return asked[0]
}

// profileEnv returns an environment that has only the values
func profileEnv(values map[string]string) environment {
	return environment{lookup: func(name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	}, all: func() map[string]string { return values }}
}

// ecKey returns a new P-256 key as PEM text
func ecKey(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}))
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

// certificatePEM returns the server certificate as PEM text
func certificatePEM(s *httptest.Server) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}))
}

// redirects lists the statuses that each case meets: one that sends the body again and one that turns the request into a GET
var redirects = []int{http.StatusTemporaryRedirect, http.StatusFound}

// refused reports whether the error says that the address answered with the redirect status
func refused(err error, status int) bool {
	return err != nil && strings.Contains(err.Error(), "answered with a redirect, HTTP "+strconv.Itoa(status)+".")
}

// TestClientRefusesRedirects checks that the environment client sends the credential to the first address and answers every redirect
// status with the redirect itself, so the server on the other origin never gets a request
func TestClientRefusesRedirects(t *testing.T) {
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect} {
		r := newRig(t, status, nil)
		req, err := http.NewRequest(http.MethodPost, r.home.URL+"/token", strings.NewReader("client_secret=secret-a"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer token-a")
		resp, err := profileEnv(nil).client(10 * time.Second).Do(req)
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

// TestTokenRequestsStayOnTheirAddress checks every request in this file that carries a credential or asks for a token: the first
// address gets the credential, a redirect ends the request with an error that gives the status, and the other origin never gets a
// request
func TestTokenRequestsStayOnTheirAddress(t *testing.T) {
	ctx := context.Background()
	key := ecKey(t)
	for _, c := range []struct {
		name string
		// call sends the request to the home address through the client in the environment
		call func(e environment, home string) error
		// kept reports whether the first address got the credential
		kept func(hop heard) bool
	}{{
		name: "service account",
		call: func(e environment, home string) error {
			g, err := serviceAccount(e, map[string]any{"client_email": "sa-a@project-a.example.test", "token_uri": home + "/token",
				"private_key": key, "private_key_id": "key-a"}, []string{cloudPlatform})
			if err != nil {
				return err
			}
			_, _, err = g.mint(ctx)
			return err
		},
		kept: func(hop heard) bool { return strings.Contains(hop.body, "assertion=") },
	}, {
		name: "authorized user",
		call: func(e environment, home string) error {
			g, err := authorizedUser(e, map[string]any{"refresh_token": "refresh-a", "client_id": "client-a", "client_secret": "secret-a",
				"token_uri": home + "/token"}, nil)
			if err != nil {
				return err
			}
			_, _, err = g.mint(ctx)
			return err
		},
		kept: func(hop heard) bool {
			return strings.Contains(hop.body, "refresh_token=refresh-a") && strings.Contains(hop.body, "client_secret=secret-a")
		},
	}, {
		name: "impersonation",
		call: func(e environment, home string) error {
			_, _, err := impersonated(e, &google{token: "source-a"}, "sa-a@project-a.example.test", nil, []string{cloudPlatform}, time.Hour,
				home+"/v1/projects/-/serviceAccounts/sa-a:generateAccessToken").mint(ctx)
			return err
		},
		kept: func(hop heard) bool { return hop.header.Get("Authorization") == "Bearer source-a" },
	}, {
		name: "token exchange",
		call: func(e environment, home string) error {
			_, err := stsPost(ctx, e, home+"/v1/token", url.Values{"subject_token": {"subject-a"}}, "client-a", "secret-a", nil)
			return err
		},
		kept: func(hop heard) bool {
			id, secret, ok := (&http.Request{Header: hop.header}).BasicAuth()
			return ok && id == "client-a" && secret == "secret-a" && strings.Contains(hop.body, "subject_token=subject-a")
		},
	}, {
		name: "workforce user",
		call: func(e environment, home string) error {
			g, err := externalUser(e, map[string]any{"refresh_token": "refresh-a", "token_url": home + "/token", "client_id": "client-a",
				"client_secret": "secret-a"}, nil)
			if err != nil {
				return err
			}
			_, _, err = g.mint(ctx)
			return err
		},
		kept: func(hop heard) bool { return strings.Contains(hop.body, "refresh_token=refresh-a") },
	}, {
		name: "identity pool address",
		call: func(e environment, home string) error {
			subject, _, err := poolSubject(e, map[string]any{"url": home + "/subject", "headers": map[string]any{"Metadata": "True"}})
			if err != nil {
				return err
			}
			_, err = subject(ctx)
			return err
		},
		kept: func(hop heard) bool { return hop.header.Get("Metadata") == "True" },
	}, {
		name: "metadata server",
		call: func(_ environment, home string) error {
			e := profileEnv(map[string]string{"GCE_METADATA_HOST": strings.TrimPrefix(home, "http://")})
			_, err := metadata(ctx, e, "instance/service-accounts/default/token", nil)
			return err
		},
		kept: func(hop heard) bool { return hop.header.Get("Metadata-Flavor") == "Google" },
	}, {
		name: "AWS metadata",
		call: func(e environment, home string) error {
			req, err := http.NewRequest(http.MethodPut, home+"/latest/api/token", nil)
			if err != nil {
				return err
			}
			req.Header.Set("X-aws-ec2-metadata-token", "session-a")
			if body, status := do(e, req); status == 0 {
				return errors.New(body)
			}
			return nil
		},
		kept: func(hop heard) bool { return hop.header.Get("X-aws-ec2-metadata-token") == "session-a" },
	}} {
		for _, status := range redirects {
			r := newRig(t, status, nil)
			if err := c.call(profileEnv(nil), r.home.URL); !refused(err, status) {
				t.Errorf("%s %d: the request ended with %v", c.name, status, err)
			}
			if hop := r.only(t, c.name); !c.kept(hop) {
				t.Errorf("%s %d: the first server took %+v", c.name, status, hop)
			}
		}
	}
}

// TestComputeEngineProbeStaysOnItsAddress checks that the Compute Engine probe sends the metadata flavor header to the metadata address
// and reads a redirect as a machine that is not on Compute Engine
func TestComputeEngineProbeStaysOnItsAddress(t *testing.T) {
	for _, status := range redirects {
		r := newRig(t, status, nil)
		e := profileEnv(map[string]string{"GCE_METADATA_IP": strings.TrimPrefix(r.home.URL, "http://")})
		if onGCE(context.Background(), e) {
			t.Errorf("%d: the probe read the redirect as Compute Engine", status)
		}
		if hop := r.only(t, strconv.Itoa(status)); hop.header.Get("Metadata-Flavor") != "Google" {
			t.Errorf("%d: the metadata address took %+v", status, hop)
		}
	}
}

// TestCustomTransportsRefuseRedirects checks the two clients with a custom transport: the GDCH exchange that trusts the
// authority in ca_cert_path, and the mTLS token exchange that presents a workload certificate
func TestCustomTransportsRefuseRedirects(t *testing.T) {
	ctx := context.Background()
	for _, status := range redirects {
		r := newRig(t, status, func(s *httptest.Server) { s.StartTLS() })
		authority := written(t, "ca.pem", certificatePEM(r.home))
		g, err := gdch(profileEnv(nil), map[string]any{"format_version": "1", "project": "project-a", "private_key_id": "key-a",
			"private_key": ecKey(t), "name": "sa-a", "token_uri": r.home.URL + "/token", "ca_cert_path": authority})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := g.mint(ctx); !refused(err, status) {
			t.Errorf("GDCH %d: the exchange ended with %v", status, err)
		}
		if hop := r.only(t, "GDCH"); !strings.Contains(hop.body, `"subject_token"`) {
			t.Errorf("GDCH %d: the first server took %+v", status, hop)
		}
	}
	for _, status := range redirects {
		r := newRig(t, status, func(s *httptest.Server) {
			s.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
			s.StartTLS()
		})
		e := profileEnv(map[string]string{"SSL_CERT_FILE": written(t, "roots.pem", certificatePEM(r.home))})
		certificate, key := workload(t)
		config, err := json.Marshal(map[string]any{"cert_configs": map[string]any{"workload": map[string]string{"cert_path": certificate,
			"key_path": key}}})
		if err != nil {
			t.Fatal(err)
		}
		location := written(t, "certificate_config.json", string(config))
		_, client, err := certificateSubject(e, map[string]any{"certificate_config_location": location})
		if err != nil {
			t.Fatal(err)
		}
		_, err = stsPost(ctx, e, r.home.URL+"/v1/token", url.Values{"subject_token": {"subject-a"}}, "", "", client)
		if !refused(err, status) {
			t.Errorf("mTLS %d: the exchange ended with %v", status, err)
		}
		if hop := r.only(t, "mTLS"); !hop.certified || !strings.Contains(hop.body, "subject_token=subject-a") {
			t.Errorf("mTLS %d: the first server took %+v", status, hop)
		}
	}
}

// workload writes a self-signed workload certificate and its key to files and returns their paths
func workload(t *testing.T) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return written(t, "workload.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))),
		written(t, "workload.key", string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: private})))
}
