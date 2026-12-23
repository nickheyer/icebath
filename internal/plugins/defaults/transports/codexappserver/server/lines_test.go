package server

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexapptransport "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/transport"
)

// TestTheAccountIsWordedForEveryKind verifies the sentences /codex account and AccountResponse.lines carry: each kind Codex reports,
// the account that does not need a separate sign-in, a signed-out account, and the plan's rate-limit windows.
func TestTheAccountIsWordedForEveryKind(t *testing.T) {
	minutes, resets := int64(300), int64(1_700_000_000)
	for _, c := range []struct {
		account codexapptransport.Account
		first   string
	}{
		{codexapptransport.Account{}, "Codex is not signed in. Run /codex signin."},
		{codexapptransport.Account{Signed: true}, "Codex does not need a separate sign-in, because its configured provider does not ask for an OpenAI login."},
		{codexapptransport.Account{Signed: true, Kind: appserver.AccountAPIKey}, "Signed in with an API key."},
		{codexapptransport.Account{Signed: true, Kind: appserver.AccountChatGPT, Plan: "plan-a"}, "Signed in to ChatGPT plan-a."},
		{codexapptransport.Account{Signed: true, Kind: appserver.AccountBedrock}, "Signed in to Amazon Bedrock."},
		{codexapptransport.Account{Signed: true, Kind: appserver.AccountGoogleGCP}, "Signed in to Google Cloud."},
		{codexapptransport.Account{Signed: true, Kind: "kind-a"}, "Signed in with kind-a."},
	} {
		if lines := AccountLines(c.account); len(lines) == 0 || lines[0] != c.first {
			t.Errorf("AccountLines(%+v) = %q, want it to start with %q", c.account, lines, c.first)
		}
	}
	lines := AccountLines(codexapptransport.Account{Signed: true, Kind: appserver.AccountChatGPT, Email: "user-a@example.test",
		Limits: &appserver.RateLimitSnapshot{Primary: &appserver.RateLimitWindow{UsedPercent: 40, Minutes: &minutes, ResetsAt: &resets},
			Secondary: &appserver.RateLimitWindow{UsedPercent: 5}}})
	if len(lines) != 4 || lines[1] != "Email: user-a@example.test." || !strings.HasPrefix(lines[2], "40% of the 5 hours limit used, resets ") ||
		lines[3] != "5% of the limit used." {
		t.Errorf("AccountLines(with limits) = %q", lines)
	}
}

// TestExtrasAreWordedWithTheirAvailability verifies that /codex extras and ExtrasResponse.lines say each plugin's state, an unusable
// plugin's reason, each server's tools and failure, the empty case, and why a list may be partial.
func TestExtrasAreWordedWithTheirAvailability(t *testing.T) {
	lines := ExtrasLines(codexapptransport.Extras{
		Plugins: []codexapptransport.Plugin{{Name: "plugin-a", Marketplace: "market-a", Enabled: true},
			{Name: "plugin-b", Marketplace: "market-a", Enabled: true, Available: "BLOCKED"}, {Name: "plugin-c"}},
		Servers: []codexapptransport.Server{{Name: "server-a", Tools: 3, State: "ready"}, {Name: "server-b", Failure: "it stopped"}},
	}, errors.New("plugin list failed"))
	want := []string{"Plugin plugin-a@market-a: on.",
		"Plugin plugin-b@market-a: unavailable (Codex reports BLOCKED), so Codex app sessions leave it disabled.",
		"Plugin plugin-c: off.", "MCP server server-a: 3 tools, ready.", "MCP server server-b: 0 tools, failed: it stopped.",
		"Failed to read all of them: plugin list failed."}
	if !slices.Equal(lines, want) {
		t.Errorf("ExtrasLines() =\n%q\nwant\n%q", lines, want)
	}
	if lines := ExtrasLines(codexapptransport.Extras{}, nil); !slices.Equal(lines, []string{"There are no plugins or MCP servers set up in Codex itself."}) {
		t.Errorf("ExtrasLines(none) = %q", lines)
	}
}

// TestPluginsCarryTheirIDAndWhetherTheyAreUsable verifies that a plugin on the wire says whether Codex marks it usable and its
// marketplace-qualified ID, so a client does not read the availability string itself.
func TestPluginsCarryTheirIDAndWhetherTheyAreUsable(t *testing.T) {
	for _, c := range []struct {
		plugin codexapptransport.Plugin
		id     string
		usable bool
	}{
		{codexapptransport.Plugin{Name: "plugin-a", Marketplace: "market-a"}, "plugin-a@market-a", true},
		{codexapptransport.Plugin{Name: "plugin-a", Marketplace: "market-a", Available: "available"}, "plugin-a@market-a", true},
		{codexapptransport.Plugin{Name: "plugin-b", Available: "BLOCKED"}, "plugin-b", false},
	} {
		if got := pluginOf(c.plugin); got.GetId() != c.id || got.GetUsable() != c.usable {
			t.Errorf("pluginOf(%+v) = %v, want id %q usable %v", c.plugin, got, c.id, c.usable)
		}
	}
}
