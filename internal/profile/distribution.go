package profile

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Distribution manifest and .env template filenames.
const (
	ManifestFile = "distribution.yaml"
	envTemplate  = ".env.template"
	envExample   = ".env.EXAMPLE"
)

// Manifest key specifying the minimum required icebath version.
const requiresKey = "icebath_requires"

// Default files owned by a distribution when distribution_owned is omitted; config.yaml is preserved on update unless forced.
var distOwned = []string{"SOUL.md", "config.yaml", "mcp.json", "skills", "cron", ManifestFile}

// userOwned reports whether name is a top-level profile entry kept for user data and local runtime state, which a distribution never
// overwrites.
func userOwned(name string) bool {
	switch name {
	case "memories", "shell-output", "plans", "workspace", "home", "backups", "cache", "local", "installs", "tools", "icebath-agent",
		".worktrees", "profiles", "bin", "node_modules", ".icebath-runtime", "node", "state.db", "state.db-shm", "state.db-wal",
		"icebath_state.db", "response_store.db", "response_store.db-shm", "response_store.db-wal", "gateway.pid", "gateway_state.json", "jobs",
		"auth.json", ".env", "auth.lock", ".config.yaml.lock", ".env.lock", "active_profile", ".update_check", "source-checks", "errors.log",
		"image_cache", "audio_cache", "document_cache", "browser_screenshots", "checkpoints", "sandboxes", "logs":
		return true
	}
	return false
}

// Relative path to the distribution's cron jobs file.
var cronStore = []string{"cron", "jobs.json"}

// Temporary staging directory used for atomic directory replacement.
const swapDir = ".dist-swap"

// DistributionError reports an invalid manifest or failed distribution install/update.
type DistributionError struct{ Msg string }

func (e *DistributionError) Error() string { return e.Msg }

func distError(format string, args ...any) error {
	return &DistributionError{Msg: fmt.Sprintf(format, args...)}
}

// Requirement describes an environment variable declared in a distribution manifest.
type Requirement struct {
	Name        string
	Description string
	Required    bool
	Default     any
}

// Manifest represents a parsed distribution.yaml file and its installation metadata.
type Manifest struct {
	Name        string
	Version     string
	Description string
	Requires    string
	Author      string
	License     string
	Env         []Requirement
	Owned       []string
	Source      string
	InstalledAt string
}

// described returns a human-readable YAML type name for validation error messages.
func described(value any) string {
	switch value.(type) {
	case nil:
		return "empty"
	case map[string]any:
		return "a mapping"
	case []any:
		return "a list"
	case string:
		return "a string"
	}
	return "a scalar value"
}

// field returns the string value for key in data, or fallback if unset.
func field(data map[string]any, key, fallback string) string {
	if value := text(data[key]); value != "" {
		return value
	}
	return fallback
}

// parseManifest validates and converts a decoded YAML document into a Manifest.
func parseManifest(doc any) (*Manifest, error) {
	data, ok := doc.(map[string]any)
	if !ok {
		return nil, distError("%s must be a mapping, got %s.", ManifestFile, described(doc))
	}
	name := strings.TrimSpace(field(data, "name", ""))
	if name == "" {
		return nil, distError("%s is missing a name field (for example, name: research).", ManifestFile)
	}
	var env []any
	if raw := data["env_requires"]; raw != nil && text(raw) != "" {
		if env, ok = raw.([]any); !ok {
			return nil, distError("env_requires in %s must be a list.", ManifestFile)
		}
	}
	owned, isList := data["distribution_owned"].([]any)
	if raw := data["distribution_owned"]; raw != nil && text(raw) != "" && !isList {
		return nil, distError("distribution_owned in %s must be a list.", ManifestFile)
	}
	m := &Manifest{Name: name, Version: field(data, "version", "0.1.0"), Description: field(data, "description", ""),
		Requires: field(data, requiresKey, ""), Author: field(data, "author", ""), License: field(data, "license", ""),
		Source: field(data, "source", ""), InstalledAt: field(data, "installed_at", "")}
	for _, entry := range env {
		row, ok := entry.(map[string]any)
		if !ok {
			return nil, distError("Each entry in env_requires in %s must be a mapping, got %s.", ManifestFile, described(entry))
		}
		variable := strings.TrimSpace(field(row, "name", ""))
		if variable == "" {
			return nil, distError("An entry in env_requires in %s is missing a name field.", ManifestFile)
		}
		required := true
		if value, set := row["required"]; set && value != nil {
			switch v := value.(type) {
			case bool:
				required = v
			case int:
				required = v != 0
			case int64:
				required = v != 0
			case uint64:
				required = v != 0
			case float64:
				required = v != 0
			case string:
				switch strings.ToLower(strings.TrimSpace(v)) {
				case "true", "1", "yes", "on":
					required = true
				case "false", "0", "no", "off", "":
					required = false
				default:
					return nil, distError("env_requires.required in %s must be true or false, not %q.", ManifestFile, v)
				}
			default:
				return nil, distError("env_requires.required in %s must be true or false.", ManifestFile)
			}
		}
		m.Env = append(m.Env, Requirement{Name: variable, Description: field(row, "description", ""), Required: required, Default: row["default"]})
	}
	for _, item := range owned {
		if p := strings.Trim(strings.TrimSpace(text(item)), "/"); p != "" {
			m.Owned = append(m.Owned, p)
		}
	}
	return m, nil
}

// manifestFile is the YAML serialization layout for distribution.yaml.
type manifestFile struct {
	Name        string            `yaml:"name"`
	Version     string            `yaml:"version"`
	Description string            `yaml:"description,omitempty"`
	Requires    string            `yaml:"icebath_requires,omitempty"`
	Author      string            `yaml:"author,omitempty"`
	License     string            `yaml:"license,omitempty"`
	Env         []requirementFile `yaml:"env_requires,omitempty"`
	Owned       []string          `yaml:"distribution_owned,omitempty"`
	Source      string            `yaml:"source,omitempty"`
	InstalledAt string            `yaml:"installed_at,omitempty"`
}

// requirementFile is the YAML representation of an environment requirement, omitting required when true.
type requirementFile struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	Required    *bool  `yaml:"required,omitempty"`
	Default     any    `yaml:"default,omitempty"`
}

func (m *Manifest) file() manifestFile {
	out := manifestFile{Name: m.Name, Version: m.Version, Description: m.Description, Requires: m.Requires, Author: m.Author, License: m.License,
		Owned: m.Owned, Source: m.Source, InstalledAt: m.InstalledAt}
	for _, r := range m.Env {
		row := requirementFile{Name: r.Name, Description: r.Description, Default: r.Default}
		if !r.Required {
			row.Required = new(bool)
		}
		out.Env = append(out.Env, row)
	}
	return out
}

// ReadManifest loads and parses distribution.yaml from dir, returning nil if the file is absent.
func ReadManifest(dir string) (*Manifest, error) {
	path := filepath.Join(dir, ManifestFile)
	if !fsx.IsFile(path) {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, distError("Cannot read %s: %s", path, strs.Sentence(err.Error()))
	}
	var doc any
	if err := yaml.Unmarshal([]byte(strings.TrimPrefix(string(data), "\xef\xbb\xbf")), &doc); err != nil {
		return nil, distError("Cannot read %s: %s", path, strs.Sentence(err.Error()))
	}
	if doc == nil {
		doc = map[string]any{}
	}
	return parseManifest(doc)
}

func writeManifest(dir string, m *Manifest) error {
	data, err := yaml.Marshal(m.file())
	if err != nil {
		return err
	}
	return fsx.Replace(filepath.Join(dir, ManifestFile), data, 0o644)
}

// versionOp splits a version requirement into its comparison operator and the version it compares with.
var versionOp = lazyRegexp(`^\s*(>=|<=|==|!=|>|<)\s*(.+?)\s*$`)

// versioned reports whether v contains a digit.
func versioned(v string) bool {
	return strings.ContainsAny(v, "0123456789")
}

// checkRequires verifies that current satisfies spec (defaulting bare versions to >=).
func checkRequires(spec, current string) error {
	if strings.TrimSpace(spec) == "" {
		return nil
	}
	op, target := ">=", strings.TrimSpace(spec)
	if m := versionOp().FindStringSubmatch(spec); m != nil {
		op, target = m[1], m[2]
	}
	if !versioned(current) {
		return distError("This distribution requires icebath %s%s, and the current icebath version is unknown.",
			op, target)
	}
	if !versioned(target) {
		return distError("%q is not a valid version number (for example, 1.2.0).", target)
	}
	order := strs.CompareVersions(strings.TrimLeft(strings.TrimSpace(current), "v"), strings.TrimLeft(target, "v"))
	if !map[string]bool{">=": order >= 0, "<=": order <= 0, "==": order == 0, "!=": order != 0, ">": order > 0, "<": order < 0}[op] {
		return distError("This distribution requires icebath %s%s, but %s is installed.", op, target, current)
	}
	return nil
}

// templateOf generates .env.EXAMPLE contents from m when no .env.template is provided.
func templateOf(m *Manifest) string {
	lines := []string{"# Environment variables required by this icebath profile distribution.", "# Copy this file to .env and fill in your values before using the profile.", ""}
	for _, r := range m.Env {
		if r.Description != "" {
			lines = append(lines, "# "+r.Description)
		}
		fallback := ""
		if r.Default != nil {
			fallback = fmt.Sprint(r.Default)
		}
		if r.Required {
			lines = append(lines, "# Required", r.Name+"="+fallback, "")
		} else {
			lines = append(lines, "# Optional", "# "+r.Name+"="+fallback, "")
		}
	}
	return strings.TrimRightFunc(strings.Join(lines, "\n"), unicode.IsSpace) + "\n"
}

// githubShorthand matches a GitHub repository written as github.com/owner/name, without a scheme.
var githubShorthand = lazyRegexp(`^github\.com/[\p{L}\p{N}_.-]+/[\p{L}\p{N}_.-]+/?$`)

// gitURL reports whether source looks like a git remote URL or GitHub shorthand.
func gitURL(source string) bool {
	source = strings.TrimSpace(source)
	for _, prefix := range []string{"git@", "ssh://", "git://", "http://", "https://"} {
		if strings.HasPrefix(source, prefix) {
			return true
		}
	}
	return strings.HasSuffix(source, ".git") || githubShorthand().MatchString(source)
}

// Plan describes the staged source and target actions for installing or updating a distribution.
type Plan struct {
	Manifest   *Manifest
	Staged     string
	Provenance string
	Target     string
	// Whether the target profile directory already exists.
	Existing bool
	// Whether the existing profile already came from a distribution.
	Distribution bool
	// Whether to keep the existing config.yaml (true on updates unless forced).
	PreservesConfig bool
	HasCron         bool
	// Map of required variable names to whether they are set in the process or profile environment.
	Set map[string]bool
}

// stage prepares source in workdir (shallow-cloning git remotes without .git, or resolving local paths) and verifies distribution.yaml exists.
func (p *Profiles) stage(ctx context.Context, source, workdir string) (string, string, error) {
	src := strings.TrimSpace(source)
	var staged, provenance, missingText string
	switch {
	case gitURL(src):
		staged, provenance = filepath.Join(workdir, "clone"), src
		address := src
		if githubShorthand().MatchString(src) {
			address = "https://" + strings.TrimRight(src, "/")
		}
		// Run git with the requesting profile's proxy and credential environment.
		cfg, err := server.Profile(ctx, p.config, "")
		if err != nil {
			return "", "", err
		}
		result, err := git.Fetch(ctx, "", 10*time.Minute, address, p.spawned(cfg), cfg.Getenv, "clone", "--depth", "1", address, staged)
		if errors.Is(err, exec.ErrNotFound) {
			return "", "", distError("Installing from a git URL requires git, which is not installed.")
		}
		if err != nil {
			return "", "", err
		}
		if result.Code != 0 {
			return "", "", distError("git failed to clone repository: %s", strs.Sentence(result.Stderr))
		}
		if err := os.RemoveAll(filepath.Join(staged, ".git")); err != nil {
			return "", "", err
		}
		missingText = fmt.Sprintf("%q does not contain %s at its root, so it is not an icebath profile distribution.", src, ManifestFile)
	case fsx.IsDir(fsx.ExpandHome(src)):
		abs, err := filepath.Abs(fsx.ExpandHome(src))
		if err != nil {
			return "", "", err
		}
		staged = fsx.Resolved(abs)
		provenance = staged
		missingText = fmt.Sprintf("Directory %q does not contain %s at its root, so it is not an icebath profile distribution.",
			filepath.Clean(fsx.ExpandHome(src)), ManifestFile)
	default:
		return "", "", distError("%q is neither a git URL nor an existing directory. Specify a git URL such as github.com/user/repo, or a directory path.", source)
	}
	if !fsx.IsFile(filepath.Join(staged, ManifestFile)) {
		return "", "", &DistributionError{Msg: missingText}
	}
	return staged, provenance, nil
}

// refuseLinks rejects any symlinks in staged before reading or copying distribution files.
func refuseLinks(staged string) error {
	return filepath.WalkDir(staged, func(at string, entry fs.DirEntry, err error) error {
		if err != nil || at == staged {
			return nil
		}
		if _, linked := fsx.LinkText(staged, at, entry.Type()); linked || entry.Type()&fs.ModeSymlink != 0 {
			rel, _ := filepath.Rel(staged, at)
			return distError("A profile distribution cannot contain symlinks or junctions (%s).", rel)
		}
		return nil
	})
}

// UploadedSource begins the source recorded for a distribution installed from an archive a client sent, followed by the archive's
// SHA-256. Such a distribution cannot be fetched again, so Update refuses it.
const UploadedSource = "uploaded:"

// unpacked extracts the distribution archive at archive, a .tar.gz of a distribution folder, into workdir. It returns the distribution
// folder in it (the archive's root, or its one top-level folder), how to describe where it came from, and the source to record.
func unpacked(archive, workdir string) (string, string, string, error) {
	digest, err := fsx.Digest(archive)
	if err != nil {
		return "", "", "", Worded("Could not read the archive " + archive + ": " + failure(err) + ".")
	}
	file, err := os.Open(archive)
	if err != nil {
		return "", "", "", Worded("Could not read the archive " + archive + ": " + failure(err) + ".")
	}
	defer file.Close()
	dest := filepath.Join(workdir, "archive")
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return "", "", "", err
	}
	tops, err := unpackFrom(file, dest)
	if err != nil {
		return "", "", "", err
	}
	staged := dest
	if !fsx.IsFile(filepath.Join(staged, ManifestFile)) && len(tops) == 1 {
		for top := range tops {
			staged = filepath.Join(dest, top)
		}
	}
	if !fsx.IsFile(filepath.Join(staged, ManifestFile)) {
		return "", "", "", distError("The archive holds no %s at its root or in its one top-level folder, so it is not an icebath profile "+
			"distribution.", ManifestFile)
	}
	return staged, "an archive a client sent (SHA-256 " + digest + ")", UploadedSource + digest, nil
}

// Plan stages source, validates its manifest and version requirements, and constructs an installation plan. allow, when set, refuses
// the resolved profile name, the manifest's own when name is empty, for a caller that may act only for some profiles.
func (p *Profiles) Plan(ctx context.Context, source, workdir, name string, allow func(target string) error) (*Plan, error) {
	staged, provenance, err := p.stage(ctx, source, workdir)
	if err != nil {
		return nil, err
	}
	return p.plan(staged, provenance, provenance, name, allow)
}

// PlanArchive is Plan for a distribution folder packed as the .tar.gz archive at archive on this computer, such as one a client uploaded
// from its own computer. The files are at the archive's root or in its one top-level folder.
func (p *Profiles) PlanArchive(archive, workdir, name string, allow func(target string) error) (*Plan, error) {
	staged, provenance, source, err := unpacked(archive, workdir)
	if err != nil {
		return nil, err
	}
	return p.plan(staged, provenance, source, name, allow)
}

// plan validates the distribution staged in staged and constructs its installation plan, recording source as where it came from.
func (p *Profiles) plan(staged, provenance, source, name string, allow func(target string) error) (*Plan, error) {
	if err := refuseLinks(staged); err != nil {
		return nil, err
	}
	manifest, err := ReadManifest(staged)
	if err != nil {
		return nil, err
	}
	if manifest == nil {
		return nil, distError("Missing %s at the root of this source, so it is not an icebath profile distribution.", ManifestFile)
	}
	if err := checkRequires(manifest.Requires, provider.Version()); err != nil {
		return nil, err
	}
	if strings.TrimSpace(name) == "" {
		name = manifest.Name
	}
	canon, err := Canon(name)
	if err != nil {
		return nil, err
	}
	if allow != nil {
		if err := allow(canon); err != nil {
			return nil, err
		}
	}
	if canon == Default {
		return nil, distError("Cannot install a distribution as default, the built-in profile in %s. Specify a different name.", p.Dir(Default))
	}
	manifest.Name, manifest.Source = canon, source
	manifest.InstalledAt = time.Now().UTC().Format("2006-01-02T15:04:05") + "+00:00"
	target := p.Dir(canon)
	existing := fsx.IsDir(target)
	plan := &Plan{Manifest: manifest, Staged: staged, Provenance: provenance, Target: target, Existing: existing,
		Distribution: fsx.IsFile(filepath.Join(target, ManifestFile)), HasCron: fsx.IsFile(filepath.Join(append([]string{staged}, cronStore...)...)),
		Set: map[string]bool{}}
	// Check whether each required variable is already defined in the process or profile environment.
	for _, r := range manifest.Env {
		_, set := os.LookupEnv(r.Name)
		if existing && !set {
			_, set = p.config.In(canon).LookupEnv(r.Name)
		}
		plan.Set[r.Name] = set
	}
	return plan, nil
}

// installerOwned reports whether parts refers to installer-managed files (credentials, non-jobs cron files, or skill dotfiles) that distributions must not overwrite.
func installerOwned(kept stores, parts []string) bool {
	if kept.private(parts) {
		return true
	}
	if len(parts) < 2 {
		return false
	}
	if parts[0] == "cron" {
		return !slices.Equal(parts[:2], cronStore)
	}
	return parts[0] == "skills" && len(parts) == 2 && strings.HasPrefix(parts[1], ".")
}

// owned pairs a staged filesystem path with its relative path components.
type owned struct {
	src   string
	parts []string
}

// ownedEntries returns the staged paths owned by the distribution, excluding user-owned and installer-owned paths.
func ownedEntries(kept stores, staged string, m *Manifest) ([]owned, error) {
	var out []owned
	if len(m.Owned) == 0 {
		entries, err := os.ReadDir(staged)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if !userOwned(entry.Name()) && !installerOwned(kept, []string{entry.Name()}) {
				out = append(out, owned{filepath.Join(staged, entry.Name()), []string{entry.Name()}})
			}
		}
		return out, nil
	}
	for _, rel := range m.Owned {
		cleaned, err := memberPath(rel)
		if err != nil || cleaned == "." {
			continue
		}
		parts := strings.Split(cleaned, "/")
		if userOwned(parts[0]) || installerOwned(kept, parts) {
			continue
		}
		src := filepath.Join(append([]string{staged}, parts...)...)
		if fsx.Exists(src) {
			out = append(out, owned{src, parts})
		}
	}
	return out, nil
}

// removeEntry removes file or directory at without following symlinks.
func removeEntry(at string) error {
	if info, err := os.Lstat(at); err == nil && info.IsDir() {
		return os.RemoveAll(at)
	}
	if err := os.Remove(at); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// replaceEntry replaces dest with src, staging directory swaps alongside dest to roll back on failure.
func replaceEntry(src, dest string) error {
	if !fsx.IsDir(src) {
		if err := removeEntry(dest); err != nil {
			return err
		}
		return fsx.Copy(src, dest)
	}
	holder := filepath.Join(filepath.Dir(dest), swapDir)
	stamp := strs.Random(16)
	staging := filepath.Join(holder, filepath.Base(dest)+".staging-"+stamp)
	backup := filepath.Join(holder, filepath.Base(dest)+".old-"+stamp)
	if err := os.MkdirAll(holder, 0o755); err != nil {
		return err
	}
	defer func() {
		os.RemoveAll(staging)
		os.Remove(holder)
	}()
	if err := copyTree(src, staging, func(string, fs.DirEntry) bool { return false }); err != nil {
		return err
	}
	if fsx.Lexists(dest) {
		if err := os.Rename(dest, backup); err != nil {
			return err
		}
	}
	if err := os.Rename(staging, dest); err != nil {
		if fsx.Lexists(backup) {
			if restore := os.Rename(backup, dest); restore != nil {
				return restore
			}
		}
		return err
	}
	rejoined(dest, staging)
	return removeEntry(backup)
}

// refuseLink returns an error if at is a symlink or a junction.
func refuseLink(at string) error {
	info, err := os.Lstat(at)
	if err != nil {
		return nil
	}
	kind := ""
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		kind = "symlink"
	case info.Mode()&fs.ModeIrregular != 0:
		if _, _, ok := fsx.Joint(at); ok {
			kind = "junction"
		}
	}
	if kind == "" {
		return nil
	}
	return distError("%s is a %s, and icebath will not replace %ss. Remove the %s or use a real directory, then try again.", at, kind,
		kind, kind)
}

// realDir ensures base/parts exists as real directories, replacing non-directory files and rejecting symlinks.
func realDir(base string, parts []string) (string, error) {
	at := base
	for _, part := range parts {
		at = filepath.Join(at, part)
		if err := refuseLink(at); err != nil {
			return "", err
		}
		if fsx.Exists(at) && !fsx.IsDir(at) {
			if err := removeEntry(at); err != nil {
				return "", err
			}
		}
		if err := os.MkdirAll(at, 0o755); err != nil {
			return "", err
		}
	}
	return at, nil
}

// container reports whether at is a grouping directory (skills category without SKILL.md, or metadata-only folder).
func container(at string, rel []string) (bool, error) {
	if !fsx.IsDir(at) {
		return false, nil
	}
	if rel[0] == "skills" {
		for i, cur := 0, at; i < len(rel); i, cur = i+1, filepath.Dir(cur) {
			if fsx.IsFile(filepath.Join(cur, "SKILL.md")) {
				return false, nil
			}
		}
		return true, nil
	}
	entries, err := os.ReadDir(at)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if entry.Name() != "DESCRIPTION.md" && !strings.HasPrefix(entry.Name(), ".") && entry.Type().IsRegular() {
			return false, nil
		}
	}
	return true, nil
}

// mergesPerRoot reports whether src should merge entry-by-entry instead of replacing the entire directory.
func mergesPerRoot(kept stores, src string, rel []string) (bool, error) {
	if !fsx.IsDir(src) {
		return false, nil
	}
	if len(rel) == 1 || kept.holds(rel) {
		return true, nil
	}
	return container(src, rel)
}

func child(rel []string, name string) []string {
	return append(append([]string(nil), rel...), name)
}

// refuseStoreReplace rejects a distribution file that would overwrite a directory containing credential stores.
func refuseStoreReplace(kept stores, dest string, rel []string) error {
	if kept.holds(rel) && fsx.IsDir(dest) {
		if info, err := os.Lstat(dest); err == nil && info.Mode()&fs.ModeSymlink == 0 {
			return distError("%s is a credential directory, and the distribution contains a file named %s at that path. icebath will not replace that "+
				"directory.", dest, strings.Join(rel, "/"))
		}
	}
	return nil
}

// refuseLinkedTargets checks every target path for symlinks or store conflicts before writing any files.
func refuseLinkedTargets(kept stores, target string, entries []owned) error {
	var walk func(src, dest string, rel []string) error
	walk = func(src, dest string, rel []string) error {
		children, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		for _, c := range children {
			parts := child(rel, c.Name())
			if installerOwned(kept, parts) {
				continue
			}
			from, to := filepath.Join(src, c.Name()), filepath.Join(dest, c.Name())
			merge, err := mergesPerRoot(kept, from, parts)
			if err != nil {
				return err
			}
			if !merge {
				if err := refuseStoreReplace(kept, to, parts); err != nil {
					return err
				}
				continue
			}
			if err := refuseLink(to); err != nil {
				return err
			}
			if err := walk(from, to, parts); err != nil {
				return err
			}
		}
		return nil
	}
	for _, e := range entries {
		depth := len(e.parts) - 1
		if fsx.IsDir(e.src) {
			depth = len(e.parts)
		}
		at := target
		for _, part := range e.parts[:depth] {
			at = filepath.Join(at, part)
			if err := refuseLink(at); err != nil {
				return err
			}
		}
		merge, err := mergesPerRoot(kept, e.src, e.parts)
		if err != nil {
			return err
		}
		if merge {
			err = walk(e.src, at, e.parts)
		} else {
			err = refuseStoreReplace(kept, filepath.Join(at, e.parts[len(e.parts)-1]), e.parts)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// mergeDir merges src into dest entry by entry, skipping installer-owned paths and the files in merged, which a registrant has
// already merged.
func mergeDir(kept stores, src, dest string, rel []string, merged map[string]bool) error {
	children, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, c := range children {
		parts := child(rel, c.Name())
		if installerOwned(kept, parts) || merged[strings.Join(parts, "/")] {
			continue
		}
		from := filepath.Join(src, c.Name())
		merge, err := mergesPerRoot(kept, from, parts)
		if err != nil {
			return err
		}
		if merge {
			sub, err := realDir(dest, []string{c.Name()})
			if err != nil {
				return err
			}
			if err := mergeDir(kept, from, sub, parts, merged); err != nil {
				return err
			}
			continue
		}
		if err := replaceEntry(from, filepath.Join(dest, c.Name())); err != nil {
			return err
		}
	}
	return nil
}

// shippedFile is a file a distribution places on its own rather than inside a directory replaced whole.
type shippedFile struct {
	src string
	rel []string
}

// shippedFiles lists the files the copy of entries places one by one, the granularity at which a registrant can merge them.
func shippedFiles(kept stores, entries []owned) ([]shippedFile, error) {
	var out []shippedFile
	var walk func(src string, rel []string) error
	walk = func(src string, rel []string) error {
		children, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		for _, c := range children {
			parts := child(rel, c.Name())
			if installerOwned(kept, parts) {
				continue
			}
			from := filepath.Join(src, c.Name())
			merge, err := mergesPerRoot(kept, from, parts)
			if err != nil {
				return err
			}
			if merge {
				if err := walk(from, parts); err != nil {
					return err
				}
			} else if !fsx.IsDir(from) {
				out = append(out, shippedFile{src: from, rel: parts})
			}
		}
		return nil
	}
	for _, e := range entries {
		merge, err := mergesPerRoot(kept, e.src, e.parts)
		if err != nil {
			return nil, err
		}
		switch {
		case merge:
			err = walk(e.src, e.parts)
		case !fsx.IsDir(e.src):
			out = append(out, shippedFile{src: e.src, rel: e.parts})
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// distribute hands every shipped file a registrant merges (such as a cron job store) to that registrant before anything else is
// copied, so a definition that cannot be merged refuses the install with nothing written. It returns the merged files' paths.
func (p *Profiles) distribute(ctx context.Context, entries []owned, target, profile string, m *Manifest) (map[string]bool, error) {
	kept := storesOf(p.config)
	files, err := shippedFiles(kept, entries)
	if err != nil {
		return nil, err
	}
	reason := fmt.Sprintf("Installed from distribution %s. Review it, then resume it to schedule it.", m.Name)
	merged := map[string]bool{}
	for _, file := range files {
		distributor := p.Registry.distributor(file.rel)
		if distributor == nil {
			continue
		}
		parent, err := realDir(target, file.rel[:len(file.rel)-1])
		if err != nil {
			return nil, err
		}
		if err := distributor.Distribute(ctx, profile, file.src, filepath.Join(parent, file.rel[len(file.rel)-1]), reason); err != nil {
			return nil, distError("Distribution %s ships %s, which cannot be merged into profile %s: %s", m.Name, strings.Join(file.rel, "/"),
				profile, strs.Full(err.Error()))
		}
		merged[strings.Join(file.rel, "/")] = true
	}
	return merged, nil
}

// copyPayload installs distribution-owned files into target, the folder of profile, optionally preserving config.yaml, and writes the
// manifest. Files a registrant merges are merged into the installed copy instead of replacing it.
func (p *Profiles) copyPayload(ctx context.Context, staged, target, profile string, m *Manifest, preserveConfig bool) error {
	if err := os.MkdirAll(target, 0o700); err != nil {
		return err
	}
	kept := storesOf(p.config)
	entries, err := ownedEntries(kept, staged, m)
	if err != nil {
		return err
	}
	if err := refuseLinkedTargets(kept, target, entries); err != nil {
		return err
	}
	merged, err := p.distribute(ctx, entries, target, profile, m)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if merged[strings.Join(e.parts, "/")] {
			continue
		}
		if len(e.parts) == 1 {
			switch name := e.parts[0]; {
			case name == envTemplate:
				if err := replaceEntry(e.src, filepath.Join(target, envExample)); err != nil {
					return err
				}
				continue
			case name == "config.yaml" && preserveConfig && fsx.IsFile(filepath.Join(target, "config.yaml")):
				continue
			}
		}
		merge, err := mergesPerRoot(kept, e.src, e.parts)
		if err != nil {
			return err
		}
		if merge {
			dest, err := realDir(target, e.parts)
			if err != nil {
				return err
			}
			if err := mergeDir(kept, e.src, dest, e.parts, merged); err != nil {
				return err
			}
			continue
		}
		parent, err := realDir(target, e.parts[:len(e.parts)-1])
		if err != nil {
			return err
		}
		if err := replaceEntry(e.src, filepath.Join(parent, e.parts[len(e.parts)-1])); err != nil {
			return err
		}
	}
	if fsx.IsFile(filepath.Join(target, "config.yaml")) {
		os.Chmod(filepath.Join(target, "config.yaml"), 0o600)
	}
	if example := filepath.Join(target, envExample); len(m.Env) > 0 && !fsx.Exists(example) {
		if err := fsx.Write(example, []byte(templateOf(m)), 0o644); err != nil {
			return err
		}
	}
	return writeManifest(target, m)
}

// fileTooling verifies the active config backend supports local config.yaml file operations.
func (p *Profiles) fileTooling(what string) error {
	if err := p.config.FileTooling(what); err != nil {
		return &ValueError{err.Error()}
	}
	return nil
}

// Install stages and installs a distribution from a git URL or directory into a profile, overwriting if force is true. allow, when set,
// refuses the resolved profile name before anything is written, as for Plan.
func (p *Profiles) Install(ctx context.Context, source, name string, force bool, allow func(target string) error) (*Plan, error) {
	return p.install(ctx, force, func(work string) (*Plan, error) { return p.Plan(ctx, source, work, name, allow) })
}

// InstallArchive is Install for a distribution folder packed as the .tar.gz archive at archive on this computer, as PlanArchive reads it.
func (p *Profiles) InstallArchive(ctx context.Context, archive, name string, force bool, allow func(target string) error) (*Plan, error) {
	return p.install(ctx, force, func(work string) (*Plan, error) { return p.PlanArchive(archive, work, name, allow) })
}

// install installs the distribution planned stages in a temporary folder, overwriting an existing profile if force is true.
func (p *Profiles) install(ctx context.Context, force bool, planned func(work string) (*Plan, error)) (*Plan, error) {
	if err := p.fileTooling("Installing a profile distribution"); err != nil {
		return nil, err
	}
	work, err := os.MkdirTemp("", "icebath_dist_install_")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)
	plan, err := planned(work)
	if err != nil {
		return nil, err
	}
	if plan.Existing && !force {
		return nil, distError("Profile %s already exists in %s. Update it in /profiles, or reinstall with force.",
			plan.Manifest.Name, plan.Target)
	}
	target := filepath.Base(plan.Target)
	if plan.Existing {
		// Pause peer processes on this profile while replacing files in place.
		_, err = p.act(ctx, actReplace, []string{target}, "", Asking{Others: true}, nil, func() (bool, error) {
			p.config.Forget(target)
			return true, p.copyPayload(ctx, plan.Staged, plan.Target, target, plan.Manifest, false)
		})
		if err != nil {
			return nil, err
		}
		p.secureProfile(target)
		return plan, nil
	}
	// Stage new profile directory and atomically rename into place before running seeders.
	h := Settled(p.config)
	if err := p.ensure(p.root(), h); err != nil {
		return nil, err
	}
	staging, err := os.MkdirTemp(p.root(), ".install-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(staging)
	for _, dir := range layout {
		if err := os.MkdirAll(filepath.Join(staging, dir), h.Made); err != nil {
			return nil, err
		}
	}
	if err := p.copyPayload(ctx, plan.Staged, staging, target, plan.Manifest, false); err != nil {
		return nil, err
	}
	check := func() error {
		if fsx.Lexists(plan.Target) {
			return taken(target)
		}
		return nil
	}
	_, err = p.act(ctx, actCreate, []string{target}, "", Asking{}, check, func() (bool, error) {
		if err := os.Rename(staging, plan.Target); err != nil {
			return true, err
		}
		rejoined(plan.Target, staging)
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	p.secureProfile(target)
	if _, err := p.Seed(ctx, Making{Profile: target, Launch: p.Start()}); err != nil {
		log.Warn().Str("profile", target).Err(err).Msg("Failed to seed installed distribution profile")
	}
	return plan, nil
}

// distProfile validates and returns the canonical name and directory for an existing profile as a DistributionError.
func (p *Profiles) distProfile(name string) (string, string, error) {
	canon, err := Canon(name)
	if err != nil {
		return "", "", err
	}
	if !p.Exists(canon) {
		return "", "", distError("%s", unknown(canon).Error())
	}
	return canon, p.Dir(canon), nil
}

// Update pulls the distribution source for profile name and applies updates, preserving user data and config.yaml unless forceConfig is set.
func (p *Profiles) Update(ctx context.Context, name string, forceConfig bool) (*Plan, error) {
	canon, target, err := p.distProfile(name)
	if err != nil {
		return nil, err
	}
	current, err := ReadManifest(target)
	if err != nil {
		return nil, err
	}
	if current == nil {
		return nil, distError("%s was not installed from a distribution (missing %s). Only profiles installed from "+
			"a distribution can be updated.", canon, ManifestFile)
	}
	switch {
	case current.Source == "":
		return nil, distError("No install source is recorded for %s. Install the distribution again from its source with force to "+
			"update it.", canon)
	case strings.HasPrefix(current.Source, UploadedSource):
		return nil, distError("%s was installed from an archive a client sent, which icebath cannot fetch again. Install the "+
			"distribution again from its folder with force to update it.", canon)
	}
	if err := p.fileTooling("Updating a profile distribution"); err != nil {
		return nil, err
	}
	work, err := os.MkdirTemp("", "icebath_dist_update_")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)
	plan, err := p.Plan(ctx, current.Source, work, canon, nil)
	if err != nil {
		return nil, err
	}
	plan.PreservesConfig = !forceConfig
	// Pause peer processes on this profile while replacing files in place.
	_, err = p.act(ctx, actReplace, []string{canon}, "", Asking{Others: true}, nil, func() (bool, error) {
		p.config.Forget(canon)
		return true, p.copyPayload(ctx, plan.Staged, plan.Target, canon, plan.Manifest, plan.PreservesConfig)
	})
	if err != nil {
		return nil, err
	}
	p.secureProfile(canon)
	return plan, nil
}

// Manifest reads the distribution manifest for profile name, or nil if it is not a distribution.
func (p *Profiles) Manifest(name string) (*Manifest, error) {
	_, dir, err := p.distProfile(name)
	if err != nil {
		return nil, err
	}
	return ReadManifest(dir)
}
