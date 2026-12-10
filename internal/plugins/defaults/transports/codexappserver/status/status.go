package status

import (
	"context"
	"fmt"

	"github.com/nickheyer/icebath/v2/internal/config"
	codexappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	codexapptransport "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/transport"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	codex *codexapptransport.Codex
}

func Register(registry *status.Registry, codex *codexapptransport.Codex) {
	registry.Register(report{codex: codex})
}

// The Codex app in the report of the install, while a provider of the profile runs on it: the providers, the program and its release,
// whose sign-in it uses, and the app servers running for sessions. The deep report reads Codex's own sign-in from Codex
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	names := r.codex.Providers(cfg)
	if len(names) == 0 {
		return nil
	}
	row := status.Row{Label: "Codex app", Value: "Runs " + strs.And(names), Mark: status.Good}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Models, Rows: []status.Row{row}}}
	}
	standing := r.codex.Standing(ctx, cfg, true)
	if standing.Problem != "" {
		row.Mark = status.Bad
		row.Notes = []string{strs.Full(standing.Problem)}
	} else {
		program := standing.Program + " " + standing.Version
		if standing.Managed {
			program += ", installed by icebath"
		}
		row.Rows = append(row.Rows, status.Row{Label: "Program", Value: program})
	}
	signIn := status.Row{Label: "Sign-in", Value: "The provider's account"}
	if standing.SignIn == codexappconfig.ByCodex {
		signIn.Value = "Codex's own account"
		if ask.Depth == status.Deep {
			switch account, err := r.codex.Account(ctx, cfg); {
			case err != nil:
				signIn.Mark, signIn.Notes = status.Warn, []string{strs.Full(err.Error())}
			case !account.Signed:
				signIn.Value, signIn.Mark = "Codex's own account, signed out", status.Bad
				signIn.Notes = []string{"Type /codex signin to sign Codex in."}
				row.Mark = status.Bad
			case account.Kind == "":
				signIn.Value, signIn.Mark = "Codex's own settings, which need no sign-in", status.Good
			default:
				signIn.Value += ", " + account.Said()
				signIn.Mark = status.Good
			}
		}
	}
	row.Rows = append(row.Rows, signIn, status.Row{Label: "Folder", Value: standing.Folder},
		status.Row{Label: "Sandbox", Value: said(cfg, codexappconfig.Sandbox)},
		status.Row{Label: "Tools offered", Value: said(cfg, codexappconfig.Tools)},
		status.Row{Label: "MCP servers", Value: said(cfg, codexappconfig.Servers)})
	running := status.Row{Label: "App servers", Value: "None running"}
	if len(standing.Live) > 0 {
		running.Value = fmt.Sprintf("%d running", len(standing.Live))
		for _, live := range standing.Live {
			doing := "idle"
			if live.Working {
				doing = "working"
			}
			running.Rows = append(running.Rows, status.Row{Label: "Session " + live.Session,
				Value: fmt.Sprintf("process %d on %s, %s", live.PID, live.Model, doing)})
		}
	}
	row.Rows = append(row.Rows, running)
	return []status.Section{{Name: status.Models, Rows: []status.Row{row}}}
}

// Value of a setting in words, as the settings screen says it
func said(cfg *config.Config, key string) string {
	if _, setting, ok := cfg.Setting(key); ok {
		return setting.Say(cfg.Get(key))
	}
	return cfg.GetString(key)
}

// What the app servers of the profile said on their standard error, once one wrote it
func (r report) Logs(cfg *config.Config) []status.Log {
	path := codexapptransport.Log(cfg)
	if !fsx.IsFile(path) {
		return nil
	}
	return []status.Log{{Title: "Codex app", Path: path}}
}
