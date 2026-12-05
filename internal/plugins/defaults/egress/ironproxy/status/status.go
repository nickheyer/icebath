package status

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	ironconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/terminal"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	egress *terminal.Egress
}

func Register(registry *status.Registry, egress *terminal.Egress) {
	registry.Register(report{egress: egress})
}

// The key proxy that keeps the real keys out of Docker sandboxes, in the full report: whether it hides them, whether it runs and listens,
// the tokens it hands the sandboxes in place of each key, and the providers it does not cover
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	if !cfg.GetBool(ironconfig.Enabled) {
		return []status.Section{{Name: status.Safety, Rows: []status.Row{{Label: "Key proxy", Value: "Off", Mark: status.Off}}}}
	}
	standing := r.egress.Status(ctx, cfg)
	row := status.Row{Label: "Key proxy", Value: "Hides the keys from Docker sandboxes, listening on port " + strconv.Itoa(standing.Port),
		Mark: status.Good}
	switch {
	case !standing.Configured():
		row.Value, row.Mark = "Turned on, not set up", status.Bad
		row.Notes = []string{"Turn Hide off and on again in /proxy."}
	case standing.PID == 0 || !standing.Listening:
		row.Value, row.Mark = "Turned on, not running", status.Warn
		row.Notes = []string{"Start it in /proxy before you start Docker sandboxes."}
	}
	if standing.Binary != "" {
		row.Rows = append(row.Rows, status.Row{Label: "Program", Value: standing.Binary + " " + strings.TrimPrefix(standing.Version, "v")})
	}
	for _, mapping := range r.egress.Mappings(cfg) {
		row.Rows = append(row.Rows, status.Row{Label: mapping.Env, Value: "for " + strs.And(mapping.Hosts), Secret: mapping.Token})
	}
	if uncovered := terminal.Uncovered(cfg, nil); len(uncovered) > 0 {
		row.Rows = append(row.Rows, status.Row{Label: "Not covered", Value: strs.And(uncovered), Mark: status.Warn,
			Notes: []string{"Their real keys are still visible inside the sandbox."}})
	}
	return []status.Section{{Name: status.Safety, Rows: []status.Row{row}}}
}

// Logs returns the profile's key proxy log while the proxy is turned on, and its request audit after the proxy writes the audit. The
// debug report includes their last lines, and the logs are capped at their size limit
func (r report) Logs(cfg *config.Config) []status.Log {
	if !cfg.GetBool(ironconfig.Enabled) {
		return nil
	}
	dir := r.egress.Dir(cfg)
	if dir == "" {
		return nil
	}
	out := []status.Log{{Title: "Key proxy", Path: filepath.Join(dir, terminal.LogFile)}}
	if audit := filepath.Join(dir, terminal.AuditFile); fsx.IsFile(audit) {
		if info, err := os.Stat(audit); err == nil && info.Size() > 0 {
			out = append(out, status.Log{Title: "Key proxy audit", Path: audit})
		}
	}
	return out
}
