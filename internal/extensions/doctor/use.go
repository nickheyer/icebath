package doctor

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Idle window before reporting unused extension grants.
const idleAfter = time.Hour

// Capability grants corresponding to the profile's memory service, context engine, or model provider; timeouts disrupt active sessions.
var roles = []string{"memory", "context", "provider"}

type uses struct {
	extensions *extensions.Extensions
}

func (u uses) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "extensions.pins", Title: "Extension pins", Area: doctor.AreaExtensions, Order: 33, Reach: doctor.Online, Run: u.pins},
		{Name: "extensions.updates", Title: "Extension updates", Area: doctor.AreaExtensions, Order: 35, Reach: doctor.Online,
			Run: u.updates},
		{Name: "extensions.unused", Title: "Grants extensions do not use", Area: doctor.AreaExtensions, Order: 36, Run: u.unused},
		{Name: "extensions.answers", Title: "Extensions that do not answer", Area: doctor.AreaExtensions, Order: 37, Run: u.answers},
		{Name: "extensions.settings", Title: "Extension settings", Area: doctor.AreaExtensions, Order: 38, Run: u.settings},
		{Name: "extensions.declared", Title: "Extension manifests", Area: doctor.AreaExtensions, Order: 39, Run: u.declared},
	}
}

// off disables the extension while preserving its installed files.
func off(cfg *config.Config, host *extensions.Extensions, name, title string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		if err := host.Turn(cfg, name, false); err != nil {
			return "", err
		}
		return "Disabled " + title, nil
	}
}

// pins compares each installed extension's pin against the current catalog, flagging removed, unlisted, incompatible, tier-changed,
// or unreviewed-commit extensions.
func (u uses) pins(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	host := u.extensions
	entries, removed, err := host.Offered(ctx, cfg, true)
	if err != nil && len(entries) == 0 && len(removed) == 0 {
		return []doctor.Finding{{Status: doctor.Note, Text: "Catalog unavailable; extension pin checks skipped",
			Detail: doctor.Said(err), Key: "catalog"}}, nil
	}
	var out []doctor.Finding
	for _, e := range host.Installed(cfg) {
		name, title := e.Name, e.Title()
		if gone, ok := extensions.PulledFrom(removed, e); ok {
			finding := doctor.Finding{Status: doctor.Fail, Text: "Catalog removed extension " + title, Detail: strs.Line(gone.Told(title)),
				Fix: "Remove it with /extensions remove " + name + ". The catalog removes an extension for security or reliability issues.",
				Key: "pulled:" + name}
			if e.On {
				finding.Repair = off(cfg, host, name, title)
			}
			out = append(out, finding)
			continue
		}
		if e.Record.Source != extensions.FromCatalog {
			continue
		}
		at := slices.IndexFunc(entries, func(entry extensions.Entry) bool { return entry.Name == e.Record.Entry })
		if at < 0 {
			if len(entries) > 0 {
				out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Catalog no longer lists " + title + "; it will not receive updates",
					Fix: "Remove it with /extensions remove " + name + ", or install it from its repository with /extensions install " +
						"<owner/repo>.", Key: "unlisted:" + name})
			}
			continue
		}
		entry := entries[at]
		if problem := entry.Problem(); problem != "" {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Catalog marks " + title + " incompatible with this system", Detail: problem,
				Fix: "Disable it with /extensions off " + name + ", or remove it with /extensions remove " + name + ".", Key: "problem:" + name})
		}
		switch {
		case e.Record.Tier != "" && entry.Tier != e.Record.Tier:
			text := "Catalog changed " + title + " tier from " + e.Record.Tier + " to " + entry.Tier
			if e.Vetted() && entry.Tier == "community" {
				text += "; features restricted to official or verified extensions will stop working on update"
			}
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: text, Key: "tier:" + name,
				Fix: "Update it to the current catalog entry with /extensions update " + name + ", or remove it."})
		case e.Record.Tier == "" && e.Record.Commit != entry.Commit:
			out = append(out, doctor.Finding{Status: doctor.Note, Text: title + " is installed at an unreviewed commit",
				Detail: e.Record.Commit + ", reviewed " + entry.Commit, Key: "commit:" + name,
				Fix: "Update it to the commit the catalog reviewed with /extensions update " + name + "."})
		}
	}
	return out, nil
}

// updates inspects pending extension updates and reports whether they expand permissions or require user input.
func (u uses) updates(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	host := u.extensions
	found, err := host.CheckUpdates(ctx, cfg)
	var out []doctor.Finding
	if err != nil {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Catalog could not be queried for updates", Detail: doctor.Said(err),
			Key: "catalog"})
	}
	for _, name := range slices.Sorted(maps.Keys(found)) {
		e, ok := host.Extension(cfg, name)
		if !ok {
			continue
		}
		title := e.Title()
		review, err := host.Update(ctx, cfg, name)
		if err != nil {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Failed to fetch update for " + title, Detail: doctor.Said(err),
				Key: "fetch:" + name, Fix: "Run /extensions update " + name + " to see the error, or remove the extension."})
			continue
		}
		asks, added := host.Asks(review), news(host, e, review)
		host.Cancel(cfg, review.Token)
		span := found[name].From + " to " + found[name].To
		if review.Widened || len(asks) > 0 {
			detail := strings.Join(append(added, asks...), " ")
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Update for " + title + " requires additional permissions",
				Detail: strs.Line(span + ": " + detail), Key: "widens:" + name,
				Fix: "Review the new permissions with /extensions update " + name + " before you update, or keep the current version."})
			continue
		}
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Update for " + title + " is available without new permissions", Detail: span,
			Key: "quiet:" + name, Fix: "Update it with /extensions update " + name + ", or let the doctor repair it.",
			Repair: update(cfg, host, name, title)})
	}
	return out, nil
}

// update returns a repair that installs the update of extension name when it still needs no new permission, once held lets the caller
// change what runs in the profile.
func update(cfg *config.Config, host *extensions.Extensions, name, title string) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		if err := held(ctx, "Updating "+title); err != nil {
			return "", err
		}
		again, err := host.Update(ctx, cfg, name)
		if err != nil {
			return "", err
		}
		if !again.Quiet() || len(host.Asks(again)) > 0 {
			host.Cancel(cfg, again.Token)
			return "", errors.New("This update now requires new permissions. Review them with /extensions update " + name + ".")
		}
		if _, err := host.Install(ctx, cfg, again.Token, nil, false); err != nil {
			return "", err
		}
		return "Installed update for " + title, nil
	}
}

// restart returns a repair that restarts the code of extension name, once held lets the caller change what runs in the profile.
func restart(cfg *config.Config, host *extensions.Extensions, name, title string) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		if err := held(ctx, "Restarting "+title); err != nil {
			return "", err
		}
		return "Restarted " + title, host.Restart(cfg, name)
	}
}

// news returns permission grants added by review relative to the installed manifest.
func news(host *extensions.Extensions, e *extensions.Extension, review *extensions.Review) []string {
	var before []string
	if e.Manifest != nil {
		before = host.Allows(e.Manifest)
	}
	var out []string
	for _, line := range review.Grants {
		if !slices.Contains(before, line) && !strings.HasPrefix(line, "Runs ") {
			out = append(out, line)
		}
	}
	return out
}

// running returns all active global and project extensions for profile.
func running(host *extensions.Extensions, profile string) []*extensions.Guest {
	return append(host.Running(profile), host.Placed(profile)...)
}

// unused flags running extensions that have not used one or more granted capabilities since startup.
func (u uses) unused(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	host := u.extensions
	var out []doctor.Finding
	for _, guest := range running(host, cfg.Profile()) {
		e := guest.Extension()
		used, since := host.Used(guest)
		if since.IsZero() || time.Since(since) < idleAfter || e.Manifest == nil {
			continue
		}
		m := e.Manifest
		registered := map[string]bool{}
		for _, registration := range guest.Registrations() {
			if spec := registration.GetSpec(); spec != nil {
				registered[string(spec.MessageName())] = true
			}
		}
		var idle []string
		for _, kind := range host.Trusted(m) {
			if !registered[kind.Name()] {
				idle = append(idle, "register "+article(kind.Noun)+" "+kind.Noun)
			}
		}
		for _, answer := range host.Granted(m) {
			if !used["request:"+answer.Grant] {
				idle = append(idle, "request "+answer.Noun)
			}
		}
		for _, grant := range []struct {
			prefix, verb string
			items        []string
		}{{"read:", "read ", m.Grants.Read}, {"write:", "write ", m.Grants.Write}, {"net:", "connect to ", m.Grants.Net},
			{"env:", "read env var ", m.Grants.Env}} {
			for _, item := range grant.items {
				if !used[grant.prefix+item] {
					idle = append(idle, grant.verb+item)
				}
			}
		}
		if len(idle) == 0 {
			continue
		}
		out = append(out, doctor.Finding{Status: doctor.Note, Text: e.Title() + " has not used all granted permissions since startup",
			Detail: strs.Line(strs.Span(time.Since(since).Round(time.Minute)) + " without " + strs.And(idle)), Key: "idle:" + e.Name,
			Fix: "Ask the author to remove unused grants from its manifest, or remove it with /extensions remove " + e.Name +
				". Unused grants increase exposure."})
	}
	return out, nil
}

// spent reports whether the extension has crashed too frequently to be restarted automatically.
func spent(host *extensions.Extensions, profile, name string) bool {
	for _, guest := range host.Known(profile) {
		if guest.Extension().Name == name {
			return guest.Spent()
		}
	}
	return false
}

// article returns the indefinite article ("a" or "an") for noun.
func article(noun string) string {
	if noun != "" && strings.ContainsRune("aeiouAEIOU", rune(noun[0])) {
		return "an"
	}
	return "a"
}

// answers flags extensions with calls that timed out within the past hour.
func (u uses) answers(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	host := u.extensions
	kinds := map[string]extensions.Kind{}
	for _, kind := range host.Kinds() {
		kinds[kind.Name()] = kind
	}
	var out []doctor.Finding
	for _, guest := range running(host, cfg.Profile()) {
		e := guest.Extension()
		silent := host.Silent(guest)
		for _, name := range slices.Sorted(maps.Keys(silent)) {
			kind, noun := kinds[name], "registrations"
			if kind.Noun != "" {
				noun = strs.Plural(kind.Noun)
			}
			status := doctor.Note
			if slices.Contains(roles, kind.Grant) {
				status = doctor.Warn
			}
			title := e.Title()
			finding := doctor.Finding{Status: status, Text: title + " " + noun + " calls timed out in the last hour",
				Detail: strs.Count(silent[name], "call"), Key: "slow:" + e.Name + ":" + name,
				Fix: e.Remedy(cfg) + " A restart often resolves timeouts."}
			if e.Place == "" {
				finding.Repair = restart(cfg, host, e.Name, title)
			}
			out = append(out, finding)
		}
	}
	return out, nil
}

// settings reports invalid extension values, undeclared setting keys, and leftover settings for uninstalled extensions.
func (u uses) settings(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	host := u.extensions
	reserved := extensionsconfig.Reserved
	var out []doctor.Finding
	installed := map[string]bool{}
	for _, e := range host.Installed(cfg) {
		installed[e.Name] = true
		if e.Manifest == nil {
			continue
		}
		section := extensionsconfig.Section(e.Name)
		stored, _ := cfg.View(section).Stored("").(map[string]any)
		declared := map[string]extensions.SettingSpec{}
		for _, spec := range e.Manifest.Settings {
			declared[spec.Key] = spec
		}
		var orphans []string
		for _, key := range slices.Sorted(maps.Keys(stored)) {
			_, ok := declared[key]
			switch {
			case slices.Contains(reserved, key):
			case !ok:
				orphans = append(orphans, key)
			default:
				full := extensionsconfig.Of(e.Name, key)
				_, setting, found := cfg.Setting(full)
				if !found {
					continue
				}
				// Parse string values as delimited lists before validation unless they are malformed JSON arrays.
				value := stored[key]
				if text, isText := value.(string); isText && setting.Kind() == config.List {
					if items, listed := setting.Listed(text); listed {
						value = items
					}
				}
				if _, err := setting.Check(value); err != nil {
					out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Setting " + setting.Title + " in " + e.Title() + " has an invalid " +
						"value; using default", Detail: doctor.Said(err), Key: "value:" + full,
						Fix: "Change it with /settings " + full + ", or let the doctor reset it to default.",
						Repair: func(context.Context) (string, error) {
							return "Reset setting " + setting.Title + " in " + e.Title() + " to default", cfg.Set(full, nil)
						}})
				}
			}
		}
		if len(orphans) > 0 {
			name, title := e.Name, e.Title()
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: title + " has leftover settings not declared in its manifest",
				Detail: strings.Join(orphans, ", "), Key: "left:" + name, Fix: "Remove unused settings with Doctor.",
				Repair: func(context.Context) (string, error) {
					for _, key := range orphans {
						if err := cfg.Set(extensionsconfig.Of(name, key), nil); err != nil {
							return "", err
						}
					}
					return "Removed " + strs.Count(len(orphans), "unused setting") + " from " + title, nil
				}})
		}
	}
	all, _ := cfg.View(extensionsconfig.Key).Stored("").(map[string]any)
	var gone []string
	for _, key := range slices.Sorted(maps.Keys(all)) {
		if _, ok := all[key].(map[string]any); ok && !installed[key] && !slices.Contains(extensionsconfig.Own, key) {
			gone = append(gone, key)
		}
	}
	if len(gone) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Settings remain for " + strs.Count(len(gone), "uninstalled extension"),
			Detail: strings.Join(gone, ", "), Key: "removed",
			Fix: "Retained in case those extensions are reinstalled. Remove them with Doctor if no longer needed.",
			Repair: func(context.Context) (string, error) {
				for _, name := range gone {
					if err := cfg.Set(extensionsconfig.Section(name), nil); err != nil {
						return "", err
					}
				}
				return "Removed leftover settings for " + strs.And(gone), nil
			}})
	}
	return out, nil
}

// declared compares each running extension's runtime registrations against its manifest declarations.
func (u uses) declared(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	host := u.extensions
	var out []doctor.Finding
	checked := 0
	for _, guest := range running(host, cfg.Profile()) {
		e := guest.Extension()
		checked++
		for _, said := range host.Declared(e) {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: e.Title() + " registrations do not match its manifest", Detail: strs.Line(said),
				Key: "declared:" + e.Name + ":" + said, Fix: "Report this to the author, or check the folder with /extensions validate <folder> " +
					"if you maintain it."})
		}
	}
	if checked > 0 && len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "All running extensions register their declared capabilities",
			Key: "agree"})
	}
	return out, nil
}
