package slash

import (
	"context"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/slash/views"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/internal/surface"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// searchShown caps the matches /search lists in text. The search view pages through the rest.
const searchShown = 10

// viewing returns /search and /storage. told is the sessions host's own status, which /storage ends with.
func (c commands) viewing(told status.Registrant) slash.Commands {
	return slash.Commands{
		views.Of("search", "[@profile] [words]", "Search session messages", c.search),
		views.Of("storage", "[@profile]", "Clean up, export, repair and import sessions",
			func(ctx context.Context, cfg *config.Config, _ *slash.Call, _ string) (string, error) {
				return c.storage(ctx, cfg, told)
			}),
	}
}

// search lists the newest messages of the profile's own sessions that match words, with the session each is in.
func (c commands) search(ctx context.Context, cfg *config.Config, _ *slash.Call, words string) (string, error) {
	if words == "" {
		return "Name what to search for, such as /search deploy script.", nil
	}
	store, err := c.sessions.Of(cfg)
	if err != nil {
		return "", err
	}
	hits, err := store.Search(ctx, &sessionsv1.SearchRequest{Query: words, Limit: searchShown, Sort: "newest", Profile: cfg.Profile(),
		ExcludeSources: surface.Inner()})
	if err != nil {
		return "", fmt.Errorf("The search failed. %s", strs.Full(err.Error()))
	}
	if len(hits) == 0 {
		return "No message in this profile's sessions matches " + strs.Typed(words) + ".", nil
	}
	var out strings.Builder
	fmt.Fprintf(&out, "The newest %s for %s:\n", strs.Count(len(hits), "match"), strs.Typed(words))
	for _, hit := range hits {
		title := strs.Filled(strs.Line(hit.GetTitle()), hit.GetSessionId())
		fmt.Fprintf(&out, "- %s, %s (%s): %s\n", title, hit.GetTime().AsTime().Local().Format("2006-01-02 15:04"), hit.GetSessionId(),
			strs.Line(hit.GetSnippet()))
	}
	return strings.TrimRight(out.String(), "\n"), nil
}

// storage says how many sessions and messages the profile holds, where they come from, how large the store is and where it lives,
// then what the sessions host reports about itself.
func (c commands) storage(ctx context.Context, cfg *config.Config, told status.Registrant) (string, error) {
	store, err := c.sessions.Of(cfg)
	if err != nil {
		return "", err
	}
	stats, err := store.Stats(ctx, cfg.Profile())
	if err != nil {
		return "", fmt.Errorf("The session store could not be read. %s", strs.Full(err.Error()))
	}
	var out strings.Builder
	fmt.Fprintf(&out, "Profile %s holds %s with %s. The store takes %s at %s.\n", cfg.Profile(),
		strs.Count(int(stats.GetSessions()), "session"), strs.Count(int(stats.GetMessages()), "message"),
		strs.Size(float64(stats.GetBytes())), stats.GetPath())
	for _, source := range stats.GetSources() {
		fmt.Fprintf(&out, "- %s: %s\n", source.GetSource(), strs.Count(int(source.GetSessions()), "session"))
	}
	if said := status.Said(ctx, cfg, told); said != "" {
		out.WriteString(said + "\n")
	}
	out.WriteString("/autoprune deletes old sessions at server startup.")
	return out.String(), nil
}
