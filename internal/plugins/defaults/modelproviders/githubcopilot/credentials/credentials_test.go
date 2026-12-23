package credentials

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	githubcopilotconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

func copilotFixture(t *testing.T, githubToken string) (*source, credentials.Account, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Set("providers.copilot.accounts.main."+providerconfig.APIKeyField, githubToken); err != nil {
		t.Fatal(err)
	}
	s := &source{
		config:   cfg,
		tokens:   map[string]exchanged{},
		failures: map[string]time.Time{},
		lastErr:  map[string]string{},
		locks:    map[string]*sync.Mutex{},
		warned:   map[string]bool{},
	}
	account := credentials.Account{
		Name:     "main",
		Provider: provider.Instance{ID: "copilot", Spec: provider.Spec{Name: githubcopilotconfig.CopilotName}},
		Fields:   cfg.View("providers.copilot.accounts.main"),
	}
	return s, account, s.id(account, githubToken)
}

func startExchangeProxy(t *testing.T, replyToken string) *atomic.Int32 {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "api.github.com"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"api.github.com"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/copilot_internal/v2/token" {
			http.NotFound(w, r)
			return
		}
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"token":%q,"expires_at":%d}`, replyToken, time.Now().Add(30*time.Minute).Unix())
	}))
	backend.TLS = &tls.Config{Certificates: []tls.Certificate{tlsCert}}
	backend.Config.SetKeepAlivesEnabled(false)
	backend.StartTLS()

	var mu sync.Mutex
	var openConns []net.Conn
	track := func(c net.Conn) {
		mu.Lock()
		openConns = append(openConns, c)
		mu.Unlock()
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT required", http.StatusMethodNotAllowed)
			return
		}
		up, err := net.DialTimeout("tcp", backend.Listener.Addr().String(), 5*time.Second)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			up.Close()
			http.Error(w, "hijacking not supported", http.StatusInternalServerError)
			return
		}
		clientConn, _, err := hj.Hijack()
		if err != nil {
			up.Close()
			return
		}
		track(up)
		track(clientConn)
		_, _ = io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n")
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = io.Copy(up, clientConn)
			if tc, ok := up.(*net.TCPConn); ok {
				_ = tc.CloseWrite()
			}
		}()
		go func() {
			defer wg.Done()
			_, _ = io.Copy(clientConn, up)
			if tc, ok := clientConn.(*net.TCPConn); ok {
				_ = tc.CloseWrite()
			}
		}()
		wg.Wait()
		up.Close()
		clientConn.Close()
	}))
	t.Cleanup(func() {
		mu.Lock()
		for _, c := range openConns {
			c.Close()
		}
		mu.Unlock()
		proxy.Close()
		backend.Close()
	})

	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("https_proxy", proxy.URL)
	t.Setenv("ALL_PROXY", "")
	t.Setenv("all_proxy", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("SSL_CERT_FILE", caFile)
	return &calls
}

func TestRenewOfAFreshTokenExchangesAgain(t *testing.T) {
	calls := startExchangeProxy(t, "new")
	s, account, key := copilotFixture(t, "ghu_synthetic-a")
	seed := exchanged{Token: "old", Expires: float64(time.Now().Add(20 * time.Minute).Unix())}
	s.tokens[key] = seed
	s.save(key, seed)

	ok, err := s.Renew(t.Context(), account)
	if !ok || err != nil {
		t.Fatalf("Renew() = (%v, %v), want (true, nil)", ok, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("exchange calls = %d, want 1", calls.Load())
	}
	got, cached := s.cached(key)
	if !cached || got.Token != "new" {
		t.Fatalf("cached(key) = (%+v, %v), want token %q", got, cached, "new")
	}
	profile, hash, _ := strings.Cut(key, "/")
	if disk := s.load(profile)[hash]; disk.Token != "new" {
		t.Fatalf("disk token = %q, want %q", disk.Token, "new")
	}
}

func TestRenewDropsTheRefusedTokenWhenTheExchangeFails(t *testing.T) {
	s, account, key := copilotFixture(t, "ghu_synthetic-b")
	seed := exchanged{Token: "old", Expires: float64(time.Now().Add(20 * time.Minute).Unix())}
	s.tokens[key] = seed
	s.save(key, seed)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := s.Renew(ctx, account)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Renew(canceled) error = %v, want context.Canceled", err)
	}
	if _, exists := s.tokens[key]; exists {
		t.Fatalf("refused token remained in memory: %+v", s.tokens[key])
	}
	profile, hash, _ := strings.Cut(key, "/")
	if _, exists := s.load(profile)[hash]; exists {
		t.Fatalf("refused token remained on disk")
	}
}

func TestRenewAdoptsATokenAnotherCallerExchanged(t *testing.T) {
	calls := startExchangeProxy(t, "new")
	s, account, key := copilotFixture(t, "ghu_synthetic-c")
	s.tokens[key] = exchanged{Token: "old", Expires: float64(time.Now().Add(20 * time.Minute).Unix())}
	s.save(key, exchanged{Token: "other", Expires: float64(time.Now().Add(25 * time.Minute).Unix())})

	ok, err := s.Renew(t.Context(), account)
	if !ok || err != nil {
		t.Fatalf("Renew() = (%v, %v), want (true, nil)", ok, err)
	}
	if calls.Load() != 0 {
		t.Fatalf("exchange calls = %d, want 0", calls.Load())
	}
	got, cached := s.cached(key)
	if !cached || got.Token != "other" {
		t.Fatalf("cached(key) = (%+v, %v), want token %q", got, cached, "other")
	}
}

func TestRenewKeepsATokenInsideTheMarginWhenTheExchangeFails(t *testing.T) {
	s, account, key := copilotFixture(t, "ghu_synthetic-d")
	seed := exchanged{Token: "expiring", Expires: float64(time.Now().Add(time.Minute).Unix())}
	s.tokens[key] = seed
	s.save(key, seed)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := s.Renew(ctx, account)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Renew(canceled) error = %v, want context.Canceled", err)
	}
	got, usable := s.usableCached(key)
	if !usable || got.Token != "expiring" {
		t.Fatalf("usableCached(key) = (%+v, %v), want token %q", got, usable, "expiring")
	}
}

func TestUnconfiguredCopilotExchangesCopilotEnvToken(t *testing.T) {
	calls := startExchangeProxy(t, "exchanged-copilot-token")
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(githubcopilotconfig.CopilotTokenEnv, "")
	t.Setenv(githubcopilotconfig.GHTokenEnv, "gho_ignored-gh-token")
	t.Setenv(githubcopilotconfig.GitHubTokenEnv, "")

	cfg := config.New(filepath.Join(dir, "icebath"))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	s := &source{
		config:   cfg,
		tokens:   map[string]exchanged{},
		failures: map[string]time.Time{},
		lastErr:  map[string]string{},
		locks:    map[string]*sync.Mutex{},
		warned:   map[string]bool{},
	}
	account := credentials.Account{
		Provider: provider.Instance{ID: githubcopilotconfig.CopilotName, Spec: provider.Spec{Name: githubcopilotconfig.CopilotName}},
		Fields:   cfg.View("").Bare(),
	}

	// GH_TOKEN stays ignored when Copilot is not configured.
	if _, ok := s.Credential(account); ok {
		t.Fatal("Credential() accepted GH_TOKEN while Copilot was unconfigured")
	}

	// Setting COPILOT_GITHUB_TOKEN opts into token exchange and caches the exchanged token.
	t.Setenv(githubcopilotconfig.CopilotTokenEnv, "gho_explicit-copilot-env")
	cred, ok := s.Credential(account)
	if !ok || cred.Token == nil {
		t.Fatalf("Credential() = (%+v, %v), want usable OAuth token function", cred, ok)
	}
	got, err := cred.Token(t.Context())
	if err != nil {
		t.Fatalf("cred.Token() error = %v", err)
	}
	if got != "exchanged-copilot-token" {
		t.Fatalf("cred.Token() = %q, want %q", got, "exchanged-copilot-token")
	}
	if calls.Load() != 1 {
		t.Fatalf("exchange calls = %d, want 1", calls.Load())
	}
	cached, ok := s.Credential(account)
	if !ok || cached.APIKey != "exchanged-copilot-token" {
		t.Fatalf("cached Credential() = (%+v, %v), want APIKey %q", cached, ok, "exchanged-copilot-token")
	}
}

func TestCopilotProgramAccountUsesACPBinary(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(githubcopilotconfig.CopilotTokenEnv, "gho_ignored-by-program-account")

	cfg := config.New(filepath.Join(dir, "icebath"))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("providers.copilot."+providerconfig.Command, binary); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("providers.copilot.accounts.cli."+providerconfig.Program, githubcopilotconfig.Program); err != nil {
		t.Fatal(err)
	}

	instance := provider.Instance{
		ID:       githubcopilotconfig.CopilotName,
		Spec:     provider.Spec{Name: githubcopilotconfig.CopilotName, ProcessCommand: "copilot"},
		Settings: cfg.View("providers.copilot"),
	}
	account := credentials.Account{
		Name:     "cli",
		Provider: instance,
		Fields:   cfg.View("providers.copilot.accounts.cli"),
	}

	s := &source{
		config:   cfg,
		tokens:   map[string]exchanged{},
		failures: map[string]time.Time{},
		lastErr:  map[string]string{},
		locks:    map[string]*sync.Mutex{},
		warned:   map[string]bool{},
	}
	if _, ok := s.Credential(account); ok {
		t.Fatal("HTTP token source claimed a Copilot CLI program account")
	}

	cred, ok := (acp{}).Credential(account)
	if !ok {
		t.Fatal("acp.Credential() = false, want true when executable exists")
	}
	if !cred.Program || cred.BaseURL != githubcopilotconfig.ACPBaseURL || cred.Auth != provider.AuthOAuth || cred.Source != binary {
		t.Fatalf("acp.Credential() = %+v, want Program=true BaseURL=%q Auth=%q Source=%q",
			cred, githubcopilotconfig.ACPBaseURL, provider.AuthOAuth, binary)
	}

	missing := filepath.Join(dir, "does-not-exist")
	if err := cfg.Set("providers.copilot."+providerconfig.Command, missing); err != nil {
		t.Fatal(err)
	}
	if _, ok := (acp{}).Credential(account); ok {
		t.Fatal("acp.Credential() = true for missing executable, want false")
	}
	why, explained := (acp{}).Why(account)
	if !explained || !strings.Contains(why, missing) {
		t.Fatalf("acp.Why() = (%q, %v), want explanation naming %q", why, explained, missing)
	}
}
