package board

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// What a cleanup removed
type Swept struct {
	Workspaces, Events, Logs int
}

// Removes the events of done and archived tasks older than events, logs older than logs, and the workspaces of archived tasks; zero keeps
func (s *Store) GC(ctx context.Context, events, logs time.Duration) (Swept, error) {
	if events < 0 || logs < 0 {
		return Swept{}, errors.New("A time to keep events or logs is zero or more, and zero keeps them all.")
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
		// A folder of this computer the task named is never the board's to remove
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
			// The record of a split stays, as the tasks it made name the task it split
			gone, err := t.Exec(`DELETE FROM task_events WHERE created_at < ? AND kind != ? AND `+
				`task_id IN (SELECT id FROM tasks WHERE status IN (?, ?))`, cutoff, EventDecomposed, Done, Archived)
			if err != nil {
				return err
			}
			n, err := gone.RowsAffected()
			swept.Events = int(n)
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
				log.Warn().Str("path", filepath.Join(s.logs(), entry.Name())).Err(err).Msg("An old log of a task could not be removed")
				continue
			}
			swept.Logs++
		}
	}
	return swept, nil
}

// Passes the write-ahead log into the file, at most every five minutes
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
		log.Debug().Str("board", s.slug).Err(err).Msg("A board's write-ahead log was not passed into its file")
		return
	}
	log.Debug().Str("board", s.slug).Int64("busy", busy).Int64("frames", frames).Int64("passed", passed).
		Msg("Passed a board's write-ahead log into its file")
}
