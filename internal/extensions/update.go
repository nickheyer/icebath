package extensions

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/internal/power"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Retry interval when background update checks are deferred on battery power.
const updateTick = time.Minute

// Available describes an available update for an installed extension.
type Available struct {
	// Current and available commit SHAs (or folder digests for local-folder installs).
	From, To string
	Checked  time.Time
}

// Updates returns cached available updates for cfg's profile keyed by extension name.
func (h *Extensions) Updates(cfg *config.Config) map[string]Available {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]Available{}
	for key, available := range h.updates {
		if key.profile == cfg.Profile() {
			out[key.name] = available
		}
	}
	return out
}

// CheckUpdates checks every installed extension's source for updates and updates the cached results.
// Unreachable sources preserve their prior status; the catalog is only queried if at least one extension came from it.
func (h *Extensions) CheckUpdates(ctx context.Context, cfg *config.Config) (map[string]Available, error) {
	found, _, err := h.checkUpdates(ctx, cfg)
	return found, err
}

// checkUpdates does what CheckUpdates does and also names the installed extensions whose source could not be queried, so their update
// status is unknown rather than current.
func (h *Extensions) checkUpdates(ctx context.Context, cfg *config.Config) (map[string]Available, []string, error) {
	defer h.working(cfg.Profile())()
	installed := h.Installed(cfg)
	var entries []Entry
	var catalogErr error
	if slices.ContainsFunc(installed, func(e *Extension) bool { return e.Record.Source == FromCatalog }) {
		entries, _, catalogErr = h.Offered(ctx, cfg, true)
	}
	// Treat the catalog as usable if a cached/embedded fallback supplied entries.
	catalog := catalogErr == nil || len(entries) > 0
	moved := false
	var unchecked []string
	for _, e := range installed {
		available, found, asked := h.newer(ctx, cfg, e, entries, catalog)
		if !asked {
			unchecked = append(unchecked, e.Name)
			continue
		}
		key := guestKey{cfg.Profile(), e.Name}
		h.mu.Lock()
		was, had := h.updates[key]
		if found {
			h.updates[key] = available
			moved = moved || !had || was.To != available.To
		} else {
			delete(h.updates, key)
			moved = moved || had
		}
		h.mu.Unlock()
	}
	if moved {
		h.changed(cfg.Profile())
	}
	return h.Updates(cfg), unchecked, catalogErr
}

// newer checks e's upstream source for a newer commit or digest, returning asked=false if the source could not be queried.
func (h *Extensions) newer(ctx context.Context, cfg *config.Config, e *Extension, entries []Entry, catalog bool) (available Available, found,
	asked bool) {
	now := time.Now()
	switch e.Record.Source {
	case FromCatalog:
		if !catalog {
			return Available{}, false, false
		}
		for _, entry := range entries {
			if entry.Name == e.Record.Entry && entry.Commit != "" && entry.Commit != e.Record.Commit {
				return Available{From: e.Record.Commit, To: entry.Commit, Checked: now}, true, true
			}
		}
	case FromGit:
		ref := cmp.Or(e.Record.Ref, "HEAD")
		result, err := git.Fetch(ctx, "", cfg.GetDuration(extensionsconfig.DownloadLimit), e.Record.URL, h.terminal.ChildEnv(cfg, nil), cfg.Getenv,
			git.LsRemoteArgs("--", e.Record.URL, ref)...)
		if err != nil || result.Code != 0 {
			return Available{}, false, false
		}
		if head := remoteCommit(result.Stdout, ref); head != "" && head != e.Record.Commit {
			return Available{From: e.Record.Commit, To: head, Checked: now}, true, true
		}
	case FromFolder:
		if !fsx.IsDir(e.Record.URL) {
			return Available{}, false, false
		}
		current, err := digest(e.Record.URL)
		if err != nil {
			return Available{}, false, false
		}
		if current != e.Record.Digest {
			return Available{From: e.Record.Digest, To: current, Checked: now}, true, true
		}
	}
	return Available{}, false, true
}

// remoteCommit resolves the checked-out commit SHA from git ls-remote output for ref (preferring branches, then peeled tags).
func remoteCommit(stdout, ref string) string {
	found := map[string]string{}
	var first string
	for _, line := range git.Lines(stdout) {
		commit, name, _ := strings.Cut(line, "\t")
		found[strings.TrimSpace(name)] = commit
		first = cmp.Or(first, commit)
	}
	return cmp.Or(found["refs/heads/"+ref], found["refs/tags/"+ref+"^{}"], found["refs/tags/"+ref], found[ref], first)
}

// Update fetches and stages the latest version of extension name from its recorded install source for user review.
func (h *Extensions) Update(ctx context.Context, cfg *config.Config, name string) (*Review, error) {
	e, ok := h.Extension(cfg, name)
	if !ok {
		return nil, fmt.Errorf("Extension %s is not installed.", name)
	}
	switch e.Record.Source {
	case FromCatalog:
		entries, removed, err := h.Offered(ctx, cfg, false)
		if !slices.ContainsFunc(entries, func(entry Entry) bool { return entry.Name == e.Record.Entry }) {
			if gone, ok := pulled(removed, e.Record.Entry, ""); ok {
				return nil, errors.New(gone.told(e.Title()))
			}
			if err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("%s is no longer listed in the catalog and cannot be updated. Remove it and reinstall from its repository.",
				e.Title())
		}
		return h.Inspect(ctx, cfg, e.Record.Entry, "")
	case FromGit:
		source := e.Record.URL
		if e.Record.Subdir != "" {
			source += "#" + e.Record.Subdir
		}
		return h.Inspect(ctx, cfg, source, e.Record.Ref)
	case FromFolder:
		return h.Inspect(ctx, cfg, e.Record.URL, "")
	}
	return nil, fmt.Errorf("%s has no recorded install source and cannot be updated. Remove and reinstall it.", name)
}

// Quiet reports whether an update review can be auto-applied without prompting the user.
func (r *Review) Quiet() bool {
	return !r.Widened && !r.Dangerous && !r.Caution && len(r.Missing) == 0 && !r.Builds
}

// Start runs the background loop that checks attended profiles for extension updates, auto-applies quiet updates,
// and stops idle project-local extension processes.
func (h *Extensions) Start(ctx context.Context) {
	h.Go(func() {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		defer context.AfterFunc(h.ctx, cancel)()
		// Subscribe to config changes for each attended profile so setting updates wake the loop.
		follows := map[string]func(){}
		defer func() {
			for _, stop := range follows {
				stop()
			}
		}()
		checked := map[string]time.Time{}
		for {
			var next time.Time
			soon := func(at time.Time) {
				if next.IsZero() || at.Before(next) {
					next = at
				}
			}
			for _, profile := range h.attending() {
				cfg := h.Config(profile)
				if follows[profile] == nil {
					follows[profile] = cfg.Follow(h.rouse)
				}
				// A settings file edit that turned an extension on or off acts as Turn does.
				if ctx.Err() == nil && h.config.Exists(profile) {
					h.reconcile(cfg)
				}
				every := cfg.GetDuration(extensionsconfig.UpdateCheck)
				if ctx.Err() != nil || every <= 0 || Safe(cfg) || !h.config.Exists(profile) || len(h.Installed(cfg)) == 0 {
					continue
				}
				if due := checked[profile].Add(every); time.Now().Before(due) {
					soon(due)
					continue
				}
				// Defer unattended update checks when battery policy pauses background downloads.
				if power.Held(cfg, power.Downloads, "Extension update check for "+profile) {
					soon(time.Now().Add(updateTick))
					continue
				}
				checked[profile] = time.Now()
				// Continue applying updates from other sources even if the catalog is unreachable.
				h.CheckUpdates(ctx, cfg)
				if cfg.GetBool(extensionsconfig.AutoApply) {
					h.applyQuiet(ctx, cfg)
				}
				soon(checked[profile].Add(every))
			}
			// Stop project extensions for projects that have exceeded the idle timeout.
			h.sweepPlaces()
			if at, ok := h.placesDue(); ok {
				soon(at)
			}
			var timer *time.Timer
			var tick <-chan time.Time
			if !next.IsZero() {
				timer = time.NewTimer(max(time.Until(next), 0))
				tick = timer.C
			}
			select {
			case <-ctx.Done():
			case <-tick:
			case <-h.roused:
			}
			if timer != nil {
				timer.Stop()
			}
			if ctx.Err() != nil {
				return
			}
		}
	})
}

// rouse wakes the background update and idle-sweep loop.
func (h *Extensions) rouse() {
	select {
	case h.roused <- struct{}{}:
	default:
	}
}

// applyQuiet installs all available updates that do not require user approval.
func (h *Extensions) applyQuiet(ctx context.Context, cfg *config.Config) {
	for name := range h.Updates(cfg) {
		review, err := h.Update(ctx, cfg, name)
		if err != nil {
			log.Warn().Str("extension", name).Str("profile", cfg.Profile()).Err(err).Msg("Failed to fetch extension update")
			continue
		}
		if !review.Quiet() {
			h.Cancel(cfg, review.Token)
			continue
		}
		if _, err := h.Install(ctx, cfg, review.Token, nil, false); err != nil {
			log.Warn().Str("extension", name).Str("profile", cfg.Profile()).Err(err).Msg("Failed to install extension update")
		}
	}
}

// Movable is an update UpdateAll can apply.
type Movable struct {
	Name     string
	From, To string
	// Install source the update comes from: catalog, git, or folder.
	Source string
}

// Skipped is an extension with an update UpdateAll does not apply, and why.
type Skipped struct {
	Name, Reason string
}

// Outcome is what applying one planned update did.
type Outcome struct {
	Name string
	// Status is OutcomeUpdated, OutcomeCurrent, OutcomeReview, or OutcomeFailed.
	Status string
	// Version range for an update, what needs review, or why it failed.
	Detail string
	// Activation of the updated extension, or nil.
	Activation *Activation
}

// Update outcome statuses.
const (
	OutcomeUpdated = "updated"
	OutcomeCurrent = "current"
	OutcomeReview  = "review"
	OutcomeFailed  = "failed"
)

// Plan is what UpdateAll found and, when applying, did.
type Plan struct {
	Movable []Movable
	Skipped []Skipped
	// Current counts installed extensions already up to date.
	Current  int
	Outcomes []Outcome
	// Err holds a catalog fetch failure; extensions from other sources were still checked.
	Err error
}

// short trims a commit or digest for display.
func short(revision string) string {
	if len(revision) > 8 {
		return revision[:8]
	}
	return revision
}

// UpdateAll checks every installed extension for an update and plans which ones can move: a catalog install re-pins to the reviewed commit,
// a git install pulls, and a folder install copies the folder again. An extension that fails to load, needs a newer icebath, or is held at
// a requested ref is skipped with the reason. With apply set, each planned update runs through the single-extension path in turn, so its
// security scan and consent still apply: an update that needs the user's review is left staged for /extensions update instead of being
// approved here, and one failure does not stop the rest.
func (h *Extensions) UpdateAll(ctx context.Context, cfg *config.Config, apply bool) Plan {
	found, unchecked, err := h.checkUpdates(ctx, cfg)
	plan := Plan{Err: err}
	var entries []Entry
	if slices.ContainsFunc(h.Installed(cfg), func(e *Extension) bool { return e.Record.Source == FromCatalog }) {
		entries, _, _ = h.Offered(ctx, cfg, false)
	}
	for _, e := range h.Installed(cfg) {
		available, ok := found[e.Name]
		switch {
		case e.Problem != "":
			plan.Skipped = append(plan.Skipped, Skipped{Name: e.Name, Reason: "needs fixing: " + e.Problem})
		case slices.Contains(unchecked, e.Name):
			plan.Skipped = append(plan.Skipped, Skipped{Name: e.Name, Reason: "update status unknown: its source could not be reached"})
		case !ok:
			plan.Current++
		case e.Record.Source == FromCatalog && e.Record.Ref != "":
			plan.Skipped = append(plan.Skipped, Skipped{Name: e.Name, Reason: "held at " + e.Record.Ref + "; update it by name with " +
				"/extensions update " + e.Name + " to move it"})
		default:
			if i := slices.IndexFunc(entries, func(entry Entry) bool { return entry.Name == e.Record.Entry }); i >= 0 &&
				e.Record.Source == FromCatalog && Older(entries[i].Icebath) {
				plan.Skipped = append(plan.Skipped, Skipped{Name: e.Name, Reason: "the update needs icebath " + entries[i].Icebath + " or newer"})
				continue
			}
			plan.Movable = append(plan.Movable, Movable{Name: e.Name, From: available.From, To: available.To, Source: e.Record.Source})
		}
	}
	if !apply {
		return plan
	}
	for _, move := range plan.Movable {
		plan.Outcomes = append(plan.Outcomes, h.updateOne(ctx, cfg, move))
	}
	return plan
}

// updateOne applies one planned update when its review needs no consent from the user.
func (h *Extensions) updateOne(ctx context.Context, cfg *config.Config, move Movable) Outcome {
	out := Outcome{Name: move.Name}
	review, err := h.Update(ctx, cfg, move.Name)
	if err != nil {
		out.Status, out.Detail = OutcomeFailed, strs.Full(err.Error())
		return out
	}
	if !review.Quiet() {
		h.Cancel(cfg, review.Token)
		var needs []string
		switch {
		case review.Dangerous:
			needs = append(needs, "the security scan found dangerous code")
		case review.Caution:
			needs = append(needs, "the security scan has findings to read")
		}
		if review.Widened {
			needs = append(needs, "it asks for more permissions")
		}
		if len(review.Missing) > 0 {
			needs = append(needs, "it needs settings that are not set")
		}
		if review.Builds {
			needs = append(needs, "it builds code on install")
		}
		out.Status = OutcomeReview
		out.Detail = "Not applied because " + strings.Join(needs, " and ") + ". Run /extensions update " + move.Name + " to review it."
		return out
	}
	e, err := h.Install(ctx, cfg, review.Token, nil, false)
	if err != nil {
		out.Status, out.Detail = OutcomeFailed, strs.Full(err.Error())
		return out
	}
	moved := e.Record.Commit
	if move.Source == FromFolder {
		moved = e.Record.Digest
	}
	if moved == move.From {
		out.Status = OutcomeCurrent
		return out
	}
	out.Status, out.Detail = OutcomeUpdated, short(move.From)+".."+short(move.To)
	out.Activation = h.Activate(ctx, cfg, e.Name)
	return out
}
