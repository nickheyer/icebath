package languages

import "github.com/nickheyer/icebath/internal/languages"

func Register(host *languages.Languages) *languages.Registry {
	registry := new(languages.Registry)
	host.Register(registry)
	return registry
}
