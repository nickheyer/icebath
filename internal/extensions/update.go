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

	"github.com/nickheyer/icebath/v2/internal/config"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/git"
	"github.com/nickheyer/icebath/v2/internal/power"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// How often the profiles looked after are gone over for the checks of updates that are due
const updateTick = time.Minute

// Newer files a check found for an installed extension
type Available struct {
	// What it is at, and what the source is at now: commits, or digests for one copied from a folder
	From, To string
	Checked  time.Time
}

// Updates the last checks found for the extensions of the profile, by name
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

// Looks for newer files of every installed extension of the profile, keeping what it found; a source that can't be reached is left as it
// was, and the catalog is read only when an extension came from it
func (h *Extensions) CheckUpdates(ctx context.Context, cfg *config.Config) (map[string]Available, error) {
	defer h.working(cfg.Profile())()
	installed := h.Installed(cfg)
	var entries []Entry
	var catalogErr error
	if slices.ContainsFunc(installed, func(e *Extension) bool { return e.Record.Source == FromCatalog }) {
		entries, _, catalogErr = h.Offered(ctx, cfg, true)
	}
	// The catalog counts as asked while a copy of it was kept, which the entries then come from
	catalog := catalogErr == nil || len(entries) > 0
	moved := false
	for _, e := range installed {
		available, found, asked := h.newer(ctx, cfg, e, entries, catalog)
		if !asked {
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
	return h.Updates(cfg), catalogErr
}

// What newer files the source of an extension has, found false when it has none, and asked false when the source could not be asked,
// such as a repository out of reach or a folder that is gone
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
			"ls-remote", "--", e.Record.URL, ref)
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

// Commit an ls-remote of the ref answered, the one a clone of the ref checks out: the branch of that name, else the commit its tag points
// at rather than the tag itself, else the first ref it named, such as HEAD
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

// Fetches the extension again from where it came from and inspects it as an install does, the review replacing the installed extension
func (h *Extensions) Update(ctx context.Context, cfg *config.Config, name string) (*Review, error) {
	e, ok := h.Extension(cfg, name)
	if !ok {
		return nil, fmt.Errorf("No extension is called %s.", name)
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
			return nil, fmt.Errorf("The catalog no longer lists %s, so it can't be updated. Remove it and install it again from where it is now.",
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
	return nil, fmt.Errorf("%s has no record of where it came from, so it can't be updated. Remove it and install it again.", name)
}

// Whether a review can be installed without asking: nothing more is granted, nothing was found, nothing is missing and nothing is built
func (r *Review) Quiet() bool {
	return !r.Widened && !r.Dangerous && !r.Caution && len(r.Missing) == 0 && !r.Builds
}

// Starts what the host does in the background as the sessions start: the profile in use looked after, then the extensions of every profile
// looked after checked for updates as often as that profile's settings say, the quiet updates put in when they say so. It ends with the
// sessions or the host, a check under way with it
func (h *Extensions) Start(ctx context.Context) {
	h.attend(h.config.Profile())
	h.Go(func() {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		defer context.AfterFunc(h.ctx, cancel)()
		checked := map[string]time.Time{}
		for {
			for _, profile := range h.attending() {
				cfg := h.Config(profile)
				every := cfg.GetDuration(extensionsconfig.UpdateCheck)
				if ctx.Err() != nil || every <= 0 || time.Since(checked[profile]) < every || Safe(cfg) || !h.config.Exists(profile) {
					continue
				}
				// The check and the updates it puts in fetch new versions with nobody asking, so they wait for the computer to be plugged
				// in as On battery says of downloads
				if power.Held(cfg, power.Downloads, "The look for updates of the extensions of "+profile) {
					continue
				}
				checked[profile] = time.Now()
				// A catalog out of reach leaves the updates of other sources found, which go in all the same
				h.CheckUpdates(ctx, cfg)
				if cfg.GetBool(extensionsconfig.AutoApply) {
					h.applyQuiet(ctx, cfg)
				}
			}
			// The code of a project's extensions ends once no session worked in the project for its idle time
			h.sweepPlaces()
			select {
			case <-ctx.Done():
				return
			case <-time.After(updateTick):
			}
		}
	})
}

// Puts in every update found that asks nothing of the person
func (h *Extensions) applyQuiet(ctx context.Context, cfg *config.Config) {
	for name := range h.Updates(cfg) {
		review, err := h.Update(ctx, cfg, name)
		if err != nil {
			log.Warn().Str("extension", name).Str("profile", cfg.Profile()).Err(err).Msg("An extension update could not be fetched")
			continue
		}
		if !review.Quiet() {
			h.Cancel(cfg, review.Token)
			continue
		}
		if _, err := h.Install(ctx, cfg, review.Token, nil, false); err != nil {
			log.Warn().Str("extension", name).Str("profile", cfg.Profile()).Err(err).Msg("An extension update could not be put in")
		}
	}
}
