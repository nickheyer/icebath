package packages

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// stagePin names the marker a cross-target staged entry carries in place of a facts record.
const stagePin = ".stage-pin.json"

// stagedPin identifies the target and artifact digests a staged entry was built from.
type stagedPin struct {
	Target string   `json:"target"`
	SHA256 []string `json:"sha256"`
}

// stageAll stages each named program and its dependencies for target into the store without recording them as installed.
func (h *Packages) stageAll(ctx context.Context, cfg *config.Config, names []string, target string, r Reporter) (bool, error) {
	if target == CurrentTarget() {
		r.Line(fmt.Sprintf("%s is this machine's target. Install the programs without a target instead.", target), ToneBad)
		return false, nil
	}
	packages, sets, unknown := h.split(names)
	if len(unknown) > 0 || len(sets) > 0 {
		r.Line(fmt.Sprintf("Only programs can be staged for another target, not %s.", strs.And(append(unknown, sets...))), ToneBad)
		return false, nil
	}
	chain, err := h.walk(packages, target)
	if err != nil {
		return false, err
	}
	s := h.store()
	release, err := s.lock(ctx, r)
	if err != nil {
		return false, err
	}
	defer release()
	l := h.lock()
	ok := true
	for _, p := range chain {
		bar := newProgress(r, p.Name)
		entry, err := h.stage(ctx, cfg, p, l, s, target, func(stage string, done, total int64, label string) { bar.report(stage, done, total, label) }, r)
		bar.finish()
		if err != nil {
			if _, known := errors.AsType[*InstallError](err); !known && !IsDownload(err, Paused) {
				return false, err
			}
			failed(ctx, r, p.Name, err)
			ok = false
			continue
		}
		r.Line(fmt.Sprintf("Staged %s for %s in %s.", p.Name, target, entry), ToneGood)
		receiptOf(ctx).step(p.Name, true, "Staged for "+target, "")
	}
	return ok, nil
}

// stage realizes p's pin for a target other than this machine into the store, marking the entry with its pin instead of a facts record.
// The caller holds the store lock.
func (h *Packages) stage(ctx context.Context, cfg *config.Config, p *Package, l *lockfile, s *store, target string,
	step func(stage string, done, total int64, label string), r Reporter) (string, error) {
	version, pinned := l.version(p.Name)
	if !pinned && !p.termux(target) {
		return "", Failure(p.Name, "No version is pinned.", "/programs pin "+p.Name+" <version> pins one.")
	}
	if reason := p.unavailable(target); reason != "" {
		return "", Failure(p.Name, fmt.Sprintf("Unsupported on %s: %s", target, reason), "none")
	}
	if err := paused(ctx); err != nil {
		return "", err
	}
	s.reclaim()
	scratch, cleanup, err := s.scratch()
	if err != nil {
		return "", err
	}
	defer cleanup()
	artifacts := l.artifacts(p.Name, target)
	var planned *closure
	if p.termux(target) {
		if planned, err = h.plan(ctx, cfg.Getenv, p, target, s, scratch, r); err != nil {
			return "", installFailure(p, s.root, err)
		}
		version, artifacts = planned.version, planned.archives
	}
	if len(artifacts) == 0 {
		return "", Failure(p.Name, fmt.Sprintf("Pinned version %s has no download for %s.", version, target),
			"/programs pin "+p.Name+" <version> pins another version.")
	}
	entryName := p.entryName(version, target)
	entry, previousEntry := s.entry(entryName), s.entry(".previous-stage-"+entryName)
	pin := stagedPin{Target: target}
	for _, a := range artifacts {
		pin.SHA256 = append(pin.SHA256, a.SHA256)
	}
	marker, err := json.Marshal(pin)
	if err != nil {
		return "", err
	}
	// An interrupted publish left the previous staged entry aside, so it is put back before the entry is judged.
	if fsx.IsDir(previousEntry) {
		if err := h.restore(s, entry, previousEntry); err != nil {
			return "", err
		}
	}
	if held, err := os.ReadFile(filepath.Join(entry, stagePin)); err == nil && bytes.Equal(held, marker) && h.verify(p, entry, target) == "" {
		s.dropDownloads(artifacts)
		return entry, nil
	}
	err = func() error {
		build := &Build{Ctx: ctx, Version: version, Target: target, Archives: artifacts, host: h, report: reporter(r), logs: h.logsDir(cfg),
			env: h.spawned(cfg), closure: planned}
		staged, err := h.prepare(ctx, p, s, scratch, artifacts, build, realizing{step: step, held: true, report: r, logs: h.logsDir(cfg),
			env: cfg.Getenv, child: build.env})
		if err != nil {
			return err
		}
		if err := paused(ctx); err != nil {
			return err
		}
		if step != nil {
			step("verify", 0, 0, "")
		}
		reason, remedy := h.verify(p, staged, target), ""
		if reason != "" && p.Repair != nil {
			reason, remedy = p.Repair(ctx, h, cfg, build.report, staged, target, reason)
		}
		if reason != "" {
			return Failure(p.Name, "Staged files failed verification: "+reason, remedy)
		}
		if err := os.WriteFile(filepath.Join(staged, stagePin), marker, 0o644); err != nil {
			return err
		}
		if err := h.publishEntry(p, s, staged, entry, previousEntry, target, func() error { return nil }); err != nil {
			return err
		}
		s.dropDownloads(artifacts)
		return nil
	}()
	if err != nil {
		return "", installFailure(p, s.root, err)
	}
	return entry, nil
}
