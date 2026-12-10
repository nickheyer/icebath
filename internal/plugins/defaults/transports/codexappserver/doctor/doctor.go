package doctor

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	codexapptransport "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/transport"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	codex       *codexapptransport.Codex
	providers   *provider.Registry
	credentials *credentials.Registry
}

func Register(registry *doctor.Registry, codex *codexapptransport.Codex, providers *provider.Registry, accounts *credentials.Registry) {
	registry.Register(checks{codex: codex, providers: providers, credentials: accounts})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "codexapp.program", Title: "Codex", Area: doctor.AreaPrograms, Order: 40, Limit: time.Minute, Run: c.program},
		{Name: "codexapp.signin", Title: "Codex sign-in", Area: doctor.AreaModels, Order: 70, Reach: doctor.Online, Limit: time.Minute,
			Run: c.signIn},
		{Name: "codexapp.folder", Title: "Codex directory", Area: doctor.AreaSettings, Order: 70, Run: c.folder},
		{Name: "codexapp.servers", Title: "Codex MCP servers and plugins", Area: doctor.AreaSettings, Order: 71, Reach: doctor.Online,
			Limit: time.Minute, Run: c.servers},
		{Name: "codexapp.threads", Title: "Orphaned Codex threads", Area: doctor.AreaStorage, Order: 70, Limit: time.Minute,
			Run: c.threads},
	}
}

// servers checks profile MCP server delegation and Codex plugin availability.
func (c checks) servers(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if len(c.codex.Providers(cfg)) == 0 {
		return nil, nil
	}
	handover, err := c.codex.Handover(ctx, cfg, "", "")
	if err != nil {
		handover.Problem = strings.TrimSpace(strs.Full(handover.Problem) + " " + strs.Full(err.Error()))
	}
	offered := cfg.GetString(codexappconfig.Tools) != codexappconfig.None
	settings := filepath.Join(c.codex.Folder(cfg), "config.toml")
	var findings []doctor.Finding
	switch cfg.GetString(codexappconfig.Servers) {
	case codexappconfig.ServersIcebath:
		finding := doctor.Finding{Status: doctor.Note, Text: "icebath runs profile MCP servers for Codex", Key: "icebath",
			Detail: "configured via MCP servers in Codex app settings in /providers"}
		if !offered {
			finding.Status, finding.Text = doctor.Warn, "Codex does not receive any profile MCP server tools"
			finding.Fix = "Set Available tools in Codex app settings in /providers to Extras only or All, or set MCP servers to Codex."
		}
		findings = append(findings, finding)
	case codexappconfig.ServersOff:
		findings = append(findings, doctor.Finding{Status: doctor.Note, Text: "Profile MCP servers are not passed to Codex", Key: "off",
			Detail: "configured via MCP servers in Codex app settings in /providers"})
	default:
		if len(handover.Handed) > 0 {
			names := make([]string, len(handover.Handed))
			for i, handed := range handover.Handed {
				names[i] = handed.Name
				if handed.Codex != "" && handed.Codex != handed.Name {
					names[i] += " as " + handed.Codex
				}
			}
			findings = append(findings, doctor.Finding{Status: doctor.Good, Text: "Codex runs " + strs.Count(len(names), "MCP server") +
				" directly", Detail: strings.Join(names, ", ")})
		}
		for _, handed := range handover.Handed {
			if len(handed.Dropped) > 0 {
				findings = append(findings, doctor.Finding{Status: doctor.Note, Text: "Codex runs " + handed.Name + " without some settings",
					Detail: "omitted: " + strings.Join(handed.Dropped, ", "), Key: "dropped/" + handed.Name})
			}
		}
		for _, kept := range handover.Kept {
			finding := doctor.Finding{Status: doctor.Note, Text: "icebath manages " + kept.Name + " for Codex", Detail: kept.Reason,
				Key: "kept/" + kept.Name}
			if !offered {
				finding.Status, finding.Text = doctor.Warn, "Codex does not receive tools from "+kept.Name+", which icebath manages"
				finding.Detail = kept.Reason
				finding.Fix = "Set Available tools in Codex app settings in /providers to Extras only or All to expose its tools."
			}
			findings = append(findings, finding)
		}
		for _, name := range handover.Owned {
			findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Codex runs its own " + name + " MCP server instead of the profile server",
				Detail: settings, Key: "owned/" + name,
				Fix: "Rename profile server " + name + " in /mcp, or remove " + name + " from " + settings +
					" so Codex uses the profile server."})
		}
		if len(handover.Handed)+len(handover.Kept)+len(handover.Owned) == 0 {
			findings = append(findings, doctor.Finding{Status: doctor.Good, Text: "No profile MCP servers are configured for Codex"})
		}
	}
	for _, plugin := range handover.Off {
		id := plugin.Name
		if plugin.Marketplace != "" {
			id += "@" + plugin.Marketplace
		}
		findings = append(findings, doctor.Finding{Status: doctor.Note, Text: "Codex disables plugin " + id + " because it is unavailable",
			Detail: plugin.Available, Key: "plugin/" + id})
	}
	if handover.Problem != "" {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Failed to read all Codex plugins or settings", Key: "unread",
			Detail: handover.Problem, Fix: "Verify Codex runs and " + settings + " is readable per the Codex binary and directory checks."})
	}
	return findings, nil
}

// threads checks for leftover Codex threads belonging to deleted icebath sessions and offers repair cleanup.
func (c checks) threads(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	orphans, err := c.codex.Orphans(ctx, cfg)
	if err != nil || len(orphans) == 0 {
		return nil, err
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "Codex still stores threads from deleted sessions", Key: "orphans",
		Detail: strs.Count(len(orphans), "thread") + " in " + c.codex.Folder(cfg),
		Fix:    "Run doctor repair to delete these orphaned conversation transcripts.",
		Repair: func(ctx context.Context) (string, error) {
			gone, err := c.codex.Forget(ctx, cfg, orphans)
			if err != nil {
				return "", err
			}
			return "Removed " + strs.Count(gone, "orphaned thread") + " from the Codex directory", nil
		}}}, nil
}

// program verifies that the Codex binary is installed and meets the minimum supported version.
func (c checks) program(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if len(c.codex.Providers(cfg)) == 0 {
		return nil, nil
	}
	standing := c.codex.Standing(ctx, cfg, true)
	if standing.Problem == "" {
		detail := standing.Program
		if standing.Managed {
			detail += ", installed by icebath"
		}
		return []doctor.Finding{{Status: doctor.Good, Text: "Codex " + standing.Version + " is available", Detail: detail}}, nil
	}
	finding := doctor.Finding{Status: doctor.Fail, Text: "Codex binary is unavailable for configured providers", Key: "missing",
		Detail: strs.Full(standing.Problem)}
	if strings.TrimSpace(cfg.GetString(codexappconfig.Program)) != "" {
		finding.Fix = "Set Program in Codex app settings in /providers to Codex " + appserver.Least.String() + " or later, or clear it so icebath installs Codex."
		return []doctor.Finding{finding}, nil
	}
	finding.Fix = "Install Codex in Codex app settings in /providers, or run doctor repair to install it."
	finding.Repair = func(ctx context.Context) (string, error) {
		program, err := c.codex.Install(ctx, cfg)
		if err != nil {
			return "", err
		}
		return "Installed Codex at " + program, nil
	}
	return []doctor.Finding{finding}, nil
}

// signIn checks Codex authentication either via Codex's own account or via configured provider credentials.
func (c checks) signIn(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	names := c.codex.Providers(cfg)
	if len(names) == 0 {
		return nil, nil
	}
	if cfg.GetString(codexappconfig.SignIn) == codexappconfig.ByCodex {
		account, err := c.codex.Account(ctx, cfg)
		switch {
		case err != nil:
			return []doctor.Finding{{Status: doctor.Warn, Text: "Could not determine Codex sign-in status", Key: "unread",
				Detail: strs.Full(err.Error()), Fix: "Verify Codex runs using the Codex binary check."}}, nil
		case !account.Signed:
			return []doctor.Finding{{Status: doctor.Fail, Text: "Codex is not signed in", Key: "signedout",
				Fix: "Run /codex signin, or set Sign-in in Codex app settings in /providers to Provider account."}}, nil
		case account.Kind == "":
			return []doctor.Finding{{Status: doctor.Good, Text: "Codex requires no separate sign-in",
				Detail: "its configured provider requires no OpenAI authentication"}}, nil
		}
		return []doctor.Finding{{Status: doctor.Good, Text: "Codex is signed in", Detail: "with " + account.Said()}}, nil
	}
	var findings []doctor.Finding
	for _, name := range names {
		instance, ok := c.providers.Instance(cfg, name)
		if !ok {
			continue
		}
		title := instance.Label()
		route, err := c.credentials.Route(ctx, instance, instance.Model.Read, nil)
		if err == nil {
			err = c.codex.Reachable(cfg, route)
		}
		if err != nil {
			findings = append(findings, doctor.Finding{Status: doctor.Fail, Text: title + " lacks valid credentials for Codex", Key: "account/" + name,
				Detail: strs.Full(err.Error()), Fix: "Authenticate " + title + " in /providers, or set Sign-in in Codex app settings in /providers to Codex account."})
			continue
		}
		findings = append(findings, doctor.Finding{Status: doctor.Good, Text: title + " credentials are valid for Codex", Key: "account/" + name})
	}
	return findings, nil
}

// folder verifies that the Codex directory is writable and config.toml is valid TOML.
func (c checks) folder(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if len(c.codex.Providers(cfg)) == 0 {
		return nil, nil
	}
	folder := c.codex.Folder(cfg)
	info, err := os.Stat(folder)
	switch {
	case errors.Is(err, fs.ErrNotExist) && strings.TrimSpace(cfg.GetString(codexappconfig.Folder)) == "" &&
		strings.TrimSpace(cfg.Getenv("CODEX_HOME")) != "":
		return []doctor.Finding{{Status: doctor.Fail, Text: "Directory configured by CODEX_HOME does not exist", Key: "missing", Detail: folder,
			Fix: "Create " + folder + ", or configure another directory under Folder in Codex app settings in /providers."}}, nil
	case errors.Is(err, fs.ErrNotExist):
		return []doctor.Finding{{Status: doctor.Good, Text: "Codex will create its directory on first run", Detail: folder}}, nil
	case err != nil:
		return []doctor.Finding{{Status: doctor.Fail, Text: "Codex directory is unreadable", Key: "unreadable", Detail: strs.Full(err.Error()),
			Fix: "Grant read/write permissions on " + folder + ", or choose another Folder in Codex app settings in /providers."}}, nil
	case !info.IsDir():
		return []doctor.Finding{{Status: doctor.Fail, Text: "Codex directory path is a file", Key: "file", Detail: folder,
			Fix: "Move or remove the file, or choose another Folder in Codex app settings in /providers."}}, nil
	}
	var findings []doctor.Finding
	if probe, err := os.CreateTemp(folder, ".icebath-*"); err != nil {
		findings = append(findings, doctor.Finding{Status: doctor.Fail, Text: "Codex directory is not writable", Key: "unwritable",
			Detail: strs.Full(err.Error()), Fix: "Grant write permissions on " + folder + ", or choose another Folder in Codex app settings in /providers."})
	} else {
		probe.Close()
		os.Remove(probe.Name())
	}
	settings := filepath.Join(folder, "config.toml")
	if data, err := os.ReadFile(settings); err == nil {
		var read map[string]any
		if err := toml.Unmarshal(data, &read); err != nil {
			findings = append(findings, doctor.Finding{Status: doctor.Fail, Text: "Codex settings file is invalid", Key: "settings",
				Detail: fmt.Sprintf("%s: %v", settings, err), Fix: "Repair or remove " + settings + ". Codex cannot start until this is resolved."})
		}
	}
	if len(findings) == 0 {
		findings = append(findings, doctor.Finding{Status: doctor.Good, Text: "Codex thread storage is available", Detail: folder})
	}
	return findings, nil
}
