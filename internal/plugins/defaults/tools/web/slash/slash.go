package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/internal/web"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type commands struct {
	backends *web.Registry
}

// Register adds /web to registry.
func Register(registry *slash.Registry, backends *web.Registry) {
	registry.Register(commands{backends: backends})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{
			Name:        "web",
			Usage:       "[@profile] [status | free | auto | <service> [both|search|pages]]",
			Help:        "View or choose the web search and page reading service",
			Run:         c.web,
			Values:      c.values,
			LocalOnly:   true,
			Sessionless: true,
			UiAction:    slash.OpenView("web"),
		},
	}
}

func (c commands) web(ctx context.Context, call *slash.Call) (string, error) {
	named, rest := profile.Split(call.Argument)
	cfg := call.Config
	if named != "" {
		reached, err := views.Profile(ctx, cfg, named)
		if err != nil {
			return "", err
		}
		cfg = reached
	}
	words := strings.Fields(strings.TrimSpace(rest))
	first := ""
	if len(words) > 0 {
		first = strings.ToLower(words[0])
	}
	switch {
	case len(words) == 0:
		call.Open(slash.OpenView("web").WithArgument(strings.TrimSpace(call.Argument)))
		return c.summary(cfg), nil
	case (first == "status" || first == "list") && len(words) == 1:
		return c.summary(cfg), nil
	case len(words) > 2:
		return "", errors.New("Usage: /web [@profile] [status | free | auto | <service> [both|search|pages]].")
	}
	use := web.Both
	if len(words) == 2 {
		parsed, ok := parseUse(words[1])
		if !ok {
			return "", errors.New("Unknown capability " + words[1] + ". Use both, search, or pages.")
		}
		use = parsed
	} else if first != webconfig.Free && first != webconfig.Auto {
		if backend, ok := c.backends.Backend(cfg, first); ok {
			switch {
			case backend.Search != nil && backend.Extract == nil:
				use = web.Searches
			case backend.Search == nil && backend.Extract != nil:
				use = web.Pages
			}
		}
	}
	note, err := c.backends.Choose(cfg, first, use, "")
	if err != nil {
		return "", fmt.Errorf("Could not update web search service: %s", strs.Full(err.Error()))
	}
	return note, nil
}

func parseUse(word string) (web.Use, bool) {
	switch strings.ToLower(strings.TrimSpace(word)) {
	case "both", "all":
		return web.Both, true
	case "search", "searches":
		return web.Searches, true
	case "page", "pages", "read", "extract":
		return web.Pages, true
	}
	return web.Unchanged, false
}

func (c commands) summary(cfg *config.Config) string {
	read := c.backends.Read(cfg)
	var out strings.Builder
	out.WriteString(read.InUse(cfg) + "\n")
	for _, backend := range read.Backends(cfg) {
		standing := read.Standing(cfg, backend)
		fmt.Fprintf(&out, "- %s (%s): %s\n", cmp.Or(backend.Title, backend.Name), backend.Name, standing.State)
	}
	return strings.TrimRight(out.String(), "\n")
}

func (c commands) values(_ context.Context, ask slash.Ask) []slash.Value {
	if ask.Config == nil {
		return nil
	}
	switch len(ask.Words) {
	case 0:
		read := c.backends.Read(ask.Config)
		out := []slash.Value{
			{Text: "status", About: "Show active web search services"},
			{Text: webconfig.Free, About: "Use free web services without an API key"},
			{Text: webconfig.Auto, About: "Pick the best configured service automatically"},
		}
		for _, backend := range read.Backends(ask.Config) {
			standing := read.Standing(ask.Config, backend)
			out = append(out, slash.Value{Text: backend.Name, About: cmp.Or(backend.Title, backend.Name) + " (" + standing.State + ")"})
		}
		return out
	case 1:
		first := strings.ToLower(ask.Words[0])
		if first == "status" || first == "list" || first == webconfig.Free || first == webconfig.Auto {
			return nil
		}
		return []slash.Value{
			{Text: "both", About: "Use for web searches and reading pages"},
			{Text: "search", About: "Use for web searches only"},
			{Text: "pages", About: "Use for reading pages only"},
		}
	}
	return nil
}
