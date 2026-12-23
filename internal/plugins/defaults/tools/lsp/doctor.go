package lsp

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/lsp/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	manager *tools.Servers
}

func registerDoctor(registry *doctor.Registry, manager *tools.Servers) {
	registry.Register(checks{manager: manager})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "lsp.servers", Title: "Code checks", Area: doctor.AreaTools, Order: 45, Run: c.servers}}
}

// Reports failed language servers, invalid exclude patterns, and untrusted folders.
func (c checks) servers(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	read, err := c.manager.Report(cfg)
	if err != nil {
		return nil, err
	}
	if !read.Checking {
		return nil, nil
	}
	var out []doctor.Finding
	for _, broken := range read.Broken {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Language server " + broken[0] + " failed in " + broken[1],
			Key: "broken:" + broken[0] + ":" + broken[1], Fix: "Inspect the failure in /lsp and reinstall the server if needed."})
	}
	if read.ExcludesInvalid {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Excluded folder patterns for code checks are invalid", Key: "excludes",
			Fix: "Fix the exclude patterns in /lsp."})
	}
	if len(read.Skipped) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Code in " + strs.And(read.Skipped) + " is skipped until trusted",
			Key: "untrusted", Fix: "Trust these folders in /lsp."})
	}
	return out, nil
}
