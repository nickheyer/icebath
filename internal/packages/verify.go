package packages

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Verdict is the outcome of verifying one program against the lockfile and its recorded digest.
type Verdict int

const (
	// Installed at the pinned version, verified, and matching its recorded digest.
	VerifiedOK Verdict = iota + 1
	VerifiedAbsent
	// Installed at a version or build other than the pin.
	VerifiedOutdated
	// Installed but failing verification.
	VerifiedBroken
	// Installed files no longer match the digest recorded at install time.
	VerifiedTampered
	// Installed files could not be read.
	VerifiedUnreadable
	VerifiedUnsupported
	// Supplied by the system package that installed icebath.
	VerifiedProvided
	// Staged files verified, but this machine cannot run them.
	VerifiedStaged
)

// Verified is the verification result for one program.
type Verified struct {
	Name    string
	Verdict Verdict
	// Installed version, if any.
	Version string
	// Explanation of the verdict.
	Detail string
	// True for optional and internal programs, whose absence or drift does not fail the check.
	Optional bool
}

// Verification reports every pinned program's state and the health of the shared uv cache.
type Verification struct {
	Programs []Verified
	// Shared uv cache directory checked for corrupt entries.
	Cache string
	// Packages with corrupt uv cache entries left after the check, and packages whose entries were removed.
	Corrupt, Repaired []string
	// Error from checking or repairing the uv cache.
	CacheError string
	// True when no program is broken, changed since it was installed or unreadable, no required program is absent or at a version other
	// than the pin, and the uv cache has neither a corrupt entry nor an error
	OK bool
}

// Verify checks every pinned program against the lockfile, re-hashing installed files against their recorded digests, and reports
// corrupt uv cache entries, deleting them when repair is set. Verification never installs or changes a program.
func (h *Packages) Verify(ctx context.Context, cfg *config.Config, repair bool) (*Verification, error) {
	l := h.lock()
	target := CurrentTarget()
	s := h.store()
	f, err := readFacts(s.root, false)
	if err != nil {
		return nil, err
	}
	out := &Verification{OK: true}
	for _, name := range l.names() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p, err := h.Package(name)
		if err != nil {
			return nil, err
		}
		row := h.verifyOne(cfg, p, l, f, s, target)
		switch row.Verdict {
		case VerifiedAbsent, VerifiedOutdated:
			out.OK = out.OK && row.Optional
		case VerifiedBroken, VerifiedTampered, VerifiedUnreadable:
			out.OK = false
		}
		out.Programs = append(out.Programs, row)
	}
	out.Cache = h.uvCache()
	corrupt := corruptCached(out.Cache)
	if len(corrupt) > 0 && repair {
		names := slices.Sorted(maps.Keys(corrupt))
		if err := h.purgeCache(ctx, cfg, names); err != nil {
			out.CacheError = err.Error()
		}
		left := corruptCached(out.Cache)
		for _, name := range names {
			if !left[name] {
				out.Repaired = append(out.Repaired, name)
			}
		}
		corrupt = left
	}
	out.Corrupt = slices.Sorted(maps.Keys(corrupt))
	if len(out.Corrupt) > 0 || out.CacheError != "" {
		out.OK = false
	}
	return out, nil
}

// verifyOne judges a single pinned program.
func (h *Packages) verifyOne(cfg *config.Config, p *Package, l *lockfile, f *facts, s *store, target string) Verified {
	row := Verified{Name: p.Name, Optional: p.optionalOn(target) || p.Internal}
	if reason := p.Missing(target); reason != "" {
		row.Verdict, row.Detail = VerifiedUnsupported, reason
		return row
	}
	pinnedVersion, _ := l.version(p.Name)
	if program, ok := h.Pinned(p.Name); ok {
		row.Version = pinnedVersion
		if lost := h.Lost(p.Name); lost != "" {
			row.Verdict, row.Detail = VerifiedBroken, lost
			return row
		}
		row.Verdict, row.Detail = VerifiedOK, "Built into the icebath image at "+program+"."
		return row
	}
	var pinned *string
	if v, ok := l.version(p.Name); ok {
		pinned = &v
	}
	f = f.pinned(p.Name, pinned, l.identity(p.Name, target))
	got, recorded := f.get(p.Name)
	if recorded {
		row.Version = got.Version
	}
	if why := p.abiReason(target); why != "" {
		if !recorded || !f.installed(p.Name, s.root, nil, nil) {
			row.Verdict, row.Detail = VerifiedUnsupported, why
			return row
		}
		entry := s.entry(got.Entry)
		if bin := p.binary(entry, target); bin != "" {
			if reason := presence(bin, entry, target, p.Emulated); reason != "" {
				row.Verdict, row.Detail = VerifiedBroken, "Staged files failed verification: "+reason+"."
				return row
			}
		}
		if verdict, detail := digestVerdict(entry, got); verdict != 0 {
			row.Verdict, row.Detail = verdict, detail
			return row
		}
		row.Verdict, row.Detail = VerifiedStaged, "Staged files are verified, but this machine cannot run them: "+why+"."
		return row
	}
	if !recorded {
		if found := h.provided(cfg, p); found != "" {
			row.Verdict, row.Detail = VerifiedProvided, "Supplied by the system package at "+found+"."
			return row
		}
		row.Verdict = VerifiedAbsent
		return row
	}
	if !f.installed(p.Name, s.root, nil, nil) {
		row.Verdict, row.Detail = VerifiedBroken, "Its store entry "+s.entry(got.Entry)+" is missing."
		return row
	}
	var version *string
	if v, ok := l.version(p.Name); ok {
		version = &v
	}
	if !f.matches(p.Name, version, l.identity(p.Name, target)) || !l.planned(p, target) {
		row.Verdict = VerifiedOutdated
		switch {
		case pinnedVersion != "" && pinnedVersion != got.Version:
			row.Detail = fmt.Sprintf("Installed %s, and %s is pinned.", got.Version, pinnedVersion)
		default:
			row.Detail = "Installed from downloads other than the pinned ones."
		}
		return row
	}
	entry := s.entry(got.Entry)
	if reason := h.verify(p, entry, target); reason != "" {
		row.Verdict, row.Detail = VerifiedBroken, "Installed but failed verification: "+reason+"."
		return row
	}
	if verdict, detail := digestVerdict(entry, got); verdict != 0 {
		row.Verdict, row.Detail = verdict, detail
		return row
	}
	row.Verdict = VerifiedOK
	return row
}

// digestVerdict re-hashes entry against the digest recorded at install time, returning 0 when they match or none was recorded.
func digestVerdict(entry string, got fact) (Verdict, string) {
	if got.Digest == "" {
		return 0, ""
	}
	digest, err := treeDigest(entry)
	if err != nil {
		detail := "Its files could not be read: " + err.Error() + "."
		if denied := deniedEntry(err, filepath.Dir(entry)); denied != "" {
			detail += " " + deniedRemedy(denied)
		}
		return VerifiedUnreadable, detail
	}
	if digest != got.Digest {
		return VerifiedTampered, "Installed files do not match the digest recorded at install time."
	}
	return 0, ""
}

// purgeCache deletes the uv cache entries of names, cleaning them through uv when it is already installed without realizing toolchains.
func (h *Packages) purgeCache(ctx context.Context, cfg *config.Config, names []string) error {
	cache := h.uvCache()
	p, err := h.Package(UV)
	if err != nil {
		return err
	}
	got, err := h.installed(p, true)
	if err != nil || got == nil || got.Binary == "" || !fsx.IsFile(got.Binary) {
		return removeCorrupt(ctx, cache, names)
	}
	env, err := uvBase(h.spawned(cfg), "")
	if err != nil {
		return err
	}
	e := &pyenv{uv: got.Binary, dest: cache, cache: cache, env: env, logs: h.logsDir(cfg), verbose: verbose(cfg)}
	return e.purge(ctx, names)
}
