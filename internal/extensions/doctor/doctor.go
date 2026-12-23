package doctor

import (
	"context"
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	extensions *extensions.Extensions
}

// Register adds doctor checks for installed extensions, permission grants, packs, and project extensions.
func Register(host *doctor.Doctor, ex *extensions.Extensions) {
	host.Register(checks{extensions: ex})
	host.Register(packs{extensions: ex})
	host.Register(uses{extensions: ex})
	host.Register(projects{extensions: ex})
}

// held refuses a repair that changes what runs in the profile (restarting an extension's code, installing its update) to whoever
// /extensions doctor fix and the ExtensionService procedures doing the same refuse it, since /doctor fix and DoctorService.Run reach
// these repairs too: a chat sender (tools.AuthorOf), a sender who may not lower a protection (tools.GuardOf), and a client the server
// holds to CanLower that nothing proves is the user, who waits for /confirm (server.Demand).
func held(ctx context.Context, what string) error {
	switch {
	case tools.AuthorOf(ctx) != (tools.Author{}):
		return errors.New(what + " modifies what runs in this profile and can only run locally in icebath. Run it from an icebath client " +
			"on this computer instead.")
	case tools.GuardOf(ctx) != "":
		return errors.New(what + " modifies what runs in this profile, so it was not run. " + tools.GuardOf(ctx))
	}
	return server.Demand(ctx, server.CanLower, what)
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "extensions.installed", Title: "Extensions", Area: doctor.AreaExtensions, Order: 30, Run: c.installed},
		{Name: "extensions.catalog", Title: "Extension catalog", Area: doctor.AreaExtensions, Order: 31, Reach: doctor.Online,
			Run: c.catalog},
		{Name: "extensions.requests", Title: "Extension requests", Area: doctor.AreaExtensions, Order: 32, Run: c.requests},
		{Name: "extensions.provenance", Title: "Extension sources", Area: doctor.AreaExtensions, Order: 33, Run: c.provenance},
	}
}

// provenance reports where each installed extension came from and whether updates can manage it: installed from the catalog, a git
// address, or a folder in good standing, placed or cloned by hand so updates leave it alone, or changed since install so an update would
// replace the changes. It reads install records and files only.
func (c checks) provenance(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	sources := c.extensions.Provenance(cfg)
	if len(sources) == 0 {
		return []doctor.Finding{{Status: doctor.Note, Text: "No extensions are installed, so there are no sources to check", Key: "none"}}, nil
	}
	var out []doctor.Finding
	for _, source := range sources {
		switch {
		case source.Changed != "":
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Extension " + source.Name + " changed since it was installed",
				Detail: strs.Line(source.Changed), Key: "changed:" + source.Name,
				Fix: "Install it again with /extensions update " + source.Name + " to return to the installed files, or keep the changes " +
					"and update it by hand."})
		case source.Cloned:
			out = append(out, doctor.Finding{Status: doctor.Note, Text: "Extension " + source.Name + " is a checkout you cloned by hand",
				Detail: source.From + ". Updates leave it alone; pull it yourself to update it.", Key: "cloned:" + source.Name})
		case source.Manual:
			out = append(out, doctor.Finding{Status: doctor.Note, Text: "Extension " + source.Name + " was installed by hand",
				Detail: source.From + ". Updates leave it alone; install it from /extensions to have updates manage it.",
				Key:    "manual:" + source.Name})
		default:
			out = append(out, doctor.Finding{Status: doctor.Good, Text: "Extension " + source.Name + " comes from " + source.From,
				Key: "source:" + source.Name})
		}
	}
	return out, nil
}

// Checks enabled extensions with allowed request targets that do not match any configured resource in the profile.
func (c checks) requests(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, extension := range c.extensions.Installed(cfg) {
		if !extension.On || extension.Problem != "" {
			continue
		}
		for _, lack := range c.extensions.Lacking(cfg, extension) {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: extension.Title() + " allowed targets match nothing configured",
				Detail: strs.Line(lack), Fix: strs.Full(lack) + " Change the allowed targets with /settings " +
					extensionsconfig.Of(extension.Name, extensionsconfig.Allowed) + ".",
				Key: "lacks:" + extension.Name + ":" + lack})
		}
	}
	return out, nil
}

// Verifies that the configured extension catalog URL is reachable, falling back to cached or bundled copies if unavailable.
func (c checks) catalog(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	address := cfg.GetString(extensionsconfig.CatalogURL)
	if address == "" {
		return []doctor.Finding{{Status: doctor.Note, Text: "No extension catalog is set; extensions can only be installed from URLs or " +
			"folders", Key: "none", Fix: "Set a catalog with /settings " + extensionsconfig.CatalogURL + "."}}, nil
	}
	entries, _, err := c.extensions.Offered(ctx, cfg, true)
	switch {
	case err == nil:
		return []doctor.Finding{{Status: doctor.Good, Text: "Extension catalog returned " + strs.Count(len(entries), "entry")}}, nil
	case address != extensionsconfig.DefaultCatalog:
		return []doctor.Finding{{Status: doctor.Warn, Text: "Custom extension catalog is unreachable; using cached copy",
			Detail: doctor.Said(err), Key: "address",
			Fix: "Change the catalog with /settings " + extensionsconfig.CatalogURL + ", or clear it to use the default catalog."}}, nil
	}
	return []doctor.Finding{{Status: doctor.Note, Text: "Default extension catalog is unreachable; using cached or bundled copy",
		Detail: doctor.Said(err), Key: "site"}}, nil
}

// Reports load errors, stopped or crash-looping extensions, and pending updates for enabled extensions.
func (c checks) installed(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	updates := c.extensions.Updates(cfg)
	var waiting []string
	running := 0
	for _, extension := range c.extensions.Installed(cfg) {
		name, title := extension.Name, extension.Name
		if manifest := extension.Manifest; manifest != nil {
			title = strs.Filled(manifest.Title, name)
		}
		if _, ok := updates[name]; ok {
			waiting = append(waiting, title)
		}
		if !extension.On {
			continue
		}
		if extension.Problem != "" {
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Extension " + title + " failed to load", Detail: strs.Line(extension.Problem),
				Fix: strs.Full(extension.Problem) + " Fix it, or remove it with /extensions remove " + name + ".", Key: "problem:" + name})
			continue
		}
		if failed := stopped(c.extensions, cfg.Profile(), name); failed != nil {
			text := "Extension " + title + " stopped running"
			if spent(c.extensions, cfg.Profile(), name) {
				text = "Extension " + title + " crashed repeatedly; automatic restarts stopped"
			}
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: text, Key: "stopped:" + name,
				Detail: strs.Line(failed.Error()), Fix: extension.Remedy(cfg),
				Repair: restart(cfg, c.extensions, name, title)})
			continue
		}
		running++
	}
	if len(waiting) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Updates are available for " + strs.And(waiting), Key: "updates",
			Fix: "Update them with /extensions update all."})
	}
	if running > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(running, "extension", "is running", "are running")})
	}
	return out, nil
}

// Returns the exit error if the extension is not running, or nil while active or not yet started.
func stopped(host *extensions.Extensions, profile, name string) error {
	for _, guest := range host.Known(profile) {
		if guest.Extension().Name == name && !guest.Running() {
			return guest.Failed()
		}
	}
	return nil
}
