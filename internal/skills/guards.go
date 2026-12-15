package skills

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// LockRefusal returns the standard refusal message for a user-locked skill.
func LockRefusal(name string) string {
	return fmt.Sprintf("Skill '%s' is locked by the user, so the agent cannot change it: skill_manage, write_file, patch and terminal all refuse. Don't retry or work around it, and don't copy it under another name. Tell the user what you would change. They can unlock it on the Curator screen (/curator unlock %s).", name, name)
}

// UnreadableRefusal returns the fail-closed refusal message when .usage.json cannot be parsed.
func UnreadableRefusal(detail string) string {
	return strings.TrimSpace("skills/.usage.json stores the user's skill locks but cannot be read right now, so the agent cannot tell which " +
		"skills are locked and refuses to change any of them. Don't retry or work around it, and don't copy a skill under another name. Tell " +
		"the user their lock record is damaged. Repairing or deleting that file restores the guards. " + strs.Full(detail))
}

// preflight checks the user content lock and, for deletes, the background review ownership guard.
func (s *Scope) preflight(ctx context.Context, action, name string) Result {
	if refused := s.lockGuard(name, action); refused != nil {
		return refused
	}
	if action != "delete" {
		return nil
	}
	if dir, ok := s.Find(name); ok {
		return s.reviewDeleteGuard(ctx, name, dir)
	}
	return nil
}

// lockGuard blocks edits to a user-locked skill by any alias and fails closed if the lock file is unreadable. Creating a skill under a
// locked name is also refused because it would duplicate the locked skill. When the lock record is unreadable, creation is still allowed
// because new folders cannot shadow skills in other tiers.
func (s *Scope) lockGuard(name, action string) Result {
	if name == "" {
		return nil
	}
	if action == "create" {
		if locked, err := s.IsLocked(name); err == nil && locked {
			return failure(fmt.Sprintf("Refusing create: %s", LockRefusal(name)), Result{"_locked": true})
		}
		return nil
	}
	candidates := []string{name, filepath.Base(name)}
	if dir, ok := s.Find(name); ok {
		candidates = append(candidates, filepath.Base(dir), readName(filepath.Join(dir, "SKILL.md"), filepath.Base(dir)))
	}
	for _, candidate := range strs.Unique(candidates) {
		locked, err := s.IsLocked(candidate)
		if err != nil {
			return failure(fmt.Sprintf("Refusing %s for skill '%s': %s", action, name, UnreadableRefusal(err.Error())), Result{"_locked": true})
		}
		if locked {
			return failure(fmt.Sprintf("Refusing %s: %s", action, LockRefusal(candidate)), Result{"_locked": true})
		}
	}
	return nil
}

// reviewDeleteGuard restricts background review deletions to skills managed by the curator.
func (s *Scope) reviewDeleteGuard(ctx context.Context, name, dir string) Result {
	if reviewing(ctx) == nil {
		return nil
	}
	const refuse = "Refusing background curator delete for"
	if record, err := s.Record(name); err == nil && record.Pinned {
		return failure(fmt.Sprintf("%s pinned skill '%s': pinned skills are off limits to autonomous maintenance. Ask the user to unpin it on the Curator screen (/curator unpin %s) if they want it changed.", refuse, name, name), nil)
	}
	if s.ExternalPath(dir) {
		return failure(fmt.Sprintf("%s skill '%s': the skill lives in skills.external_dirs, which are externally owned and read-only to autonomous curation.", refuse, name), nil)
	}
	unverified := failure(fmt.Sprintf("%s skill '%s': agent ownership could not be verified because the provenance record is unavailable or unreadable.", refuse, name), nil)
	if s.HubInstalled(name) {
		return failure(fmt.Sprintf("%s hub-installed skill '%s'.", refuse, name), nil)
	}
	bundled, err := s.Bundled(name)
	if err != nil {
		return unverified
	}
	if bundled {
		return failure(fmt.Sprintf("%s bundled skill '%s'.", refuse, name), nil)
	}
	usage, err := s.Usage()
	if err != nil {
		return unverified
	}
	if record := usage[name]; !record.Managed() {
		detail := "no usage record"
		if record != nil {
			detail = "created_by=" + strings.TrimSpace(record.CreatedBy)
			if record.CreatedBy == "" {
				detail = "created_by=None"
			}
		}
		return failure(fmt.Sprintf("%s skill '%s': the curator does not manage it (%s), and only skills it manages may be archived autonomously. The user can adopt it on the Curator screen (/curator adopt %s) to opt it in.", refuse, name, detail, name), nil)
	}
	return nil
}

// readGuard requires background reviews to read a skill file before modifying or removing it.
func (s *Scope) readGuard(ctx context.Context, name, target, action, label string) Result {
	if reviewing(ctx) == nil || readInReview(ctx, target) {
		return nil
	}
	return failure(fmt.Sprintf("Refusing background curator %s for skill '%s': the current %s content has not been loaded in this review turn. Call skill_view(name) for SKILL.md, or skill_view(name, file_path=...) for a supporting file, then retry the write using the content just returned.", action, name, label), Result{"_read_before_write_required": true})
}

// consolidationGuard requires background review deletes to specify a non-empty absorbed_into target.
func (s *Scope) consolidationGuard(ctx context.Context, name string, absorbed *string) Result {
	if reviewing(ctx) == nil || strings.TrimSpace(strs.Deref(absorbed)) != "" {
		return nil
	}
	return failure(fmt.Sprintf("Refusing background curator delete of skill '%s': the consolidation pass may only archive a skill it has absorbed into an umbrella. Pass absorbed_into=<umbrella> (the umbrella must already exist) to record a verified consolidation. Pruning a skill with no forwarding target is not permitted here because the curator archives unused skills on its own. Keeping '%s' active.", name, name), Result{"_fail_closed": true})
}
