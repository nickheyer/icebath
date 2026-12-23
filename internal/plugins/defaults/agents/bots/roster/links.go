package roster

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Linked returns the bots a relaying client reaches on its other connections, each addressed by the shortest target that names it here
// unambiguously: its bare handle, its title slug, or handle@connection.
func (r *Roster) Linked(ctx context.Context, cfg *config.Config) ([]Bot, error) {
	if r.store == nil {
		return nil, nil
	}
	links, _, err := r.store.Links(ctx)
	if err != nil || len(links) == 0 {
		return nil, err
	}
	taken, err := r.taken(cfg)
	if err != nil {
		return nil, err
	}
	forms := linkForms(links, taken)
	out := make([]Bot, len(links))
	for i, link := range links {
		out[i] = linkBot(link, forms[i])
	}
	return out, nil
}

// Elsewhere resolves query among the bots a relaying client reaches only, for a bare name that addresses the caller's own bot here but may
// name a bot of the same name on another machine. It returns ErrNoBot when no relayed bot answers to it.
func (r *Roster) Elsewhere(ctx context.Context, cfg *config.Config, query string) (Bot, error) {
	want := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(query), "@"))
	if strings.ContainsAny(want, "/@") {
		return Bot{}, fmt.Errorf("No bot matches %s. %w", strs.Typed(query), ErrNoBot)
	}
	return r.linked(ctx, cfg, want, "", query)
}

// Form returns the target that addresses the bot with handle on a relaying client's connection from here, for stamping messages the
// client relays so replies route back.
func (r *Roster) Form(ctx context.Context, cfg *config.Config, connection, handle string) string {
	fallback := handle + "@" + connection
	if r.store == nil {
		return fallback
	}
	links, _, err := r.store.Links(ctx)
	if err != nil {
		return fallback
	}
	taken, err := r.taken(cfg)
	if err != nil {
		return fallback
	}
	for i, form := range linkForms(links, taken) {
		if strings.EqualFold(links[i].Connection, connection) && strings.EqualFold(links[i].Handle, handle) {
			return form
		}
	}
	return fallback
}

// linked resolves want (a handle, profile, or title slug) among relayed bots, on connection when given. It returns ErrNoBot when nothing
// matches and a plain error naming the choices when several bots match.
func (r *Roster) linked(ctx context.Context, cfg *config.Config, want, connection, query string) (Bot, error) {
	if r.store == nil || want == "" {
		return Bot{}, fmt.Errorf("No bot matches %s. %w", strs.Typed(query), ErrNoBot)
	}
	links, _, err := r.store.Links(ctx)
	if err != nil {
		return Bot{}, err
	}
	var rows []mail.Link
	for _, link := range links {
		if connection == "" || strings.EqualFold(link.Connection, connection) {
			rows = append(rows, link)
		}
	}
	matches := slices.DeleteFunc(slices.Clone(rows), func(link mail.Link) bool { return !linkIDs(link)[want] })
	if len(matches) == 0 {
		matches = slices.DeleteFunc(slices.Clone(rows), func(link mail.Link) bool { return !linkAliases(link)[want] })
	}
	switch len(matches) {
	case 0:
		if connection != "" {
			return Bot{}, fmt.Errorf("No bot named %s is listed on connection %s or as a configured peer. %w", strs.Typed(want),
				strs.Typed(connection), ErrNoBot)
		}
		return Bot{}, fmt.Errorf("No bot matches %s. %w", strs.Typed(query), ErrNoBot)
	case 1:
		taken, err := r.taken(cfg)
		if err != nil {
			return Bot{}, err
		}
		forms := linkForms(links, taken)
		at := slices.IndexFunc(links, func(link mail.Link) bool {
			return link.Connection == matches[0].Connection && link.Profile == matches[0].Profile
		})
		return linkBot(matches[0], forms[at]), nil
	}
	targets := make([]string, len(matches))
	for i, link := range matches {
		targets[i] = "@" + link.Handle + "@" + link.Connection
	}
	return Bot{}, fmt.Errorf("%d bots on other connections answer to %s. Use one of %s.", len(matches), strs.Typed(want), strs.Or(targets))
}

// taken returns the lowercase forms local bots and cfg's peers answer to, which a relayed bot's bare form must not shadow.
func (r *Roster) taken(cfg *config.Config) (map[string]bool, error) {
	local, err := r.Local()
	if err != nil {
		return nil, err
	}
	out := map[string]bool{mail.DefaultHandle: true}
	for _, peer := range r.Peers(cfg) {
		out[strings.ToLower(peer)] = true
	}
	for _, bot := range local {
		out[bot.Handle], out[bot.Profile] = true, true
		for _, friendly := range []string{bot.Title, bot.Name} {
			for _, form := range Aliases(friendly) {
				out[form] = true
			}
		}
	}
	return out, nil
}

// linkBot converts a relayed roster row into a roster entry addressed by form.
func linkBot(link mail.Link, form string) Bot {
	return Bot{Link: link.Connection, LinkLabel: strs.Filled(link.Label, link.Connection), There: link.Handle, Handle: form,
		Name: strs.Filled(link.Title, link.Handle), Title: link.Title, Role: Role(link.Title), Description: link.Description, Online: link.Online}
}

// linkIDs returns the lowercase routing IDs of a relayed bot: its handle and profile name.
func linkIDs(link mail.Link) map[string]bool {
	return map[string]bool{strings.ToLower(link.Handle): true, strings.ToLower(link.Profile): true}
}

// linkAliases returns every lowercase bare form that addresses a relayed bot: its routing IDs plus its title slugs.
func linkAliases(link mail.Link) map[string]bool {
	out := linkIDs(link)
	for _, form := range Aliases(link.Title) {
		out[form] = true
	}
	return out
}

// linkForms returns one unambiguous target per relayed row: the bare handle when no other relayed row and no local bot answers to it, else
// the title slug under the same test, else handle@connection.
func linkForms(links []mail.Link, taken map[string]bool) []string {
	ids, aliases := map[string]int{}, map[string]int{}
	for _, link := range links {
		for form := range linkIDs(link) {
			ids[form]++
		}
		for form := range linkAliases(link) {
			aliases[form]++
		}
	}
	out := make([]string, len(links))
	for i, link := range links {
		out[i] = link.Handle + "@" + link.Connection
		handle := strings.ToLower(link.Handle)
		if !taken[handle] && ids[handle] == 1 {
			out[i] = link.Handle
			continue
		}
		if slugs := Aliases(link.Title); len(slugs) > 0 && !taken[slugs[0]] && aliases[slugs[0]] == 1 {
			out[i] = slugs[0]
		}
	}
	return out
}
