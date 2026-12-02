package redaction

import "github.com/nickheyer/icebath/v2/internal/tools/redact"

func Register(host *redact.Redaction) *redact.Registry {
	registry := new(redact.Registry)
	host.Register(registry)
	return registry
}
