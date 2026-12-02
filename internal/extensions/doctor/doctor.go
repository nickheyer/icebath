package doctor

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	extensions *extensions.Extensions
}

// Registers the checks of the extensions the profile installed, of how each is used and of the packs it installed them with
func Register(host *doctor.Doctor, ex *extensions.Extensions) {
	host.Register(checks{extensions: ex})
	host.Register(packs{extensions: ex})
	host.Register(uses{extensions: ex})
	host.Register(projects{extensions: ex})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "extensions.installed", Title: "Extensions", Area: doctor.AreaExtensions, Order: 30, Run: c.installed},
		{Name: "extensions.catalog", Title: "Catalog of extensions", Area: doctor.AreaExtensions, Order: 31, Reach: doctor.Online,
			Run: c.catalog},
		{Name: "extensions.requests", Title: "What extensions ask icebath for", Area: doctor.AreaExtensions, Order: 32, Run: c.requests},
	}
}

// Each extension that is on and is granted requests of icebath which can't be answered as the profile is set up, such as an MCP server its
// allow list names that the profile does not have: what the person set for it reaches nothing there
func (c checks) requests(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, extension := range c.extensions.Installed(cfg) {
		if !extension.On || extension.Problem != "" {
			continue
		}
		for _, lack := range c.extensions.Lacking(cfg, extension) {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "What " + extension.Title() + " is allowed to ask for reaches nothing here",
				Detail: strs.Line(lack), Fix: strs.Full(lack) + " Change what it is allowed under Allowed in its settings in /extensions.",
				Key: "lacks:" + extension.Name + ":" + lack})
		}
	}
	return out, nil
}

// The catalog of extensions read now from the address the profile reads it at: one the profile set that does not answer is wrong, as
// nothing is offered or updated from it but what was kept; icebath's own failing is worked around by the copy kept or the one icebath ships
func (c checks) catalog(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	address := cfg.GetString(extensionsconfig.CatalogURL)
	if address == "" {
		return []doctor.Finding{{Status: doctor.Note, Text: "No catalog of extensions is read, so extensions come from addresses and folders " +
			"alone", Key: "none", Fix: "Set Catalog in Extensions in /settings to read one."}}, nil
	}
	entries, _, err := c.extensions.Offered(ctx, cfg, true)
	switch {
	case err == nil:
		return []doctor.Finding{{Status: doctor.Good, Text: "The catalog of extensions answers with " + strs.Count(len(entries), "entry")}}, nil
	case address != extensionsconfig.DefaultCatalog:
		return []doctor.Finding{{Status: doctor.Warn, Text: "The catalog of extensions you set does not answer, so it offers only what was " +
			"kept of it", Detail: doctor.Said(err), Key: "address",
			Fix: "Correct Catalog in Extensions in /settings, or clear it to read icebath's own."}}, nil
	}
	return []doctor.Finding{{Status: doctor.Note, Text: "icebath.app does not answer with the catalog of extensions, so the copy kept or the " +
		"one icebath ships is offered", Detail: doctor.Said(err), Key: "site"}}, nil
}

// Each extension turned on: one that can't load, one whose code stopped, which is started again on repair, and updates its last check
// found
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
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The extension " + title + " can't load", Detail: strs.Line(extension.Problem),
				Fix: strs.Full(extension.Problem) + " Fix it or remove it in /extensions.", Key: "problem:" + name})
			continue
		}
		if failed := stopped(c.extensions, cfg.Profile(), name); failed != nil {
			text := "The code of the extension " + title + " stopped"
			if spent(c.extensions, cfg.Profile(), name) {
				text = "The code of the extension " + title + " ended again and again, so icebath no longer starts it"
			}
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: text, Key: "stopped:" + name,
				Detail: strs.Line(failed.Error()), Fix: "Read its log in /extensions, then start it again there or let the doctor do it.",
				Repair: func(context.Context) (string, error) {
					return "Started " + title + " again", c.extensions.Restart(cfg, name)
				}})
			continue
		}
		running++
	}
	if len(waiting) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Updates of " + strs.And(waiting) + " wait", Key: "updates",
			Fix: "Update them in /extensions."})
	}
	if running > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(running, "extension", "works", "work")})
	}
	return out, nil
}

// Why the code of the extension of the profile stopped, nil while it runs or was never started
func stopped(host *extensions.Extensions, profile, name string) error {
	for _, guest := range host.Known(profile) {
		if guest.Extension().Name == name && !guest.Running() {
			return guest.Failed()
		}
	}
	return nil
}
