package server

import (
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/server"
)

// Offers names the sessions-only mode of this server in capability negotiation, so a window attached to it runs the schedules and chat
// apps the server leaves alone, and a client tells it from a full server.
func (s *service) Offers() server.Offers {
	if !s.gateway.ServesSessionsOnly() {
		return server.Offers{}
	}
	return server.Offers{Features: []string{gateway.SessionsOnlyFeature}}
}
