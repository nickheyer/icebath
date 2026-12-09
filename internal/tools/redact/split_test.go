package redact

import (
	"encoding/base64"
	"strings"
	"testing"
)

// A mask that keeps nothing of what it was given, as a pass at a safety boundary masks
func starMask(string) string {
	return "***"
}

// Invisible characters a token can be split by, made from their code points so the source shows them
var (
	zeroWidth     = string(rune(0x200b))
	byteOrder     = string(rune(0xfeff))
	lineSeparator = string(rune(0x2028))
)

// The shadow takes out whole escape sequences, 7 and 8 bit CSI, nF, SS2 and SS3 with their character and the cursor escapes, and lone
// control and zero width characters, and maps every rune it keeps back to the original; an orphan ESC is noise alone
func TestShadeTakesOutNoise(t *testing.T) {
	for text, want := range map[string]string{
		"\x1b[32mabc\x1b[0m":         "abc",
		"\x1b[38;5;200mab\x1b[?25h":  "ab",
		"\u009b31mab\u009b0m":        "ab",
		"a\x1b(Bb\x1b[mc":            "abc",
		"a\x1b7b\x1b8c\x1bMd\x1bOAe": "abcde",
		"a\x1b=b\x1b>c":              "abc",
		"a\x1bNOT b":                 "aT b",
		"a" + zeroWidth + "b" + byteOrder + "c" + lineSeparator + "d\x7fe": "abcde",
		"a\x1b":        "a",
		"a\x1b[":       "a[",
		"a\x1b[12":     "a[12",
		"plain é text": "plain é text",
	} {
		sh := shade(text)
		if sh.text != want {
			t.Errorf("shade(%q) = %q, not %q", text, sh.text, want)
			continue
		}
		o := textRunes(text)
		for i, at := range sh.orig {
			if o.r[at] != sh.r[i] || sh.noise[at] {
				t.Errorf("shade(%q) maps rune %d to %d", text, i, at)
			}
		}
	}
}

// Overlapping spans merge, a merged span plain only when every part is
func TestUnionMergesOverlaps(t *testing.T) {
	got := union([]span{{5, 9, true}, {0, 3, false}, {2, 6, true}, {9, 12, true}, {10, 11, false}})
	want := []span{{0, 9, false}, {9, 12, false}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("union gave %v", got)
	}
}

// A token wrapped in colour codes masks and keeps the codes, a CSI inside a token masks both fragments, and the noise is taken out of what
// the mask is given; every shape pass in force gives the same
func TestColouredTokensMask(t *testing.T) {
	body := strings.Repeat("a", 24)
	for _, wrap := range [][2]string{{"\x1b[32m", "\x1b[0m"}, {"\x1b[38;5;200m", "\x1b[?25h"}, {"\u009b31m", "\u009b0m"}} {
		text := wrap[0] + "sk-" + body + wrap[1]
		if got := maskSplit(text, spanMask, inForce()); got != wrap[0]+"<sk-"+body+">"+wrap[1] {
			t.Errorf("maskSplit(%q) = %q", text, got)
		}
		if got := prefixPass(text, starMask); got != wrap[0]+"***"+wrap[1] {
			t.Errorf("prefixPass(%q) = %q", text, got)
		}
		if got := Shapes(text, Mode{Force: true}); strings.Contains(got, body[:12]) || !strings.HasPrefix(got, wrap[0]) ||
			!strings.HasSuffix(got, wrap[1]) {
			t.Errorf("Shapes(%q) = %q", text, got)
		}
	}
	text := "sk-" + strings.Repeat("a", 12) + "\x1b[31m" + strings.Repeat("b", 12)
	if got := maskSplit(text, spanMask, inForce()); got != "<sk-"+strings.Repeat("a", 12)+strings.Repeat("b", 12)+">" {
		t.Errorf("maskSplit(%q) = %q", text, got)
	}
	if got := prefixPass(text, starMask); got != "***" {
		t.Errorf("prefixPass(%q) = %q", text, got)
	}
	if got := Shapes(text, Mode{Force: true}); strings.Contains(got, strings.Repeat("a", 12)) || strings.Contains(got, strings.Repeat("b", 12)) {
		t.Errorf("Shapes(%q) = %q", text, got)
	}
}

// A token whose split part runs to a line break masks that part and keeps the next line; a coloured token before a line break masks; a
// complete token before a line break is the contiguous pass's and never takes the next line in; every shape pass in force gives the same
func TestSplitTokensStopAtLineBreaks(t *testing.T) {
	head, mid := "sk-"+strings.Repeat("a", 15), strings.Repeat("b", 25)
	for _, eol := range []string{"\n", "\x1b[0m\r\n"} {
		text := head + "\x1b" + mid + eol + "button [ref=e3]"
		if got := prefixPass(text, starMask); got != "***"+eol+"button [ref=e3]" {
			t.Errorf("prefixPass(%q) = %q", text, got)
		}
		if got := Shapes(text, Mode{Force: true}); strings.Contains(got, mid) || !strings.HasSuffix(got, eol+"button [ref=e3]") {
			t.Errorf("Shapes(%q) = %q", text, got)
		}
	}
	body := strings.Repeat("a", 24)
	for _, after := range []string{"\x1b[0m", ""} {
		text := "\x1b[32msk-" + body + after + "\nbutton [ref=e3]"
		if got := prefixPass(text, starMask); got != "\x1b[32m***"+after+"\nbutton [ref=e3]" {
			t.Errorf("prefixPass(%q) = %q", text, got)
		}
		if got := Shapes(text, Mode{Force: true}); strings.Contains(got, body[:12]) || !strings.HasPrefix(got, "\x1b[32msk-") ||
			!strings.HasSuffix(got, after+"\nbutton [ref=e3]") {
			t.Errorf("Shapes(%q) = %q", text, got)
		}
	}
	token := "ghp_" + strings.Repeat("F", 29)
	text := token + "\x1b[0m\nbutton [ref=e3]"
	if got := maskSplit(text, spanMask, inForce()); got != text {
		t.Errorf("the split pass took a complete token: %q", got)
	}
	if got := prefixPass(text, starMask); got != "***\x1b[0m\nbutton [ref=e3]" {
		t.Errorf("prefixPass(%q) = %q", text, got)
	}
	if got := Shapes(text, Mode{Force: true}); strings.Contains(got, strings.Repeat("F", 20)) || !strings.HasSuffix(got, "\x1b[0m\nbutton [ref=e3]") {
		t.Errorf("Shapes(%q) = %q", text, got)
	}
}

// Prose stays as it is: an orphan ESC never turns later live text into noise, a coloured word that only starts like a token is no token,
// and a split token that runs into a KEY= name is left whole. The first two keep through every shape pass in force too
func TestSplitKeepsProse(t *testing.T) {
	for i, text := range []string{
		"sk-aaaaa\x1bNOT TOKEN, prose!\x1b[31mbbbbbbbbbb end",
		"\x1b[1mbold\x1b[0m plain \x1b[32msk-learn\x1b[0m",
		"PASSWORD=sk-\x1b[0maaaaaaaaaaaa=",
	} {
		if got := prefixPass(text, starMask); got != text {
			t.Errorf("prefixPass(%q) = %q", text, got)
		}
		if got := Shapes(text, Mode{Force: true}); i < 2 && got != text {
			t.Errorf("Shapes(%q) = %q", text, got)
		}
	}
}

// An escape that is no CSI before a token glues a letter to its head, tput sgr0's ESC ( B ESC [ m, the cursor escapes and SS3 alike, and
// the token still masks, in the prefix pass, every shape pass in force and the egress scrub
func TestNonCSIEscapesBeforeATokenMask(t *testing.T) {
	body := strings.Repeat("Q", 40)
	for _, seq := range []string{"\x1b(B\x1b[m", "\x1b(B", "\x1b7", "\x1b8", "\x1bM", "\x1bOA"} {
		text := "\x1b[31mOPENAI key:" + seq + "sk-proj-" + body
		for pass, got := range map[string]string{
			"prefixPass": prefixPass(text, starMask), "Shapes": Shapes(text, Mode{Force: true}), "Egress": Egress("", text, false, false),
		} {
			if strings.Contains(got, body[:12]) {
				t.Errorf("%s(%q) = %q", pass, text, got)
			}
		}
	}
}

// A Grafana Cloud token split by a zero width character or an escape masks its base64 tail, padding and + included, and keeps what
// follows, in the prefix pass and every shape pass in force
func TestSplitGrafanaCloudTokenMasks(t *testing.T) {
	for _, payload := range []string{`{"o":"1234567","n":"stack-xx","k":"Zq9"}`, `{"o":"1","n":"stack-x","k":"k>>"}`} {
		token := "glc_" + base64.StdEncoding.EncodeToString([]byte(payload))
		for _, split := range []string{zeroWidth, "\x1b", "\x1b[32m"} {
			text := token[:30] + split + token[30:] + " done"
			for _, got := range []string{prefixPass(text, starMask), Shapes(text, Mode{Force: true})} {
				if strings.Contains(got, token[30:len(token)-4]) || !strings.HasSuffix(got, " done") {
					t.Errorf("a split %q gave %q", token, got)
				}
			}
		}
	}
}

// A token that a skipped or shorter match overlaps still masks: one after a skipped glued field on the line before, one after a glued
// field mid line, one inside the tail of a refresh token match, and one past a match an earlier one holds. Every shape pass in force
// masks each, and so does a read of a secret file, whose marks keep only a vendor label
func TestOverlappingMatchesMask(t *testing.T) {
	g1 := "1//" + "0aS42YiA" + zeroWidth + "3ML0Entm5qgXXDNJHdAq"
	glc := "gl" + "c_PUxeylAbudU5oacBSIskLkgtDcQ"
	masked := func(text string, fragments ...string) {
		t.Helper()
		for _, m := range []Mode{{Force: true}, {Force: true, Read: true, Secret: true}} {
			got := Shapes(text, m)
			for _, fragment := range fragments {
				if strings.Contains(got, fragment) {
					t.Errorf("Shapes(%q, %+v) = %q keeps %q", text, m, got, fragment)
				}
			}
		}
	}
	for _, sep := range []string{"\n", "\t", "\r\n"} {
		for _, glued := range []string{"my-sk-learn-config.", "log-sk-abc.", "my-sk-a."} {
			masked("my-sk-learn-config."+g1+sep+glued+glc+"\rx5\n", "3ML0Entm5qgX", "AbudU5oacBSI")
		}
	}
	masked("x-sk-\tAKIAVji9tEIWRoJv\rxreYspK8jfM1oKkDiyAATZxx2SuQm"+"my-sk-learn-config."+g1+"\nmy-sk-learn-config."+glc+"\rx5\n",
		"AbudU5oacBSI")
	for _, split := range []string{"", zeroWidth} {
		refresh := "1//" + "0zHbvuQAXdRVU" + split + "aPFrEcBpQOSnacj0hfv"
		masked("x "+refresh+"log-sk-abc.gl"+"c_dwWJmRyYkVqZMvgdmIT53yB end", "dwWJmRyYkVqZ")
	}
	for _, refresh := range []string{g1, "1//" + "0zHbvuQAXdRVUaPFrEcBpQOSnacj0hfv"} {
		sk := "sk-" + "proj-Ab3dEf6hIj9kLm2nOp5qRs8tUv-" + "hf_" + "AbCdEfGhIjKlMnOpQrStUvWxYz123456-xy_"
		masked("x "+sk+refresh+" end", refresh[12:24])
	}
}

// Many short glued candidates, each skipped, keep the text as it is in time linear in it, in the prefix pass and every shape pass in force
func TestManyGluedLinesStayLinear(t *testing.T) {
	text := strings.Repeat("my-sk-a.\n", 11112)
	linearRun(t, "the prefix pass over 11,112 glued lines", func() {
		if got := prefixPass(text, Ends); got != text {
			t.Errorf("the glued lines changed")
		}
	})
	linearRun(t, "the shape passes over 11,112 glued lines", func() {
		if got := Shapes(text, Mode{Force: true}); got != text {
			t.Errorf("the shape passes changed the glued lines")
		}
	})
}
