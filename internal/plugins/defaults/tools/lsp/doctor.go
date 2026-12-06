package lsp

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/lsp/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	manager *tools.Manager
}

func registerDoctor(registry *doctor.Registry, manager *tools.Manager) {
	registry.Register(checks{manager: manager})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "lsp.servers", Title: "Code checks", Area: doctor.AreaTools, Order: 45, Run: c.servers}}
}

// Language servers that failed in a folder and are not tried again yet, the patterns of folders kept out that do not read, and folders
// whose code is not checked until they are trusted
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
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The language server " + broken[0] + " failed in " + broken[1],
			Key: "broken:" + broken[0] + ":" + broken[1], Fix: "See why in /lsp, and install it again there if it is broken."})
	}
	if read.ExcludesInvalid {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The folders kept out of code checks are not written as patterns", Key: "excludes",
			Fix: "Correct the folders kept out in /lsp."})
	}
	if len(read.Skipped) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Code in " + strs.And(read.Skipped) + " is not checked until trusted",
			Key: "untrusted", Fix: "Trust the folders in /lsp."})
	}
	return out, nil
}
