package board

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Swept counts resources deleted by Store.GC.
type Swept struct {
	Workspaces, Events, Logs int
}

// GC deletes workspaces of archived tasks, events of finished tasks older than events, and logs older than logs. A zero age keeps them.
func (s *Store) GC(ctx context.Context, events, logs time.Duration) (Swept, error) {
	if events < 0 || logs < 0 {
		return Swept{}, errors.New("Retention durations must be zero or positive (zero disables pruning).")
	}
	var swept Swept
	archived, err := s.Tasks(ctx, Filter{Status: Archived})
	if err != nil {
		return Swept{}, err
	}
	for _, task := range archived {
		path := task.Workspace.Path
		if path == "" && task.Workspace.Kind == Scratch {
			path = filepath.Join(s.workspaces(), task.ID)
		}
		// Never delete user-specified dir workspaces.
		if path == "" || task.Workspace.Kind == Dir || !fsx.IsDir(path) {
			continue
		}
		s.cleanup(ctx, task.ID)
		if !fsx.Lexists(path) {
			swept.Workspaces++
		}
	}
	if events > 0 {
		cutoff := time.Now().Add(-events).Unix()
		err := s.write(ctx, func(t *tx) error {
			// The highest pruned ID is kept, so a follower resuming from a cursor below it is told it missed events (Resumes).
			var pruned int64
			if err := t.QueryRow(`SELECT MAX(COALESCE((SELECT MAX(id) FROM task_events WHERE created_at < ? AND kind != ? AND task_id IN `+
				`(SELECT id FROM tasks WHERE status IN (?, ?))), 0), COALESCE((SELECT MAX(event_id) FROM task_removals WHERE created_at < ?), 0))`,
				cutoff, EventDecomposed, Done, Archived, cutoff).Scan(&pruned); err != nil {
				return err
			}
			if pruned > 0 {
				if _, err := t.Exec(`INSERT INTO board_meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET `+
					`value = MAX(CAST(value AS INTEGER), CAST(excluded.value AS INTEGER))`, metaHorizon, pruned); err != nil {
					return err
				}
			}
			// Retain decomposition events so child tasks keep their origin record.
			gone, err := t.Exec(`DELETE FROM task_events WHERE created_at < ? AND kind != ? AND `+
				`task_id IN (SELECT id FROM tasks WHERE status IN (?, ?))`, cutoff, EventDecomposed, Done, Archived)
			if err != nil {
				return err
			}
			n, err := gone.RowsAffected()
			if err != nil {
				return err
			}
			// The deleted events of tasks removed from the board age out with the rest.
			removed, err := t.Exec(`DELETE FROM task_removals WHERE created_at < ?`, cutoff)
			if err != nil {
				return err
			}
			m, err := removed.RowsAffected()
			swept.Events = int(n + m)
			return err
		})
		if err != nil {
			return swept, err
		}
	}
	if logs > 0 {
		cutoff := time.Now().Add(-logs)
		entries, err := os.ReadDir(s.logs())
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return swept, err
		}
		for _, entry := range entries {
			info, err := entry.Info()
			if err != nil || !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) {
				continue
			}
			if err := os.Remove(filepath.Join(s.logs(), entry.Name())); err != nil {
				log.Warn().Str("path", filepath.Join(s.logs(), entry.Name())).Err(err).Msg("Failed to remove old task log")
				continue
			}
			swept.Logs++
		}
	}
	return swept, nil
}

// Checkpoint runs a passive WAL checkpoint at most once every five minutes.
func (s *Store) Checkpoint(ctx context.Context) {
	s.mu.Lock()
	if time.Since(s.checkpointed) < 5*time.Minute {
		s.mu.Unlock()
		return
	}
	s.checkpointed = time.Now()
	s.mu.Unlock()
	var busy, frames, passed int64
	err := s.read(ctx, func(q sqlitex.Querier) error {
		return q.QueryRowContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &frames, &passed)
	})
	if err != nil {
		log.Debug().Str("board", s.slug).Err(err).Msg("Failed to checkpoint board WAL")
		return
	}
	log.Debug().Str("board", s.slug).Int64("busy", busy).Int64("frames", frames).Int64("passed", passed).
		Msg("Checkpointed board WAL")
}
