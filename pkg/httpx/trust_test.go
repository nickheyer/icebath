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

// lookup is an environment that holds the values given and nothing else
func lookup(values map[string]string) Env {
	return func(name string) string { return values[name] }
}

// reach asks the server for its root through a client with the TLS settings given, and returns what failed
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

// authority writes the certificate of the server to a PEM file in a new folder and returns the folder and the file's path
func authority(t *testing.T, server *httptest.Server) (string, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, path
}

// A provider's CA file adds its authorities to those the environment trusts, so a server it signed is reached, and a ~ in its path stands
// for the environment's HOME. Without the file the same server is refused
func TestTrustAddsTheCAFile(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	dir, path := authority(t, server)
	env := lookup(map[string]string{"HOME": dir})

	config, err := Trust{CA: path}.Config(env)
	if err != nil {
		t.Fatalf("a CA file that holds a certificate is refused: %v", err)
	}
	if config.MinVersion != tls.VersionTLS12 || config.InsecureSkipVerify || config.RootCAs == nil {
		t.Fatalf("the settings are %+v", config)
	}
	if err := reach(t, config, server); err != nil {
		t.Errorf("the server the CA file signed is not reached: %v", err)
	}

	config, err = Trust{CA: "~" + string(filepath.Separator) + "ca.pem"}.Config(env)
	if err != nil {
		t.Fatalf("a CA file under ~ is refused: %v", err)
	}
	if err := reach(t, config, server); err != nil {
		t.Errorf("the server the CA file under ~ signed is not reached: %v", err)
	}

	config, err = Trust{}.Config(env)
	if err != nil || config.RootCAs != nil {
		t.Fatalf("no CA file gives the authorities %v and the error %v", config.RootCAs, err)
	}
	if err := reach(t, config, server); err == nil {
		t.Error("a server no authority signed is reached without its CA file")
	}
}

// A CA file that can't be read, or that holds no certificate, is left out: the settings check the server against the authorities the
// environment trusts, and the error names the file as the setting writes it, never by the value of a variable it names
func TestTrustLeavesOutACAFileItCantUse(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.pem")
	env := lookup(nil)

	config, err := Trust{CA: missing, Shown: "${CA_FILE}"}.Config(env)
	if config == nil || config.MinVersion != tls.VersionTLS12 || config.RootCAs != nil || config.InsecureSkipVerify {
		t.Fatalf("a missing CA file gives the settings %+v", config)
	}
	if err == nil || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a missing CA file gives the error %v", err)
	}
	if text := err.Error(); !strings.Contains(text, "${CA_FILE}") || strings.Contains(text, missing) || !strings.HasSuffix(text, ".") ||
		strings.HasSuffix(text, "..") {
		t.Errorf("a missing CA file is said as %q", text)
	}
	if err := reach(t, config, server); err == nil {
		t.Error("a server no authority signed is reached with a missing CA file")
	}

	empty := filepath.Join(dir, "empty.pem")
	if err := os.WriteFile(empty, []byte("no certificate\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config, err = Trust{CA: empty}.Config(env)
	if config == nil || config.RootCAs != nil {
		t.Fatalf("a CA file with no certificate gives the settings %+v", config)
	}
	if err == nil || !strings.Contains(err.Error(), empty) || !strings.Contains(err.Error(), "no certificates") {
		t.Errorf("a CA file with no certificate gives the error %v", err)
	}
}

// Insecure leaves the server unchecked and reads no CA file, so a missing one is no error
func TestTrustInsecureChecksNothing(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	config, err := Trust{CA: filepath.Join(t.TempDir(), "missing.pem"), Insecure: true}.Config(lookup(nil))
	if err != nil {
		t.Fatalf("an unchecked server reads its CA file: %v", err)
	}
	if !config.InsecureSkipVerify || config.MinVersion != tls.VersionTLS12 {
		t.Fatalf("the settings are %+v", config)
	}
	if err := reach(t, config, server); err != nil {
		t.Errorf("an unchecked server is not reached: %v", err)
	}
}

// Untrusted answers nothing for every variable a client reads its proxy or its certificate authorities from, in any case on Windows, and
// passes every other, so a connection built from it goes direct and trusts the system's authorities
func TestUntrustedHidesTheProxyAndTheAuthorities(t *testing.T) {
	values := map[string]string{"HOME": "/home/user-a", "Https_Proxy": "http://proxy-b.example.test:3128"}
	for _, name := range trusted {
		values[name] = "http://proxy-a.example.test:3128"
	}
	values["SSL_CERT_FILE"] = filepath.Join(t.TempDir(), "ca.pem")
	values["SSL_CERT_DIR"] = t.TempDir()
	env := lookup(values)
	if !Proxied(env) {
		t.Fatal("the environment sets no proxy")
	}
	untrusted := Untrusted(env)
	for _, name := range []string{"HTTPS_PROXY", "no_proxy", "SSL_CERT_FILE"} {
		if got := untrusted(name); got != "" {
			t.Errorf("%s reads %q", name, got)
		}
	}
	for _, name := range trusted {
		if got := untrusted(name); got != "" {
			t.Errorf("%s reads %q", name, got)
		}
	}
	if got := untrusted("HOME"); got != "/home/user-a" {
		t.Errorf("HOME reads %q", got)
	}
	// A name in another case is the same variable on Windows alone
	want := values["Https_Proxy"]
	if runtime.GOOS == "windows" {
		want = ""
	}
	if got := untrusted("Https_Proxy"); got != want {
		t.Errorf("Https_Proxy reads %q; want %q", got, want)
	}
	if Proxied(untrusted) || Roots(untrusted) != nil {
		t.Error("a connection built from the environment still goes through the proxy or trusts its authorities")
	}
}
