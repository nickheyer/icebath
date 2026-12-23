package update

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/power"
	updatesconfig "github.com/lotekrelay/icebath/v2/internal/update/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// refreshing is the task label used when program updates wait for AC power.
const refreshing = "Updating managed programs to pinned versions"

// Post-update startup tasks.
const (
	// Verify all feature databases and restore from recent snapshots if needed.
	stepDatabases = "databases"
	// Update managed feature programs to the versions pinned by the new release.
	stepPrograms = "programs"
	// Persist the destination channel when a retired channel redirects.
	stepChannel = "channel"
)

// Retry thresholds for post-update tasks.
const (
	triesAtOnce = 2
	retryWait   = 15 * time.Minute
	triesMost   = 6
)

// owed tracks pending post-update tasks persisted until the new binary completes them.
type owed struct {
	Update  string        `json:"update"`
	Install string        `json:"install"`
	Program string        `json:"program"`
	From    install.Build `json:"from"`
	To      install.Build `json:"to"`
	// Digest is the new binary SHA-256 digest used to detect external replacements.
	Digest string `json:"digest"`
	// Retired and Destination record channel redirection for stepChannel.
	Retired     string `json:"retired,omitempty"`
	Destination string `json:"destination,omitempty"`
	// Steps lists pending tasks, Failures records per-step errors, and Held records power-deferral reasons.
	Steps    []string          `json:"steps"`
	Failures map[string]string `json:"failures,omitempty"`
	Held     map[string]string `json:"held,omitempty"`
	Tries    int               `json:"tries"`
	Last     time.Time         `json:"last,omitzero"`
	Page     string            `json:"page,omitempty"`
	// Snapshot is the pre-update quick snapshot that post-update checks compare the profiles' files with.
	Snapshot string `json:"snapshot,omitempty"`
	// Settings lists the setting keys the previous build knew, so the first startup can name the settings this version adds.
	Settings []string `json:"settings,omitempty"`
	// Told holds the warnings post-update checks raised, kept until every task is done and the receipt records them.
	Told []string `json:"told,omitempty"`
}

// owedPath returns the pending post-update task file path for an installation.
func (u *Updater) owedPath(id string) string {
	return filepath.Join(u.records(), "owed", id+".json")
}

// owing loads pending post-update tasks for an installation.
func (u *Updater) owing(id string) (owed, bool) {
	var o owed
	data, err := os.ReadFile(u.owedPath(id))
	if err != nil || json.Unmarshal(data, &o) != nil {
		return owed{}, false
	}
	return o, true
}

func (u *Updater) keepOwed(o owed) error {
	data, err := json.MarshalIndent(o, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(u.owedPath(o.Install), data, 0o600)
}

// owe writes pending post-update tasks for the new binary's first startup.
func (r *run) owe(built install.Build) {
	snap := r.snapshot()
	o := owed{Update: snap.ID, Install: r.id, Program: r.plan.Install.Program, From: r.plan.Build, To: built,
		Steps: []string{stepDatabases, stepPrograms}, Page: r.plan.Target.Page, Settings: knownSettings(r.u.config)}
	if snap.Backup != nil {
		o.Snapshot = snap.Backup.Snapshot
	}
	o.Digest, _ = fsx.Digest(o.Program)
	if r.plan.Retired != "" {
		o.Retired, o.Destination = r.plan.Retired, r.plan.Channel
		o.Steps = append(o.Steps, stepChannel)
	}
	if err := r.u.keepOwed(o); err != nil {
		r.edit(func(rec *Receipt) {
			rec.owe("completion", "Failed to save post-update tasks: "+err.Error(), "")
		})
		return
	}
	r.edit(func(rec *Receipt) {
		rec.step("owed", true, "Post-update tasks will run on first startup of the new version.")
	})
}

// complete runs pending post-update tasks once the new binary starts, retrying failed steps until triesMost.
func (u *Updater) complete(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	u.settleOwed(ctx, false)
}

// Settle runs pending post-update tasks immediately, bypassing retry delays.
func (u *Updater) Settle(ctx context.Context) ([]string, error) {
	return u.settleOwed(ctx, true)
}

func (u *Updater) settleOwed(ctx context.Context, now bool) ([]string, error) {
	id := install.ID()
	o, ok := u.owing(id)
	if !ok {
		return nil, nil
	}
	b := install.Running()
	checkout := sync.OnceValue(func() string { return install.Source(ctx) })
	if !serves(ctx, b, o.To, checkout) {
		// A probe that cancellation cut short proves nothing, so the tasks are neither dropped nor kept for a rebuild.
		if ctx.Err() != nil {
			return o.Steps, ctx.Err()
		}
		// Wait for a binary that carries the update to run, and drop tasks if the binary was replaced out-of-band.
		if digest, err := fsx.Digest(o.Program); err == nil && o.Digest != "" && digest != o.Digest {
			// A rebuild that still carries the update keeps the tasks for its own first startup.
			if rebuilt, err := install.Read(o.Program); err == nil && serves(ctx, rebuilt, o.To, checkout) {
				o.Digest = digest
				u.keepOwed(o)
				return o.Steps, nil
			}
			if ctx.Err() != nil {
				return o.Steps, ctx.Err()
			}
			os.Remove(u.owedPath(id))
			u.amend(o.Update, func(r *Receipt) {
				r.owe("completion", "The updated binary was replaced before its first startup, so pending post-update tasks were dropped.", "")
			})
		}
		return o.Steps, nil
	}
	if !now && (o.Tries >= triesMost || o.Tries >= triesAtOnce && time.Since(o.Last) < retryWait) {
		return o.Steps, nil
	}
	h := u.holding("running post-update tasks")
	h.Update = o.Update
	release, other, err := lockUpdate(id, h)
	if err != nil || other != nil {
		return o.Steps, err
	}
	defer release()
	// Re-read in case another process completed the tasks while acquiring the lock.
	if o, ok = u.owing(id); !ok {
		return nil, nil
	}
	say := func(line string) { u.note(o.Update, line) }
	o.Failures, o.Held = map[string]string{}, map[string]string{}
	var left, failed []string
	stopped := false
	for i, step := range o.Steps {
		// A stop does not start another step, and the step it cut short did not fail: both wait for the next start.
		if ctx.Err() != nil {
			left, stopped = append(left, o.Steps[i:]...), true
			break
		}
		if why := u.held(step, now); why != "" {
			o.Held[step] = why
			left = append(left, step)
			continue
		}
		if err := u.settleStep(ctx, &o, step, say); err != nil {
			if ctx.Err() != nil {
				left, stopped = append(left, o.Steps[i:]...), true
				break
			}
			o.Failures[step] = err.Error()
			left = append(left, step)
			failed = append(failed, step)
			say(err.Error())
		}
	}
	o.Steps = left
	// The steps that finished before the stop stay done, and the stop does not count as a try.
	if stopped {
		u.keepOwed(o)
		return left, ctx.Err()
	}
	// Power-held steps did not attempt execution, so skip incrementing Tries.
	if len(failed) > 0 || len(o.Held) == 0 {
		o.Tries, o.Last = o.Tries+1, time.Now()
	}
	if len(left) > 0 {
		u.keepOwed(o)
		if len(failed) == 0 {
			return left, nil
		}
		retry := "icebath will retry on next startup."
		if o.Tries >= triesMost {
			retry = "Run /doctor to repair."
		}
		u.amend(o.Update, func(r *Receipt) {
			for _, step := range failed {
				r.owe(step, o.Failures[step], retry)
			}
		})
		return left, errors.New("Some post-update tasks failed: " + o.Failures[failed[0]])
	}
	os.Remove(u.owedPath(id))
	added := addedSettings(u.config, o.Settings)
	u.amend(o.Update, func(r *Receipt) {
		for _, line := range o.Told {
			r.step("checks", true, line)
		}
		if len(added) > 0 {
			r.step("settings", true, addedSaid(added))
		}
		r.Completed = time.Now()
		r.Followups = slices.DeleteFunc(r.Followups, func(f Followup) bool {
			return slices.Contains([]string{stepDatabases, stepPrograms, stepChannel, "completion"}, f.Step)
		})
		if r.Outcome == Partial && len(r.Followups) == 0 && len(r.Actions) == 0 {
			r.Outcome = Success
		}
	})
	text := "Updated icebath from " + o.From.Shown() + " to " + b.Shown() + "."
	if len(added) > 0 {
		text += " " + addedSaid(added)
	}
	for _, line := range o.Told {
		text += " " + strs.Full(line)
	}
	if o.Page != "" {
		text += " Release notes: " + o.Page
	}
	u.emit(Event{Kind: Completed, Text: text, Version: b.Shown(), Update: o.Update})
	say(text)
	return nil, nil
}

// settleStep executes one post-update task. Warnings the database checks raise are kept on o for the receipt and the completion notice.
func (u *Updater) settleStep(ctx context.Context, o *owed, step string, say func(string)) error {
	switch step {
	case stepDatabases:
		if u.backups == nil {
			return nil
		}
		o.Told = nil
		warn := func(line string) {
			say(line)
			o.Told = append(o.Told, line)
		}
		var broken []string
		for _, damage := range u.backups.AfterUpdate(ctx, o.Snapshot, warn) {
			if damage.Restored == "" {
				broken = append(broken, fmt.Sprintf("%s of %s (%s)", damage.Title, profileSaid(damage.Profile), damage.Problem))
			}
		}
		if len(broken) > 0 {
			return fmt.Errorf("Database checks failed with no valid snapshot to restore: %s. Run /backup to restore from a snapshot.",
				strings.Join(broken, ", "))
		}
	case stepPrograms:
		if !u.config.GetBool(updatesconfig.Programs) || u.packages == nil {
			return nil
		}
		return u.refreshPrograms(ctx, say)
	case stepChannel:
		adopted, err := u.adopt(o.Install, o.Program, o.Retired, o.Destination)
		if err != nil {
			return fmt.Errorf("Failed to save replacement channel %s for retired %s: %w", o.Destination, o.Retired, err)
		}
		if adopted {
			say("Switched update channel to " + o.Destination + " because " + o.Retired + " is retired.")
		}
	}
	return nil
}

// held returns a reason if a post-update step must wait for AC power, or empty if ready.
func (u *Updater) held(step string, now bool) string {
	if step != stepPrograms || !u.config.GetBool(updatesconfig.Programs) || u.packages == nil {
		return ""
	}
	if now {
		power.Release(power.Downloads, refreshing)
		return ""
	}
	return power.Waits(u.config, power.Downloads, refreshing)
}

// profileSaid formats a profile name, defaulting to "every profile" when empty.
func profileSaid(profile string) string {
	if profile == "" {
		return "every profile"
	}
	return "the profile " + profile
}

// refreshPrograms updates outdated managed programs to the versions pinned by the running build.
func (u *Updater) refreshPrograms(ctx context.Context, say func(string)) error {
	programs, err := u.packages.List(u.config)
	if err != nil {
		return err
	}
	var names []string
	for _, p := range programs {
		if p.Standing == packages.Outdated && !p.Updated {
			names = append(names, p.Name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	say("Updating " + fmt.Sprint(len(names)) + " managed programs to pinned versions...")
	ok, err := u.packages.Install(ctx, u.config, packages.InstallArgs{Names: names}, reporter{say: say})
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("Some managed programs failed to update to pinned versions. /programs history says which, and /programs check retries them.")
	}
	return nil
}

// reporter forwards package manager log lines to the update log.
type reporter struct {
	say func(string)
}

func (r reporter) Line(text string, _ packages.Tone) { r.say(text) }
func (r reporter) Status(string)                     {}
func (r reporter) Live() bool                        { return false }

// amend updates a saved update receipt in place, and writes nothing when change leaves the receipt unchanged.
func (u *Updater) amend(update string, change func(r *Receipt)) {
	r, ok := readReceipt(u.receipts(), update)
	if !ok || r.ID != update {
		return
	}
	before, err := json.Marshal(r)
	change(&r)
	if after, again := json.Marshal(r); err == nil && again == nil && bytes.Equal(before, after) {
		return
	}
	u.keep(&r)
}

// Owed returns pending post-update tasks, per-step failure or hold reasons, and the update ID.
func (u *Updater) Owed() (steps []string, why map[string]string, update string) {
	o, ok := u.owing(install.ID())
	if !ok {
		return nil, nil, ""
	}
	why = maps.Clone(o.Failures)
	if why == nil {
		why = map[string]string{}
	}
	maps.Copy(why, o.Held)
	return o.Steps, why, o.Update
}

// settingsNamed is how many added settings the completion notice names before it counts the rest.
const settingsNamed = 8

// knownSettings returns the keys of the settings this build registers for cfg's profile, leaving out internal ones.
func knownSettings(cfg *config.Config) []string {
	var keys []string
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			if !setting.Internal {
				keys = append(keys, setting.Key)
			}
		}
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

// addedSettings returns the titles of the settings this build registers that the previous build, which knew before, did not. A
// previous build that recorded nothing yields none.
func addedSettings(cfg *config.Config, before []string) []string {
	if len(before) == 0 {
		return nil
	}
	var added []string
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			if setting.Internal || slices.Contains(before, setting.Key) {
				continue
			}
			added = append(added, setting.Title+" in "+section.Title)
		}
	}
	return slices.Compact(added)
}

// addedSaid words the settings a new version adds.
func addedSaid(added []string) string {
	named := added[:min(len(added), settingsNamed)]
	if rest := len(added) - len(named); rest > 0 {
		named = append(slices.Clone(named), fmt.Sprintf("%d more", rest))
	}
	return "This version adds " + strs.Count(len(added), "setting") + ": " + strs.And(named) + ". Review them in /settings."
}
