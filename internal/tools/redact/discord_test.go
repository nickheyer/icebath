package redact

import (
	"encoding/base64"
	"strings"
	"testing"
)

const (
	// A Discord bot token whose user id 123456789012345678 encodes to its first segment
	botToken = "MTIzNDU2Nzg5MDEyMzQ1Njc4.GxAbCd.7Zq1rJ8mN0pQ2sT4uV6wX8yA0bC2dE4f"
	// A token of the discontinued mfa. form, its 84 characters after the dot
	mfaBotToken = "mfa." + "VkO_2G4Qv3T--NO--lWetW_tjND-toY_XyGMTCsGrhkGRlEjJ1nHPvKIhQEB" + "Zq1rJ8mN0pQ2sT4uV6wX8yA0"
)

// Every token masks to *** so a test sees exactly what was masked
func discordStars(string) string { return "***" }

// A token for the user id led by lead, its first segment built from the id the way a real token encodes its bot's id
func botTokenFor(lead string) string {
	head := strings.TrimRight(base64.StdEncoding.EncodeToString([]byte(lead+"12345678901234567")), "=")
	return head + ".GxAbCd.7Zq1rJ8mN0pQ2sT4uV6wX8yA0bC2dE4fGh"
}

// A bare token, one as a JSON value under a key that names no secret, and the mfa. form mask whole
func TestDiscordTokensMask(t *testing.T) {
	for text, want := range map[string]string{
		"connecting with " + botToken:              "connecting with ***",
		`{"value": "` + botToken + `"}`:            `{"value": "***"}`,
		mfaBotToken:                                "***",
		botToken + " and " + botToken:              "*** and ***",
		"token " + mfaBotToken + " " + mfaBotToken: "token *** ***",
	} {
		if got := discord(text, discordStars); got != want {
			t.Errorf("discord(%q) = %q, not %q", text, got, want)
		}
	}
	for _, mode := range []Mode{{}, {Force: true}} {
		for _, text := range []string{"connecting with " + botToken, `{"value": "` + botToken + `"}`, mfaBotToken} {
			if got := Shapes(text, mode); strings.Contains(got, "7Zq1rJ8mN0pQ") || strings.Contains(got, "VkO_2G4Qv3T") {
				t.Errorf("Shapes(%q, %+v) kept the token: %q", text, mode, got)
			}
		}
	}
}

// A run after mfa. shorter than a real secret is a dotted name, kept in a file read and in code
func TestDiscordMFADottedNamesKeep(t *testing.T) {
	for _, text := range []string{
		"    ok = mfa.verify_totp_code_for_user(user, code)\n",
		"mfa.require_totp_for_admin_users: true\n",
		"import mfa.authentication_backends_module\n",
	} {
		if got := discord(text, discordStars); got != text {
			t.Errorf("discord(%q) = %q", text, got)
		}
		for _, mode := range []Mode{{Read: true}, {Code: true}} {
			if got := Shapes(text, mode); got != text {
				t.Errorf("Shapes(%q, %+v) = %q", text, mode, got)
			}
		}
	}
}

// A long dotted CamelCase identifier fits the shape, but its first segment decodes to no snowflake, so code stays as it is
func TestDiscordShapeAloneKeeps(t *testing.T) {
	for _, text := range []string{
		"MyVeryLongModuleNameHere.Config.SomeExtremelyLongAttributeName_value",
		"org.apache.commons.lang3.StringUtils.isNotBlank(someVariableName)",
		"Mozilla.Firefox.Nightly.channel.release.update.manifest.checksum.value",
		"NetworkManagerConfiguration.Setting.SomeExtremelyLongAttributeValue",
		"OrganizationalUnitSettings.Values.AnotherLongAttributeNameHere_x",
	} {
		if got := discord(text, discordStars); got != text {
			t.Errorf("discord(%q) = %q", text, got)
		}
		if got := Shapes(text, Mode{}); got != text {
			t.Errorf("Shapes(%q) = %q", text, got)
		}
	}
}

// Ids led by 1, 2, 4, 7 and 9 encode to M, N and O: each token masks in terminal output, in a file read with the mark that keeps
// nothing, and in a log line
func TestDiscordEveryIDLeadMasks(t *testing.T) {
	for _, lead := range []string{"1", "2", "4", "7", "9"} {
		token := botTokenFor(lead)
		if got := discord(`{"token": "`+token+`"}`, discordStars); got != `{"token": "***"}` {
			t.Errorf("the token of an id led by %s gave %q", lead, got)
		}
		terminal := Command("", `{"token": "`+token+`"}`, "cat bot.json", Mode{}, nil)
		read := Shapes("token: "+token+"\n", Mode{Read: true})
		logged := Logged("connecting with " + token)
		for _, out := range []string{terminal, read, logged} {
			if strings.Contains(out, token) || strings.Contains(out, "7Zq1rJ8mN0pQ") {
				t.Errorf("the token of an id led by %s survived: %q", lead, out)
			}
		}
		if !strings.Contains(read, "redacted-secret") {
			t.Errorf("a file read of the token of an id led by %s gave %q, not the mark that keeps nothing", lead, read)
		}
	}
}

// A git sha, a UUID and dotted text led by N whose first segment is too long stay byte for byte
func TestDiscordNearbyShapesKeep(t *testing.T) {
	text := "commit 9fceb02d0ae598e95dc970b74767f19372d61af8\n" +
		"id 550e8400-e29b-41d4-a716-446655440000\n" +
		"NotADiscordTokenButLongEnough.Abcdef.ThisIsJustADottedIdentifierHere\n"
	if got := discord(text, discordStars); got != text {
		t.Errorf("discord changed the text to %q", got)
	}
	if got := Command("", text, "git log", Mode{}, nil); got != text {
		t.Errorf("the output of git log changed to %q", got)
	}
}

// A token glued to an escape spelling, a percent code or a colour masks, the text on its left kept; mfa. after an escape spelling
// counts as standing at a word start
func TestDiscordTokensAfterEscapesMask(t *testing.T) {
	// A JSON spelling of a blank: a backslash, u and four hex digits
	space := `\` + "u0020"
	for _, left := range []string{`\n`, `\t`, "%0A", space, "\x1b[31m", `\x1b[0m`} {
		if got, want := discord("line"+left+botToken, discordStars), "line"+left+"***"; got != want {
			t.Errorf("discord after %q gave %q, not %q", left, got, want)
		}
		if got := Shapes("line"+left+botToken, Mode{}); strings.Contains(got, "7Zq1rJ8mN0pQ") || !strings.HasPrefix(got, "line"+left) {
			t.Errorf("Shapes after %q gave %q", left, got)
		}
	}
	for _, left := range []string{`\n`, "%0A", space, "\x1b[31m", `\b`, `\f`, `\x0c`} {
		if got, want := discord("line"+left+mfaBotToken, discordStars), "line"+left+"***"; got != want {
			t.Errorf("discord of mfa. after %q gave %q, not %q", left, got, want)
		}
		if got := Shapes("line"+left+mfaBotToken, Mode{}); strings.Contains(got, mfaBotToken) || !strings.HasPrefix(got, "line"+left) {
			t.Errorf("Shapes of mfa. after %q gave %q", left, got)
		}
	}
}

// An escape spelling counts before mfa. only when it starts within the twelve characters before it: a raw colour code and an escaped one
// of twelve characters do, an escaped one of thirteen leaves the letter it ends in glued to mfa.
func TestDiscordMFAEscapeReach(t *testing.T) {
	for left, masked := range map[string]bool{"\x1b[38;5;196m": true, `\x1b[1;31;4m`: true, `\x1b[1;31;42m`: false} {
		want := "line" + left + mfaBotToken
		if masked {
			want = "line" + left + "***"
		}
		if got := discord("line"+left+mfaBotToken, discordStars); got != want {
			t.Errorf("discord of mfa. after %q gave %q, not %q", left, got, want)
		}
	}
}

// A dot that ends the run is punctuation: a token at the end of a sentence masks and what follows it stays
func TestDiscordTokensAtSentenceEndMask(t *testing.T) {
	// The last tail is the one character horizontal ellipsis, U+2026
	for _, tail := range []string{".", "...", ". Next sentence.", ".\n", string(rune(0x2026))} {
		for _, token := range []string{botToken, mfaBotToken} {
			if got, want := discord("Bot token: "+token+tail, discordStars), "Bot token: ***"+tail; got != want {
				t.Errorf("discord(%q) = %q, not %q", "Bot token: "+token+tail, got, want)
			}
			parts := strings.Split(token, ".")
			got := Shapes("Bot token: "+token+tail, Mode{})
			if strings.Contains(got, parts[len(parts)-1][:12]) || !strings.HasSuffix(got, tail) {
				t.Errorf("Shapes(%q) = %q", "Bot token: "+token+tail, got)
			}
		}
	}
}

// A dot that a token character follows continues a dotted name, and mfa. glued to a word or a dot stands inside one: neither form
// claims them
func TestDiscordDottedContinuationKeeps(t *testing.T) {
	for _, text := range []string{botToken + ".attr", mfaBotToken + ".attr", "x." + mfaBotToken, "schema" + mfaBotToken} {
		if got := discord(text, discordStars); got != text {
			t.Errorf("discord(%q) = %q", text, got)
		}
		if got := Shapes(text, Mode{}); got != text {
			t.Errorf("Shapes(%q) = %q", text, got)
		}
	}
}

// The segment lengths bound each form: a first segment of 23 to 28 characters, a second of 6 or 7, a third of 27 or more, and exactly 84
// after mfa.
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
		if got := discord(text, discordStars); got != want {
			t.Errorf("discord(%q) = %q, not %q", text, got, want)
		}
	}
}

// The first segment counts only when it decodes to 17 to 20 ASCII digits; a segment one character past a whole base64 quantum is no
// base64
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

// Runs of candidate letters, of first segments with no second and of mfa. with no secret scan in time linear in the text
func TestDiscordScansLinear(t *testing.T) {
	text := strings.Repeat("MNOm", 50000) + strings.Repeat("M"+strings.Repeat("a", 23)+".", 20000) + strings.Repeat("mfa.", 20000)
	linearRun(t, "the scan of 780,000 candidate characters", func() {
		if got := discord(text, discordStars); got != text {
			t.Errorf("a text of candidate letters with no token changed")
		}
	})
}
