package doctor

import (
	"context"
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/acp"
	acpconfig "github.com/lotekrelay/icebath/v2/internal/acp/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
)

type checks struct {
	editors *acp.ACP
}

// Register adds the check that a code editor can be served.
func Register(host *doctor.Doctor, editors *acp.ACP) {
	host.Register(checks{editors: editors})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "acp.editors", Title: "Code editors", Area: doctor.AreaTools, Order: 80, Run: c.served}}
}

// served checks what an editor needs before it can open a session: editor connections turned on, an agent that runs editor
// sessions, and a session store that opens for the profile.
func (c checks) served(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(acpconfig.Enabled) {
		return nil, nil
	}
	err := c.editors.Ready(cfg)
	switch {
	case err == nil:
		return nil, nil
	case errors.Is(err, acp.ErrNoAgent):
		return []doctor.Finding{{Status: doctor.Fail, Text: "No agent runs editor sessions", Key: "agent",
			Fix: "Editor sessions need the agent, which this icebath was built without. Install a build that includes it."}}, nil
	}
	return []doctor.Finding{{Status: doctor.Fail, Text: "The session store did not open", Detail: err.Error(), Key: "store",
		Fix: "An editor cannot open a session until the session store opens. Fix what the storage checks report."}}, nil
}
