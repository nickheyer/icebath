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
		{Name: "codexapp.signin", Title: "Sign-in of Codex", Area: doctor.AreaModels, Order: 70, Reach: doctor.Online, Limit: time.Minute,
			Run: c.signIn},
		{Name: "codexapp.folder", Title: "Folder of Codex", Area: doctor.AreaSettings, Order: 70, Run: c.folder},
		{Name: "codexapp.threads", Title: "Codex threads of deleted sessions", Area: doctor.AreaStorage, Order: 70, Limit: time.Minute,
			Run: c.threads},
	}
}

// Whether Codex's folder still holds threads of sessions deleted since, which hold what was said in them: they go on repair
func (c checks) threads(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	orphans, err := c.codex.Orphans(ctx, cfg)
	if err != nil || len(orphans) == 0 {
		return nil, err
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "Codex still keeps the threads of deleted sessions", Key: "orphans",
		Detail: strs.Count(len(orphans), "thread") + " in " + c.codex.Folder(cfg),
		Fix:    "Let the doctor remove them, as they hold what was said in sessions you deleted.",
		Repair: func(ctx context.Context) (string, error) {
			gone, err := c.codex.Forget(ctx, cfg, orphans)
			if err != nil {
				return "", err
			}
			return "Removed " + strs.Count(gone, "thread") + " of deleted sessions from Codex's folder", nil
		}}}, nil
}

// Whether the Codex program the providers on the Codex app need is on this computer, of a release the Codex app takes: one the package
// manager keeps is installed or updated on repair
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
		return []doctor.Finding{{Status: doctor.Good, Text: "Codex " + standing.Version + " runs the Codex app", Detail: detail}}, nil
	}
	finding := doctor.Finding{Status: doctor.Fail, Text: "Codex can't run the providers set to the Codex app", Key: "missing",
		Detail: strs.Full(standing.Problem)}
	if strings.TrimSpace(cfg.GetString(codexappconfig.Program)) != "" {
		finding.Fix = "Set Program in Codex app settings in /providers to Codex " + appserver.Least.String() + " or later, or clear it so icebath installs Codex."
		return []doctor.Finding{finding}, nil
	}
	finding.Fix = "Install Codex in Codex app settings in /providers, or let the doctor install it."
	finding.Repair = func(ctx context.Context) (string, error) {
		program, err := c.codex.Install(ctx, cfg)
		if err != nil {
			return "", err
		}
		return "Installed Codex at " + program, nil
	}
	return []doctor.Finding{finding}, nil
}

// Whether Codex can sign in for every provider set to the Codex app: with Codex's own sign-in, that it is signed in. With the provider's
// account, that each provider has one Codex can use
func (c checks) signIn(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	names := c.codex.Providers(cfg)
	if len(names) == 0 {
		return nil, nil
	}
	if cfg.GetString(codexappconfig.SignIn) == codexappconfig.ByCodex {
		account, err := c.codex.Account(ctx, cfg)
		switch {
		case err != nil:
			return []doctor.Finding{{Status: doctor.Warn, Text: "Codex could not say whose sign-in it holds", Key: "unread",
				Detail: strs.Full(err.Error()), Fix: "See that Codex runs, as the check of Codex says."}}, nil
		case !account.Signed:
			return []doctor.Finding{{Status: doctor.Fail, Text: "Codex is not signed in", Key: "signedout",
				Fix: "Type /codex signin, or set Sign-in in Codex app settings in /providers to the provider's account."}}, nil
		}
		var detail []string
		switch {
		case account.Kind == appserver.AccountAPIKey:
			detail = append(detail, "with an API key")
		case account.Email != "":
			detail = append(detail, account.Email)
		}
		if account.Plan != "" {
			detail = append(detail, "ChatGPT "+account.Plan)
		}
		return []doctor.Finding{{Status: doctor.Good, Text: "Codex is signed in", Detail: strings.Join(detail, ", ")}}, nil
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
			findings = append(findings, doctor.Finding{Status: doctor.Fail, Text: title + " has no sign-in Codex can use", Key: "account/" + name,
				Detail: strs.Full(err.Error()), Fix: "Sign " + title + " in in /providers, or set Sign-in in Codex app settings in /providers to Codex's own."})
			continue
		}
		findings = append(findings, doctor.Finding{Status: doctor.Good, Text: title + " signs Codex in", Key: "account/" + name})
	}
	return findings, nil
}

// Whether Codex can keep its threads in its folder and read its own settings there, as an app server that can't stops at its start
func (c checks) folder(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if len(c.codex.Providers(cfg)) == 0 {
		return nil, nil
	}
	folder := c.codex.Folder(cfg)
	info, err := os.Stat(folder)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return []doctor.Finding{{Status: doctor.Good, Text: "Codex makes its folder when it first runs", Detail: folder}}, nil
	case err != nil:
		return []doctor.Finding{{Status: doctor.Fail, Text: "The folder of Codex can't be read", Key: "unreadable", Detail: strs.Full(err.Error()),
			Fix: "Let your user read and write " + folder + ", or name another as Folder in Codex app settings in /providers."}}, nil
	case !info.IsDir():
		return []doctor.Finding{{Status: doctor.Fail, Text: "The folder of Codex is a file", Key: "file", Detail: folder,
			Fix: "Move the file away, or name another folder as Folder in Codex app settings in /providers."}}, nil
	}
	var findings []doctor.Finding
	if probe, err := os.CreateTemp(folder, ".icebath-*"); err != nil {
		findings = append(findings, doctor.Finding{Status: doctor.Fail, Text: "Codex can't write in its folder", Key: "unwritable",
			Detail: strs.Full(err.Error()), Fix: "Let your user write in " + folder + ", or name another as Folder in Codex app settings in /providers."})
	} else {
		probe.Close()
		os.Remove(probe.Name())
	}
	settings := filepath.Join(folder, "config.toml")
	if data, err := os.ReadFile(settings); err == nil {
		var read map[string]any
		if err := toml.Unmarshal(data, &read); err != nil {
			findings = append(findings, doctor.Finding{Status: doctor.Fail, Text: "Codex can't read its settings", Key: "settings",
				Detail: fmt.Sprintf("%s: %v", settings, err), Fix: "Repair or remove " + settings + ". Codex cannot start until this is resolved."})
		}
	}
	if len(findings) == 0 {
		findings = append(findings, doctor.Finding{Status: doctor.Good, Text: "Codex thread storage is available", Detail: folder})
	}
	return findings, nil
}
