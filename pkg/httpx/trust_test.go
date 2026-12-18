package httpx

import (
	"crypto/tls"
	"encoding/pem"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// lookup returns an Env backed by values.
func lookup(values map[string]string) Env {
	return func(name string) string { return values[name] }
}

// reach performs a GET request to server using config and returns any error.
func reach(t *testing.T, config *tls.Config, server *httptest.Server) error {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: config}, Timeout: 10 * time.Second}
	defer client.CloseIdleConnections()
	response, err := client.Get(server.URL)
	if err != nil {
		return err
	}
	response.Body.Close()
	return nil
}

// authority writes server's certificate to a PEM file in a temporary directory and returns the directory and file path.
func authority(t *testing.T, server *httptest.Server) (string, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, path
}

// TestTrustAddsTheCAFile verifies that Trust.CA (including "~" expansion) enables trusting a server's CA certificate.
func TestTrustAddsTheCAFile(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	dir, path := authority(t, server)
	env := lookup(map[string]string{"HOME": dir})

	config, err := Trust{CA: path}.Config(env)
	if err != nil {
		t.Fatalf("Config() unexpected error: %v", err)
	}
	if config.MinVersion != tls.VersionTLS12 || config.InsecureSkipVerify || config.RootCAs == nil {
		t.Fatalf("unexpected TLS config: %+v", config)
	}
	if err := reach(t, config, server); err != nil {
		t.Errorf("request with CA file failed: %v", err)
	}

	config, err = Trust{CA: "~" + string(filepath.Separator) + "ca.pem"}.Config(env)
	if err != nil {
		t.Fatalf("Config() with ~ path failed: %v", err)
	}
	if err := reach(t, config, server); err != nil {
		t.Errorf("request with ~ CA file failed: %v", err)
	}

	config, err = Trust{}.Config(env)
	if err != nil || config.RootCAs != nil {
		t.Fatalf("empty Trust returned RootCAs=%v, err=%v", config.RootCAs, err)
	}
	if err := reach(t, config, server); err == nil {
		t.Error("expected untrusted server request to fail without CA file")
	}
}

// TestTrustLeavesOutACAFileItCantUse verifies fallback to environment Roots and Shown redaction when Trust.CA is missing or empty.
func TestTrustLeavesOutACAFileItCantUse(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.pem")
	env := lookup(nil)

	config, err := Trust{CA: missing, Shown: "${CA_FILE}"}.Config(env)
	if config == nil || config.MinVersion != tls.VersionTLS12 || config.RootCAs != nil || config.InsecureSkipVerify {
		t.Fatalf("missing CA file config = %+v", config)
	}
	if err == nil || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing CA file err = %v, want fs.ErrNotExist", err)
	}
	if text := err.Error(); !strings.Contains(text, "${CA_FILE}") || strings.Contains(text, missing) || !strings.HasSuffix(text, ".") ||
		strings.HasSuffix(text, "..") {
		t.Errorf("missing CA error = %q", text)
	}
	if err := reach(t, config, server); err == nil {
		t.Error("expected untrusted server request to fail with missing CA file")
	}

	empty := filepath.Join(dir, "empty.pem")
	if err := os.WriteFile(empty, []byte("no certificate\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config, err = Trust{CA: empty}.Config(env)
	if config == nil || config.RootCAs != nil {
		t.Fatalf("empty CA file config = %+v", config)
	}
	if err == nil || !strings.Contains(err.Error(), empty) || !strings.Contains(err.Error(), "no certificates") {
		t.Errorf("empty CA file err = %v", err)
	}
}

// TestTrustInsecureChecksNothing verifies that Insecure skips certificate verification and does not read Trust.CA.
func TestTrustInsecureChecksNothing(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	config, err := Trust{CA: filepath.Join(t.TempDir(), "missing.pem"), Insecure: true}.Config(lookup(nil))
	if err != nil {
		t.Fatalf("Insecure Config() returned unexpected error: %v", err)
	}
	if !config.InsecureSkipVerify || config.MinVersion != tls.VersionTLS12 {
		t.Fatalf("unexpected TLS config: %+v", config)
	}
	if err := reach(t, config, server); err != nil {
		t.Errorf("insecure request failed: %v", err)
	}
}

// TestUntrustedHidesTheProxyAndTheAuthorities verifies that Untrusted clears proxy and CA variables while preserving others.
func TestUntrustedHidesTheProxyAndTheAuthorities(t *testing.T) {
	values := map[string]string{"HOME": "/home/user-a", "Https_Proxy": "http://proxy-b.example.test:3128"}
	for _, name := range trusted() {
		values[name] = "http://proxy-a.example.test:3128"
	}
	values["SSL_CERT_FILE"] = filepath.Join(t.TempDir(), "ca.pem")
	values["SSL_CERT_DIR"] = t.TempDir()
	env := lookup(values)
	if !Proxied(env) {
		t.Fatal("expected Proxied(env) to be true")
	}
	untrusted := Untrusted(env)
	for _, name := range []string{"HTTPS_PROXY", "no_proxy", "SSL_CERT_FILE"} {
		if got := untrusted(name); got != "" {
			t.Errorf("%s = %q, want empty", name, got)
		}
	}
	for _, name := range trusted() {
		if got := untrusted(name); got != "" {
			t.Errorf("%s = %q, want empty", name, got)
		}
	}
	if got := untrusted("HOME"); got != "/home/user-a" {
		t.Errorf("HOME = %q, want /home/user-a", got)
	}
	// Mixed-case names match only on Windows.
	want := values["Https_Proxy"]
	if runtime.GOOS == "windows" {
		want = ""
	}
	if got := untrusted("Https_Proxy"); got != want {
		t.Errorf("Https_Proxy = %q, want %q", got, want)
	}
	if Proxied(untrusted) || Roots(untrusted) != nil {
		t.Error("expected Untrusted env to clear proxy and CA roots")
	}
}

// TestUnproxiedHidesTheProxyAndKeepsTheAuthorities verifies that Unproxied clears every proxy variable while CA and other variables
// pass through.
func TestUnproxiedHidesTheProxyAndKeepsTheAuthorities(t *testing.T) {
	values := map[string]string{"HOME": "/home/user-a"}
	for _, name := range unproxied() {
		values[name] = "http://proxy-a.example.test:3128"
	}
	values["SSL_CERT_FILE"] = filepath.Join(t.TempDir(), "ca.pem")
	values["SSL_CERT_DIR"] = t.TempDir()
	direct := Unproxied(lookup(values))
	for _, name := range unproxied() {
		if got := direct(name); got != "" {
			t.Errorf("%s = %q, want empty", name, got)
		}
	}
	if Proxied(direct) {
		t.Error("expected Unproxied env to configure no proxy")
	}
	for _, name := range []string{"HOME", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if got := direct(name); got != values[name] {
			t.Errorf("%s = %q, want %q", name, got, values[name])
		}
	}
}
