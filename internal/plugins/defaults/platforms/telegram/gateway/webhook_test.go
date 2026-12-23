package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	telegramconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// hookToken is the synthetic bot token used across webhook tests.
const hookToken = "123456:hook-SECRET"

// hookCall records an incoming HTTP request received by hookServer.
type hookCall struct {
	host, path string
	body       map[string]any
}

// hookServer starts a test Bot API server that records requests and returns hook for getWebhookInfo.
func hookServer(t *testing.T, hook string) (*httptest.Server, func() []hookCall) {
	t.Helper()
	var mu sync.Mutex
	var heard []hookCall
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		heard = append(heard, hookCall{host: r.Host, path: r.URL.Path, body: body})
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/getWebhookInfo") {
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"url": hook}})
			return
		}
		io.WriteString(w, `{"ok":true,"result":true}`)
	}))
	t.Cleanup(server.Close)
	return server, func() []hookCall {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(heard)
	}
}

// blankTelegram clears Telegram environment variables so test settings are not overridden.
func blankTelegram(t *testing.T) {
	t.Helper()
	for _, name := range []string{"TELEGRAM_BOT_TOKEN", "TELEGRAM_BASE_URL", "TELEGRAM_BASE_FILE_URL", "TELEGRAM_PROXY",
		"TELEGRAM_FALLBACK_IPS", "TELEGRAM_DISCOVER_IPS"} {
		t.Setenv(name, "")
	}
}

// hookConfig builds a test config with hookToken and the given setting overrides.
func hookConfig(t *testing.T, values map[string]any) *config.Config {
	t.Helper()
	blankTelegram(t)
	settings := map[string]any{telegramconfig.Token: hookToken}
	maps.Copy(settings, values)
	return gatewaytest.Config(t, telegramconfig.Register, settings)
}

func TestWebhookCallsReachTheBotAPI(t *testing.T) {
	server, heard := hookServer(t, "https://hook.example.test/in")
	cfg := hookConfig(t, map[string]any{telegramconfig.BaseURL: server.URL})
	hook, err := Webhook(context.Background(), cfg)
	if err != nil || hook != "https://hook.example.test/in" {
		t.Fatalf("Webhook = %q, %v", hook, err)
	}
	if err := DeleteWebhook(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	calls := heard()
	if len(calls) != 2 || calls[0].path != "/bot"+hookToken+"/getWebhookInfo" || calls[1].path != "/bot"+hookToken+"/deleteWebhook" {
		t.Fatalf("Bot API requests = %+v", calls)
	}
	if drop, ok := calls[1].body["drop_pending_updates"]; !ok || drop != false {
		t.Errorf("deleteWebhook body = %v", calls[1].body)
	}
}

func TestWebhookWithoutATokenSendsNothing(t *testing.T) {
	blankTelegram(t)
	server, heard := counting(t)
	cfg := gatewaytest.Config(t, telegramconfig.Register, map[string]any{telegramconfig.BaseURL: server.URL})
	if hook, err := Webhook(context.Background(), cfg); hook != "" || err != nil {
		t.Errorf("Webhook = %q, %v", hook, err)
	}
	if err := DeleteWebhook(context.Background(), cfg); err != nil {
		t.Error(err)
	}
	if heard.Load() != 0 {
		t.Errorf("Bot API received %d requests, want 0", heard.Load())
	}
}

// Verify that webhook helper calls never follow redirects and report the target host/port without leaking the token.
func TestWebhookCallsNeverFollowARedirect(t *testing.T) {
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect} {
		other, heard := counting(t)
		cfg := hookConfig(t, map[string]any{telegramconfig.BaseURL: bouncing(t, status, other).URL})
		_, looked := Webhook(context.Background(), cfg)
		deleted := DeleteWebhook(context.Background(), cfg)
		if heard.Load() != 0 {
			t.Errorf("%d: redirect target received %d requests, want 0", status, heard.Load())
		}
		for _, err := range []error{looked, deleted} {
			if err == nil {
				t.Fatalf("%d: expected redirect call to fail", status)
			}
			said := err.Error()
			if strings.Contains(said, hookToken) || strings.Contains(said, "hook-SECRET") {
				t.Errorf("%d: error leaked token: %s", status, said)
			}
			if !strings.Contains(said, strings.TrimPrefix(other.URL, "http://")) || !strings.Contains(said, fmt.Sprint(status)) {
				t.Errorf("%d: error missing redirect target or status: %s", status, said)
			}
		}
	}
}

func TestWebhookRefusalHidesTheToken(t *testing.T) {
	for _, description := range []string{"Unauthorized", "Unauthorized: no bot " + hookToken} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": http.StatusUnauthorized, "description": description})
		}))
		t.Cleanup(server.Close)
		_, err := Webhook(context.Background(), hookConfig(t, map[string]any{telegramconfig.BaseURL: server.URL}))
		if err == nil || !strings.Contains(err.Error(), "Unauthorized") || strings.Contains(err.Error(), "hook-SECRET") {
			t.Errorf("%q: error = %v", description, err)
		}
		if refused, ok := errors.AsType[*failure](err); !ok || refused.Code != http.StatusUnauthorized {
			t.Errorf("%q: lost *failure or code: %#v", description, err)
		}
	}
}

// floodServer starts a test Bot API server that returns 429 for the first waits requests before succeeding.
func floodServer(t *testing.T, waits int32, seconds int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	heard := new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if heard.Add(1) <= waits {
			w.WriteHeader(http.StatusTooManyRequests)
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": http.StatusTooManyRequests,
				"description": fmt.Sprintf("Too Many Requests: retry after %d", seconds), "parameters": map[string]any{"retry_after": seconds}})
			return
		}
		io.WriteString(w, `{"ok":true,"result":{"url":"https://hook.example.test/in"}}`)
	}))
	t.Cleanup(server.Close)
	return server, heard
}

func TestWebhookCallsSitOutAShortFloodWait(t *testing.T) {
	server, heard := floodServer(t, 1, 1)
	hook, err := Webhook(context.Background(), hookConfig(t, map[string]any{telegramconfig.BaseURL: server.URL}))
	if err != nil || hook != "https://hook.example.test/in" || heard.Load() != 2 {
		t.Errorf("Webhook = %q, %v after %d requests", hook, err, heard.Load())
	}
}

func TestWebhookLongFloodWaitFailsAtOnce(t *testing.T) {
	server, heard := floodServer(t, 1, 30)
	_, err := Webhook(context.Background(), hookConfig(t, map[string]any{telegramconfig.BaseURL: server.URL}))
	refused, ok := errors.AsType[*failure](err)
	if !ok || refused.Method != "getWebhookInfo" || refused.Code != http.StatusTooManyRequests || refused.RetryAfter != 30 {
		t.Errorf("error = %#v", err)
	}
	if heard.Load() != 1 {
		t.Errorf("requests = %d, want 1", heard.Load())
	}
}

// Verify that consecutive flood waits exceeding the caller deadline return *failure immediately instead of sleeping to deadline.
func TestWebhookFloodWaitPastTheDeadlineIsTheRefusal(t *testing.T) {
	server, heard := floodServer(t, 2, floodWait)
	cfg := hookConfig(t, map[string]any{telegramconfig.BaseURL: server.URL})
	ctx, cancel := context.WithTimeout(context.Background(), floodWait*time.Second)
	defer cancel()
	_, err := Webhook(ctx, cfg)
	refused, ok := errors.AsType[*failure](err)
	if !ok || refused.Method != "getWebhookInfo" || refused.Code != http.StatusTooManyRequests || refused.RetryAfter != floodWait {
		t.Errorf("error = %#v", err)
	}
	if errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil || heard.Load() != 1 {
		t.Errorf("context err = %v, requests = %d", ctx.Err(), heard.Load())
	}
	if err != nil && !strings.HasPrefix(err.Error(), "Telegram refused getWebhookInfo: Too Many Requests") {
		t.Errorf("unexpected error text %q", err.Error())
	}
}

func TestWebhookUnreadableResult(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"ok":true,"result":{"url":5}}`)
	}))
	t.Cleanup(server.Close)
	_, err := Webhook(context.Background(), hookConfig(t, map[string]any{telegramconfig.BaseURL: server.URL}))
	if err == nil || !strings.HasPrefix(err.Error(), "Telegram returned an unreadable result for getWebhookInfo: ") {
		t.Fatalf("Webhook error = %v", err)
	}
	if _, decoded := errors.AsType[*json.UnmarshalTypeError](err); !decoded {
		t.Errorf("error lost *json.UnmarshalTypeError: %#v", err)
	}
}

func TestWebhookUnreachableHidesTheToken(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	address := closed.URL
	closed.Close()
	_, err := Webhook(context.Background(), hookConfig(t, map[string]any{telegramconfig.BaseURL: address}))
	if err == nil || strings.Contains(err.Error(), "hook-SECRET") {
		t.Errorf("error leaked token: %v", err)
	}
	if _, ok := errors.AsType[*url.Error](err); !ok {
		t.Errorf("error lost *url.Error: %#v", err)
	}
}

func TestWebhookCallsUseTheTelegramProxy(t *testing.T) {
	proxy, heard := hookServer(t, "https://hook.example.test/in")
	cfg := hookConfig(t, map[string]any{telegramconfig.BaseURL: "http://bot-api.example.test", telegramconfig.Proxy: proxy.URL})
	if hook, err := Webhook(context.Background(), cfg); err != nil || hook != "https://hook.example.test/in" {
		t.Fatalf("Webhook = %q, %v", hook, err)
	}
	if calls := heard(); len(calls) != 1 || calls[0].host != "bot-api.example.test" || calls[0].path != "/bot"+hookToken+"/getWebhookInfo" {
		t.Errorf("proxy requests = %+v", calls)
	}
}

func TestReach(t *testing.T) {
	profile := httpx.Env(func(name string) string {
		switch name {
		case "HTTPS_PROXY", "NO_PROXY":
			return "profile"
		case "EXTRA":
			return "kept"
		}
		return ""
	})
	own := "https://api.telegram.org/bot" + hookToken
	for _, c := range []struct {
		name     string
		values   map[string]any
		base     string
		listed   []string
		discover bool
		ways     bool
		warned   bool
	}{
		{"defaults", nil, own, telegramconfig.DefaultFallbacks, false, true, false},
		{"own server", nil, "http://127.0.0.1:8081/bot" + hookToken, nil, false, false, false},
		{"private addresses", map[string]any{telegramconfig.Fallbacks: []string{"10.0.0.1", "203.0.113.7", "203.0.113.7", "127.0.0.1"}},
			own, []string{"203.0.113.7"}, false, true, true},
		{"lookups only", map[string]any{telegramconfig.Fallbacks: []string{}, telegramconfig.Discover: true}, own, nil, true, true, false},
		{"neither", map[string]any{telegramconfig.Fallbacks: []string{}}, own, nil, false, false, false},
	} {
		var logged bytes.Buffer
		logger := zerolog.New(&logged)
		env, ways := reach(hookConfig(t, c.values), profile, c.base, &logger)
		if env("HTTPS_PROXY") != "profile" || env("EXTRA") != "kept" {
			t.Errorf("%s: environment changed without Telegram proxy", c.name)
		}
		switch {
		case !c.ways && ways != nil:
			t.Errorf("%s: reach returned unexpected paths %+v", c.name, ways)
		case c.ways && (ways == nil || !slices.Equal(ways.listed, c.listed) || ways.discover != c.discover || ways.log != &logger):
			t.Errorf("%s: paths = %+v, want addresses=%v discover=%v", c.name, ways, c.listed, c.discover)
		}
		if warned := logged.Len() > 0; warned != c.warned {
			t.Errorf("%s: logged = %q, want warned=%v", c.name, logged.String(), c.warned)
		}
	}
	const proxied = "http://proxy.example.test:3128"
	quiet := zerolog.Nop()
	env, _ := reach(hookConfig(t, map[string]any{telegramconfig.Proxy: proxied}), profile, own, &quiet)
	for name, want := range map[string]string{"HTTPS_PROXY": proxied, "http_proxy": proxied, "ALL_PROXY": proxied, "NO_PROXY": "",
		"no_proxy": "", "EXTRA": "kept"} {
		if got := env(name); got != want {
			t.Errorf("with Telegram proxy, %s = %q, want %q", name, got, want)
		}
	}
}
