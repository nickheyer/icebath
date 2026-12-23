package slash

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// usage is what /size takes: a profile to ask about from a client of the user's own, and a surface prompt.Surfaces lists.
const usage = "[@profile] [surface]"

type commands struct {
	prompt *prompt.Prompt
}

// Register adds /size to registry. It answers in icebath's own clients and in chat apps alike, and a client that has a view of the
// prompt's size is asked to open it.
func Register(registry *slash.Registry, pm *prompt.Prompt) {
	c := commands{prompt: pm}
	registry.Register(slash.Commands{{Name: "size", Usage: usage, Help: "Show how large the prompt of a new session here is, part by part",
		Sessionless: true, ReadOnly: true, UiAction: slash.OpenView("size"), Run: c.size}})
}

// size answers with the measured prompt a new session in the caller's folder would start with: on the surface the caller is on, or on
// the surface it names, for the caller's profile, or for the profile it names with @ from a client of the user's own.
func (c commands) size(ctx context.Context, call *slash.Call) (string, error) {
	call.Open(slash.OpenView("size").WithArgument(strings.TrimSpace(call.Argument)))
	cfg, rest, caller := call.Config, strings.TrimSpace(call.Argument), call.Caller()
	if named, after := profile.Split(call.Argument); named != "" {
		if !surface.IsDirect(caller.Surface) {
			return slash.Answered("", slash.Wrong("size", usage, "A chat app is answered about the profile it runs on, so name no profile there."))
		}
		reached, err := views.Profile(ctx, cfg, named)
		if err != nil {
			return "", err
		}
		cfg, rest = reached, after
	}
	if slash.Helping(rest) {
		return "Usage: /size " + usage + "\nShows the prompt a new session in this folder starts with, part by part, on the surface you are " +
			"on or on the one you name: " + listed() + ".", nil
	}
	platform := caller.Stamp()
	if rest != "" {
		named, ok := surfaceOf(rest)
		if !ok {
			return slash.Answered("", slash.Wrong("size", usage, strs.Typed(rest)+" is not a surface a prompt is built for. Name one of "+
				strs.Or(names())+", or none for the surface you are on."))
		}
		platform = named
	}
	sized, err := c.prompt.Size(ctx, cfg, call.Cwd, platform)
	if err != nil {
		return "", fmt.Errorf("The prompt could not be built. %s", strs.Full(err.Error()))
	}
	return said(sized), nil
}

// names returns the name of every surface prompt.Surfaces lists.
func names() []string {
	var out []string
	for _, each := range prompt.Surfaces() {
		out = append(out, each.Name)
	}
	return out
}

// listed returns every surface prompt.Surfaces lists with its title.
func listed() string {
	var out []string
	for _, each := range prompt.Surfaces() {
		out = append(out, each.Name+" ("+each.Title+")")
	}
	return strings.Join(out, ", ")
}

// surfaceOf returns the surface of prompt.Surfaces that word names, in any letter case or by another name of the same client kind,
// such as web for webapp.
func surfaceOf(word string) (string, bool) {
	known := prompt.Surfaces()
	for _, each := range known {
		if surface.Normalize(word) == each.Name {
			return each.Name, true
		}
	}
	for _, each := range known {
		if surface.Same(word, each.Name) {
			return each.Name, true
		}
	}
	return "", false
}

// titled returns the title prompt.Surfaces gives platform with its name, or the name alone for a surface it does not list, such as a
// chat app.
func titled(platform string) string {
	for _, each := range prompt.Surfaces() {
		if each.Name == platform {
			return each.Title + " (" + platform + ")"
		}
	}
	return platform
}

// changes says how often the parts of tier change, in words that follow the name of a part.
func changes(tier prompt.Tier) string {
	switch tier {
	case prompt.Identity, prompt.Stable:
		return "never changes"
	}
	return "changes " + strings.ToLower(tier.Changes())
}

// said writes a measured prompt as plain text that reads the same in an icebath client and in a chat app.
func said(sized prompt.Sizing) string {
	size := func(n int64) string { return strs.Size(float64(n)) }
	lines := []string{
		fmt.Sprintf("A new session here starts with a prompt of %s, %s.", size(sized.Bytes), strs.Counted(float64(sized.Chars), "characters")),
		"Surface: " + titled(sized.Platform),
		"Model: " + cmp.Or(sized.Model, "none set"),
	}
	if len(sized.Sections) > 0 {
		lines = append(lines, "", "Parts:")
		for _, section := range sized.Sections {
			lines = append(lines, "- "+section.Name+": "+size(section.Bytes))
		}
	}
	lines = append(lines, "", "How often each part changes:")
	for _, tier := range sized.Tiers {
		lines = append(lines, fmt.Sprintf("- %s, which %s: %s", strs.Capital(tier.Tier.Holds()), changes(tier.Tier), size(tier.Bytes)))
	}
	lines = append(lines, "", fmt.Sprintf("Tool descriptions: %s for %s.", size(sized.ToolBytes), strs.Count(int(sized.Tools), "tool")))
	for _, toolset := range sized.Toolsets {
		lines = append(lines, fmt.Sprintf("- %s: %s, %s", toolset.Name, strs.Count(int(toolset.Tools), "tool"), size(toolset.Bytes)))
	}
	if files := prompt.SourceLines(sized.Sources); len(files) > 0 {
		lines = append(lines, "", files[0]+":")
		lines = append(lines, files[1:]...)
	}
	return strings.Join(lines, "\n")
}
