package runner

import "github.com/nickheyer/icebath/v2/internal/runner"

func Register(host *runner.Runner) *runner.Registry {
	registry := new(runner.Registry)
	host.Register(registry)
	return registry
}
