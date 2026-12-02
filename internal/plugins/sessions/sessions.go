package sessions

import "github.com/nickheyer/icebath/v2/internal/sessions"

func Register(host *sessions.Sessions) *sessions.Registry {
	registry := new(sessions.Registry)
	host.Register(registry)
	return registry
}
