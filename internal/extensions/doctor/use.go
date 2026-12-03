package doctor

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long the code of an extension runs before the grants it never used are said
const idleAfter = time.Hour

// Kinds whose registrations are the profile's own memory, context engine or model provider, by the word that grants them, which a call
// that ran out of time leaves the person without
var roles = []string{"memory", "context", "provider"}

type uses struct {
	extensions *extensions.Extensions
}

func (u uses) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "extensions.pins", Title: "Pins of extensions", Area: doctor.AreaExtensions, Order: 33, Reach: doctor.Online, Run: u.pins},
		{Name: "extensions.updates", Title: "Updates of extensions", Area: doctor.AreaExtensions, Order: 35, Reach: doctor.Online,
			Run: u.updates},
		{Name: "extensions.unused", Title: "Grants extensions do not use", Area: doctor.AreaExtensions, Order: 36, Run: u.unused},
		{Name: "extensions.answers", Title: "Extensions that do not answer", Area: doctor.AreaExtensions, Order: 37, Run: u.answers},
		{Name: "extensions.settings", Title: "Settings of extensions", Area: doctor.AreaExtensions, Order: 38, Run: u.settings},
		{Name: "extensions.declared", Title: "What extensions declare", Area: doctor.AreaExtensions, Order: 39, Run: u.declared},
	}
}

// Turns the extension off, its files kept for the person to look at
func off(cfg *config.Config, host *extensions.Extensions, name, title string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		if err := host.Turn(cfg, name, false); err != nil {
			return "", err
		}
		return "Turned " + title + " off", nil
	}
}

// Each extension's pin against the catalog read now: one the catalog pulled, by name or repository; one it no longer lists, which gets no
// update; one that can't run here any more; one whose tier changed since it was installed; one installed at a commit the catalog did not
// review
func (u uses) pins(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	host := u.extensions
	entries, removed, err := host.Offered(ctx, cfg, true)
	if err != nil && len(entries) == 0 && len(removed) == 0 {
		return []doctor.Finding{{Status: doctor.Note, Text: "The catalog could not be read, so the pins of the extensions were not checked",
			Detail: doctor.Said(err), Key: "catalog"}}, nil
	}
	var out []doctor.Finding
	for _, e := range host.Installed(cfg) {
		name, title := e.Name, e.Title()
		if gone, ok := extensions.PulledFrom(removed, e); ok {
			finding := doctor.Finding{Status: doctor.Fail, Text: "The catalog pulled the extension " + title, Detail: strs.Line(gone.Told(title)),
				Fix: "Remove it in /extensions: an extension is pulled for harm it does or a flaw it has.", Key: "pulled:" + name}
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
				out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The catalog no longer lists " + title + ", so it gets no update",
					Fix: "Remove it, or install it again from its repository in /extensions.", Key: "unlisted:" + name})
			}
			continue
		}
		entry := entries[at]
		if problem := entry.Problem(); problem != "" {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The catalog says " + title + " can't run here", Detail: problem,
				Fix: "Turn it off or remove it in /extensions.", Key: "problem:" + name})
		}
		switch {
		case e.Record.Tier != "" && entry.Tier != e.Record.Tier:
			text := "The catalog lists " + title + " as " + entry.Tier + " now, not " + e.Record.Tier
			if e.Vetted() && entry.Tier == "community" {
				text += ", so what only official or verified extensions may bring goes as it updates"
			}
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: text, Key: "tier:" + name,
				Fix: "Update it in /extensions to install the catalog's entry as it stands now, or remove it."})
		case e.Record.Tier == "" && e.Record.Commit != entry.Commit:
			out = append(out, doctor.Finding{Status: doctor.Note, Text: title + " is installed at a commit the catalog did not review",
				Detail: extensions.Short(e.Record.Commit) + ", reviewed " + extensions.Short(entry.Commit), Key: "commit:" + name,
				Fix: "Update it in /extensions to the commit the catalog reviewed."})
		}
	}
	return out, nil
}

// What each update a check finds now would change: fetched and reviewed as an update is, an update that lets an extension reach more or
// asks the person's word says what it adds; one that asks nothing new is put in by the repair
func (u uses) updates(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	host := u.extensions
	found, err := host.CheckUpdates(ctx, cfg)
	var out []doctor.Finding
	if err != nil {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "The catalog could not be asked for updates", Detail: doctor.Said(err),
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
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The update of " + title + " could not be fetched", Detail: doctor.Said(err),
				Key: "fetch:" + name, Fix: "Update it in /extensions to see why, or remove it."})
			continue
		}
		asks, added := host.Asks(review), news(host, e, review)
		host.Cancel(cfg, review.Token)
		span := extensions.Short(found[name].From) + " to " + extensions.Short(found[name].To)
		if review.Widened || len(asks) > 0 {
			detail := strings.Join(append(added, asks...), " ")
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "An update of " + title + " waits and asks for more than you agreed to",
				Detail: strs.Line(span + ": " + detail), Key: "widens:" + name,
				Fix: "Update it in /extensions, which shows all it would do before anything is installed, or leave it as it is."})
			continue
		}
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "An update of " + title + " waits and asks nothing new", Detail: span,
			Key: "quiet:" + name, Fix: "Update it in /extensions, or let the doctor put it in.",
			Repair: func(ctx context.Context) (string, error) {
				again, err := host.Update(ctx, cfg, name)
				if err != nil {
					return "", err
				}
				if !again.Quiet() || len(host.Asks(again)) > 0 {
					host.Cancel(cfg, again.Token)
					return "", errors.New("The update asks something new now. Update it in /extensions to see what.")
				}
				if _, err := host.Install(ctx, cfg, again.Token, nil, false); err != nil {
					return "", err
				}
				return "Put the update of " + title + " in", nil
			}})
	}
	return out, nil
}

// What an update may do that the extension installed may not, a line each as its review says them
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

// Running guests of the profile, those of its projects among them
func running(host *extensions.Extensions, profile string) []*extensions.Guest {
	return append(host.Running(profile), host.Placed(profile)...)
}

// Grants each extension's code never used since it started, an hour or more ago: kinds of trust it registers nothing of, requests it never
// asked, files, hosts and variables it never touched. A grant no code uses is room for code that misuses it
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
				idle = append(idle, "to be "+article(kind.Noun)+" "+kind.Noun)
			}
		}
		for _, answer := range host.Granted(m) {
			if !used["request:"+answer.Grant] {
				idle = append(idle, "to ask for "+answer.Noun)
			}
		}
		for _, grant := range []struct {
			prefix, verb string
			items        []string
		}{{"read:", "to read ", m.Grants.Read}, {"write:", "to write ", m.Grants.Write}, {"net:", "to reach ", m.Grants.Net},
			{"env:", "to read the variable ", m.Grants.Env}} {
			for _, item := range grant.items {
				if !used[grant.prefix+item] {
					idle = append(idle, grant.verb+item)
				}
			}
		}
		if len(idle) == 0 {
			continue
		}
		out = append(out, doctor.Finding{Status: doctor.Note, Text: e.Title() + " has not used all it is granted since it started",
			Detail: strs.Line(strs.Span(time.Since(since).Round(time.Minute)) + " without " + strs.And(idle)), Key: "idle:" + e.Name,
			Fix: "Ask its author to drop what it does not use from its manifest, or remove it in /extensions: a grant no code uses is room " +
				"for code that misuses it."})
	}
	return out, nil
}

// Whether the code of the extension of the profile ended too often of late to be started again when it is needed
func spent(host *extensions.Extensions, profile, name string) bool {
	for _, guest := range host.Known(profile) {
		if guest.Extension().Name == name {
			return guest.Spent()
		}
	}
	return false
}

// The article a noun takes
func article(noun string) string {
	if noun != "" && strings.ContainsRune("aeiouAEIOU", rune(noun[0])) {
		return "an"
	}
	return "a"
}

// Extensions whose calls ran out of time in the last hour: the profile's memory service, context engine or model provider leaves the
// person without it, any other kind only slows what it serves. Starting it again often helps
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
			finding := doctor.Finding{Status: status, Text: "Calls of the " + noun + " of " + title + " ran out of time in the last hour",
				Detail: strs.Count(silent[name], "call"), Key: "slow:" + e.Name + ":" + name,
				Fix: "Read its log in /extensions. Starting it again often helps; the doctor does that."}
			if e.Place == "" {
				finding.Repair = func(context.Context) (string, error) {
					return "Started " + title + " again", host.Restart(cfg, e.Name)
				}
			}
			out = append(out, finding)
		}
	}
	return out, nil
}

// Settings of extensions that no longer read: values under an extension that its manifest no longer declares, values that no longer read
// as the setting takes them, and the settings of extensions no longer installed, which installing them again would find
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
				// The value is read as the settings read it, a list written as one text split by the setting's Split, before it is checked.
				// A text that starts with [ and is no JSON list is checked as it is, which refuses it
				value := stored[key]
				if text, isText := value.(string); isText && setting.Kind() == config.List {
					if items, listed := setting.Listed(text); listed {
						value = items
					}
				}
				if _, err := setting.Check(value); err != nil {
					out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The setting " + setting.Title + " of " + e.Title() + " holds a value " +
						"it no longer takes, so its default stands in", Detail: doctor.Said(err), Key: "value:" + full,
						Fix: "Set it again in the settings of the extension in /extensions, or let the doctor put back its default.",
						Repair: func(context.Context) (string, error) {
							return "Put back the default of " + setting.Title + " of " + e.Title(), cfg.Set(full, nil)
						}})
				}
			}
		}
		if len(orphans) > 0 {
			name, title := e.Name, e.Title()
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: title + " keeps settings its manifest no longer declares",
				Detail: strings.Join(orphans, ", "), Key: "left:" + name, Fix: "Let the doctor remove them; nothing reads them.",
				Repair: func(context.Context) (string, error) {
					for _, key := range orphans {
						if err := cfg.Set(extensionsconfig.Of(name, key), nil); err != nil {
							return "", err
						}
					}
					return "Removed " + strs.Count(len(orphans), "setting") + " " + title + " no longer declares", nil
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
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Settings of " + strs.Count(len(gone), "extension") + " no longer installed " +
			"are kept", Detail: strings.Join(gone, ", "), Key: "removed",
			Fix: "They wait for those extensions to be installed again. Let the doctor remove them if you will not.",
			Repair: func(context.Context) (string, error) {
				for _, name := range gone {
					if err := cfg.Set(extensionsconfig.Section(name), nil); err != nil {
						return "", err
					}
				}
				return "Removed the settings of " + strs.And(gone), nil
			}})
	}
	return out, nil
}

// Alpha's Plugin Doctor for each extension that runs: what its code registered against what its manifest declares and grants, the tools
// and hooks it says it adds and does not, those it adds and does not say, and what the host left out and why
func (u uses) declared(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	host := u.extensions
	var out []doctor.Finding
	checked := 0
	for _, guest := range running(host, cfg.Profile()) {
		e := guest.Extension()
		checked++
		for _, said := range host.Declared(e) {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: e.Title() + " does not do what its manifest says", Detail: strs.Line(said),
				Key: "declared:" + e.Name + ":" + said, Fix: "Tell its author, or validate its folder in /extensions if it is yours."})
		}
	}
	if checked > 0 && len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Every extension that runs registers what its manifest says",
			Key: "agree"})
	}
	return out, nil
}
