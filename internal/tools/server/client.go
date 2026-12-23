package server

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1"
)

// ClientEnvRules returns the rules a session keeps a client's environment by, as tools.ClientRules holds them for a client on this
// computer or elsewhere, with the names the profile's terminal.client_env_passthrough adds for a client on this computer, the limits
// tools.CheckClient enforces, and the variables icebath stamps on every process it starts.
func (s *service) ClientEnvRules(ctx context.Context, request *toolsv1.ClientEnvRulesRequest) (*toolsv1.ClientEnvRulesResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	local := sessions.OnThisMachine(ctx, request.GetClientHost())
	var extra []string
	if local {
		extra = cfg.GetStringSlice(terminalconfig.ClientEnvPassthrough)
	}
	rules := tools.ClientRules(local, extra)
	return &toolsv1.ClientEnvRulesResponse{Local: local, Behaviour: rules.Behaviour, Names: rules.Names, Prefixes: rules.Prefixes,
		Secret: rules.Secret, MaxNames: tools.ClientMaxNames, MaxChars: tools.ClientMaxChars,
		Launched: []string{terminal.LineageEnv, tools.DelegatedMarker, terminal.SpawnEnv}, AnyCase: tools.FoldsNames()}, nil
}
