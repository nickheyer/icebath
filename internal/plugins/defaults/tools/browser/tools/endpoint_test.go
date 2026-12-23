package tools

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// TestTheBrowserAddressIsShownAsWritten verifies that ${NAME} references in browser.cdp_url drive expanded endpoints while preserving
// the unexpanded display form in logs and user messages.
func TestTheBrowserAddressIsShownAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(browserconfig.CDPURLEnv, "")
	cfg := config.New(dir)
	browserconfig.Register(cfg, func(*config.Config) []config.Option { return nil })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	b := &Browser{r: &registrant{config: cfg, sessions: newSessions(), supervisors: newSupervisors(), execs: newExecSessions()}}
	cfg.Guard(browserconfig.CDPURL, b.guard())
	t.Setenv("ICEBATH_TEST_CDP", "http://127.0.0.1:9333")
	if err := cfg.Change(browserconfig.CDPURL, "${ICEBATH_TEST_CDP}"); err != nil {
		t.Fatal(err)
	}
	if got := b.Endpoint(cfg); got != "http://127.0.0.1:9333" {
		t.Fatalf("Endpoint = %q, want http://127.0.0.1:9333", got)
	}
	if got := b.Shown(cfg); got != "${ICEBATH_TEST_CDP}" {
		t.Fatalf("Shown = %q, want ${ICEBATH_TEST_CDP}", got)
	}
	if got := cfg.Stored(browserconfig.CDPURL); got != "${ICEBATH_TEST_CDP}" {
		t.Fatalf("Stored = %v, want ${ICEBATH_TEST_CDP}", got)
	}
	// Logs and messages rewrite the expanded endpoint and host back to the configured variable syntax.
	said := b.r.said(cfg, "dial ws://127.0.0.1:9333/devtools/browser/x failed, then asked http://127.0.0.1:9333")
	if said != "dial ws://${ICEBATH_TEST_CDP}/devtools/browser/x failed, then asked ${ICEBATH_TEST_CDP}" {
		t.Fatalf("said = %q", said)
	}
	if said := b.r.said(cfg, "dial ws://127.0.0.1:9555/devtools failed"); said != "dial ws://127.0.0.1:9555/devtools failed" {
		t.Fatalf("unrelated address modified: %q", said)
	}
	// Without a live override, Shown falls back to the configured setting value.
	b.r.live.set(cfg.Profile(), "", "")
	if got := b.Shown(cfg); got != "${ICEBATH_TEST_CDP}" {
		t.Fatalf("Shown = %q, want ${ICEBATH_TEST_CDP}", got)
	}
	// Addresses attached directly via /browser connect are displayed unchanged.
	b.Attach(t.Context(), cfg, "http://127.0.0.1:9444", "http://127.0.0.1:9444")
	if got := b.Shown(cfg); got != "http://127.0.0.1:9444" {
		t.Fatalf("Shown = %q, want http://127.0.0.1:9444", got)
	}
	if said := b.r.said(cfg, "dial ws://127.0.0.1:9444/devtools failed"); said != "dial ws://127.0.0.1:9444/devtools failed" {
		t.Fatalf("direct address modified: %q", said)
	}
}

// none is an empty environment lookup so HTTP requests bypass proxies.
var none = httpx.Env(func(string) string { return "" })

// keyed injects synthetic userinfo and an apiKey query parameter into server+path.
func keyed(server, path string) string {
	return strings.Replace(server, "http://", "http://user-a:pass-a@", 1) + path + "?apiKey=key-secret-a&q=words"
}

// TestWebSocketURLKeepsTheKeyOnItsOrigin verifies that cross-origin redirects drop apiKey, Authorization, and Referer while keeping other params.
func TestWebSocketURLKeepsTheKeyOnItsOrigin(t *testing.T) {
	var mu sync.Mutex
	var heard []*http.Request
	record := func(r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		heard = append(heard, r.Clone(context.Background()))
	}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record(r)
		io.WriteString(w, `{"webSocketDebuggerUrl":"ws://127.0.0.1:9/devtools/browser/abc"}`)
	}))
	t.Cleanup(other.Close)
	home := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record(r)
		http.Redirect(w, r, other.URL+r.URL.Path+"?"+r.URL.RawQuery, http.StatusFound)
	}))
	t.Cleanup(home.Close)
	ws, err := webSocketURL(context.Background(), none, keyed(home.URL, "/json/version"))
	if err != nil || ws != "ws://127.0.0.1:9/devtools/browser/abc" {
		t.Fatalf("webSocketURL = %q, %v", ws, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(heard) != 2 {
		t.Fatalf("request count = %d, want 2", len(heard))
	}
	first, next := heard[0], heard[1]
	if first.URL.Query().Get("apiKey") != "key-secret-a" || first.Header.Get("Authorization") == "" {
		t.Errorf("first request missing credentials: %s %v", first.URL, first.Header)
	}
	if next.URL.Query().Has("apiKey") || next.URL.Query().Get("q") != "words" || next.Header.Get("Authorization") != "" ||
		next.Header.Get("Referer") != "" {
		t.Errorf("redirect leaked credentials or dropped query param: %s %v", next.URL, next.Header)
	}
}

// TestWebSocketURLFailuresShowNoKey verifies that discovery errors include only scheme, host, and port without credentials.
func TestWebSocketURLFailuresShowNoKey(t *testing.T) {
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "refused", http.StatusForbidden)
	}))
	t.Cleanup(refusing.Close)
	closed := httptest.NewServer(http.NotFoundHandler())
	gone := closed.URL
	closed.Close()
	for _, c := range []struct{ address, shown string }{
		{keyed(refusing.URL, "/json/version"), refusing.URL},
		{keyed(gone, "/key-secret-a/json/version"), gone},
		{"http://user-a:pass-a@[::1/json/version?apiKey=key-secret-a", "the browser address"},
	} {
		_, err := webSocketURL(context.Background(), none, c.address)
		if err == nil {
			t.Fatalf("%s: expected discovery error", c.shown)
		}
		said := err.Error()
		for _, secret := range []string{"key-secret-a", "user-a", "pass-a"} {
			if strings.Contains(said, secret) {
				t.Errorf("%s: error leaked secret %s: %s", c.shown, secret, said)
			}
		}
		if !strings.Contains(said, c.shown) {
			t.Errorf("error missing %s: %s", c.shown, said)
		}
	}
}

// TestVersioned verifies that versioned appends /json/version before query parameters and fragments.
func TestVersioned(t *testing.T) {
	for root, want := range map[string]string{
		"http://127.0.0.1:9222":                     "http://127.0.0.1:9222/json/version",
		"http://127.0.0.1:9222/":                    "http://127.0.0.1:9222/json/version",
		"https://cloud.example/session?apiKey=k-1":  "https://cloud.example/session/json/version?apiKey=k-1",
		"https://cloud.example?apiKey=k-1":          "https://cloud.example/json/version?apiKey=k-1",
		"https://cloud.example/?apiKey=k-1#top":     "https://cloud.example/json/version?apiKey=k-1#top",
		"https://cloud.example/json/version?a=1":    "https://cloud.example/json/version?a=1",
		"http://127.0.0.1:9222/JSON/VERSION":        "http://127.0.0.1:9222/JSON/VERSION",
		"https://cloud.example/session#part":        "https://cloud.example/session/json/version#part",
		"https://cloud.example/json/version/?key=k": "https://cloud.example/json/version/json/version?key=k",
	} {
		if got := versioned(root); got != want {
			t.Errorf("versioned(%q) = %q, want %q", root, got, want)
		}
	}
}

// TestDebugReadyNeverFollowsARedirect verifies that debugReady rejects redirecting loopback ports.
func TestDebugReadyNeverFollowsARedirect(t *testing.T) {
	var heard atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		heard.Add(1)
		io.WriteString(w, "{}")
	}))
	t.Cleanup(other.Close)
	home := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(home.Close)
	if debugReady(context.Background(), home.URL, 5*time.Second) || heard.Load() != 0 {
		t.Errorf("redirecting port reported ready (target probes = %d)", heard.Load())
	}
	if !debugReady(context.Background(), other.URL, 5*time.Second) {
		t.Error("answering port reported not ready")
	}
}

// redactingConfig returns a default profile config with ICEBATH_REDACT_SECRETS set to on.
func redactingConfig(t *testing.T, on bool) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(browserconfig.CDPURLEnv, "")
	t.Setenv("ICEBATH_REDACT_SECRETS", strconv.FormatBool(on))
	cfg := config.New(dir)
	browserconfig.Register(cfg, func(*config.Config) []config.Option { return nil })
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if cfg.GetBool(toolsconfig.RedactSecrets) != on {
		t.Fatalf("redaction = %v, want %v", !on, on)
	}
	return cfg
}

// held registers synthetic vault and secret-source values for the profile until the test completes.
func held(t *testing.T, cfg *config.Config, filled, source string) {
	t.Helper()
	profile := cfg.Profile()
	redact.Fill(profile, filled)
	redact.Publish(profile, redact.SourcesOrigin, map[string]string{"CDP_PASSWORD": source}, redact.Least)
	t.Cleanup(func() { redact.Forget(profile) })
}

// TestRedactEndpoint verifies that redactEndpoint masks path tokens, credential query parameters, and userinfo passwords while preserving
// loopback addresses, DevTools target IDs, short path segments, and hostnames regardless of the redaction switch.
func TestRedactEndpoint(t *testing.T) {
	const token = "a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8s9T0u1V2w3X4y5Z6a7B8c9D0e1F2"
	const target = "0a1b2c3d-4e5f-4789-abcd-ef0123456789"
	address := "https://cdp.example.com/" + token
	for _, on := range []bool{true, false} {
		cfg := redactingConfig(t, on)
		for _, text := range []string{
			address + "/json/version",
			"Cannot connect to host " + address + " ssl:default",
			"(" + address + ").",
			"HTTPS://CDP.EXAMPLE.COM/" + token,
			address + "?session=1",
			"wss://cdp.example.com/" + token + "/devtools/browser/" + target,
			"wss://cdp.example.com/devtools/browser/" + token,
			"HTTPSConnectionPool(host='cdp.example.com', port=443): Max retries exceeded with url: /" + token + "/json/version",
		} {
			got := redactEndpoint(cfg, text)
			if strings.Contains(got, token) || !strings.Contains(got, "***") {
				t.Errorf("redaction %v: redactEndpoint(%q) = %q", on, text, got)
			}
			if strings.Contains(text, target) && !strings.Contains(got, target) {
				t.Errorf("redaction %v: redactEndpoint(%q) dropped target ID: %q", on, text, got)
			}
		}
		for _, text := range []string{
			"",
			"http://127.0.0.1:9222",
			"http://127.0.0.1:9222/json/version",
			"ws://localhost:9222/devtools/browser/" + target,
			"ws://127.0.0.1:9222/devtools/page/8F1A2B3C4D5E6F708192A3B4C5D6E7F8",
			"https://cdp.example.com/" + strings.Repeat("a", 31),
			"wss://chrome-1234567890.us-east-1.cdp.example.com/json/version",
			"connect ws://127.0.0.1:9222/x failed: refused",
		} {
			if got := redactEndpoint(cfg, text); got != text {
				t.Errorf("redaction %v: redactEndpoint(%q) = %q, want it unchanged", on, text, got)
			}
		}
		for text, want := range map[string]string{
			address + "/json/version": "https://cdp.example.com/***/json/version",
			"https://cdp.example/json/version?access_token=super-secret-token-123456&q=words": "https://cdp.example/json/version?access_token=***&q=words",
			"wss://cdp.example/devtools/browser/abc?token=super-secret-token-999":             "wss://cdp.example/devtools/browser/abc?token=***",
			"wss://provider.example/session?token=aaa-secret&apikey=bbb-secret":               "wss://provider.example/session?token=***&apikey=***",
			"wss://user:p4ssw0rd@cdp.example/devtools/browser/x":                              "wss://user:***@cdp.example/devtools/browser/x",
			"connect wss://h/x?token=leak-me failed":                                          "connect wss://h/x?token=*** failed",
			"https://cdp.example?apiKey=key-secret-a&Signature=sig-a&page=2#frag":             "https://cdp.example?apiKey=***&Signature=***&page=2#frag",
			"https://cdp.example/x?userToken=penpot-a":                                        "https://cdp.example/x?userToken=***",
			"https://cdp.example/x?code&key=k-1&Key=k-2&sig=":                                 "https://cdp.example/x?code&key=***&Key=***&sig=***",
		} {
			if got := redactEndpoint(cfg, text); got != want {
				t.Errorf("redaction %v: redactEndpoint(%q) = %q, want %q", on, text, got, want)
			}
		}
	}
}

// TestRedactEndpointMasksHeldValues verifies that redactEndpoint masks held vault and source values regardless of the redaction toggle.
func TestRedactEndpointMasksHeldValues(t *testing.T) {
	for _, on := range []bool{true, false} {
		cfg := redactingConfig(t, on)
		held(t, cfg, "vault-pass-a1", "source-pass-b2")
		got := redactEndpoint(cfg, "wss://cdp.example/s/vault-pass-a1/devtools/browser/x?region=source-pass-b2&q=1")
		if strings.Contains(got, "vault-pass-a1") || strings.Contains(got, "source-pass-b2") {
			t.Errorf("redaction %v: leaked held value: %q", on, got)
		}
		if !strings.HasPrefix(got, "wss://cdp.example/s/") || !strings.HasSuffix(got, "/devtools/browser/x?region="+redact.SourceMark+"&q=1") {
			t.Errorf("redaction %v: surrounding address altered: %q", on, got)
		}
	}
}

// TestRedactEndpointFollowsTheSwitch verifies that credential patterns and assignments follow the redaction toggle while URL tokens are always masked.
func TestRedactEndpointFollowsTheSwitch(t *testing.T) {
	const vendor = "ghp_a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5p6q7r8"
	endpoint := "wss://user-a:pass-secret-a@cloud.example/" + pathToken + "/devtools/browser/x?token=key-secret-a"
	text := "connect " + endpoint + " failed: " + vendor + " API_TOKEN=abc123longvalue"
	masked := "wss://user-a:***@cloud.example/***/devtools/browser/x?token=***"
	if got, want := redactEndpoint(redactingConfig(t, false), text), "connect "+masked+" failed: "+vendor+" API_TOKEN=abc123longvalue"; got != want {
		t.Errorf("redaction off: redactEndpoint = %q, want %q", got, want)
	}
	got := redactEndpoint(redactingConfig(t, true), text)
	for _, secret := range append(slices.Clone(endpointSecrets), vendor, "abc123longvalue") {
		if strings.Contains(got, secret) {
			t.Errorf("redaction on: redactEndpoint leaked %s: %q", secret, got)
		}
	}
	if !strings.HasPrefix(got, "connect "+masked+" failed: ") || !strings.HasSuffix(got, " API_TOKEN=***") {
		t.Errorf("redaction on: redactEndpoint = %q", got)
	}
}

// TestRedactEndpointEndsAnAddressAtPythonWhitespace verifies URL termination at Python Unicode whitespace characters while treating soft
// hyphens as non-whitespace.
func TestRedactEndpointEndsAnAddressAtPythonWhitespace(t *testing.T) {
	long, other := strings.Repeat("a", 20), strings.Repeat("b", 20)
	// Whitespace code points and soft hyphen.
	nbsp, nel, emSpace := string(rune(0xa0)), string(rune(0x85)), string(rune(0x2003))
	lineSep, ideographic, softHyphen := string(rune(0x2028)), string(rune(0x3000)), string(rune(0xad))
	first := "https://a.example/x?q=1"
	cases := map[string]string{
		first + nbsp + "https://b.example/y?token=blank-secret-a":             first + nbsp + "https://b.example/y?token=***",
		first + "\v" + "https://b.example/y?token=blank-secret-a":             first + "\v" + "https://b.example/y?token=***",
		first + "\x1f" + "wss://b.example/y?apikey=blank-secret-a":            first + "\x1f" + "wss://b.example/y?apikey=***",
		first + "#top" + lineSep + "https://b.example/y?token=blank-secret-a": first + "#top" + lineSep + "https://b.example/y?token=***",
		first + ideographic + "ftp://b.example/y?key=blank-secret-a":          first + ideographic + "ftp://b.example/y?key=***",
		"https://a.example/" + long + nbsp + other + "/" + long + emSpace + other: "https://a.example/" + long + nbsp + other + "/" + long +
			emSpace + other,
		"https://a.example/" + long + nel + other + long: "https://a.example/" + long + nel + other + long,
		"https://a.example/" + long + softHyphen + other: "https://a.example/***",
	}
	for _, on := range []bool{true, false} {
		cfg := redactingConfig(t, on)
		for text, want := range cases {
			if got := redactEndpoint(cfg, text); got != want {
				t.Errorf("redaction %v: redactEndpoint(%q) = %q, want %q", on, text, got, want)
			}
		}
	}
}

// TestResolveCDPLogsShowNoKey verifies that resolveCDP redacts secrets in all discovery log messages while preserving hostnames.
func TestResolveCDPLogsShowNoKey(t *testing.T) {
	cfg := browserConfig(t)
	r := &registrant{config: cfg, sessions: newSessions(), supervisors: newSupervisors(), execs: newExecSessions()}
	logged := captureLog(t)
	socket := "ws://user-a:pass-secret-a@127.0.0.1:9/devtools/browser/" + pathToken + "?token=key-secret-a"
	answering := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"webSocketDebuggerUrl":"`+socket+`"}`)
	}))
	t.Cleanup(answering.Close)
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "{}") }))
	t.Cleanup(silent.Close)
	closed := httptest.NewServer(http.NotFoundHandler())
	gone := closed.URL
	closed.Close()
	keyedRoot := func(server string) string { return server + "/" + pathToken + "?token=key-secret-a" }
	if got := resolveCDP(context.Background(), none, keyedRoot(answering.URL), r.sayer(cfg)); got != socket {
		t.Fatalf("resolveCDP = %q, want %q", got, socket)
	}
	for _, server := range []string{silent.URL, gone} {
		if got := resolveCDP(context.Background(), none, keyedRoot(server), r.sayer(cfg)); got != keyedRoot(server) {
			t.Fatalf("resolveCDP(%s) = %q, want raw fallback", server, got)
		}
	}
	text := logged.String()
	for _, secret := range endpointSecrets {
		if strings.Contains(text, secret) {
			t.Errorf("log leaked secret %s: %s", secret, text)
		}
	}
	for _, line := range []string{
		"browser: CDP endpoint resolved",
		strings.TrimPrefix(answering.URL, "http://") + "/***?token=***",
		"ws://user-a:***@127.0.0.1:9/devtools/browser/***?token=***",
		"browser: CDP discovery did not return a webSocketDebuggerUrl, using raw endpoint",
		strings.TrimPrefix(silent.URL, "http://") + "/***/json/version?token=***",
		"browser: CDP discovery failed, using raw endpoint",
		strings.TrimPrefix(gone, "http://") + "/***/json/version?token=***",
	} {
		if !strings.Contains(text, line) {
			t.Errorf("log missing %q: %s", line, text)
		}
	}
}
