package backup

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// keeper is a Holder with a Kept it returned and the settings of the profile whose Keeps returned it. id tells the registrants of the
// backup apart: every Kept one Holder returns for a part is one store, held once.
type keeper struct {
	holder Holder
	id     int
	cfg    *config.Config
	kept   Kept
}

// hold takes the hold on k's store.
func (k *keeper) hold(ctx context.Context) (func(), error) {
	return k.holder.Hold(ctx, k.cfg, k.kept)
}

// group is the store a Holder keeps whole in a part: the files under every path it declared there.
type group struct {
	keeper *keeper
	// part is the part it is in and dir the folder of that part as listed; key names the store by part and Holder.
	part     *part
	dir, key string
	// skipped and oversized are what listing the part without the hold found too large to copy in the store; they stand in the manifest
	// only when the hold cannot be had, since listing the store again under the hold measures it again.
	skipped   []string
	oversized bool
}

// groupOf returns the store a Holder keeps whole that the path names in part x, whose folder is dir, is in, or nil when no Holder
// declared a path that covers names. groups holds each one found so far by part and Holder, and gets the one returned when it is new.
func groupOf(groups map[string]*group, x *part, dir string, names []string) *group {
	var found *rule
	for i := range x.rules {
		if r := &x.rules[i]; r.keeper != nil && r.covers(names) && (found == nil || len(r.names) < len(found.names)) {
			found = r
		}
	}
	if found == nil {
		return nil
	}
	// Key by registrant identity and scope (profile vs shared + external path), not merged part name, so a nested external Holder store
	// keeps the exact same key in putBack and snapshotHeld even when putBack builds parts across all profiles.
	profile := ""
	if found.keeper.cfg != nil {
		profile = found.keeper.cfg.Profile()
	}
	scope := "profile:" + profile
	if strings.HasPrefix(x.name, "outside/") {
		scope = "outside:" + profile + "\x00" + filepath.Clean(found.keeper.kept.Path)
	}
	key := scope + "\x00" + strconv.Itoa(found.keeper.id)
	if h := groups[key]; h != nil {
		return h
	}
	h := &group{keeper: found.keeper, part: x, dir: dir, key: key}
	groups[key] = h
	return h
}

// roots returns where the store h is on this computer: the outermost of the paths its Holder declared in the part, wildcards matched
// against what is there now.
func (h *group) roots() []string {
	var outer []rule
	for _, r := range h.part.rules {
		if r.keeper == nil || r.keeper.id != h.keeper.id {
			continue
		}
		if !slices.ContainsFunc(h.part.rules, func(o rule) bool {
			return o.keeper != nil && o.keeper.id == h.keeper.id && len(o.names) < len(r.names) && o.covers(r.names)
		}) {
			outer = append(outer, r)
		}
	}
	var out []string
	for _, r := range outer {
		found := []string{h.dir}
		for _, name := range r.names {
			var next []string
			for _, at := range found {
				if !strings.ContainsAny(name, "*?[") {
					next = append(next, filepath.Join(at, name))
					continue
				}
				entries, _ := os.ReadDir(at)
				for _, entry := range entries {
					if matches(name, entry.Name()) {
						next = append(next, filepath.Join(at, entry.Name()))
					}
				}
			}
			found = next
		}
		for _, path := range found {
			if !slices.Contains(out, path) {
				out = append(out, path)
			}
		}
	}
	return out
}

// grouped returns the store a Holder keeps whole that names in x is in, or nil. A plan that lists one held store again tracks none.
func (p *plan) grouped(x *part, dir string, names []string) *group {
	if p.groups == nil {
		return nil
	}
	return groupOf(p.groups, x, dir, names)
}

// under copies the files of the store h as they are while h is held. It takes the hold, unless the caller of the backup holds the store
// already (p.prior), lists the files afresh the way p listed them, passes each to copy, and lets the hold go. When the hold cannot be had
// it passes each file p listed there to copy with the reason instead. It returns the fresh listing, whose files too large to copy stand
// for the store in the manifest, and the error of copy or the end of ctx, which stop it.
func (p *plan) under(ctx context.Context, h *group, copy func(x member, problem string) error) (plan, error) {
	release, err := func() {}, error(nil)
	if why, held := p.prior[h.key]; !held {
		release, err = h.keeper.hold(ctx)
	} else if why != "" {
		err = errors.New(why)
	}
	if err != nil {
		if ctx.Err() != nil {
			return plan{}, ctx.Err()
		}
		problem := strs.Sentence(err.Error())
		for _, x := range p.members {
			if x.held != h {
				continue
			}
			if err := copy(x, problem); err != nil {
				return plan{}, err
			}
		}
		return plan{skipped: h.skipped, oversized: h.oversized}, nil
	}
	defer release()
	fresh := plan{secrets: p.secrets, credentials: p.credentials, why: p.why, skip: p.skip, limit: p.limit}
	for _, root := range h.roots() {
		fresh.list(h.part, h.dir, root, map[string]bool{})
	}
	for _, x := range fresh.members {
		if err := ctx.Err(); err != nil {
			return plan{}, err
		}
		if err := copy(x, ""); err != nil {
			return plan{}, err
		}
	}
	return fresh, nil
}

// relisted adds what listing a held store again found too large to copy, fresh, to what m says was left out for size.
func (m *Manifest) relisted(fresh plan) {
	m.Skipped = append(m.Skipped, fresh.skipped...)
	m.Oversized = m.Oversized || fresh.oversized
}

// stage copies the file of x to to while its store is held, with the file's modification time, and returns x read from the copy, so an
// archive compresses it after letting the hold go. A database is copied with SQLite's online backup and a link keeps the text it was
// listed with. It returns why the file could not be copied, or the end of ctx.
func stage(ctx context.Context, x member, to string) (member, string, error) {
	if x.link != "" {
		return x, "", nil
	}
	if x.database {
		if err := sqlitex.Copy(ctx, x.path, to, copyWait); err != nil {
			if ctx.Err() != nil {
				return x, "", ctx.Err()
			}
			return x, strs.Sentence(err.Error()), nil
		}
	} else if err := copyFile(x.path, to); err != nil {
		return x, strs.Sentence(err.Error()), nil
	}
	if info, err := os.Lstat(x.path); err == nil {
		os.Chtimes(to, info.ModTime(), info.ModTime())
	}
	x.staged = to
	return x, "", nil
}

// copyFile copies the file at from to a new file at to that only this account can read.
func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(to)
	}
	return err
}

// stagedCopy names the copy of the n-th file of a held store in an archive's staging folder.
func stagedCopy(staging string, n int) string {
	return filepath.Join(staging, "held-"+strconv.Itoa(n))
}

// holds takes the hold on each store a Holder keeps whole before a restore puts the first of its files in place, and lets it go once
// the last one is settled, so no writer of the store and no garbage collection sees it half put back.
type holds struct {
	ctx context.Context
	// left counts the files of each store not settled yet, released holds each taken hold's release, and failed why a hold could not be
	// had.
	left     map[*group]int
	released map[*group]func()
	failed   map[*group]string
}

// holdsFor returns the holds of the stores the files of writes are in.
func holdsFor(ctx context.Context, writes []writing) *holds {
	h := &holds{ctx: ctx, left: map[*group]int{}, released: map[*group]func(){}, failed: map[*group]string{}}
	for _, w := range writes {
		if w.held != nil {
			h.left[w.held]++
		}
	}
	return h
}

// take holds the store w is in, when it is in one and is not held yet, and returns why w cannot be put in place: the hold could not be
// had. A store whose hold could not be had is not asked again.
func (h *holds) take(w writing) string {
	if w.held == nil || h.released[w.held] != nil {
		return ""
	}
	if why, ok := h.failed[w.held]; ok {
		return why
	}
	release, err := w.held.keeper.hold(h.ctx)
	if err != nil {
		why := strs.Sentence(err.Error())
		h.failed[w.held] = why
		return why
	}
	h.released[w.held] = release
	return ""
}

// settled counts w as settled and lets the hold on its store go once every file of the store is.
func (h *holds) settled(w writing) {
	if w.held == nil {
		return
	}
	h.left[w.held]--
	if release := h.released[w.held]; release != nil && h.left[w.held] == 0 {
		release()
		delete(h.released, w.held)
	}
}

// close lets every hold still taken go.
func (h *holds) close() {
	for held, release := range h.released {
		release()
		delete(h.released, held)
	}
}
