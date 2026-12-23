package server

import (
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// seenFor bounds how long cached model image-capability checks remain valid.
const seenFor = time.Minute

// seeing caches per-model image capability checks.
type seeing struct {
	mu    sync.Mutex
	known map[seeingKey]seen
}

// seeingKey identifies a cached image capability lookup by provider, model, and image input mode.
type seeingKey struct {
	provider, model, input string
}

type seen struct {
	takes bool
	at    time.Time
}

// takesImages reports whether the session's model accepts image attachments directly, caching local metadata lookups for seenFor.
func (a *Agent) takesImages(r *run, settings *config.Config, route provider.Route) bool {
	key := seeingKey{provider: route.Provider, model: route.Model, input: settings.GetString(agentconfig.ImageInput)}
	a.seeing.mu.Lock()
	if found, ok := a.seeing.known[key]; ok && time.Since(found.at) < seenFor {
		a.seeing.mu.Unlock()
		return found.takes
	}
	a.seeing.mu.Unlock()
	takes := a.helpers(r, settings, route).TakesImages(models.Offline(a.ctx))
	a.seeing.mu.Lock()
	defer a.seeing.mu.Unlock()
	if a.seeing.known == nil {
		a.seeing.known = map[seeingKey]seen{}
	}
	a.seeing.known[key] = seen{takes: takes, at: time.Now()}
	return takes
}
