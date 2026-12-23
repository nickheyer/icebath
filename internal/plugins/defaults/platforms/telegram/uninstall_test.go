package telegram

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	telegramconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
)

// leftToken is the synthetic bot token used in uninstall tests.
const leftToken = "123456:left-SECRET-0123456789"

// leftConfig builds a test profile config with Telegram env vars cleared so overrides do not leak in.
func leftConfig(t *testing.T, base string) *config.Config {
	t.Helper()
	for _, name := range []string{"TELEGRAM_BOT_TOKEN", "TELEGRAM_BASE_URL", "TELEGRAM_BASE_FILE_URL", "TELEGRAM_PROXY",
		"TELEGRAM_FALLBACK_IPS", "TELEGRAM_DISCOVER_IPS", "TELEGRAM_WEBHOOK_URL"} {
		t.Setenv(name, "")
	}
	return gatewaytest.Config(t, telegramconfig.Register, map[string]any{telegramconfig.Token: leftToken,
		telegramconfig.WebhookURL: "https://hook.example.test/in", telegramconfig.BaseURL: base})
}

// answering starts a test Bot API server that replies with status and body and counts requests.
func answering(t *testing.T, status int, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	heard := new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		heard.Add(1)
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server, heard
}

// Verify that failed webhook checks report the sanitized reason without leaking the bot token.
func TestUninstallSaysWhyTheWebhookWasNotChecked(t *testing.T) {
	refused, _ := answering(t, http.StatusUnauthorized, `{"ok":false,"error_code":401,"description":"Unauthorized"}`)
	echoed, _ := answering(t, http.StatusUnauthorized,
		`{"ok":false,"error_code":401,"description":"Unauthorized: no bot `+leftToken+` at /bot`+leftToken+`/getWebhookInfo"}`)
	other, otherHeard := answering(t, http.StatusOK, `{"ok":true,"result":{"url":"https://elsewhere.example.test/in"}}`)
	bouncing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(bouncing.Close)
	closed := httptest.NewServer(http.NotFoundHandler())
	gone := closed.URL
	closed.Close()
	for _, c := range []struct {
		name, base string
		// want is the full message when exact is true, or its prefix otherwise.
		want  string
		exact bool
	}{
		{"refused", refused.URL, "The webhook was not checked. Telegram refused getWebhookInfo: Unauthorized.", true},
		{"echoed", echoed.URL, "The webhook was not checked. Telegram refused getWebhookInfo: Unauthorized: no bot 123456:", false},
		{"redirected", bouncing.URL, "The webhook was not checked. Telegram could not be reached for getWebhookInfo: the Bot API server " +
			"redirected the request to " + other.URL + " with status 302.", false},
		{"unreachable", gone, "The webhook was not checked. Telegram could not be reached for getWebhookInfo: ", false},
	} {
		got := left{}.Leftovers(context.Background(), leftConfig(t, c.base))
		if len(got) != 1 {
			t.Fatalf("%s: Leftovers = %+v", c.name, got)
		}
		it := got[0]
		if it.Title != "Telegram webhook" || it.Part != uninstall.Data || it.Profile != "default" || it.Where != "" || it.Remove != nil {
			t.Errorf("%s: unexpected leftover %+v", c.name, it)
		}
		if c.exact && it.Kept != c.want || !c.exact && !strings.HasPrefix(it.Kept, c.want) {
			t.Errorf("%s: Kept = %q, want %q", c.name, it.Kept, c.want)
		}
		if strings.Contains(it.Kept, "left-SECRET") || !strings.HasSuffix(it.Kept, ".") {
			t.Errorf("%s: invalid Kept message %q", c.name, it.Kept)
		}
	}
	if otherHeard.Load() != 0 {
		t.Errorf("redirect target received %d requests, want 0", otherHeard.Load())
	}
}

// Verify that an active webhook is reported for removal and profiles without a webhook URL make no API calls.
func TestUninstallFindsTheWebhook(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	heard := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.URL.Path)
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/getWebhookInfo") {
			io.WriteString(w, `{"ok":true,"result":{"url":"https://hook.example.test/in"}}`)
			return
		}
		io.WriteString(w, `{"ok":true,"result":true}`)
	}))
	t.Cleanup(server.Close)
	cfg := leftConfig(t, server.URL)
	got := left{}.Leftovers(context.Background(), cfg)
	if len(got) != 1 || got[0].Where != "https://hook.example.test/in" || got[0].Kept != "" || got[0].Remove == nil {
		t.Fatalf("Leftovers = %+v", got)
	}
	if err := got[0].Remove(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sent := heard(); !slices.Equal(sent, []string{"/bot" + leftToken + "/getWebhookInfo", "/bot" + leftToken + "/deleteWebhook"}) {
		t.Errorf("Bot API requests = %v", sent)
	}
	if err := cfg.Set(telegramconfig.WebhookURL, ""); err != nil {
		t.Fatal(err)
	}
	if got := (left{}).Leftovers(context.Background(), cfg); len(got) != 0 || len(heard()) != 2 {
		t.Errorf("without webhook URL: got %+v after %d calls", got, len(heard()))
	}
}
