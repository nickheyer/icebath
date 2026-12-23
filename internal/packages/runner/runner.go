package runner

import (
	"context"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// How often PATH links and image-bundled programs are verified.
const upkeepEvery = time.Minute

type tending struct {
	packages *packages.Packages
}

// Register adds the package upkeep service to the runner host.
func Register(host *runner.Runner, pk *packages.Packages) {
	host.Register(tending{packages: pk})
}

// Sources returns nil because upkeep runs as a background service, not tracked jobs.
func (tending) Sources() []runner.Source {
	return nil
}

func (tending) Service() runner.Service {
	return runner.Service{Name: "programs", Title: "Programs on PATH",
		About: "Links installed program commands onto PATH, and installs the bundled programs in the image"}
}

// Start verifies PATH links and bundled programs immediately and then every upkeepEvery.
func (t tending) Start(ctx context.Context, _ *runner.Runner) error {
	t.packages.Upkeep(ctx)
	return runner.Every(ctx, func() time.Duration { return upkeepEvery }, func(ctx context.Context) error {
		t.packages.Upkeep(ctx)
		return nil
	})
}

// Unready returns any unresolved symlink or missing bundled program errors.
func (t tending) Unready() string {
	return strings.Join(t.packages.Trouble(), " ")
}
