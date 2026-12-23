package status

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/status"
)

// Changed rows strip userinfo, queries, and long path segments from URLs (both scalar and list items) while preserving other single-line text.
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
		t.Fatalf("report returned %+v", sections)
	}
	// Shared sections may also appear under Changed if overridden by environment variables.
	changed := sections[0].Rows[1]
	at := slices.IndexFunc(changed.Rows, func(row status.Row) bool { return row.Value == "svc" })
	if at < 0 {
		t.Fatalf("Changed rows = %+v, missing svc", changed.Rows)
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
			t.Errorf("%s = %q, want %q", label, got[label], want)
		}
		if strings.Contains(got[label], key) || strings.Contains(got[label], long) {
			t.Errorf("%s leaked key: %q", label, got[label])
		}
	}
	// String slices (from environment variables or pins) redact each URL item the same way.
	if got := shown(config.Setting{}, []string{"https://a.example.test/?key=" + key, "a plain word"}); got != "https://a.example.test/, a plain word" {
		t.Errorf("shown(slice) = %q", got)
	}
}

// A changed address is said as written, so a ${NAME} reference in it stays a name, and it keeps no password, query or fragment also
// when the reference stands for its host, its port, its scheme or its scheme and host together, which leave the written text no
// address Go parses; a pattern keeps every character, also one that names its scheme as written; and text that holds an address
// keeps all but its password.
func TestChangedAddressesWithAReferenceShowNoKey(t *testing.T) {
	const key = "fig5521"
	for value, want := range map[string]string{
		"http://user:" + key + "@localhost:${SVC_PORT}/v1?token=" + key: "http://localhost:${SVC_PORT}/v1",
		"https://user:" + key + "@${SVC_HOST}:8443":                     "https://${SVC_HOST}:8443",
		"${SVC_SCHEME}://user:" + key + "@svc.example.test/v1#" + key:   "${SVC_SCHEME}://svc.example.test/v1",
		"${SVC_BASE}/v1?token=" + key:                                   "${SVC_BASE}/v1",
		`^https?://(www\.)?svc\.example\.test/.*$`:                      `^https?://(www\.)?svc\.example\.test/.*$`,
		`^https://(www\.)?svc\.example\.test/.*$`:                       `^https://(www\.)?svc\.example\.test/.*$`,
		"curl http://user:" + key + "@svc.example.test/v1":              "curl http://***:***@svc.example.test/v1",
	} {
		for _, said := range []string{shown(config.Setting{}, value), shown(config.Setting{}, []any{value})} {
			if said != want || strings.Contains(said, key) {
				t.Errorf("shown(%q) = %q, want %q", value, said, want)
			}
		}
	}
	// A path that begins with a reference keeps its "?" and "#", which are no query or fragment in a path.
	paths := config.Setting{Key: "svc.logs", Default: []string{}, Path: &config.Path{Kind: config.PathFile}}
	if got, want := shown(paths, []any{"${SVC_HOME}/logs/app-?.log", "${SVC_HOME}/notes/#inbox.md"}),
		"${SVC_HOME}/logs/app-?.log, ${SVC_HOME}/notes/#inbox.md"; got != want {
		t.Errorf("shown(path setting) = %q, want %q", got, want)
	}
	if got, want := shown(paths, []string{"${SVC_HOME}/logs/app-?.log", "${SVC_HOME}/notes/#inbox.md"}),
		"${SVC_HOME}/logs/app-?.log, ${SVC_HOME}/notes/#inbox.md"; got != want {
		t.Errorf("shown(path setting, []string) = %q, want %q", got, want)
	}
	// An address is said with its host and path as written, not escaped again.
	if got, want := shown(config.Setting{}, "https://user:"+key+"@tg.example.test/bot{token}/straße?token="+key),
		"https://tg.example.test/bot{token}/straße"; got != want {
		t.Errorf("shown(placeholder address) = %q, want %q", got, want)
	}
}
