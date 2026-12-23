package status

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	ironconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/egress/ironproxy/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/egress/ironproxy/terminal"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	egress *terminal.Egress
}

func Register(registry *status.Registry, egress *terminal.Egress) status.Registrant {
	told := report{egress: egress}
	registry.Register(told)
	return told
}

// Sections reports key proxy status, listener details, token mappings, and uncovered providers.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	if !cfg.GetBool(ironconfig.Enabled) {
		return []status.Section{{Name: status.Safety, Rows: []status.Row{{Label: "Key proxy", Value: "Off", Mark: status.Off}}}}
	}
	standing := r.egress.Status(ctx, cfg)
	row := status.Row{Label: "Key proxy", Value: "Hiding keys from Docker sandboxes on port " + strconv.Itoa(standing.Port),
		Mark: status.Good}
	switch {
	case !standing.Configured():
		row.Value, row.Mark = "Enabled, not configured", status.Bad
		row.Notes = []string{"Run /egress setup."}
	case standing.PID == 0 || !standing.Listening:
		row.Value, row.Mark = "Enabled, not running", status.Warn
		row.Notes = []string{"Run /egress start before launching Docker sandboxes."}
	}
	if standing.Binary != "" {
		row.Rows = append(row.Rows, status.Row{Label: "Program", Value: standing.Binary + " " + strings.TrimPrefix(standing.Version, "v")})
	}
	for _, mapping := range r.egress.Mappings(cfg) {
		row.Rows = append(row.Rows, status.Row{Label: mapping.Env, Value: "for " + strs.And(mapping.Hosts), Secret: mapping.Token})
	}
	if uncovered := terminal.Uncovered(cfg, nil); len(uncovered) > 0 {
		row.Rows = append(row.Rows, status.Row{Label: "Not covered", Value: strs.And(uncovered), Mark: status.Warn,
			Notes: []string{"These providers sign requests or make short-lived tokens, so their real keys stay inside the sandbox."}})
	}
	return []status.Section{{Name: status.Safety, Rows: []status.Row{row}}}
}

// Logs returns the key proxy log and non-empty audit log paths when the proxy is enabled.
func (r report) Logs(cfg *config.Config) []status.Log {
	if !cfg.GetBool(ironconfig.Enabled) {
		return nil
	}
	dir := r.egress.Dir(cfg)
	if dir == "" {
		return nil
	}
	// Both logs belong to the proxy: one captures its output and the other is kept open directly by the proxy process.
	out := []status.Log{{Title: "Key proxy", Path: filepath.Join(dir, terminal.LogFile), Held: true}}
	if audit := filepath.Join(dir, terminal.AuditFile); fsx.IsFile(audit) {
		if info, err := os.Stat(audit); err == nil && info.Size() > 0 {
			out = append(out, status.Log{Title: "Key proxy audit", Path: audit, Held: true})
		}
	}
	return out
}
