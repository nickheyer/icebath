package doctor

import (
	"cmp"
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	hub "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/skills/skills"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/skills/pending"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Endpoint that any GitHub token can query without consuming rate-limit quota
const rateLimit = "https://api.github.com/rate_limit"

type checks struct {
	skills *skills.Registry
	hub    *hub.Hub
}

func Register(registry *doctor.Registry, registered *skills.Registry, h *hub.Hub) {
	registry.Register(checks{skills: registered, hub: h})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "skills.hub", Title: "Hub skills", Area: doctor.AreaExtensions, Order: 20, Reach: doctor.Online, Limit: time.Minute,
			Run: c.installed},
		{Name: "skills.github", Title: "GitHub token", Area: doctor.AreaNetwork, Order: 40, Reach: doctor.Online, Run: github},
		{Name: "skills.index", Title: "Skills hub index", Area: doctor.AreaExtensions, Order: 21, Reach: doctor.Online, Run: index},
		{Name: "skills.pending", Title: "Changes waiting for approval", Area: doctor.AreaExtensions, Order: 22, Run: c.held},
	}
}

// Pending writes older than this threshold trigger a reminder if unreviewed
const unlooked = 7 * 24 * time.Hour

// Checks pending skill and memory changes for unreadable queue files or week-old unreviewed items.
func (c checks) held(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	scope := c.skills.Scope(cfg, "")
	var out []doctor.Finding
	for _, queue := range []struct {
		subsystem, label, where string
	}{{pending.Skills, "for skills", "/skills pending"}, {pending.Memory, "for agent memory", "/memory pending"}} {
		q := pending.Of(scope.Home(), queue.subsystem)
		records, unreadable, err := q.List()
		if err != nil {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Pending changes " + queue.label + " cannot be read",
				Detail: doctor.Said(err), Key: queue.subsystem + ".read", Fix: "Check the directory " + q.Dir + " and its permissions."})
			continue
		}
		if unreadable > 0 {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Some pending changes " + queue.label + " cannot be read",
				Detail: strs.Count(unreadable, "file") + " in " + q.Dir, Key: queue.subsystem + ".unreadable",
				Fix: "Check the unreadable files in " + q.Dir + ", and remove any that are not change records."})
		}
		seen := q.Seen()
		stale := 0
		for _, r := range records {
			if time.Since(r.Created()) > unlooked && seen.Before(r.Created()) {
				stale++
			}
		}
		if stale > 0 {
			out = append(out, doctor.Finding{Status: doctor.Warn, Key: queue.subsystem + ".unread",
				Text:   strs.Count(stale, "change") + " " + queue.label + " waited over a week for approval without review",
				Detail: strs.Count(len(records), "pending change") + " total", Fix: "Review them with " + queue.where + "."})
		}
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "No pending changes are waiting for review"})
	}
	return out, nil
}

// Probes icebath.app for the hub skill index and official skill archive.
func index(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, published := range []struct{ address, text, key string }{
		{hub.IndexURL, "icebath.app did not return the skills hub index, so searches use the cached or bundled index", "index"},
		{hub.OptionalArchive, "icebath.app did not return the official skills archive, so only bundled official skills are available", "official"},
	} {
		status, _, err := doctor.Probe(ctx, cfg, http.MethodHead, published.address, http.Header{"User-Agent": {"icebath"}}, nil)
		switch {
		case err != nil:
			out = append(out, doctor.Finding{Status: doctor.Note, Text: published.text, Detail: doctor.Said(err), Key: published.key,
				Fix: "Verify network access to icebath.app, including any configured profile proxy."})
		case status != http.StatusOK:
			out = append(out, doctor.Finding{Status: doctor.Note, Text: published.text, Detail: "HTTP " + strconv.Itoa(status),
				Key: published.key})
		}
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good,
			Text: "icebath.app serves both the skills hub index and the official skills archive"})
	}
	return out, nil
}

// Verifies hub-installed skills against the lockfile and checks for orphaned entries or available updates.
func (c checks) installed(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	scope := c.skills.Scope(cfg, "")
	if _, err := skills.ReadLock(scope.Dir()); err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The hub install lockfile cannot be read", Detail: doctor.Said(err),
			Fix: "Repair or remove .hub/lock.json in the skills folder. Installed skills remain intact, but hub updates will not work until it is fixed.",
			Key: "lock"}}, nil
	}
	checked, err := c.hub.Check(ctx, scope, "")
	if err != nil {
		return nil, err
	}
	var out []doctor.Finding
	var updates []string
	for _, check := range checked {
		switch check.Status {
		case "orphaned":
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Hub skill " + check.Name + " is recorded as installed, but its folder is missing",
				Key: "orphaned:" + check.Name, Fix: reinstall(check)})
		case "invalid_install":
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The install record for " + check.Name + " does not point to a folder inside the skills directory",
				Key: "invalid:" + check.Name, Fix: reinstall(check)})
		case "update_available":
			updates = append(updates, check.Name)
		}
	}
	if len(updates) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Updates are available on the hub for " + strs.And(updates), Key: "updates",
			Fix: "Run /skills update to install them."})
	}
	if len(out) == 0 && len(checked) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(len(checked), "hub skill", "is", "are") + " intact"})
	}
	return out, nil
}

// Verifies the configured GitHub token against the rate-limit API.
func github(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	variable, token := "", ""
	for _, name := range []string{"GITHUB_TOKEN", "GH_TOKEN"} {
		if value := strings.TrimSpace(cfg.Getenv(name)); value != "" {
			variable, token = name, value
			break
		}
	}
	if token == "" {
		return []doctor.Finding{{Status: doctor.Note, Text: "No GitHub token is configured, so GitHub limits requests to 60 per hour", Key: "none",
			Fix: "Set GITHUB_TOKEN in the profile .env file for a higher limit."}}, nil
	}
	header := http.Header{"Authorization": {"Bearer " + token}, "Accept": {"application/vnd.github+json"}, "User-Agent": {"icebath"}}
	status, _, err := doctor.Probe(ctx, cfg, http.MethodGet, rateLimit, header, nil)
	switch {
	case err != nil:
		return []doctor.Finding{{Status: doctor.Warn, Text: "Cannot reach GitHub", Detail: doctor.Said(err), Key: "unreached",
			Fix: "Check your network connection."}}, nil
	case status == http.StatusUnauthorized:
		return []doctor.Finding{{Status: doctor.Fail, Text: "GitHub rejected " + variable + " (expired or revoked)", Key: "refused",
			Fix: "Update or remove " + variable + " in the profile .env file."}}, nil
	case status != http.StatusOK:
		return []doctor.Finding{{Status: doctor.Warn, Text: "GitHub returned HTTP " + strconv.Itoa(status) + " for " + variable, Key: "status"}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "GitHub accepts " + variable}}, nil
}

// reinstall says how to clear the broken install record of check and install the skill again.
func reinstall(check hub.Check) string {
	return "Remove the record with /skills uninstall " + check.Name + ", then install the skill again with /skills install " +
		cmp.Or(check.Identifier, check.Name) + " if you still want it."
}
