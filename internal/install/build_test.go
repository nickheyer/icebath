package install

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

// Sample commit hash and timestamp for build marker tests.
const builtCommit = "81488371a43149e1418ccf390a25df6283f9a5ee"

var builtTime = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// builtText prepends the runtime marker prefix to an ldflags payload.
func builtText(values string) string {
	return string(builtStart()) + values
}

func TestGivenOfReadsTheValuesARecipeGives(t *testing.T) {
	for _, c := range []struct {
		name, values string
		want         given
	}{
		{"all three", "v1.4.2," + builtCommit + ",2026-12-01T12:00:00Z,", given{"v1.4.2", builtCommit, builtTime}},
		{"prerelease", "v1.5.0-main.4," + builtCommit + ",,", given{version: "v1.5.0-main.4", commit: builtCommit}},
		{"version without v prefix", "1.4.2,,,", given{version: "v1.4.2"}},
		{"commit only (Nix style)", "," + builtCommit + ",,", given{commit: builtCommit}},
		{"SHA-256 commit", "," + strings.Repeat("ab", 32) + ",,", given{commit: strings.Repeat("ab", 32)}},
		{"short commit prefix", ",8148837,,", given{commit: "8148837"}},
		{"timestamp with timezone offset", ",,2026-12-01T04:00:00-08:00,", given{at: builtTime}},
		{"empty fields", ",,,", given{}},
		{"ignores trailing text after third comma", "v1.4.2,,,v9.9.9,", given{version: "v1.4.2"}},
	} {
		got, ok := givenOf([]byte(c.values))
		if !ok {
			t.Errorf("%s: failed to parse %q", c.name, c.values)
			continue
		}
		if got.version != c.want.version || got.commit != c.want.commit || !got.at.Equal(c.want.at) {
			t.Errorf("%s: parsed %q as %+v, want %+v", c.name, c.values, got, c.want)
		}
	}
}

func TestGivenOfRefusesWhatNoRecipeGives(t *testing.T) {
	for name, values := range map[string]string{
		"empty input":                "",
		"too few commas":             "v1.4.2," + builtCommit + ",",
		"invalid version":            "v1.4,,,",
		"version with leading space": " v1.4.2,,,",
		"commit shorter than 7 hex":  "v1.4.2,814883,,",
		"uppercase commit hash":      "v1.4.2," + strings.ToUpper(builtCommit) + ",,",
		"commit longer than 64 hex":  "v1.4.2," + strings.Repeat("ab", 33) + ",,",
		"invalid timestamp":          "v1.4.2,,yesterday,",
		"field exceeds max length":   strings.Repeat("1", builtValue+1) + ",,,",
		"false-positive prefix text": " is the word the value starts with",
	} {
		if got, ok := givenOf([]byte(values)); ok {
			t.Errorf("%s: unexpectedly parsed %q as %+v", name, values, got)
		}
	}
}

func TestScanMarksFindsWhatABuildWasGivenAndTheEpoch(t *testing.T) {
	text := "\x7fELF" + strings.Repeat("\x00", 4096) + builtText("v2.0.1,"+builtCommit+",2026-12-01T12:00:00Z,") + "trailing binary data" +
		strings.Repeat("\x90", 4096) + epochMark + "more binary data"
	found, err := scanMarks(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	if found.built == nil || found.built.version != "v2.0.1" || found.built.commit != builtCommit || !found.built.at.Equal(builtTime) {
		t.Errorf("parsed built metadata as %+v, want v2.0.1/%s", found.built, builtCommit)
	}
	if want := markOf([]byte(epochMark)).epoch; found.epoch != want || want <= 0 {
		t.Errorf("parsed epoch %d, want %d (> 0)", found.epoch, want)
	}
}

func TestScanMarksFindsNoneInBytesThatHoldNone(t *testing.T) {
	found, err := scanMarks(strings.NewReader(strings.Repeat("binary data without markers ", 100_000)))
	if err != nil {
		t.Fatal(err)
	}
	if found.built != nil || found.epoch != 0 {
		t.Errorf("unexpectedly found built=%+v epoch=%d in unmarked bytes", found.built, found.epoch)
	}
}

func TestScanMarksPassesAStartThatBeginsNoValue(t *testing.T) {
	text := builtText("false positive prefix, ") + strings.Repeat("x", 300) + builtText(","+builtCommit+",,")
	found, err := scanMarks(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	if found.built == nil || found.built.commit != builtCommit || found.built.version != "" {
		t.Errorf("parsed built metadata as %+v, want commit=%s", found.built, builtCommit)
	}
}

// Verify markers split across 1 MiB chunk boundaries are detected at every byte offset.
func TestScanMarksFindsAMarkCutByTheEndOfAPiece(t *testing.T) {
	const piece = 1 << 20
	value := builtText("v2.0.1," + builtCommit + ",2026-12-01T12:00:00Z,")
	for _, mark := range []string{value, epochMark} {
		for _, end := range []int{piece, 2 * piece} {
			for cut := 0; cut <= len(mark); cut++ {
				var data bytes.Buffer
				data.WriteString(strings.Repeat("\x01", end-cut))
				data.WriteString(mark)
				data.WriteString(strings.Repeat("\x02", piece/2))
				found, err := scanMarks(&data)
				if err != nil {
					t.Fatal(err)
				}
				if mark == value && (found.built == nil || found.built.version != "v2.0.1" || found.built.commit != builtCommit) {
					t.Fatalf("marker split with %d bytes before chunk boundary at %d parsed as %+v", cut, end, found.built)
				}
				if mark == epochMark && found.epoch <= 0 {
					t.Fatalf("epoch marker split with %d bytes before chunk boundary at %d was not found", cut, end)
				}
			}
		}
	}
}
