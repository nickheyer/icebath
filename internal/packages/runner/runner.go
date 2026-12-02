package runner

import (
	"context"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// How often the links of the commands and what the image pins are looked at again
const upkeepEvery = time.Minute

type tending struct {
	packages *packages.Packages
}

// Registers what the package manager keeps right while icebath runs, the programs the image carries installed and the commands linked
// onto PATH, as a service of the runner host
func Register(host *runner.Runner, pk *packages.Packages) {
	host.Register(tending{packages: pk})
}

// Runs started: none, keeping links is no run
func (tending) Sources() []runner.Source {
	return nil
}

func (tending) Service() runner.Service {
	return runner.Service{Name: "programs", Title: "Programs on PATH",
		About: "Links the commands of the programs icebath installed onto PATH, and in the image installs those it carries"}
}

// Looks at the links and, in the image, at the programs it carries as the service starts and every minute after
func (t tending) Start(ctx context.Context, _ *runner.Runner) error {
	t.packages.Upkeep(ctx)
	return runner.Every(ctx, func() time.Duration { return upkeepEvery }, func(ctx context.Context) error {
		t.packages.Upkeep(ctx)
		return nil
	})
}

// What the last look found wrong: commands that could not be linked, programs of the image that are missing
func (t tending) Unready() string {
	return strings.Join(t.packages.Trouble(), " ")
}
