package cli

import "github.com/nickheyer/icebath/v2/internal/cli"

func Register(host *cli.CLI) *cli.Registry {
	registry := new(cli.Registry)
	host.Register(registry)
	return registry
}
