package server

import (
	"context"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// How long what was found of whether a model takes images holds, so a helper model set to see images later is followed
const seenFor = time.Minute

// Whether each model takes the images of a message as they are, as last found out
type seeing struct {
	mu    sync.Mutex
	known map[seeingKey]seen
}

// What whether a model takes images depends on: the model and how the settings say images reach it
type seeingKey struct {
	provider, model, input, sees string
}

type seen struct {
	takes bool
	at    time.Time
}

// Whether the session's model takes the images a message attaches as they are, which the state its windows read says, so a window sends
// the pages of a PDF as images or as their text. Found out once a minute for each model and setting of images at most, as that may ask a
// model server of this computer, and never for longer than three seconds
func (a *Agent) takesImages(r *run, settings *config.Config, route provider.Route) bool {
	key := seeingKey{provider: route.Provider, model: route.Model, input: settings.GetString(agentconfig.ImageInput),
		sees: settings.GetString(agentconfig.SupportsVision)}
	a.seeing.mu.Lock()
	if found, ok := a.seeing.known[key]; ok && time.Since(found.at) < seenFor {
		a.seeing.mu.Unlock()
		return found.takes
	}
	a.seeing.mu.Unlock()
	ctx, cancel := context.WithTimeout(a.ctx, 3*time.Second)
	defer cancel()
	takes := a.helpers(r, settings, route).TakesImages(ctx)
	a.seeing.mu.Lock()
	defer a.seeing.mu.Unlock()
	if a.seeing.known == nil {
		a.seeing.known = map[seeingKey]seen{}
	}
	a.seeing.known[key] = seen{takes: takes, at: time.Now()}
	return takes
}
