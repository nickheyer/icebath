package prompt

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Who the agent is when the profile's SOUL.md says nothing, and what a new profile's SOUL.md starts as
const defaultIdentity = provider.Persona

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

// Path of the SOUL.md of the env's profile
func soulPath(env *prompt.Env) string {
	return filepath.Join(env.Config.ProfileDir(env.Config.Profile()), soulFile)
}

// Whether the SOUL.md of the profile's folder is the user's own: the profile came from no distribution, or its distribution names what it
// owns and SOUL.md is not among them. A distribution that names nothing owns its whole payload, and a manifest that does not read is still
// a distribution's, so its SOUL.md is not the user's
func ownSoul(dir string) bool {
	manifest, err := profile.ReadManifest(dir)
	switch {
	case err != nil:
		return false
	case manifest == nil:
		return true
	}
	return len(manifest.Owned) > 0 && !slices.ContainsFunc(manifest.Owned, func(entry string) bool {
		return path.Clean(strings.ReplaceAll(entry, `\`, "/")) == soulFile
	})
}

// The profile's SOUL.md as the identity, seeded with the default identity when the profile has none, otherwise the default identity. What
// looks like an injection in the user's own file is told to the user and loaded anyway. A SOUL.md the profile's distribution owns came
// unscanned from elsewhere, so the agent keeps the default identity with the notice of the blocked file in place of the file's text
func identity(ctx context.Context, env *prompt.Env) string {
	if env.IgnoreRules {
		return defaultIdentity
	}
	soul := soulPath(env)
	// A link that points nowhere or back at itself is replaced by the default identity, never written through
	if _, err := os.Stat(soul); errors.Is(err, fs.ErrNotExist) || err != nil && fsx.Loops(soul) {
		if fsx.IsDir(filepath.Dir(soul)) {
			if err := fsx.Write(soul, []byte(defaultIdentity), 0o600); err != nil {
				env.Notify("⚠ icebath could not write the default " + soulFile + " to " + soul + ", so the agent uses its default identity. " +
					Cause(err, "write"))
			}
		}
	}
	text, ok := read(ctx, env, soul)
	if text = strings.TrimSpace(text); !ok || text == "" {
		return defaultIdentity
	}
	if found := prompt.Threats(text, prompt.Context); len(found) > 0 {
		if !ownSoul(filepath.Dir(soul)) {
			env.Flag(prompt.Found{Source: prompt.SourceContext, From: "the distribution's " + soulFile, Threats: found, Did: prompt.DidRemove,
				See: "It came with the profile's distribution, so it is not taken as your own. Open " + soul + " to read it."})
			return defaultIdentity + "\n\n" + blockedText(soulFile, found)
		}
		env.Flag(prompt.Found{Source: prompt.SourceContext, From: "your " + soulFile, Threats: found, Did: prompt.DidKeep,
			See: "Check " + soul + " if you did not write that text."})
	}
	return truncate(env, text, soulFile, soul)
}
