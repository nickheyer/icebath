package doctor

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	hub "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/skills/skills"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/skills/pending"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Address every kind of GitHub token reaches without spending what it may ask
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
		{Name: "skills.hub", Title: "Skills of the hub", Area: doctor.AreaExtensions, Order: 20, Reach: doctor.Online, Limit: time.Minute,
			Run: c.installed},
		{Name: "skills.github", Title: "GitHub token", Area: doctor.AreaNetwork, Order: 40, Reach: doctor.Online, Run: github},
		{Name: "skills.index", Title: "Index of the skills hub", Area: doctor.AreaExtensions, Order: 21, Reach: doctor.Online, Run: index},
		{Name: "skills.pending", Title: "Changes waiting for approval", Area: doctor.AreaExtensions, Order: 22, Run: c.held},
	}
}

// Writes held this long with nobody looking at them since are worth a word
const unlooked = 7 * 24 * time.Hour

// Whether changes to skills and notes held for approval wait unread: those held more than a week that nobody looked at since, and records
// of the queues that can't be read
func (c checks) held(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	scope := c.skills.Scope(cfg, "")
	var out []doctor.Finding
	for _, queue := range []struct {
		subsystem, of, where string
	}{{pending.Skills, "to skills", "/skills pending"}, {pending.Memory, "to the agent's notes", "the Memory screen"}} {
		q := pending.Of(scope.Home(), queue.subsystem)
		records, unreadable, err := q.List()
		if err != nil {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The changes " + queue.of + " held for approval can't be read",
				Detail: doctor.Said(err), Key: queue.subsystem + ".read", Fix: "Check the folder " + q.Dir + " and its permissions."})
			continue
		}
		if unreadable > 0 {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Some changes " + queue.of + " held for approval can't be read",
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
				Text:   strs.Count(stale, "change") + " " + queue.of + " waited over a week for approval, and nobody looked",
				Detail: strs.Count(len(records), "change") + " wait in all", Fix: "Review them with " + queue.where + "."})
		}
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "No change held for approval waits unread"})
	}
	return out, nil
}

// Whether icebath.app answers with the index of the registries' skills and the archive of the official ones, asked by their headers
// alone: without them searches of the hub read the copy kept last or the index icebath ships, and no official skill newer than this
// build is offered
func index(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, published := range []struct{ address, text, key string }{
		{hub.IndexURL, "icebath.app does not answer with the index of the skills hub, so searches read the copy kept last or the one " +
			"icebath ships", "index"},
		{hub.OptionalArchive, "icebath.app does not answer with the archive of the official skills, so no official skill newer than " +
			"this build is offered", "official"},
	} {
		status, _, err := doctor.Probe(ctx, cfg, http.MethodHead, published.address, http.Header{"User-Agent": {"icebath"}}, nil)
		switch {
		case err != nil:
			out = append(out, doctor.Finding{Status: doctor.Note, Text: published.text, Detail: doctor.Said(err), Key: published.key,
				Fix: "Check that this computer can reach icebath.app, through the profile's proxy if it uses a proxy."})
		case status != http.StatusOK:
			out = append(out, doctor.Finding{Status: doctor.Note, Text: published.text, Detail: "HTTP " + strconv.Itoa(status),
				Key: published.key})
		}
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good,
			Text: "icebath.app answers with the index of the skills hub and the official skills"})
	}
	return out, nil
}

// Skills installed from the hub against the record of them and their sources: a record that can't be read, a skill whose folder is gone or
// whose record names no folder, and updates waiting
func (c checks) installed(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	scope := c.skills.Scope(cfg, "")
	if _, err := skills.ReadLock(scope.Dir()); err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The record of the skills installed from the hub can't be read", Detail: doctor.Said(err),
			Fix: "Fix or move away .hub/lock.json in the skills folder; the skills stay, but updating them does not work until then.",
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
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The skill " + check.Name + " was installed from the hub, but its folder is gone",
				Key: "orphaned:" + check.Name, Fix: "Uninstall " + check.Name + " in /skills, or install it again there."})
		case "invalid_install":
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The record of the skill " + check.Name + " names no folder of the skills",
				Key: "invalid:" + check.Name, Fix: "Uninstall " + check.Name + " in /skills, or install it again there."})
		case "update_available":
			updates = append(updates, check.Name)
		}
	}
	if len(updates) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Updates are available on the hub for " + strs.And(updates), Key: "updates",
			Fix: "Update them in /skills."})
	}
	if len(out) == 0 && len(checked) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(len(checked), "skill of the hub", "is", "are") + " as installed"})
	}
	return out, nil
}

// Whether the GitHub token the profile has is accepted, which the skills hub and the agent's GitHub work use. Without one GitHub answers
// sixty requests an hour
func github(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	variable, token := "", ""
	for _, name := range []string{"GITHUB_TOKEN", "GH_TOKEN"} {
		if value := strings.TrimSpace(cfg.Getenv(name)); value != "" {
			variable, token = name, value
			break
		}
	}
	if token == "" {
		return []doctor.Finding{{Status: doctor.Note, Text: "No GitHub token is set, so GitHub answers sixty requests an hour", Key: "none",
			Fix: "Set GITHUB_TOKEN in the .env of the profile for more."}}, nil
	}
	header := http.Header{"Authorization": {"Bearer " + token}, "Accept": {"application/vnd.github+json"}, "User-Agent": {"icebath"}}
	status, _, err := doctor.Probe(ctx, cfg, http.MethodGet, rateLimit, header, nil)
	switch {
	case err != nil:
		return []doctor.Finding{{Status: doctor.Warn, Text: "GitHub can't be reached", Detail: doctor.Said(err), Key: "unreached",
			Fix: "Check the network of this computer."}}, nil
	case status == http.StatusUnauthorized:
		return []doctor.Finding{{Status: doctor.Fail, Text: "GitHub refuses " + variable + ", which ran out or was revoked", Key: "refused",
			Fix: "Put a fresh token in " + variable + " in the .env of the profile, or take it out."}}, nil
	case status != http.StatusOK:
		return []doctor.Finding{{Status: doctor.Warn, Text: "GitHub answered the token with HTTP " + strconv.Itoa(status), Key: "status"}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "GitHub accepts " + variable}}, nil
}
