package packages

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	packagesconfig "github.com/nickheyer/icebath/v2/internal/packages/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// noMatureVersion matches npm's report that a range has no version published before the --before date.
var noMatureVersion = regexp.MustCompile(`No matching version found for ((?:@[^@\s/]+/)?[^@\s]+)@(\S+?)\s+with a date before`)

// releaseCutoff returns the newest publish time a Node package version may have under the profile's minimum release age, or the
// zero time when the age hold is off.
func releaseCutoff(cfg *config.Config, now time.Time) time.Time {
	days := cfg.GetInt(packagesconfig.ReleaseAge)
	if days <= 0 {
		return time.Time{}
	}
	return now.Add(-time.Duration(days) * 24 * time.Hour)
}

// ReleaseAge returns the npm arguments that hold back versions newer than the profile's minimum release age, for features that
// install Node packages themselves; it returns nil when the hold is off.
func (h *Packages) ReleaseAge(cfg *config.Config) []string {
	if cutoff := releaseCutoff(cfg, time.Now()); !cutoff.IsZero() {
		return []string{"--before=" + cutoff.UTC().Format(time.RFC3339)}
	}
	return nil
}

// exemption is one exact release-age exception: a package and the versions it may take however young they are.
type exemption struct {
	name     string
	versions []string
}

// parseExemption splits name@v1 || v2 into its package and versions; other shapes are not exemptions.
func parseExemption(entry string) (exemption, bool) {
	entry = strings.TrimSpace(entry)
	at := strings.LastIndex(entry, "@")
	if at <= 0 || strings.Contains(entry[:at], "*") {
		return exemption{}, false
	}
	e := exemption{name: entry[:at]}
	for _, part := range strings.Split(entry[at+1:], "||") {
		if part = strings.TrimSpace(part); part != "" {
			e.versions = append(e.versions, part)
		}
	}
	return e, len(e.versions) > 0
}

// String renders the exemption as it is stored.
func (e exemption) String() string {
	return e.name + "@" + strings.Join(e.versions, " || ")
}

// exemptions returns the profile's well-formed release-age exceptions.
func exemptions(cfg *config.Config) []exemption {
	var out []exemption
	for _, entry := range cfg.GetStringSlice(packagesconfig.ReleaseExempt) {
		if e, ok := parseExemption(entry); ok {
			out = append(out, e)
		}
	}
	return out
}

// lockedVersions returns every package version a Node project's package-lock.json holds, keyed by package name.
func lockedVersions(tree string) map[string]map[string]bool {
	data, err := os.ReadFile(filepath.Join(tree, "package-lock.json"))
	if err != nil {
		return nil
	}
	var doc struct {
		Packages map[string]struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"packages"`
	}
	if json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &doc) != nil {
		return nil
	}
	out := map[string]map[string]bool{}
	for key, p := range doc.Packages {
		_, name, found := strings.Cut(key, "node_modules/")
		if !found {
			continue
		}
		// A nested key (node_modules/a/node_modules/b) names its innermost package.
		if i := strings.LastIndex(name, "node_modules/"); i >= 0 {
			name = name[i+len("node_modules/"):]
		}
		if p.Name != "" {
			name = p.Name
		}
		if out[name] == nil {
			out[name] = map[string]bool{}
		}
		out[name][p.Version] = true
	}
	return out
}

// npmOutput runs npm with args in dir and returns its combined output, exit code, and any failure to run it.
func npmOutput(ctx context.Context, runner *Runner, npm, dir string, timeout time.Duration, args ...string) (string, int, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := runner.Command(ctx, npm, args...)
	cmd.Dir = dir
	cmd.WaitDelay = time.Second
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	err := cmd.Run()
	said := strings.ToValidUTF8(output.String(), "�")
	if ctx.Err() == context.DeadlineExceeded {
		return said, 0, errTimedOut
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return said, exit.ExitCode(), nil
	}
	return said, 0, err
}

// publishTimes returns when each version of a Node package was published, from the registry npm is configured for.
func publishTimes(ctx context.Context, runner *Runner, npm, dir, name string) (map[string]time.Time, error) {
	out, code, err := npmOutput(ctx, runner, npm, dir, 2*time.Minute, "view", name, "time", "--json")
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("npm view %s exited with code %d: %s", name, code, strs.Line(out))
	}
	var raw map[string]string
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &raw); err != nil {
		return nil, fmt.Errorf("npm view %s returned unreadable publish times: %w", name, err)
	}
	times := map[string]time.Time{}
	for version, at := range raw {
		if parsed, err := time.Parse(time.RFC3339, at); err == nil && version != "created" && version != "modified" {
			times[version] = parsed
		}
	}
	return times, nil
}

// matching returns the versions of name that satisfy rng, as npm resolves the range, oldest first.
func matching(ctx context.Context, runner *Runner, npm, dir, name, rng string) ([]string, error) {
	out, code, err := npmOutput(ctx, runner, npm, dir, 2*time.Minute, "view", name+"@"+rng, "version", "--json")
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("npm view %s@%s exited with code %d: %s", name, rng, code, strs.Line(out))
	}
	out = strings.TrimSpace(out)
	var many []string
	if json.Unmarshal([]byte(out), &many) == nil {
		return many, nil
	}
	var one string
	if json.Unmarshal([]byte(out), &one) == nil && one != "" {
		return []string{one}, nil
	}
	return nil, nil
}

// immaturePicks names each name@version an update needs but the release age holds back, from npm's no-matching-version report: the
// newest version in each refused range.
func immaturePicks(ctx context.Context, runner *Runner, npm, dir, output string) []string {
	picks := map[string]bool{}
	for _, m := range noMatureVersion.FindAllStringSubmatch(output, -1) {
		versions, err := matching(ctx, runner, npm, dir, m[1], m[2])
		if err != nil || len(versions) == 0 {
			continue
		}
		picks[m[1]+"@"+versions[len(versions)-1]] = true
	}
	return slices.Sorted(maps.Keys(picks))
}

// exemptHint tells the user how to let picks the release age holds back through.
func exemptHint(picks []string) string {
	if len(picks) == 0 {
		return "Only versions newer than the minimum release age match. Wait for them to age, or add each exact name@version to " +
			"Release age exceptions in /config."
	}
	return "Only versions newer than the minimum release age match. Wait for them to age, or add " + strs.And(picks) +
		" to Release age exceptions in /config."
}

// updateTree updates one tracked Node project within its declared ranges, holding back versions younger than the minimum release
// age except for exempted versions, and returns an InstallError naming the held-back picks when nothing old enough matches.
func (h *Packages) updateTree(ctx context.Context, cfg *config.Config, runner *Runner, npm, tree string, r Reporter) *InstallError {
	cutoff := releaseCutoff(cfg, time.Now())
	args := []string{"update"}
	if !cutoff.IsZero() {
		args = append(args, "--before="+cutoff.UTC().Format(time.RFC3339))
	}
	out, code, err := npmOutput(ctx, runner, npm, tree, 900*time.Second, args...)
	switch {
	case err == errTimedOut:
		return &InstallError{Package: "npm", Cause: "Timed out after 15 minutes.", Remedy: "none", Log: keepLog(h.logsDir(cfg), "npm-update", out)}
	case err != nil:
		return &InstallError{Package: "npm", Cause: "Failed to run: " + err.Error(), Remedy: "none"}
	case code != 0:
		failure := &InstallError{Package: "npm", Cause: fmt.Sprintf("Exited with code %d.", code), Remedy: "none",
			Log: keepLog(h.logsDir(cfg), "npm-update", out)}
		if !cutoff.IsZero() && noMatureVersion.MatchString(out) {
			failure.Cause = "Exited with code " + fmt.Sprint(code) + " because a declared range has no version older than the minimum release age."
			failure.Remedy = exemptHint(immaturePicks(ctx, runner, npm, tree, out))
		}
		return failure
	}
	if cutoff.IsZero() {
		return nil
	}
	locked := lockedVersions(tree)
	for _, e := range exemptions(cfg) {
		if locked[e.name] == nil {
			continue
		}
		times, err := publishTimes(ctx, runner, npm, tree, e.name)
		if err != nil {
			r.Line(fmt.Sprintf("Could not apply the release age exception for %s: %s", e.name, strs.Full(err.Error())), ToneWarn)
			continue
		}
		var newest time.Time
		for _, version := range e.versions {
			if at, ok := times[version]; ok && at.After(newest) {
				newest = at
			}
		}
		// Only an exempt version younger than the hold needs the exception; the update above already reached older ones.
		if newest.IsZero() || !newest.After(cutoff) {
			continue
		}
		h.applyExemption(ctx, cfg, runner, npm, tree, e, newest, cutoff, r)
	}
	return nil
}

// applyExemption updates e's package in tree to its exempt version, which is younger than cutoff. npm's --before date covers the
// whole resolution, so it is set just past the exempt version's publish time, and every other version the update brings in is then
// checked: an exception covers only its own exact versions, so when the update also pulls in another version younger than the hold
// (a dependency of the exempt version, or a different version of the package itself), the project is put back as it was.
func (h *Packages) applyExemption(ctx context.Context, cfg *config.Config, runner *Runner, npm, tree string, e exemption, newest, cutoff time.Time,
	r Reporter) {
	manifests := map[string][]byte{}
	for _, name := range []string{"package.json", "package-lock.json"} {
		if data, err := os.ReadFile(filepath.Join(tree, name)); err == nil {
			manifests[name] = data
		}
	}
	held := lockedVersions(tree)
	before := newest.Add(time.Second).UTC().Format(time.RFC3339)
	out, code, err := npmOutput(ctx, runner, npm, tree, 900*time.Second, "update", e.name, "--before="+before)
	if err != nil || code != 0 {
		detail := strs.Line(out)
		if err != nil {
			detail = err.Error()
		}
		r.Line(fmt.Sprintf("Could not update %s to its exempt version: %s", e.name, strs.Full(detail)), ToneWarn)
		return
	}
	exempt := map[string]bool{}
	for _, other := range exemptions(cfg) {
		for _, version := range other.versions {
			exempt[other.name+"@"+version] = true
		}
	}
	var young []string
	for name, versions := range lockedVersions(tree) {
		var added []string
		for version := range versions {
			if !held[name][version] && !exempt[name+"@"+version] {
				added = append(added, version)
			}
		}
		if len(added) == 0 {
			continue
		}
		times, err := publishTimes(ctx, runner, npm, tree, name)
		if err != nil {
			// A version whose age cannot be read is not known to be old enough.
			for _, version := range added {
				young = append(young, name+"@"+version)
			}
			continue
		}
		for _, version := range added {
			if at, ok := times[version]; !ok || at.After(cutoff) {
				young = append(young, name+"@"+version)
			}
		}
	}
	if len(young) == 0 {
		r.Line(fmt.Sprintf("Updated %s within its release age exception in %s.", e.name, tree), ToneDim)
		return
	}
	slices.Sort(young)
	for name, data := range manifests {
		if err := fsx.Write(filepath.Join(tree, name), data, 0o644); err != nil {
			r.Line(fmt.Sprintf("Could not put %s back after a refused release age exception: %s", filepath.Join(tree, name), strs.Full(err.Error())), ToneBad)
			return
		}
	}
	restore := []string{"ci", "--no-audit", "--no-fund"}
	if _, locked := manifests["package-lock.json"]; !locked {
		restore = []string{"install", "--no-audit", "--no-fund", "--before=" + cutoff.UTC().Format(time.RFC3339)}
	}
	if out, code, err := npmOutput(ctx, runner, npm, tree, 900*time.Second, restore...); err != nil || code != 0 {
		detail := strs.Line(out)
		if err != nil {
			detail = err.Error()
		}
		r.Line(fmt.Sprintf("Could not reinstall the Node packages of %s after a refused release age exception: %s", tree, strs.Full(detail)), ToneBad)
		return
	}
	r.Line(fmt.Sprintf("Did not apply the release age exception for %s in %s, because the update would also bring in %s, newer than the minimum "+
		"release age. Add them to Release age exceptions in /config to allow them as well.", e, tree, strs.And(young)), ToneWarn)
}

// pruneExemptions drops the versions of release-age exceptions that no tracked Node project's lock holds any more, removing an
// exception once none of its versions remain, and returns the entries it changed.
func (h *Packages) pruneExemptions(cfg *config.Config, trees []string) ([]string, error) {
	entries := cfg.GetStringSlice(packagesconfig.ReleaseExempt)
	if len(entries) == 0 {
		return nil, nil
	}
	held := map[string]map[string]bool{}
	for _, tree := range trees {
		for name, versions := range lockedVersions(tree) {
			if held[name] == nil {
				held[name] = map[string]bool{}
			}
			maps.Copy(held[name], versions)
		}
	}
	var kept, dropped []string
	for _, entry := range entries {
		e, ok := parseExemption(entry)
		if !ok {
			kept = append(kept, entry)
			continue
		}
		still := slices.DeleteFunc(slices.Clone(e.versions), func(v string) bool { return !held[e.name][v] })
		if len(still) == len(e.versions) {
			kept = append(kept, entry)
			continue
		}
		dropped = append(dropped, entry)
		if len(still) > 0 {
			kept = append(kept, exemption{name: e.name, versions: still}.String())
		}
	}
	if len(dropped) == 0 {
		return nil, nil
	}
	if kept == nil {
		kept = []string{}
	}
	return dropped, cfg.Set(packagesconfig.ReleaseExempt, kept)
}

// heldBack returns name@version for each dependency of the tracked Node projects whose newest in-range version the minimum release
// age holds back, comparing npm's wanted versions with and without the age hold. It uses an installed npm only.
func (h *Packages) heldBack(ctx context.Context, cfg *config.Config, trees []string) []string {
	cutoff := releaseCutoff(cfg, time.Now())
	if cutoff.IsZero() || len(trees) == 0 {
		return nil
	}
	p, err := h.Package(NPM)
	if err != nil {
		return nil
	}
	if got, err := h.installed(p, true); err != nil || got == nil {
		return nil
	}
	runner := &Runner{Name: NPM, Env: npmEnv(filepath.Join(h.storeRoot(), ".npm-cache"), h.dir(), h.EnvFor([]string{NPM}, h.spawned(cfg)))}
	npm := Which("npm", runner.Env[pathKey(runner.Env)])
	if npm == "" {
		return nil
	}
	wanted := func(tree string, extra ...string) map[string]string {
		out, _, err := npmOutput(ctx, runner, npm, tree, 5*time.Minute, append([]string{"outdated", "--json"}, extra...)...)
		if err != nil {
			return nil
		}
		var doc map[string]json.RawMessage
		if json.Unmarshal([]byte(strings.TrimSpace(out)), &doc) != nil {
			return nil
		}
		versions := map[string]string{}
		for name, raw := range doc {
			var one struct {
				Wanted string `json:"wanted"`
			}
			if json.Unmarshal(raw, &one) == nil && one.Wanted != "" {
				versions[name] = one.Wanted
			}
		}
		return versions
	}
	exempt := map[string]bool{}
	for _, e := range exemptions(cfg) {
		for _, version := range e.versions {
			exempt[e.name+"@"+version] = true
		}
	}
	held := map[string]bool{}
	for _, tree := range trees {
		if !fsx.IsFile(filepath.Join(tree, "package.json")) {
			continue
		}
		free := wanted(tree)
		aged := wanted(tree, "--before="+cutoff.UTC().Format(time.RFC3339))
		for name, version := range free {
			if aged[name] != version && !exempt[name+"@"+version] {
				held[name+"@"+version] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(held))
}
