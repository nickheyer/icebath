package profile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Subdirectories created in every new profile so commands have standard paths before first write.
var layout = []string{"memories", "skills", "logs", "home"}

// Files copied when cloning a profile's settings.
var cloneFiles = []string{"config.yaml", ".env", "SOUL.md", "memories/MEMORY.md", "memories/USER.md"}

// historical reports whether name is a top-level runtime history entry, which a full clone omits.
func historical(name string) bool {
	switch name {
	case "state.db", "state.db-wal", "state.db-shm", "shell-output", "backups", "state-snapshots", "checkpoints", "cron", "webhooks", "loops",
		"runs", "webapp":
		return true
	}
	return false
}

// Runtime files and sockets removed from full clones so the copy does not attach to the source's live processes.
var runtimeFiles = []string{"gateway.pid", "gateway_state.json", "jobs", "bot-desktop/launcher.pid", "bot-desktop/env", "bot-desktop/rfb.sock",
	"bot-desktop/lease.json", "bot-desktop/lease.lock", "bot-desktop/browser-profile/DevToolsActivePort", "bot-desktop/browser-profile/SingletonLock",
	"bot-desktop/browser-profile/SingletonCookie", "bot-desktop/browser-profile/SingletonSocket"}

// Marker file indicating a profile opts out of optional bundled skills.
const noSkillsMarker = ".no-bundled-skills"

// StarterSoul is the persona written to SOUL.md in a new profile that is given none.
const StarterSoul = provider.Persona + "\n"

// Request specifies options for creating or cloning a profile.
type Request struct {
	Name string
	// Copy settings, keys, skills, and extensions from From (or Launch if From is empty).
	Clone bool
	From  string
	// Copy all source files except runtime history.
	All bool
	// Copy messaging channels from the source profile.
	Channels bool
	// Copy agent import sync state from the source profile.
	SyncImports bool
	// Skip seeding optional bundled skills.
	NoSkills bool
	Soul     string
	// Skip copying API keys, sign-ins, and model settings from Launch or From.
	NoCredentials bool
	// Copy the launch profile's sign-ins into the new profile instead of borrowing the default profile's.
	Isolated bool
	// Originating profile for the request (defaults to the active startup profile).
	Launch string
	// Default model and provider to configure on the new profile.
	Model, Provider string
	// User-written description of what the profile is good at.
	Description string
}

// Made describes the created profile and any warnings or notes produced during setup.
type Made struct {
	Name string
	Path string
	// Source profile used for cloning or key copying.
	Source string
	// Profile that originated the request.
	Launch string
	// Items seeded or carried over during creation.
	Seeded, Notes []string
	// Non-fatal warnings encountered after the profile directory was created.
	Warnings []string
	// Whether API keys were copied from Launch's .env file.
	Keys bool
	// Extensions the new profile holds, by folder name, sorted.
	Extensions []string
	// ImportSync is true when the new profile keeps its imported agent configurations in sync with their sources.
	ImportSync bool
}

// extensionsIn returns the folder names in the extensions folder of the profile folder dir, leaving out hidden entries, sorted.
func extensionsIn(dir string) []string {
	entries, err := os.ReadDir(filepath.Join(dir, "extensions"))
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), ".") && (entry.IsDir() || entry.Type()&fs.ModeSymlink != 0) {
			out = append(out, entry.Name())
		}
	}
	slices.Sort(out)
	return out
}

// source resolves the source profile name and directory for cloning.
func (p *Profiles) source(r Request) (string, string, error) {
	label := r.Launch
	if r.From != "" {
		canon, err := Canon(r.From)
		if err != nil {
			return "", "", err
		}
		label = canon
	}
	dir := p.Dir(label)
	if !fsx.IsDir(dir) {
		return "", "", &NotFoundError{fmt.Sprintf("Profile %s does not exist to copy from because %s is missing.", label, dir)}
	}
	return label, dir, nil
}

// refuseRequest validates mutually exclusive profile creation options.
func refuseRequest(r Request) error {
	cloning := r.Clone || r.From != "" || r.All
	switch {
	case r.NoSkills && cloning:
		return &ValueError{"A cloned profile inherits the source profile's skills and cannot skip bundled skills."}
	case r.SyncImports && !cloning:
		return &ValueError{"Syncing imports requires cloning from an existing profile."}
	case r.Channels && !cloning:
		return &ValueError{"Chat app channels can only be copied when cloning a profile."}
	case r.Isolated && r.NoCredentials:
		return &ValueError{"A profile created without credentials has no sign-ins to copy. Choose one of the two."}
	}
	return nil
}

// Create stages a new profile directory, atomically renames it into place, and runs feature seeders/makers.
func (p *Profiles) Create(r Request) (Made, error) {
	if err := refuseRequest(r); err != nil {
		return Made{}, err
	}
	canon, err := Canon(r.Name)
	if err != nil {
		return Made{}, err
	}
	if canon == Default {
		return Made{}, &ValueError{fmt.Sprintf("Profile default already exists in %s. Choose another name.", p.Dir(Default))}
	}
	var made Made
	check := func() error {
		if fsx.Lexists(p.Dir(canon)) {
			return taken(canon)
		}
		return nil
	}
	_, err = p.act(context.Background(), actCreate, []string{canon}, "", Asking{}, check, func() (bool, error) {
		made, err = p.create(canon, r)
		return true, err
	})
	return made, err
}

// create builds and publishes a new profile directory under the profile operation lock.
func (p *Profiles) create(canon string, r Request) (Made, error) {
	dir := p.Dir(canon)
	if r.Launch == "" {
		r.Launch = p.Start()
	}
	var err error
	cloning := r.Clone || r.From != "" || r.All
	label, sourceDir := r.Launch, ""
	if cloning {
		if err := p.fileTooling("Copying a profile"); err != nil {
			return Made{}, err
		}
		if label, sourceDir, err = p.source(r); err != nil {
			return Made{}, err
		}
	}
	making := Making{Profile: canon, All: r.All, Launch: r.Launch, Bare: r.NoCredentials, Isolated: r.Isolated, Channels: r.Channels,
		Model: r.Model, Provider: r.Provider}
	if cloning {
		making.Source = label
	}
	if why := p.Refuses(making); why != "" {
		return Made{}, &ValueError{why}
	}
	staging := filepath.Join(p.root(), fmt.Sprintf(".%s.staging-%d", canon, os.Getpid()))
	h := Settled(p.config)
	if err := p.ensure(p.root(), h); err != nil {
		return Made{}, err
	}
	os.RemoveAll(staging)
	published := false
	defer func() {
		if !published {
			os.RemoveAll(staging)
		}
	}()
	bare := cloning && r.NoCredentials
	madeMode := h.Made
	if r.All {
		err = cloneAll(storesOf(p.config), sourceDir, staging, bare, madeMode)
	} else {
		err = bootstrap(storesOf(p.config), sourceDir, staging, r.SyncImports, bare, madeMode)
	}
	if err != nil {
		return Made{}, err
	}
	if bare {
		if err := forgetKeys(p.config.In(label), staging); err != nil {
			return Made{}, err
		}
	}
	// Strip feature-excluded settings and env vars before publishing the staged profile.
	left := p.Leaves(making)
	gone, err := leave(staging, left)
	if err != nil {
		return Made{}, unkeyable(err, label, "it cannot be copied without the settings the new profile leaves out", "create the profile again")
	}
	if err := finish(staging, r); err != nil {
		return Made{}, err
	}
	if err := os.Rename(staging, dir); err != nil {
		return Made{}, err
	}
	rejoined(dir, staging)
	published = true
	p.secureProfile(canon)
	made := Made{Name: canon, Path: dir, Source: label, Launch: r.Launch, Extensions: extensionsIn(dir),
		ImportSync: syncing(dir)}
	// Create is not given a request context, so seeding runs under the process context the User hooks use.
	life, _ := p.hooked()
	seeded, err := p.Seed(life, making)
	made.Seeded = seeded
	made.Warnings = append(made.Warnings, warnings(err)...)
	// A launch profile a plugin runs elsewhere lends no keys: this host reads nothing from its .env.
	if !r.NoCredentials && AwayAt(p.Dir(r.Launch)) == nil {
		copied, err := mirrorKeys(p.Dir(r.Launch), dir, variables(left))
		if err != nil {
			made.Warnings = append(made.Warnings, "Could not copy API keys from "+r.Launch+" into .env: "+failure(err)+".")
		}
		made.Keys = copied
	}
	notes, err := p.Made(making)
	if len(gone) > 0 {
		notes = append([]string{fmt.Sprintf("Excluded %s from profile %s.", strs.And(gone), label)}, notes...)
	}
	if r.SyncImports && !made.ImportSync {
		notes = append(notes, "Profile "+label+" has no "+ImportRecord+", so "+canon+" keeps no imported agent configurations in sync.")
	}
	made.Notes = notes
	made.Warnings = append(made.Warnings, warnings(err)...)
	if cloning && r.Channels {
		// Chat apps copied with their credentials leave two profiles holding one bot, unless the chat app lets profiles share it.
		if shared := p.Shares(canon, label); len(shared) > 0 {
			made.Warnings = append(made.Warnings, SharedWarning(canon, label, shared))
		}
	}
	return made, nil
}

// leave removes excluded settings from config.yaml and excluded variables from .env in dir, returning the titles of features that matched.
func leave(dir string, left []Left) ([]string, error) {
	if len(left) == 0 {
		return nil, nil
	}
	held := make([]bool, len(left))
	path := filepath.Join(dir, "config.yaml")
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		kept, err := config.Without(data, func(settings *yaml.Node) {
			for i, one := range left {
				for _, key := range one.Keys {
					if dropKey(settings, strings.Split(key, ".")) {
						held[i] = true
					}
				}
			}
		})
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(kept, data) {
			if err := fsx.Write(path, kept, 0o600); err != nil {
				return nil, err
			}
		}
	}
	env := filepath.Join(dir, ".env")
	data, err = os.ReadFile(env)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		text := config.Recoded(data)
		var kept []byte
		from := 0
		for _, one := range config.Assignments(text) {
			at := slices.IndexFunc(left, func(l Left) bool { return slices.Contains(l.Variables, one.Name) })
			if at < 0 {
				continue
			}
			held[at] = true
			kept = append(kept, text[from:one.Start]...)
			from = one.After(text)
		}
		// Skip rewriting .env if no variables were removed to preserve its original encoding.
		if from > 0 {
			if err := fsx.Write(env, append(kept, text[from:]...), 0o600); err != nil {
				return nil, err
			}
		}
	}
	var titles []string
	for i, one := range left {
		if held[i] {
			titles = append(titles, one.Title)
		}
	}
	return titles, nil
}

// dropKey deletes the case-insensitive key path from mapping and reports whether it existed.
func dropKey(mapping *yaml.Node, path []string) bool {
	if mapping == nil || mapping.Kind != yaml.MappingNode || len(path) == 0 {
		return false
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if !strings.EqualFold(mapping.Content[i].Value, path[0]) {
			continue
		}
		if len(path) == 1 {
			mapping.Content = slices.Delete(mapping.Content, i, i+2)
			return true
		}
		return dropKey(mapping.Content[i+1], path[1:])
	}
	return false
}

// variables collects all environment variable names across left.
func variables(left []Left) []string {
	var out []string
	for _, one := range left {
		out = append(out, one.Variables...)
	}
	return out
}

// warnings formats non-fatal errors from post-creation hooks as capitalized sentences.
func warnings(err error) []string {
	var out []string
	for _, one := range failures(err) {
		out = append(out, strs.Sentence(failure(one)))
	}
	return out
}

// cloneAll copies all profile files from source to dest except runtime history and (if bare) credential stores.
func cloneAll(kept stores, source, dest string, bare bool, dirMode fs.FileMode) error {
	if err := copyTree(source, dest, func(rel string, entry fs.DirEntry) bool {
		return !strings.Contains(rel, "/") && historical(rel) || unexportable(entry) || bare && kept.store(rel)
	}); err != nil {
		return err
	}
	// Replace symlinks for mutable root files with regular copies so edits stay isolated.
	for _, name := range []string{".env", "config.yaml", "SOUL.md"} {
		at := filepath.Join(dest, name)
		if info, err := os.Lstat(at); err != nil || info.Mode()&fs.ModeSymlink == 0 {
			continue
		}
		target := fsx.Resolved(at)
		if err := os.Remove(at); err != nil {
			return err
		}
		if fsx.IsFile(target) {
			if err := fsx.Copy(target, at); err != nil {
				return err
			}
		}
	}
	for _, dir := range layout {
		if err := os.MkdirAll(filepath.Join(dest, dir), dirMode); err != nil {
			return err
		}
	}
	for _, stale := range runtimeFiles {
		if err := os.RemoveAll(filepath.Join(dest, filepath.FromSlash(stale))); err != nil {
			return err
		}
	}
	return nil
}

// bootstrap creates the layout directories in dest and copies core config, memory, skill, and extension files from source if provided.
func bootstrap(kept stores, source, dest string, syncImports, bare bool, dirMode fs.FileMode) error {
	for _, dir := range layout {
		if err := os.MkdirAll(filepath.Join(dest, dir), dirMode); err != nil {
			return err
		}
	}
	if source == "" {
		return nil
	}
	files := cloneFiles
	if syncImports {
		files = append(files, ImportRecord)
	}
	for _, rel := range files {
		if bare && kept.store(rel) {
			continue
		}
		if err := copyFile(source, dest, rel); err != nil {
			return err
		}
	}
	for _, tree := range []string{"skills", "extensions"} {
		if fsx.IsDir(filepath.Join(source, tree)) {
			if err := copyTree(filepath.Join(source, tree), filepath.Join(dest, tree), func(rel string, entry fs.DirEntry) bool {
				return unexportable(entry) || bare && kept.store(tree+"/"+rel)
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// copyFile copies rel from source to dest if present, restricting .env to owner-only permissions.
func copyFile(source, dest, rel string) error {
	from := filepath.Join(source, filepath.FromSlash(rel))
	if !fsx.IsFile(from) {
		return nil
	}
	to := filepath.Join(dest, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	if err := fsx.Copy(from, to); err != nil {
		return err
	}
	if rel == ".env" {
		return os.Chmod(to, 0o600)
	}
	return nil
}

// seedFile writes text to path only if nothing already exists at path.
func seedFile(path, text string, mode os.FileMode) error {
	if fsx.Lexists(path) {
		return nil
	}
	return fsx.Write(path, []byte(text), mode)
}

// finish writes initial .env, SOUL.md, and optional bundled-skills marker files in dir.
func finish(dir string, r Request) error {
	if r.Soul != "" {
		if err := fsx.Write(filepath.Join(dir, "SOUL.md"), []byte(r.Soul), 0o644); err != nil {
			return err
		}
	}
	if described := strings.TrimSpace(r.Description); described != "" {
		generated := false
		if err := WriteMeta(dir, MetaUpdate{Description: &described, Generated: &generated}); err != nil {
			return err
		}
	}
	if err := seedFile(filepath.Join(dir, ".env"), "", 0o600); err != nil {
		return err
	}
	if fsx.IsFile(filepath.Join(dir, "config.yaml")) {
		os.Chmod(filepath.Join(dir, "config.yaml"), 0o600)
	}
	if err := seedFile(filepath.Join(dir, personaFile), StarterSoul, 0o644); err != nil {
		return err
	}
	if r.NoSkills {
		if err := seedFile(filepath.Join(dir, noSkillsMarker), "This profile was created without bundled skills, so it receives only "+
			"essential bundled skills.\nDelete this file to copy all bundled skills into this profile on next startup.\n",
			0o644); err != nil {
			return err
		}
	}
	return nil
}

// forgetKeys removes .env and strips secret settings from config.yaml in dir using source's config schema.
func forgetKeys(source *config.Config, dir string) error {
	if err := os.Remove(filepath.Join(dir, ".env")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	path := filepath.Join(dir, "config.yaml")
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	stripped, err := Unkeyed(source, data)
	if err != nil {
		return unkeyable(err, source.Profile(), "it cannot be copied without its keys", "create the profile again")
	}
	return fsx.Write(path, stripped, 0o600)
}

// mirrorKeys copies launch's .env into dir if dir's .env is still empty, omitting variables listed in left.
func mirrorKeys(launch, dir string, left []string) (bool, error) {
	from, to := filepath.Join(launch, ".env"), filepath.Join(dir, ".env")
	held, err := config.ReadDotenv(from)
	if err != nil || len(held) == 0 {
		return false, err
	}
	own, err := config.ReadDotenv(to)
	if err != nil || len(own) > 0 {
		return false, err
	}
	data, err := os.ReadFile(from)
	if err != nil {
		return false, err
	}
	text := config.Recoded(data)
	var kept []byte
	at := 0
	for _, one := range config.Assignments(text) {
		if slices.Contains(left, one.Name) {
			kept = append(kept, text[at:one.Start]...)
			at = one.After(text)
		}
	}
	return true, fsx.Write(to, append(kept, text[at:]...), 0o600)
}
