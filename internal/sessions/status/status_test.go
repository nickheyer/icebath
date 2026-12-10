package status

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/status"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// declared is a test store returning preset stats, errors, and health probe results.
type declared struct {
	sessions.Store
	stats   *sessionsv1.StatsResponse
	failed  error
	found   sessions.Probe
	latches bool
	latched bool
}

func (d *declared) Stores() map[string]sessions.Store { return map[string]sessions.Store{"sqlite": d} }

func (d *declared) Stats(context.Context, string) (*sessionsv1.StatsResponse, error) {
	if d.failed != nil {
		return nil, d.failed
	}
	return d.stats, nil
}

func (d *declared) Health() sessions.Health { return d }

func (d *declared) State() sessions.State {
	if d.latched {
		return sessions.StateCorrupt
	}
	return sessions.StateOK
}

func (d *declared) Probe(context.Context) sessions.Probe {
	d.latched = d.latched || d.latches
	return d.found
}

// reported returns the sessions section from a full status report for store.
func reported(t *testing.T, store *declared) status.Section {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	host := sessions.New(cfg, nil)
	host.Register(store)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	sections := report{sessions: host}.Sections(t.Context(), status.Ask{Config: cfg, Depth: status.Full})
	if len(sections) != 1 || sections[0].Name != status.Sessions {
		t.Fatalf("sections = %+v, want single sessions section", sections)
	}
	return sections[0]
}

// storeRow extracts the "Session store" row from section.
func storeRow(t *testing.T, section status.Section) status.Row {
	t.Helper()
	for _, row := range section.Rows {
		if row.Label == "Session store" {
			return row
		}
	}
	t.Fatalf("missing Session store row in %+v", section.Rows)
	return status.Row{}
}

// Verify store health reporting across healthy, uninitialized, unavailable, and corrupt states.
func TestStoreHealthReachesTheReport(t *testing.T) {
	stats := &sessionsv1.StatsResponse{Sessions: 2, Messages: 5}
	damaged := status.Row{Label: "Health", Value: "Damaged", Mark: status.Bad,
		Notes: []string{"Session store has structural damage. Run icebath sessions repair to fix it (creates a backup first)."}}
	for _, c := range []struct {
		name  string
		store *declared
		mark  status.Mark
		row   *status.Row
	}{
		{"healthy", &declared{found: sessions.Probe{Status: sessions.ProbeOK}}, status.Good, nil},
		{"no file yet", &declared{found: sessions.Probe{Status: sessions.ProbeOK, Detail: sessions.DetailUninitialized}}, status.Good, nil},
		{"unreadable", &declared{found: sessions.Probe{Status: sessions.ProbeDegraded, Detail: "SQLITE_BUSY"}}, status.Warn,
			&status.Row{Label: "Health", Value: "Unavailable, SQLITE_BUSY", Mark: status.Warn}},
		{"unreadable with control characters in the error", &declared{found: sessions.Probe{Status: sessions.ProbeDegraded,
			Detail: "SQLITE_\x1b[31mBUSY\r\U0000202E\U000E0041"}}, status.Warn,
			&status.Row{Label: "Health", Value: "Unavailable, SQLITE_BUSY", Mark: status.Warn}},
		{"unreadable for no reason given", &declared{found: sessions.Probe{Status: sessions.ProbeDegraded}}, status.Warn,
			&status.Row{Label: "Health", Value: "Unavailable", Mark: status.Warn}},
		{"found damaged by the probe", &declared{found: sessions.Probe{Status: sessions.ProbeDegraded, Detail: sessions.DetailCorrupt}},
			status.Bad, &damaged},
		{"latched before", &declared{latched: true, found: sessions.Probe{Status: sessions.ProbeDegraded, Detail: sessions.DetailCorrupt}},
			status.Bad, &damaged},
		{"latched with a probe that reads", &declared{latched: true, found: sessions.Probe{Status: sessions.ProbeOK}}, status.Bad, &damaged},
		{"latched by the probe itself", &declared{latches: true, found: sessions.Probe{Status: sessions.ProbeDegraded}}, status.Bad, &damaged},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.store.stats = stats
			row := storeRow(t, reported(t, c.store))
			if row.Mark != c.mark {
				t.Errorf("store row mark = %v, want %v", row.Mark, c.mark)
			}
			var health []status.Row
			for _, under := range row.Rows {
				if under.Label == "Health" {
					health = append(health, under)
				}
			}
			switch {
			case c.row == nil && len(health) > 0:
				t.Errorf("healthy store produced unexpected health rows: %+v", health)
			case c.row != nil && len(health) != 1:
				t.Errorf("health rows = %+v, want [%+v]", health, *c.row)
			case c.row != nil && (health[0].Value != c.row.Value || health[0].Mark != c.row.Mark ||
				strings.Join(health[0].Notes, "\n") != strings.Join(c.row.Notes, "\n")):
				t.Errorf("health row = %+v, want %+v", health[0], *c.row)
			}
		})
	}
}

// unsafe reports whether text contains terminal escape sequences, control characters, bidi overrides, or tag runes.
func unsafe(text string) bool {
	return strings.ContainsFunc(text, func(r rune) bool {
		return r < 0x20 && r != '\t' || r >= 0x7f && r <= 0x9f || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 ||
			r >= 0xe0000 && r <= 0xe007f
	})
}

// shown collects all labels, values, and notes recursively from rows.
func shown(rows []status.Row) []string {
	var out []string
	for _, row := range rows {
		out = append(out, row.Label, row.Value)
		out = append(out, row.Notes...)
		out = append(out, shown(row.Rows)...)
	}
	return out
}

// Verify that untrusted store strings (sources, paths, journal modes, errors) are sanitized to single safe lines.
func TestReportShowsStoreTextSafely(t *testing.T) {
	hostile := "\x1b[31m\x1b]0;x\x07\r\U0000202E\U000E0041"
	section := reported(t, &declared{found: sessions.Probe{Status: sessions.ProbeOK}, stats: &sessionsv1.StatsResponse{Sessions: 1,
		Sources: []*sessionsv1.SourceCount{{Source: "telegram" + hostile, Sessions: 1}}, Path: "/data/sessions" + hostile + ".db",
		JournalMode: "wal" + hostile}})
	all := strings.Join(shown(section.Rows), "\n")
	if unsafe(strings.ReplaceAll(all, "\n", " ")) {
		t.Errorf("sessions section contains unsafe characters: %q", all)
	}
	for _, want := range []string{"telegram", "/data/sessions .db", "wal"} {
		if !strings.Contains(all, want) {
			t.Errorf("sessions section %q missing %q", all, want)
		}
	}
	failed := reported(t, &declared{failed: errors.New("the file /data/\x1b[2Jsessions.db\r\U0000202E\U000E0041 is locked")})
	if notes := strings.Join(shown(failed.Rows), "\n"); unsafe(strings.ReplaceAll(notes, "\n", " ")) ||
		!strings.Contains(notes, "The file /data/sessions.db is locked.") {
		t.Errorf("unreadable store notes = %q", notes)
	}
}
