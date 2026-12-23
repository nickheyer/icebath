package config

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// declare makes the masker take this chat app's declaration the way the kernel hands it over, so the tests that go through the masker
// see its tokens masked.
func declare(t *testing.T) {
	t.Helper()
	gatewaytest.Config(t, Register, nil)
}

// linearRun fails the test when run takes longer than a scan that is linear in its input can.
func linearRun(t *testing.T, what string, run func()) {
	t.Helper()
	start := time.Now()
	run()
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("%s took %v", what, took)
	}
}

const (
	// Discord bot token encoding user ID 123456789012345678 in base64.
	botToken = "MTIzNDU2Nzg5MDEyMzQ1Njc4.GxAbCd.7Zq1rJ8mN0pQ2sT4uV6wX8yA0bC2dE4f"
	// Legacy mfa. bot token with an 84-character secret suffix.
	mfaBotToken = "mfa." + "VkO_2G4Qv3T--NO--lWetW_tjND-toY_XyGMTCsGrhkGRlEjJ1nHPvKIhQEB" + "Zq1rJ8mN0pQ2sT4uV6wX8yA0"
)

// discordStars replaces matched Discord tokens with "***" to verify exact match spans.
func discordStars(string) string { return "***" }

// botTokenFor builds a synthetic Discord token for a user ID starting with lead.
func botTokenFor(lead string) string {
	head := strings.TrimRight(base64.StdEncoding.EncodeToString([]byte(lead+"12345678901234567")), "=")
	return head + ".GxAbCd.7Zq1rJ8mN0pQ2sT4uV6wX8yA0bC2dE4fGh"
}

// Bare tokens, JSON string values, and mfa. tokens are masked completely.
func TestDiscordTokensMask(t *testing.T) {
	declare(t)
	for text, want := range map[string]string{
		"connecting with " + botToken:              "connecting with ***",
		`{"value": "` + botToken + `"}`:            `{"value": "***"}`,
		mfaBotToken:                                "***",
		botToken + " and " + botToken:              "*** and ***",
		"token " + mfaBotToken + " " + mfaBotToken: "token *** ***",
	} {
		if got := maskTokens(text, discordStars); got != want {
			t.Errorf("maskTokens(%q) = %q, not %q", text, got, want)
		}
	}
	for _, mode := range []redact.Mode{{}, {Force: true}} {
		for _, text := range []string{"connecting with " + botToken, `{"value": "` + botToken + `"}`, mfaBotToken} {
			if got := redact.Shapes(text, mode); strings.Contains(got, "7Zq1rJ8mN0pQ") || strings.Contains(got, "VkO_2G4Qv3T") {
				t.Errorf("redact.Shapes(%q, %+v) leaked token: %q", text, mode, got)
			}
		}
	}
}

// Dotted identifiers starting with "mfa." shorter than 84 chars are preserved in file reads and code mode.
func TestDiscordMFADottedNamesKeep(t *testing.T) {
	declare(t)
	for _, text := range []string{
		"    ok = mfa.verify_totp_code_for_user(user, code)\n",
		"mfa.require_totp_for_admin_users: true\n",
		"import mfa.authentication_backends_module\n",
	} {
		if got := maskTokens(text, discordStars); got != text {
			t.Errorf("maskTokens(%q) = %q", text, got)
		}
		for _, mode := range []redact.Mode{{Read: true}, {Code: true}} {
			if got := redact.Shapes(text, mode); got != text {
				t.Errorf("redact.Shapes(%q, %+v) = %q", text, mode, got)
			}
		}
	}
}

// Long dotted CamelCase identifiers are ignored when the first segment does not decode to a Discord snowflake.
func TestDiscordShapeAloneKeeps(t *testing.T) {
	declare(t)
	for _, text := range []string{
		"MyVeryLongModuleNameHere.Config.SomeExtremelyLongAttributeName_value",
		"org.apache.commons.lang3.StringUtils.isNotBlank(someVariableName)",
		"Mozilla.Firefox.Nightly.channel.release.update.manifest.checksum.value",
		"NetworkManagerConfiguration.Setting.SomeExtremelyLongAttributeValue",
		"OrganizationalUnitSettings.Values.AnotherLongAttributeNameHere_x",
	} {
		if got := maskTokens(text, discordStars); got != text {
			t.Errorf("maskTokens(%q) = %q", text, got)
		}
		if got := redact.Shapes(text, redact.Mode{}); got != text {
			t.Errorf("redact.Shapes(%q) = %q", text, got)
		}
	}
}

// User IDs starting with 1, 2, 4, 7, and 9 encode to M, N, and O; all mask across terminal, file read, and log outputs.
func TestDiscordEveryIDLeadMasks(t *testing.T) {
	declare(t)
	for _, lead := range []string{"1", "2", "4", "7", "9"} {
		token := botTokenFor(lead)
		if got := maskTokens(`{"token": "`+token+`"}`, discordStars); got != `{"token": "***"}` {
			t.Errorf("token with leading digit %s gave %q", lead, got)
		}
		terminal := redact.Command("", `{"token": "`+token+`"}`, "cat bot.json", redact.Mode{}, nil)
		read := redact.Shapes("token: "+token+"\n", redact.Mode{Read: true})
		logged := redact.Logged("connecting with " + token)
		for _, out := range []string{terminal, read, logged} {
			if strings.Contains(out, token) || strings.Contains(out, "7Zq1rJ8mN0pQ") {
				t.Errorf("token with leading digit %s leaked: %q", lead, out)
			}
		}
		if !strings.Contains(read, "redacted-secret") {
			t.Errorf("file read of token with leading digit %s gave %q, want redacted-secret marker", lead, read)
		}
	}
}

// Git SHAs, UUIDs, and dotted N-prefixed identifiers with an oversized first segment remain unchanged.
func TestDiscordNearbyShapesKeep(t *testing.T) {
	declare(t)
	text := "commit 9fceb02d0ae598e95dc970b74767f19372d61af8\n" +
		"id 550e8400-e29b-41d4-a716-446655440000\n" +
		"NotADiscordTokenButLongEnough.Abcdef.ThisIsJustADottedIdentifierHere\n"
	if got := maskTokens(text, discordStars); got != text {
		t.Errorf("discord modified text to %q", got)
	}
	if got := redact.Command("", text, "git log", redact.Mode{}, nil); got != text {
		t.Errorf("git log output modified to %q", got)
	}
}

// Tokens preceded by escape sequences, percent-encoding, or ANSI colors are masked while preserving the prefix.
func TestDiscordTokensAfterEscapesMask(t *testing.T) {
	declare(t)
	// JSON escape for an ASCII space.
	space := `\` + "u0020"
	for _, left := range []string{`\n`, `\t`, "%0A", space, "\x1b[31m", `\x1b[0m`} {
		if got, want := maskTokens("line"+left+botToken, discordStars), "line"+left+"***"; got != want {
			t.Errorf("discord after %q gave %q, not %q", left, got, want)
		}
		if got := redact.Shapes("line"+left+botToken, redact.Mode{}); strings.Contains(got, "7Zq1rJ8mN0pQ") || !strings.HasPrefix(got, "line"+left) {
			t.Errorf("Shapes after %q gave %q", left, got)
		}
	}
	for _, left := range []string{`\n`, "%0A", space, "\x1b[31m", `\b`, `\f`, `\x0c`} {
		if got, want := maskTokens("line"+left+mfaBotToken, discordStars), "line"+left+"***"; got != want {
			t.Errorf("discord of mfa. after %q gave %q, not %q", left, got, want)
		}
		if got := redact.Shapes("line"+left+mfaBotToken, redact.Mode{}); strings.Contains(got, mfaBotToken) || !strings.HasPrefix(got, "line"+left) {
			t.Errorf("Shapes of mfa. after %q gave %q", left, got)
		}
	}
}

// Escape sequences before mfa. act as boundaries only when starting within 12 characters.
func TestDiscordMFAEscapeReach(t *testing.T) {
	for left, masked := range map[string]bool{"\x1b[38;5;196m": true, `\x1b[1;31;4m`: true, `\x1b[1;31;42m`: false} {
		want := "line" + left + mfaBotToken
		if masked {
			want = "line" + left + "***"
		}
		if got := maskTokens("line"+left+mfaBotToken, discordStars); got != want {
			t.Errorf("discord of mfa. after %q gave %q, not %q", left, got, want)
		}
	}
}

// Trailing dots at the end of a sentence are treated as punctuation and preserved after the mask.
func TestDiscordTokensAtSentenceEndMask(t *testing.T) {
	declare(t)
	// Last tail is Unicode U+2026 horizontal ellipsis.
	for _, tail := range []string{".", "...", ". Next sentence.", ".\n", string(rune(0x2026))} {
		for _, token := range []string{botToken, mfaBotToken} {
			if got, want := maskTokens("Bot token: "+token+tail, discordStars), "Bot token: ***"+tail; got != want {
				t.Errorf("maskTokens(%q) = %q, not %q", "Bot token: "+token+tail, got, want)
			}
			parts := strings.Split(token, ".")
			got := redact.Shapes("Bot token: "+token+tail, redact.Mode{})
			if strings.Contains(got, parts[len(parts)-1][:12]) || !strings.HasSuffix(got, tail) {
				t.Errorf("redact.Shapes(%q) = %q", "Bot token: "+token+tail, got)
			}
		}
	}
}

// Dotted continuations (<token>.attr) and mfa. preceded by an identifier character or dot are ignored.
func TestDiscordDottedContinuationKeeps(t *testing.T) {
	declare(t)
	for _, text := range []string{botToken + ".attr", mfaBotToken + ".attr", "x." + mfaBotToken, "schema" + mfaBotToken} {
		if got := maskTokens(text, discordStars); got != text {
			t.Errorf("maskTokens(%q) = %q", text, got)
		}
		if got := redact.Shapes(text, redact.Mode{}); got != text {
			t.Errorf("redact.Shapes(%q) = %q", text, got)
		}
	}
}

// Segment lengths enforce exact bounds: 23-28, 6-7, and >=27 for ID tokens, and 84 chars for mfa. tokens.
func TestDiscordSegmentLengths(t *testing.T) {
	head := strings.Split(botToken, ".")[0]
	third := strings.Split(botToken, ".")[2]
	for text, want := range map[string]string{
		head + ".GxAbCd7." + third:          "***",
		head + ".GxAbC." + third:            head + ".GxAbC." + third,
		head + ".GxAbCd7x." + third:         head + ".GxAbCd7x." + third,
		head + ".GxAbCd." + third[:27]:      "***",
		head + ".GxAbCd." + third[:26]:      head + ".GxAbCd." + third[:26],
		mfaBotToken[:len(mfaBotToken)-1]:    mfaBotToken[:len(mfaBotToken)-1],
		mfaBotToken + "x":                   mfaBotToken + "x",
		mfaBotToken + "-":                   mfaBotToken + "-",
		"mfa " + mfaBotToken[len("mfa."):]:  "mfa " + mfaBotToken[len("mfa."):],
		"(" + mfaBotToken + ")":             "(***)",
		"key=" + mfaBotToken + ";":          "key=***;",
		"Prefix" + botToken:                 "Prefix***",
		"x" + head[1:] + ".GxAbCd." + third: "x" + head[1:] + ".GxAbCd." + third,
	} {
		if got := maskTokens(text, discordStars); got != want {
			t.Errorf("maskTokens(%q) = %q, not %q", text, got, want)
		}
	}
}

// First segment must decode to 17-20 ASCII digits; invalid base64 lengths (mod 4 == 1) are rejected.
func TestDiscordSnowflake(t *testing.T) {
	encode := func(id string) string {
		return strings.TrimRight(base64.URLEncoding.EncodeToString([]byte(id)), "=")
	}
	for head, want := range map[string]bool{
		encode("12345678901234567"):     true,
		encode("123456789012345678"):    true,
		encode("1234567890123456789"):   true,
		encode("12345678901234567890"):  true,
		encode("1234567890123456"):      false,
		encode("123456789012345678901"): false,
		encode("12345678901234567x"):    false,
		"MyVeryLongModuleNameHere":      false,
		"MTIzNDU2Nzg5MDEyMzQ1Njc4M":     false,
	} {
		if got := snowflake(head); got != want {
			t.Errorf("snowflake(%q) = %v, not %v", head, got, want)
		}
	}
}

// Non-matching candidate prefixes scan in linear time.
func TestDiscordScansLinear(t *testing.T) {
	text := strings.Repeat("MNOm", 50000) + strings.Repeat("M"+strings.Repeat("a", 23)+".", 20000) + strings.Repeat("mfa.", 20000)
	linearRun(t, "scanning 780,000 candidate characters", func() {
		if got := maskTokens(text, discordStars); got != text {
			t.Errorf("candidate text without tokens was modified")
		}
	})
}
