package status

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/status"
)

// The Changed rows give each address without its user info, its query and its long path segments, alone and in a list, and every other
// text on one line as it is written
func TestChangedAddressesShowNoKey(t *testing.T) {
	const key = "fig5521"
	long := strings.Repeat("t", 40)
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: "svc", Title: "Service", Settings: []config.Setting{
		{Key: "svc.address", Title: "Address", Default: "", Empty: true, Starts: []string{"http://", "https://", "ws://", "wss://"}},
		{Key: "svc.hook", Title: "Hook", Default: "", Empty: true},
		{Key: "svc.mirrors", Title: "Mirrors", Default: []string{}},
		{Key: "svc.note", Title: "Note", Default: "", Empty: true},
		{Key: "svc.listen", Title: "Listen", Default: "", Empty: true},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	for setting, value := range map[string]any{
		"svc.address": "wss://user:" + key + "@svc.example.test:8443/v1/socket?token=" + key + "#" + key,
		"svc.hook":    "https://hooks.example.test/in/" + long,
		"svc.mirrors": []string{"https://a.example.test/feed?key=" + key, "http://u:" + key + "@b.example.test:81/feed", "a plain word"},
		"svc.note":    "two  lines\nof words",
		"svc.listen":  "127.0.0.1:8443",
	} {
		if err := cfg.Set(setting, value); err != nil {
			t.Fatalf("set %s: %v", setting, err)
		}
	}
	sections := report{}.Sections(t.Context(), status.Ask{Config: cfg, Depth: status.Full})
	if len(sections) != 1 || len(sections[0].Rows) != 2 || sections[0].Rows[1].Label != "Changed" {
		t.Fatalf("the report gave %+v", sections)
	}
	// The sections that every settings folder has may show as changed too, when this computer's variables set them
	changed := sections[0].Rows[1]
	at := slices.IndexFunc(changed.Rows, func(row status.Row) bool { return row.Value == "svc" })
	if at < 0 {
		t.Fatalf("the Changed row lists %+v", changed.Rows)
	}
	got := map[string]string{}
	for _, row := range changed.Rows[at].Rows {
		got[row.Label] = row.Value
	}
	for label, want := range map[string]string{
		"Address": "wss://svc.example.test:8443/v1/socket",
		"Hook":    "https://hooks.example.test/in/***",
		"Mirrors": "https://a.example.test/feed, http://b.example.test:81/feed, a plain word",
		"Note":    "two lines of words",
		"Listen":  "127.0.0.1:8443",
	} {
		if got[label] != want {
			t.Errorf("%s reads %q, want %q", label, got[label], want)
		}
		if strings.Contains(got[label], key) || strings.Contains(got[label], long) {
			t.Errorf("%s shows the key: %q", label, got[label])
		}
	}
	// A list of text, as a variable or a pin may give one, shows each item the same way
	if got := shown([]string{"https://a.example.test/?key=" + key, "a plain word"}); got != "https://a.example.test/, a plain word" {
		t.Errorf("a list of text reads %q", got)
	}
}
