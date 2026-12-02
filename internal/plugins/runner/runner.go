package runner

import "github.com/nickheyer/icebath/internal/runner"

func Register(host *runner.Runner) *runner.Registry {
	registry := new(runner.Registry)
	host.Register(registry)
	return registry
}
