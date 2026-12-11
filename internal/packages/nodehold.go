package packages

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// pnpmNoMature is pnpm's error code when the minimum release age refused every version a request matches.
const pnpmNoMature = "ERR_PNPM_NO_MATURE_MATCHING_VERSION"

// pnpmViolation matches the lines of pnpm's refusal that name each too-young version.
var pnpmViolation = regexp.MustCompile(`(?m)^\s+(\S+@\S+) was published at `)

// Longest putting a Node project back after a refused install may take.
const nodeRestoreWait = 900 * time.Second

// NodeHold is a Node project's state before an npm install that a release age exception widened, so the install can be checked against
// the hold afterwards and put back when it brought in more than the exception covers.
type NodeHold struct {
	tree   string
	cutoff time.Time
	// Versions the project's lock held before the install.
	locked map[string]map[string]bool
	// Manifests that existed before the install, by file name.
	manifests map[string][]byte
}

// HoldNode prepares an npm install of specs into tree under the profile's minimum release age. It returns the --before argument the
// install passes (nil when the hold is off) and, when a release age exception lists one of specs at an exact version younger than the
// hold, the NodeHold the install is checked with afterwards (nil otherwise). npm applies one date to the whole resolution, so the date
// then sits just past the newest such version's publish time, and Check refuses anything else younger than the hold that came in with it.
func (h *Packages) HoldNode(ctx context.Context, cfg *config.Config, runner *Runner, npm, tree string, specs []string) ([]string, *NodeHold) {
	cutoff := releaseCutoff(cfg, time.Now())
	if cutoff.IsZero() {
		return nil, nil
	}
	before := cutoff
	for _, spec := range specs {
		e, ok := parseExemption(spec)
		if !ok || len(e.versions) != 1 || !Exempt(cfg, e.name, e.versions[0]) {
			continue
		}
		times, err := publishTimes(ctx, runner, npm, tree, e.name)
		if err != nil {
			continue
		}
		if at, ok := times[e.versions[0]]; ok && at.After(before) {
			before = at.Add(time.Second)
		}
	}
	args := []string{"--before=" + before.UTC().Format(time.RFC3339)}
	if !before.After(cutoff) {
		return args, nil
	}
	held := &NodeHold{tree: tree, cutoff: cutoff, locked: lockedVersions(tree), manifests: map[string][]byte{}}
	for _, name := range []string{"package.json", "package-lock.json"} {
		if data, err := os.ReadFile(filepath.Join(tree, name)); err == nil {
			held.manifests[name] = data
		}
	}
	return args, held
}

// Check returns, sorted, each name@version the install brought into the project's lock that no release age exception lists and that was
// published after the hold allows, or whose publish time npm cannot report. When there are any, it puts the project back as it was before
// the install: the manifests it had, and the packages they install. The error reports a failure to put it back.
func (n *NodeHold) Check(ctx context.Context, cfg *config.Config, runner *Runner, npm string) ([]string, error) {
	var young []string
	for name, versions := range lockedVersions(n.tree) {
		var added []string
		for version := range versions {
			if !n.locked[name][version] && !Exempt(cfg, name, version) {
				added = append(added, version)
			}
		}
		if len(added) == 0 {
			continue
		}
		times, err := publishTimes(ctx, runner, npm, n.tree, name)
		for _, version := range added {
			if at, ok := times[version]; err != nil || !ok || at.After(n.cutoff) {
				young = append(young, name+"@"+version)
			}
		}
	}
	if len(young) == 0 {
		return nil, nil
	}
	slices.Sort(young)
	return young, n.restore(ctx, runner, npm)
}

// restore writes back the manifests the project had, removes those it did not have, and reinstalls what the restored manifests hold.
func (n *NodeHold) restore(ctx context.Context, runner *Runner, npm string) error {
	for _, name := range []string{"package.json", "package-lock.json"} {
		path := filepath.Join(n.tree, name)
		data, had := n.manifests[name]
		var err error
		if had {
			err = os.WriteFile(path, data, 0o644)
		} else if err = os.Remove(path); errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		if err != nil {
			return fmt.Errorf("Could not put %s back: %s", path, strs.Sentence(err.Error()))
		}
	}
	var args []string
	switch {
	case n.manifests["package-lock.json"] != nil:
		args = []string{"ci", "--no-audit", "--no-fund"}
	case n.manifests["package.json"] != nil:
		args = []string{"install", "--no-audit", "--no-fund", "--before=" + n.cutoff.UTC().Format(time.RFC3339)}
	default:
		// Nothing was installed with npm here before, so nothing the install added stays.
		if err := os.RemoveAll(filepath.Join(n.tree, "node_modules")); err != nil {
			return fmt.Errorf("Could not remove the packages installed in %s: %s", n.tree, strs.Sentence(err.Error()))
		}
		return nil
	}
	out, code, err := npmOutput(ctx, runner, npm, n.tree, nodeRestoreWait, args...)
	switch {
	case err != nil:
		return fmt.Errorf("Could not reinstall the Node packages of %s: %s", n.tree, strs.Sentence(err.Error()))
	case code != 0:
		return fmt.Errorf("Could not reinstall the Node packages of %s: npm exited with code %d: %s", n.tree, code, strs.Full(strs.Line(out)))
	}
	return nil
}

// Exempt reports whether the profile's release age exceptions list the exact version of the Node package name.
func Exempt(cfg *config.Config, name, version string) bool {
	for _, e := range exemptions(cfg) {
		if e.name == name && slices.Contains(e.versions, version) {
			return true
		}
	}
	return false
}

// HeldBack explains an npm or pnpm install the minimum release age refused, naming the versions it held back, or returns "" when output
// shows no such refusal. For npm it asks the registry, through npm in dir, for the newest version of each refused range.
func (h *Packages) HeldBack(ctx context.Context, runner *Runner, npm, dir, output string) string {
	if strings.Contains(output, pnpmNoMature) {
		var picks []string
		for _, m := range pnpmViolation.FindAllStringSubmatch(output, -1) {
			if !slices.Contains(picks, m[1]) {
				picks = append(picks, m[1])
			}
		}
		slices.Sort(picks)
		return exemptHint(picks)
	}
	if !noMatureVersion.MatchString(output) {
		return ""
	}
	return exemptHint(immaturePicks(ctx, runner, npm, dir, output))
}
