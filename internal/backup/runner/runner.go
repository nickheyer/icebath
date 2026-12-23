package runner

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

type tending struct {
	backup *backup.Backup
}

// Register registers the background backup scheduler service with the runner host.
func Register(host *runner.Runner, bk *backup.Backup) {
	host.Register(tending{backup: bk})
}

// Sources returns nil because scheduled backups do not spawn agent runs.
func (tending) Sources() []runner.Source {
	return nil
}

func (tending) Service() runner.Service {
	return runner.Service{Name: "backups", Title: "Backups", About: "Runs scheduled backups and applies pending external restores"}
}

func (t tending) Start(ctx context.Context, _ *runner.Runner) error {
	return t.backup.Tend(ctx)
}
