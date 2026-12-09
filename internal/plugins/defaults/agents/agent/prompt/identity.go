package prompt

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Who the agent is when the profile's SOUL.md says nothing, and what a new profile's SOUL.md starts as
const defaultIdentity = provider.Identity

// Where the agent finds out about icebath itself
const helpGuidance = "For help with Icebath Agent itself (configuring, setting up, using, extending, or troubleshooting it) or to " +
	"understand your own features, tools, or capabilities, icebath's own help is the authoritative reference: `/help` for the slash " +
	"commands and `/settings` for every setting, which is where to point the user, since everything icebath does is done there. Never run " +
	"icebath's own program to find out, and never send the user to command line flags."

// Where the agent finds out about icebath itself when the turn lists the icebath-agent skill
const helpSkillGuidance = "For help with Icebath Agent itself (configuring, setting up, using, extending, or troubleshooting it) or to " +
	"understand your own features, tools, or capabilities, icebath's own help is the authoritative reference: `/help` for the slash " +
	"commands and `/settings` for every setting, which is where to point the user, since everything icebath does is done there. Never run " +
	"icebath's own program to find out, and never send the user to command line flags. The `icebath-agent` skill has the actual commands " +
	"and proven workflows. Load it with skill_view(name='icebath-agent') before " +
	"configuring, modifying, or troubleshooting Icebath so you don't guess or invent workarounds."

const soulFile = "SOUL.md"

// The profile's SOUL.md as the identity, seeded with the default identity when the profile has none, otherwise the default identity. The
// user's own file: what looks like an injection in it is told to the user and loaded anyway
func identity(ctx context.Context, env *prompt.Env) string {
	if env.IgnoreRules {
		return defaultIdentity
	}
	path := filepath.Join(env.Config.ProfileDir(env.Config.Profile()), soulFile)
	// A link that points nowhere or back at itself is replaced by the default identity, never written through
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) || err != nil && fsx.Loops(path) {
		if fsx.IsDir(filepath.Dir(path)) {
			if err := fsx.Write(path, []byte(defaultIdentity), 0o600); err != nil {
				env.Notify("⚠ icebath could not write the default " + soulFile + " to " + path + ", so the agent uses its default identity. " +
					Cause(err, "write"))
			}
		}
	}
	text, ok := read(ctx, env, path)
	if text = strings.TrimSpace(text); !ok || text == "" {
		return defaultIdentity
	}
	if found := prompt.Threats(text, prompt.Context); len(found) > 0 {
		env.Flag(prompt.Found{Source: prompt.SourceContext, From: "your " + soulFile, Threats: found, Did: prompt.DidKeep,
			See: "Check " + path + " if you did not write that text."})
	}
	return truncate(env, text, soulFile, path)
}
