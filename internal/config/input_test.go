package config_test

import (
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// TestInputTextOpensANumberInItsUnit verifies the text and the unit tag a value opens in for editing: a share in percent, a size in its
// largest whole unit, a duration in typed form with the setting's unit as the tag, a plain count with no tag, a reference as written
// with no tag, and nothing for a setting that is neither a number nor a duration.
func TestInputTextOpensANumberInItsUnit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		setting   config.Setting
		value     any
		text, tag string
	}{
		{"share", config.Setting{Default: 0.5, Counts: config.Share}, 0.25, "25", "%"},
		{"size", config.Setting{Default: 0, Counts: config.Bytes}, 3221225472, "3", "GiB"},
		{"odd size", config.Setting{Default: 0, Counts: config.Bytes}, 1000, "1000", "bytes"},
		{"seconds", config.Setting{Default: 30 * time.Second}, 90, "90s", "s"},
		{"milliseconds", config.Setting{Default: 2 * time.Second, Unit: time.Millisecond}, 3600000, "1h", "ms"},
		{"days", config.Setting{Default: 24 * time.Hour, Unit: 24 * time.Hour}, 3, "3", "days"},
		{"counted", config.Setting{Default: 5, Counts: "lines"}, 7, "7", "lines"},
		{"plain", config.Setting{Default: 8080, Counts: config.Plain}, 9090, "9090", ""},
		{"reference", config.Setting{Default: 5, Counts: "lines"}, "${MAX_LINES}", "${MAX_LINES}", ""},
		{"unset", config.Setting{Default: 0, Counts: config.Bytes, Nullable: true}, nil, "", "bytes"},
		{"text", config.Setting{Default: "x"}, "y", "", ""},
	} {
		text, tag := tc.setting.InputText(tc.value)
		if text != tc.text || tag != tc.tag {
			t.Errorf("%s: InputText(%v) = %q, %q, want %q, %q", tc.name, tc.value, text, tag, tc.text, tc.tag)
		}
	}
}

// TestInputInCountsABareNumberInTheTag verifies that typed text and a number value both count in the tag a client sends back, that an
// empty tag takes the setting's own unit, and that a tag naming no unit of the kind is refused.
func TestInputInCountsABareNumberInTheTag(t *testing.T) {
	size := config.Setting{Title: "Size", Default: 0, Counts: config.Bytes}
	share := config.Setting{Title: "Share", Default: 0.5, Counts: config.Share}
	wait := config.Setting{Title: "Wait", Default: 30 * time.Second}
	for _, tc := range []struct {
		name    string
		setting config.Setting
		value   any
		tag     string
		want    any
	}{
		{"typed size", size, "3", "GiB", 3221225472},
		{"number size", size, 3, "GiB", 3221225472},
		{"size with its own unit", size, "2 MiB", "GiB", 2097152},
		{"bare size", size, "512", "", 512},
		{"typed share", share, "50", "", 0.5},
		{"number share with percent", share, 50, "%", 0.5},
		{"number share as written", share, 0.25, "", 0.25},
		{"minutes", wait, "2", "min", 120},
		{"number minutes", wait, 2, "min", 120},
		{"seconds", wait, "90", "", 90},
		{"typed duration", wait, "1m", "s", 60},
		{"reference", wait, "${WAIT}", "min", "${WAIT}"},
	} {
		got, err := tc.setting.InputIn(tc.value, tc.tag)
		if err != nil || got != tc.want {
			t.Errorf("%s: InputIn(%v, %q) = %v (%T), %v, want %v (%T)", tc.name, tc.value, tc.tag, got, got, err, tc.want, tc.want)
		}
	}
	if _, err := wait.InputIn("2", "parsecs"); err == nil {
		t.Error("InputIn with the tag parsecs took a duration, want it refused")
	}
	if _, err := size.InputIn("2", "furlongs"); err == nil {
		t.Error("InputIn with the tag furlongs took a size, want it refused")
	}
	if got, err := size.Input("2GiB"); err != nil || got != 2147483648 {
		t.Errorf("Input(2GiB) = %v, %v, want 2147483648", got, err)
	}
}

// TestInputTextAndInputInRoundTrip verifies that the text and tag a value opens in give the same value back.
func TestInputTextAndInputInRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		setting config.Setting
		value   any
	}{
		{config.Setting{Title: "Size", Default: 0, Counts: config.Bytes}, 3221225472},
		{config.Setting{Title: "Size", Default: 0, Counts: config.Bytes}, 1500},
		{config.Setting{Title: "Share", Default: 0.5, Counts: config.Share}, 0.35},
		{config.Setting{Title: "Wait", Default: 30 * time.Second}, 5400},
		{config.Setting{Title: "Wait", Default: 2 * time.Second, Unit: time.Millisecond}, 1500},
		{config.Setting{Title: "Lines", Default: 5, Counts: "lines"}, 12},
	} {
		text, tag := tc.setting.InputText(tc.value)
		got, err := tc.setting.InputIn(text, tag)
		if err != nil || got != tc.value {
			t.Errorf("%s %v opens as %q %q and comes back as %v, %v", tc.setting.Title, tc.value, text, tag, got, err)
		}
	}
}

// TestTheWordsOfSettingsFilesAreNoSectionKeys verifies that no top-level section takes the word /settings keeps for the settings files
// or for their check, as a fixed section or as a dynamic one.
func TestTheWordsOfSettingsFilesAreNoSectionKeys(t *testing.T) {
	for _, key := range []string{config.FilesTarget, config.CheckTarget, "Files"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("Register of a top-level section %s did not panic", key)
				}
			}()
			cfg := config.New(t.TempDir())
			defer cfg.Close()
			cfg.Register(config.Sections{{Key: key, Title: "Taken"}})
		}()
	}
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	cfg.Register(dynamic{{Key: config.CheckTarget, Title: "Taken"}})
	if err := cfg.CheckFollows(); err == nil {
		t.Error("CheckFollows took a dynamic top-level section named check")
	}
}

// dynamic registers its sections as a dynamic registrant.
type dynamic []config.Section

func (d dynamic) Sections(*config.Config) []config.Section {
	return d
}
