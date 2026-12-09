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

// declared is a store that answers the stats, the failure and the health a test gives it. With latches set, its probe latches the state
// the way the SQLite store latches a file whose probe read met structural damage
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

// reported returns the sessions section of the full report, over the store as the storage that the settings select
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
		t.Fatalf("the full report has the sections %+v, want the sessions section alone", sections)
	}
	return sections[0]
}

// storeRow returns the session store row of the sessions section
func storeRow(t *testing.T, section status.Section) status.Row {
	t.Helper()
	for _, row := range section.Rows {
		if row.Label == "Session store" {
			return row
		}
	}
	t.Fatalf("the sessions section has no session store row: %+v", section.Rows)
	return status.Row{}
}

// The store health reaches the full report: a store that this process latched as damaged, or whose probe found damage, is marked bad
// with a Damaged row that says how to repair it, a store the probe can't read is marked as a warning with the kind of error, and a
// healthy store or one with no file yet adds no row. The probe runs before the state is read, so a probe that latches the state counts
func TestStoreHealthReachesTheReport(t *testing.T) {
	stats := &sessionsv1.StatsResponse{Sessions: 2, Messages: 5}
	damaged := status.Row{Label: "Health", Value: "Damaged", Mark: status.Bad,
		Notes: []string{"The session store has structural damage. Run icebath sessions repair to fix it, which makes a backup first."}}
	for _, c := range []struct {
		name  string
		store *declared
		mark  status.Mark
		row   *status.Row
	}{
		{"healthy", &declared{found: sessions.Probe{Status: sessions.ProbeOK}}, status.Good, nil},
		{"no file yet", &declared{found: sessions.Probe{Status: sessions.ProbeOK, Detail: sessions.DetailUninitialized}}, status.Good, nil},
		{"unreadable", &declared{found: sessions.Probe{Status: sessions.ProbeDegraded, Detail: "SQLITE_BUSY"}}, status.Warn,
			&status.Row{Label: "Health", Value: "Can't be read right now, SQLITE_BUSY", Mark: status.Warn}},
		{"unreadable with control characters in the error", &declared{found: sessions.Probe{Status: sessions.ProbeDegraded,
			Detail: "SQLITE_\x1b[31mBUSY\r\U0000202E\U000E0041"}}, status.Warn,
			&status.Row{Label: "Health", Value: "Can't be read right now, SQLITE_BUSY", Mark: status.Warn}},
		{"unreadable for no reason given", &declared{found: sessions.Probe{Status: sessions.ProbeDegraded}}, status.Warn,
			&status.Row{Label: "Health", Value: "Can't be read right now", Mark: status.Warn}},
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
				t.Errorf("the session store row is marked %v, want %v", row.Mark, c.mark)
			}
			var health []status.Row
			for _, under := range row.Rows {
				if under.Label == "Health" {
					health = append(health, under)
				}
			}
			switch {
			case c.row == nil && len(health) > 0:
				t.Errorf("a store in good health has the health rows %+v", health)
			case c.row != nil && len(health) != 1:
				t.Errorf("the session store has the health rows %+v, want %+v alone", health, *c.row)
			case c.row != nil && (health[0].Value != c.row.Value || health[0].Mark != c.row.Mark ||
				strings.Join(health[0].Notes, "\n") != strings.Join(c.row.Notes, "\n")):
				t.Errorf("the session store has the health row %+v, want %+v", health[0], *c.row)
			}
		})
	}
}

// unsafe reports whether shown text has an escape sequence, a control character other than a tab, a carriage return, a bidi control or
// a TAG character
func unsafe(text string) bool {
	return strings.ContainsFunc(text, func(r rune) bool {
		return r < 0x20 && r != '\t' || r >= 0x7f && r <= 0x9f || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 ||
			r >= 0xe0000 && r <= 0xe007f
	})
}

// shown returns the labels, values and notes of the rows and every row under them
func shown(rows []status.Row) []string {
	var out []string
	for _, row := range rows {
		out = append(out, row.Label, row.Value)
		out = append(out, row.Notes...)
		out = append(out, shown(row.Rows)...)
	}
	return out
}

// The text the store reports, which can quote a stored source, a path from the settings or an error, shows on one line in the report
// with no escape sequence, carriage return, bidi control or TAG character, and the words around them stay
func TestReportShowsStoreTextSafely(t *testing.T) {
	hostile := "\x1b[31m\x1b]0;x\x07\r\U0000202E\U000E0041"
	section := reported(t, &declared{found: sessions.Probe{Status: sessions.ProbeOK}, stats: &sessionsv1.StatsResponse{Sessions: 1,
		Sources: []*sessionsv1.SourceCount{{Source: "telegram" + hostile, Sessions: 1}}, Path: "/data/sessions" + hostile + ".db",
		JournalMode: "wal" + hostile}})
	all := strings.Join(shown(section.Rows), "\n")
	if unsafe(strings.ReplaceAll(all, "\n", " ")) {
		t.Errorf("the sessions section shows %q", all)
	}
	for _, want := range []string{"telegram", "/data/sessions .db", "wal"} {
		if !strings.Contains(all, want) {
			t.Errorf("the sessions section shows %q, without %q", all, want)
		}
	}
	failed := reported(t, &declared{failed: errors.New("the file /data/\x1b[2Jsessions.db\r\U0000202E\U000E0041 is locked")})
	if notes := strings.Join(shown(failed.Rows), "\n"); unsafe(strings.ReplaceAll(notes, "\n", " ")) ||
		!strings.Contains(notes, "The file /data/sessions.db is locked.") {
		t.Errorf("a store that can't be read shows %q", notes)
	}
}
