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

	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Fallback identity used when SOUL.md is empty and to seed new profiles.
const defaultIdentity = provider.Persona

// Help instructions directing the agent to built-in slash references.
const helpGuidance = "For help with Icebath Agent itself (configuring, setting up, using, extending, or troubleshooting it) or to " +
	"understand your own features, tools, or capabilities, icebath's own help is the authoritative reference: `/help` for the slash " +
	"commands and `/settings` for every setting, which is where to point the user, since everything icebath does is done there. Never run " +
	"the icebath binary itself to check, and never direct the user to command-line flags."

// Help instructions used when the icebath-agent skill is listed in the current turn.
const helpSkillGuidance = "For help with Icebath Agent itself (configuring, setting up, using, extending, or troubleshooting it) or to " +
	"understand your own features, tools, or capabilities, icebath's own help is the authoritative reference: `/help` for the slash " +
	"commands and `/settings` for every setting, which is where to point the user, since everything icebath does is done there. Never run " +
	"the icebath binary itself to check, and never direct the user to command-line flags. The `icebath-agent` skill has the actual commands " +
	"and proven workflows. Load it with skill_view(name='icebath-agent') before " +
	"configuring, modifying, or troubleshooting Icebath so you don't guess or invent workarounds."

const soulFile = "SOUL.md"

// Returns the path to SOUL.md for the active profile.
func soulPath(env *prompt.Env) string {
	return filepath.Join(env.Config.ProfileDir(env.Config.Profile()), soulFile)
}

// Reports whether SOUL.md belongs to the user rather than a distribution manifest.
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

// Loads the profile's SOUL.md (seeding it with defaultIdentity if missing). User-owned threats are flagged and kept, while
// distribution-owned threats are blocked.
func identity(ctx context.Context, env *prompt.Env) string {
	if env.IgnoreRules {
		return defaultIdentity
	}
	soul := soulPath(env)
	// Replace broken or cyclic symlinks with defaultIdentity instead of writing through them.
	if _, err := os.Stat(soul); errors.Is(err, fs.ErrNotExist) || err != nil && fsx.Loops(soul) {
		if fsx.IsDir(filepath.Dir(soul)) {
			if err := fsx.Write(soul, []byte(defaultIdentity), 0o600); err != nil {
				env.Notify("Could not write the default " + soulFile + " to " + soul + ", so the default identity is used. " +
					Cause(err, "write"))
			}
		}
	}
	text, ok := read(ctx, env, soul)
	if text = strings.TrimSpace(text); !ok || text == "" {
		return defaultIdentity
	}
	if found := env.Threats(text, prompt.Context); len(found) > 0 {
		if !ownSoul(filepath.Dir(soul)) {
			env.Flag(prompt.Found{Source: prompt.SourceContext, From: "the distribution's " + soulFile, Threats: found, Did: prompt.DidRemove,
				See: "It came from the profile distribution rather than your own config. Open " + soul + " to inspect it."})
			return defaultIdentity + "\n\n" + blockedText(soulFile, found)
		}
		env.Flag(prompt.Found{Source: prompt.SourceContext, From: "your " + soulFile, Threats: found, Did: prompt.DidKeep,
			See: "Check " + soul + " if you did not write that text."})
	}
	return truncate(env, text, soulFile, soul)
}
