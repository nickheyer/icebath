package doctor

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Name of the store the plugin registers
const store = "sqlite"

// Size past which the write-ahead log of the database was not merged back for long
const longLog = 64 << 20

type checks struct {
	stores *sessions.Registry
}

func Register(registry *doctor.Registry, stores *sessions.Registry) {
	registry.Register(checks{stores: stores})
}

// What is checked of the database file, for a profile whose sessions are kept in it
func (c checks) Checks(cfg *config.Config) []doctor.Check {
	if !strings.EqualFold(strings.TrimSpace(cfg.GetString(sessionsconfig.Store)), store) {
		return nil
	}
	return []doctor.Check{
		{Name: "sessions.sqlite.place", Title: "Session database file", Area: doctor.AreaStorage, Order: 12, Run: c.place},
		{Name: "sessions.sqlite.log", Title: "Session database log", Area: doctor.AreaStorage, Order: 13, Run: c.log},
	}
}

// File of the database the settings name, empty when they name none that is whole
func file(cfg *config.Config) string {
	path := fsx.ExpandHome(strings.TrimSpace(cfg.GetString(sqliteconfig.Path)))
	if path == "" || !filepath.IsAbs(path) {
		return ""
	}
	return filepath.Clean(path)
}

// Whether the database is on a file system where its locks hold: one on a share in write-ahead mode is switched to the delete journal
func (c checks) place(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	path := file(cfg)
	if path == "" {
		return nil, nil
	}
	kind := doctor.Shared(filepath.Dir(path))
	if kind == "" || !strings.EqualFold(cfg.GetString(sqliteconfig.JournalMode), sqliteconfig.WAL) {
		return nil, nil
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "The session database is on a " + kind + " file system in write-ahead mode",
		Detail: path, Key: "shared-wal",
		Fix: "Set Journal mode to Delete in /settings under Session storage › SQLite and switch the database with Journal mode in " +
			"/storage, or keep the file on a disk of this computer: the write-ahead log is not safe across computers.",
		Repair: func(ctx context.Context) (string, error) {
			if err := cfg.Set(sqliteconfig.JournalMode, sqliteconfig.Delete); err != nil {
				return "", err
			}
			found, err := c.stores.Store(store)
			if err != nil {
				return "", err
			}
			var said []string
			err = found.Maintain(ctx, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_JOURNAL_MODE, Mode: sqliteconfig.Delete, Path: path},
				func(line string, _ sessions.Tone) { said = append(said, strings.TrimSpace(line)) })
			if err != nil {
				return "", err
			}
			return strings.Join(append([]string{"Set Journal mode to Delete."}, said...), " "), nil
		}}}, nil
}

// Whether the write-ahead log of the database was merged back lately: one grown large is merged back as the store is tidied
func (c checks) log(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	path := file(cfg)
	if path == "" {
		return nil, nil
	}
	info, err := os.Stat(path + "-wal")
	if err != nil || info.Size() < longLog {
		return nil, nil
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "The write-ahead log of the session database is large", Key: "long-log",
		Detail: strs.Size(float64(info.Size())), Fix: "It shrinks once no other process holds the database. Stop every other icebath of " +
			"this computer, then optimize the store in /storage or let the doctor do it.",
		Repair: func(ctx context.Context) (string, error) {
			found, err := c.stores.Store(store)
			if err != nil {
				return "", err
			}
			var said []string
			err = found.Maintain(ctx, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_OPTIMIZE},
				func(line string, _ sessions.Tone) { said = append(said, strings.TrimSpace(line)) })
			if err != nil {
				return "", err
			}
			return strings.Join(said, " "), nil
		}}}, nil
}
