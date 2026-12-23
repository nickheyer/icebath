package server

import agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"

// SaveTreeIn saves tree as the fan-out of session in profile, as the server saves a reply's fan-out once its subagents ended, so a test
// outside this package can place a saved spawn tree.
func (a *Agent) SaveTreeIn(profile, session string, tree *agentv1.SpawnTree) (string, error) {
	return a.saveTreeIn(profile, session, tree)
}
