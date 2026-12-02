package approvals

import "github.com/nickheyer/icebath/v2/internal/approvals"

func Register(host *approvals.Approvals) *approvals.Registry {
	registry := new(approvals.Registry)
	host.Register(registry)
	return registry
}
