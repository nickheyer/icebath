package runner

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

type tending struct {
	backup *backup.Backup
}

// Registers the work of backups while icebath runs, the restores of other icebaths taken up and the backups the schedule owes, as a
// service of the runner host
func Register(host *runner.Runner, bk *backup.Backup) {
	host.Register(tending{backup: bk})
}

// Runs started: none, the backups the schedule owes are no runs
func (tending) Sources() []runner.Source {
	return nil
}

func (tending) Service() runner.Service {
	return runner.Service{Name: "backups", Title: "Backups", About: "Takes the backups the schedule owes and takes up restores made elsewhere"}
}

func (t tending) Start(ctx context.Context, _ *runner.Runner) error {
	return t.backup.Tend(ctx)
}
