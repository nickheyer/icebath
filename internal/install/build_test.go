package install

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

// A commit as a build is given one, and the time of it
const builtCommit = "81488371a43149e1418ccf390a25df6283f9a5ee"

var builtTime = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// The value a recipe gives a build with -X, its start put together as the program puts it together
func builtText(values string) string {
	return string(builtStart()) + values
}

func TestGivenOfReadsTheValuesARecipeGives(t *testing.T) {
	for _, c := range []struct {
		name, values string
		want         given
	}{
		{"all three", "v1.4.2," + builtCommit + ",2026-12-01T12:00:00Z,", given{"v1.4.2", builtCommit, builtTime}},
		{"a prerelease", "v1.5.0-main.4," + builtCommit + ",,", given{version: "v1.5.0-main.4", commit: builtCommit}},
		{"a version with no v", "1.4.2,,,", given{version: "v1.4.2"}},
		{"the commit alone, as Nix gives it", "," + builtCommit + ",,", given{commit: builtCommit}},
		{"a commit of SHA-256", "," + strings.Repeat("ab", 32) + ",,", given{commit: strings.Repeat("ab", 32)}},
		{"the first digits of a commit", ",8148837,,", given{commit: "8148837"}},
		{"a time with an offset", ",,2026-12-01T04:00:00-08:00,", given{at: builtTime}},
		{"nothing", ",,,", given{}},
		{"what follows the third comma is not the value's", "v1.4.2,,,v9.9.9,", given{version: "v1.4.2"}},
	} {
		got, ok := givenOf([]byte(c.values))
		if !ok {
			t.Errorf("%s: %q was not read", c.name, c.values)
			continue
		}
		if got.version != c.want.version || got.commit != c.want.commit || !got.at.Equal(c.want.at) {
			t.Errorf("%s: %q read as %+v, not %+v", c.name, c.values, got, c.want)
		}
	}
}

func TestGivenOfRefusesWhatNoRecipeGives(t *testing.T) {
	for name, values := range map[string]string{
		"no values":                  "",
		"two commas":                 "v1.4.2," + builtCommit + ",",
		"a version that is none":     "v1.4,,,",
		"a version with a space":     " v1.4.2,,,",
		"a commit of six digits":     "v1.4.2,814883,,",
		"a commit in capitals":       "v1.4.2," + strings.ToUpper(builtCommit) + ",,",
		"a commit longer than any":   "v1.4.2," + strings.Repeat("ab", 33) + ",,",
		"a time that is none":        "v1.4.2,,yesterday,",
		"a value longer than any is": strings.Repeat("1", builtValue+1) + ",,,",
		"text that only starts so":   " is the word the value starts with",
	} {
		if got, ok := givenOf([]byte(values)); ok {
			t.Errorf("%s: %q read as %+v", name, values, got)
		}
	}
}

func TestScanMarksFindsWhatABuildWasGivenAndTheEpoch(t *testing.T) {
	text := "\x7fELF" + strings.Repeat("\x00", 4096) + builtText("v2.0.1,"+builtCommit+",2026-12-01T12:00:00Z,") + "the next text of the program" +
		strings.Repeat("\x90", 4096) + epochMark + "more of the program"
	found, err := scanMarks(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	if found.built == nil || found.built.version != "v2.0.1" || found.built.commit != builtCommit || !found.built.at.Equal(builtTime) {
		t.Errorf("what the build was given read as %+v", found.built)
	}
	if want := markOf([]byte(epochMark)).epoch; found.epoch != want || want <= 0 {
		t.Errorf("the epoch read as %d, and the mark alone as %d", found.epoch, want)
	}
}

func TestScanMarksFindsNoneInBytesThatHoldNone(t *testing.T) {
	found, err := scanMarks(strings.NewReader(strings.Repeat("a program with no mark ", 100_000)))
	if err != nil {
		t.Fatal(err)
	}
	if found.built != nil || found.epoch != 0 {
		t.Errorf("found %+v and the epoch %d in bytes that hold neither", found.built, found.epoch)
	}
}

func TestScanMarksPassesAStartThatBeginsNoValue(t *testing.T) {
	text := builtText("is how the value starts, ") + strings.Repeat("x", 300) + builtText(","+builtCommit+",,")
	found, err := scanMarks(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	if found.built == nil || found.built.commit != builtCommit || found.built.version != "" {
		t.Errorf("what the build was given read as %+v", found.built)
	}
}

// A mark is found wherever the end of a piece cuts it: at every place across the end of the first piece and of the second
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
					t.Fatalf("a value with %d of its bytes before the end of a piece at %d read as %+v", cut, end, found.built)
				}
				if mark == epochMark && found.epoch <= 0 {
					t.Fatalf("an epoch mark with %d of its bytes before the end of a piece at %d was not found", cut, end)
				}
			}
		}
	}
}
