package tools

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/images"
	"github.com/lotekrelay/icebath/v2/internal/images/imagestest"
	"github.com/lotekrelay/icebath/v2/internal/web"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
)

// pathToken is a synthetic 40-character cloud browser path key distinct from a DevTools target ID.
const pathToken = "k1e2y3s4e5c6r7e8t9p0a1t2h3t4o5k6e7n8x9y0"

// endpointSecrets lists synthetic credentials used in endpoint redaction tests.
var endpointSecrets = []string{"key-secret-a", "pass-secret-a", pathToken}

// TestExecConnectFailureShowsNoKey verifies that execSession.connect errors redact query keys, path tokens, and passwords while preserving the host.
func TestExecConnectFailureShowsNoKey(t *testing.T) {
	cfg := browserConfig(t)
	r := &registrant{config: cfg, sessions: newSessions(), supervisors: newSupervisors(), execs: newExecSessions()}
	closed := httptest.NewServer(http.NotFoundHandler())
	gone := strings.TrimPrefix(closed.URL, "http://")
	closed.Close()
	for _, c := range []struct{ endpoint, host string }{
		{"wss://user-a:pass-secret-a@[::1/devtools/browser/" + pathToken + "?token=key-secret-a", "[::1"},
		{"wss://user-a:pass-secret-a@cloud.example/" + pathToken + "/devtools/browser/x?apiKey=key-secret-a", "cloud.example"},
		{"ws://" + gone + "/devtools/browser/" + pathToken + "?token=key-secret-a", gone},
	} {
		s := &execSession{}
		err := s.connect(context.Background(), none, c.endpoint, r.sayer(cfg))
		if err == nil {
			s.disconnect()
			t.Fatalf("%s: expected connection error", c.host)
		}
		said := err.Error()
		for _, secret := range endpointSecrets {
			if strings.Contains(said, secret) {
				t.Errorf("%s: error leaked secret %s: %s", c.host, secret, said)
			}
		}
		if !strings.Contains(said, c.host) || !strings.HasPrefix(said, "the browser at ") {
			t.Errorf("error missing host %s or expected prefix: %s", c.host, said)
		}
	}
}

// TestShrinkFileRefusesImagesItCannotRead resizes saved screenshots whose boxes make the AVIF reader panic (an empty pitm box, and a
// 64-bit box size that wraps its offset), a PNG whose header declares 65535x65535 pixels and holds no data, and a 15000x15000 PNG whose
// data a decoder with no pixel bound would allocate in full. Each is refused with its file left as it was, and each PNG as an
// *images.Bomb before the Go heap grows by 64 MiB.
func TestShrinkFileRefusesImagesItCannotRead(t *testing.T) {
	dir := t.TempDir()
	for name, data := range map[string][]byte{
		"empty-pitm.webp":  imagestest.EmptyPitm(),
		"wrapped-box.avif": imagestest.WrappedBox(),
		"oversized.png":    imagestest.PNGHeader(65535, 65535),
		"bomb.png":         imagestest.PNGBomb(15000, 15000),
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		err := shrinkFile(path, 100)
		runtime.ReadMemStats(&after)
		if err == nil {
			t.Errorf("%s: shrinkFile returned no error", name)
		}
		if filepath.Ext(name) == ".png" {
			if !errors.As(err, new(*images.Bomb)) {
				t.Errorf("%s: shrinkFile returned %v, want *images.Bomb", name, err)
			}
			if grown := after.TotalAlloc - before.TotalAlloc; grown > 64<<20 {
				t.Errorf("%s: shrinkFile allocated %d bytes, want under 64 MiB", name, grown)
			}
		}
		if kept, err := os.ReadFile(path); err != nil || !bytes.Equal(kept, data) {
			t.Errorf("%s: shrinkFile changed the file", name)
		}
	}
}

// TestShrinkFileScalesReadableScreenshots verifies that a valid PNG screenshot is scaled so its longest side fits.
func TestShrinkFileScalesReadableScreenshots(t *testing.T) {
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewNRGBA(image.Rect(0, 0, 400, 200))); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "shot.png")
	if err := os.WriteFile(path, encoded.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := shrinkFile(path, 100); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if config, err := png.DecodeConfig(bytes.NewReader(data)); err != nil || config.Width != 100 || config.Height != 50 {
		t.Errorf("shrinkFile wrote %+v, %v, want a 100x50 PNG", config, err)
	}
}

func clearProxyEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(name, "")
	}
}

// TestHTTPGetRefusesDNSRebindingToMetadataOnLocalRoute verifies that local http_get still dials through web.Guarded so DNS rebinding
// to 169.254.169.254 after checkURL is refused at connect time.
func TestHTTPGetRefusesDNSRebindingToMetadataOnLocalRoute(t *testing.T) {
	clearProxyEnv(t)
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	var aQueries atomic.Int32
	go func() {
		buf := make([]byte, 512)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if n < 12 {
				continue
			}
			pos := 12
			for pos < n && buf[pos] != 0 {
				pos += 1 + int(buf[pos])
			}
			if pos+5 > n {
				continue
			}
			qend := pos + 5
			qtype := binary.BigEndian.Uint16(buf[pos+1 : pos+3])
			resp := make([]byte, 0, qend+16)
			resp = append(resp, buf[0], buf[1], 0x81, 0x80, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00)
			resp = append(resp, buf[12:qend]...)
			if qtype == 1 {
				resp[7] = 1
				ip := [4]byte{93, 184, 216, 34}
				if aQueries.Add(1) >= 2 {
					ip = [4]byte{169, 254, 169, 254}
				}
				resp = append(resp, 0xc0, 0x0c, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x04, ip[0], ip[1], ip[2], ip[3])
			}
			_, _ = pc.WriteTo(resp, addr)
		}
	}()

	orig := net.DefaultResolver
	t.Cleanup(func() { net.DefaultResolver = orig })
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "udp4", pc.LocalAddr().String())
		},
	}

	r, cfg := localBrowsing(t)
	webconfig.Register(cfg, func(*config.Config, string) []config.Option { return nil })
	h := &helperRun{ctx: context.Background(), reg: r, cfg: cfg, local: true}
	_, err = h.httpGet("http://rebind.example.test/", nil, 5)
	if err == nil {
		t.Fatal("httpGet succeeded despite DNS rebinding to metadata address")
	}
	if _, blocked := errors.AsType[*web.BlockedError](err); !blocked {
		t.Fatalf("httpGet error = %T (%v), want *web.BlockedError", err, err)
	}
	if aQueries.Load() < 2 {
		t.Fatalf("expected DNS resolution at check and dial time, saw %d A queries", aQueries.Load())
	}
}

// TestHTTPGetEnforcesBrowserPrivateSettingOverWebSetting verifies that a remote browser route refuses private addresses when
// browser.private_urls is off even if web.private_urls is on.
func TestHTTPGetEnforcesBrowserPrivateSettingOverWebSetting(t *testing.T) {
	clearProxyEnv(t)
	r, cfg := localBrowsing(t)
	webconfig.Register(cfg, func(*config.Config, string) []config.Option { return nil })
	if err := cfg.Set(browserconfig.PrivateURLs, false); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(webconfig.PrivateURLs, true); err != nil {
		t.Fatal(err)
	}
	r.live.set(cfg.Profile(), "wss://cloud.example/devtools/browser/x", "")
	h := &helperRun{ctx: context.Background(), reg: r, cfg: cfg, local: false}
	if _, err := h.httpGet("http://10.0.0.1/", nil, 5); err == nil {
		t.Fatal("httpGet(http://10.0.0.1/) succeeded with browser.private_urls=false and web.private_urls=true")
	}
}

// TestHTTPGetUsesBrowserUseProviderFetch verifies that httpGet delegates to the Browser Use provider's Fetch hook when active.
func TestHTTPGetUsesBrowserUseProviderFetch(t *testing.T) {
	r, cfg := localBrowsing(t)
	webconfig.Register(cfg, func(*config.Config, string) []config.Option { return nil })
	var gotURL string
	var gotHeader string
	var gotTimeout time.Duration
	r.browser.Register(browser.Declared{Services: []browser.Provider{{
		Name:      "browser-use",
		Title:     "Browser Use",
		Detect:    1,
		Available: func(*config.Config) bool { return true },
		Fetch: func(_ context.Context, _ *config.Config, target string, hdrs map[string]string, timeout time.Duration) (string, error) {
			gotURL, gotHeader, gotTimeout = target, hdrs["X-Test"], timeout
			return "fetched via cloud", nil
		},
	}}})
	if err := cfg.Set(browserconfig.CloudProvider, "browser-use"); err != nil {
		t.Fatal(err)
	}
	h := &helperRun{ctx: context.Background(), reg: r, cfg: cfg, local: false}
	body, err := h.httpGet("https://93.184.216.34/page", json.RawMessage(`{"X-Test":"ok"}`), 12)
	if err != nil {
		t.Fatalf("httpGet failed: %v", err)
	}
	if body != "fetched via cloud" || gotURL != "https://93.184.216.34/page" || gotHeader != "ok" || gotTimeout != 12*time.Second {
		t.Fatalf("Fetch received (%q, %q, %v) -> %q", gotURL, gotHeader, gotTimeout, body)
	}
}

// TestRedirectBlockedByFetchInterception verifies that Fetch.requestPaused interception blocks both a cloud-route redirect to a
// private address and a local-route redirect to a blocklisted host, returning the recorded refusal from gotoURL.
func TestRedirectBlockedByFetchInterception(t *testing.T) {
	for _, tc := range []struct {
		name      string
		local     bool
		blocklist []string
		redirect  string
		wantSub   string
	}{
		{
			name:     "cloud route blocks redirect to private literal",
			local:    false,
			redirect: "http://10.0.0.5/admin",
			wantSub:  "private or internal",
		},
		{
			name:      "local route blocks redirect to blocklisted host",
			local:     true,
			blocklist: []string{"blocked.example.invalid"},
			redirect:  "https://blocked.example.invalid/secret",
			wantSub:   "Blocked by website policy",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var failedReason atomic.Value
			upgrader := websocket.Upgrader{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				conn, err := upgrader.Upgrade(w, req, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				var navID int64
				var navSession string
				for {
					var cmd struct {
						ID        int64           `json:"id"`
						Method    string          `json:"method"`
						Params    json.RawMessage `json:"params"`
						SessionID string          `json:"sessionId"`
					}
					if conn.ReadJSON(&cmd) != nil {
						return
					}
					switch cmd.Method {
					case "Fetch.enable":
						_ = conn.WriteJSON(map[string]any{"id": cmd.ID, "result": map[string]any{}})
					case "Page.navigate":
						navID, navSession = cmd.ID, cmd.SessionID
						_ = conn.WriteJSON(map[string]any{
							"method":    "Fetch.requestPaused",
							"sessionId": cmd.SessionID,
							"params": map[string]any{
								"requestId":    "req-redirect-1",
								"resourceType": "Document",
								"request":      map[string]any{"url": tc.redirect},
							},
						})
					case "Fetch.failRequest":
						var p map[string]any
						_ = json.Unmarshal(cmd.Params, &p)
						failedReason.Store(p["errorReason"])
						_ = conn.WriteJSON(map[string]any{"id": cmd.ID, "result": map[string]any{}})
						_ = conn.WriteJSON(map[string]any{"id": navID, "sessionId": navSession, "result": map[string]any{"frameId": "f1", "errorText": "net::ERR_BLOCKED_BY_CLIENT"}})
					case "Fetch.continueRequest":
						_ = conn.WriteJSON(map[string]any{"id": cmd.ID, "result": map[string]any{}})
						_ = conn.WriteJSON(map[string]any{"id": navID, "sessionId": navSession, "result": map[string]any{"frameId": "f1"}})
					default:
						_ = conn.WriteJSON(map[string]any{"id": cmd.ID, "result": map[string]any{}})
					}
				}
			}))
			t.Cleanup(srv.Close)

			r, cfg := localBrowsing(t)
			webconfig.Register(cfg, func(*config.Config, string) []config.Option { return nil })
			if !tc.local {
				r.live.set(cfg.Profile(), "wss://cloud.example/devtools/browser/x", "")
			}
			if len(tc.blocklist) > 0 {
				if err := cfg.Set(webconfig.BlocklistEnabled, true); err != nil {
					t.Fatal(err)
				}
				if err := cfg.Set(webconfig.BlocklistDomains, tc.blocklist); err != nil {
					t.Fatal(err)
				}
			}
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
			es := &execSession{}
			es.navCheck = r.navChecker(cfg, tc.local)
			if err := es.connect(context.Background(), none, wsURL, r.sayer(cfg)); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(es.disconnect)
			es.session, es.target = "sid-1", "t-1"
			h := &helperRun{ctx: context.Background(), reg: r, cfg: cfg, local: tc.local, s: es}
			h.enableNavGuard()
			_, err := h.gotoURL("https://93.184.216.34/start", false)
			if err == nil {
				t.Fatalf("gotoURL succeeded, want refusal containing %q", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("gotoURL error = %q, want substring %q", err.Error(), tc.wantSub)
			}
			if got := failedReason.Load(); got != "BlockedByClient" {
				t.Fatalf("Fetch.failRequest errorReason = %v, want BlockedByClient", got)
			}
		})
	}
}

// TestPrintableKeyFollowsTheUSLayout verifies the physical code, virtual key code and shift state of letters, digits, shifted symbols
// and punctuation, and that a character off the US layout is not a printable key.
func TestPrintableKeyFollowsTheUSLayout(t *testing.T) {
	t.Parallel()
	for char, want := range map[rune]struct {
		code    string
		vk      int
		shifted bool
	}{
		'a':  {"KeyA", 65, false},
		'Q':  {"KeyQ", 81, true},
		'7':  {"Digit7", 55, false},
		'!':  {"Digit1", 49, true},
		';':  {"Semicolon", 186, false},
		':':  {"Semicolon", 186, true},
		'"':  {"Quote", 222, true},
		'|':  {"Backslash", 220, true},
		'`':  {"Backquote", 192, false},
		'~':  {"Backquote", 192, true},
		'?':  {"Slash", 191, true},
		'\\': {"Backslash", 220, false},
	} {
		code, vk, shifted, ok := printableKey(char)
		if !ok || code != want.code || vk != want.vk || shifted != want.shifted {
			t.Errorf("printableKey(%q) = %q, %d, %v, %v, want %q, %d, %v", char, code, vk, shifted, ok, want.code, want.vk, want.shifted)
		}
	}
	for _, char := range []rune{'é', ' ', '\t'} {
		if code, vk, shifted, ok := printableKey(char); ok || code != "" || vk != 0 || shifted {
			t.Errorf("printableKey(%q) = %q, %d, %v, %v, want nothing", char, code, vk, shifted, ok)
		}
	}
	if named := namedKeys()["Enter"]; named.vk != 13 || named.code != "Enter" || named.text != "\r" {
		t.Errorf("Enter is %+v", named)
	}
	if code := domKeyCodes()["ArrowDown"]; code != 40 {
		t.Errorf("ArrowDown has keyCode %d, want 40", code)
	}
}
