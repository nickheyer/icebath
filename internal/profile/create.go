package profile

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Folders every new profile has from the start: those read before anything writes them, such as the home its commands start in. Every other
// folder is made by the feature that writes it, as it first writes
var layout = []string{"memories", "skills", "styles", "logs", "home"}

// Files a clone of a profile's settings copies when the source has them
var cloneFiles = []string{"config.yaml", ".env", "SOUL.md", "memories/MEMORY.md", "memories/USER.md"}

// Entries at the top of a profile a full clone never copies: its history and what it keeps of its runs
var history = map[string]bool{"state.db": true, "state.db-wal": true, "state.db-shm": true, "shell-output": true, "backups": true,
	"state-snapshots": true, "checkpoints": true, "cron": true, "webhooks": true, "loops": true, "runs": true, "webapp": true}

// Files and folders a full clone drops so the copy never attaches to what the source runs
var runtimeFiles = []string{"gateway.pid", "gateway_state.json", "jobs", "bot-desktop/launcher.pid", "bot-desktop/env", "bot-desktop/rfb.sock",
	"bot-desktop/lease.json", "bot-desktop/lease.lock", "bot-desktop/browser-profile/DevToolsActivePort", "bot-desktop/browser-profile/SingletonLock",
	"bot-desktop/browser-profile/SingletonCookie", "bot-desktop/browser-profile/SingletonSocket"}

// File in a profile's folder that keeps bundled skills out of it
const noSkillsMarker = ".no-bundled-skills"

// Everything a create can be asked for, the zero value a fresh profile taking the keys, sign-ins and model of the profile it is made from
type Request struct {
	Name string
	// Copies the settings, keys, skills and extensions of a profile: the one named by From, otherwise the one in use
	Clone bool
	From  string
	// Copies every file of the source but its history, not its settings alone
	All bool
	// Copies the messaging channels of the source too
	Channels bool
	// Carries over where agent imports sync from
	SyncImports bool
	// NoSkills skips seeding the bundled skills
	NoSkills    bool
	Description string
	Soul        string
	// NoCredentials skips copying keys, sign-ins and the model: from the launch profile for a fresh profile, or from the source for a copy
	NoCredentials bool
	// Profile the request came from, the one in use when empty
	Launch string
	// Model to pin, with its provider
	Model, Provider string
}

// What a create did
type Made struct {
	Name string
	Path string
	// Profile it was cloned from, or the one it took keys from
	Source string
	// Profile the request came from
	Launch string
	// What features put into it, and what they carried over into it from the profile it came from
	Seeded, Notes []string
	// Steps that failed, the profile made all the same
	Warnings []string
	// Keys of the launch profile's .env were copied into it
	Keys bool
}

// Folder of the profile's files to copy from: the one named, otherwise the one the request came from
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
		return "", "", &NotFoundError{fmt.Sprintf("There is no profile named %s to copy from, because its folder %s is missing.", label, dir)}
	}
	return label, dir, nil
}

// Refuses what no create takes
func refuseRequest(r Request) error {
	cloning := r.Clone || r.From != "" || r.All
	switch {
	case r.NoSkills && cloning:
		return &ValueError{"A copy gets the source profile's skills, so it can't also skip the bundled skills."}
	case r.SyncImports && !cloning:
		return &ValueError{"Only a copy keeps syncing imports, because it takes the record of imported agents from the profile it copies."}
	case r.Channels && !cloning:
		return &ValueError{"Chat app channels can only be copied when the profile is a copy."}
	}
	return nil
}

// Makes a profile in a hidden staging folder published with one rename, then has every feature do its part for it. Only the make itself
// fails it, what a feature could not do coming back as a warning. Every act on profiles of every process waits for it, so no two makes of
// one name and no rename to that name meet
func (p *Profiles) Create(r Request) (Made, error) {
	if err := refuseRequest(r); err != nil {
		return Made{}, err
	}
	canon, err := Canon(r.Name)
	if err != nil {
		return Made{}, err
	}
	if canon == Default {
		return Made{}, &ValueError{fmt.Sprintf("There is a profile named default already, the built-in one in %s. Pick another name.", p.Dir(Default))}
	}
	var made Made
	check := func() error {
		if fsx.Lexists(p.Dir(canon)) {
			return taken(canon)
		}
		return nil
	}
	_, err = p.act(actCreate, []string{canon}, "", Asking{}, check, func() (bool, error) {
		made, err = p.create(canon, r)
		return true, err
	})
	return made, err
}

// Makes the profile of the canonical name as Create says, under the act that holds every other act off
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
	making := Making{Profile: canon, All: r.All, Launch: r.Launch, Bare: r.NoCredentials, Channels: r.Channels, Model: r.Model, Provider: r.Provider}
	if cloning {
		making.Source = label
	}
	if why := p.Refuses(making); why != "" {
		return Made{}, &ValueError{why}
	}
	staging := filepath.Join(p.root(), fmt.Sprintf(".%s.staging-%d", canon, os.Getpid()))
	if err := fsx.MakeUserDir(p.root(), 0o700); err != nil {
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
	if r.All {
		err = cloneAll(sourceDir, staging, bare)
	} else {
		err = bootstrap(sourceDir, staging, r.SyncImports, bare)
	}
	if err != nil {
		return Made{}, err
	}
	if bare {
		if err := forgetKeys(p.config.In(label), staging); err != nil {
			return Made{}, err
		}
	}
	// What the features have the profile leave behind of the one it is made from goes before the profile is in place
	left := p.Leaves(making)
	gone, err := leave(staging, left)
	if err != nil {
		return Made{}, err
	}
	if err := finish(staging, r); err != nil {
		return Made{}, err
	}
	if err := os.Rename(staging, dir); err != nil {
		return Made{}, err
	}
	published = true
	// The folder takes the mode and the owner the home asks, as the folders of every profile do
	p.secureProfile(canon)
	made := Made{Name: canon, Path: dir, Source: label, Launch: r.Launch}
	seeded, err := p.Seed(making)
	made.Seeded = seeded
	made.Warnings = append(made.Warnings, warnings(err)...)
	if !r.NoCredentials {
		copied, err := mirrorKeys(p.Dir(r.Launch), dir, variables(left))
		if err != nil {
			made.Warnings = append(made.Warnings, "The API keys from "+r.Launch+" could not be copied into the keys file: "+failure(err)+".")
		}
		made.Keys = copied
	}
	notes, err := p.Made(making)
	if len(gone) > 0 {
		notes = append([]string{fmt.Sprintf("Did not copy %s from the profile %s.", strs.And(gone), label)}, notes...)
	}
	made.Notes = notes
	made.Warnings = append(made.Warnings, warnings(err)...)
	return made, nil
}

// Takes out of the profile being made in the folder what the features have it leave behind: their settings from its config.yaml and the
// variables that set them from its .env. The titles of those it held anything of, in order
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
		var lines []string
		for _, line := range strings.SplitAfter(string(data), "\n") {
			if name, ok := config.Assigned(line); ok {
				if at := slices.IndexFunc(left, func(one Left) bool { return slices.Contains(one.Variables, name) }); at >= 0 {
					held[at] = true
					continue
				}
			}
			lines = append(lines, line)
		}
		if kept := strings.Join(lines, ""); kept != string(data) {
			if err := fsx.Write(env, []byte(kept), 0o600); err != nil {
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

// Takes the setting at the path out of the mapping, each part of the path matched in any case as a key is read. Whether it held it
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

// Variables of the .env the features have a new profile leave behind
func variables(left []Left) []string {
	var out []string
	for _, one := range left {
		out = append(out, one.Variables...)
	}
	return out
}

// Warning lines of what features could not do for a profile just made
func warnings(err error) []string {
	var out []string
	for _, one := range failures(err) {
		out = append(out, strs.Sentence(failure(one)))
	}
	return out
}

// Copies every file of the source but its history and the files of its runs
func cloneAll(source, dest string, bare bool) error {
	if err := copyTree(source, dest, func(rel string, entry fs.DirEntry) bool {
		return !strings.Contains(rel, "/") && history[rel] || unexportable(entry) || bare && credentialStore(rel)
	}); err != nil {
		return err
	}
	// Files a profile writes in place are its own, so a linked one in the source is never written through from the copy
	for _, name := range []string{".env", "config.yaml", "auth.json", "SOUL.md"} {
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
		if err := os.MkdirAll(filepath.Join(dest, dir), 0o755); err != nil {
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

// Fresh layout, with the settings, keys, skills, memory files and installed extensions of the source when there is one
func bootstrap(source, dest string, syncImports, bare bool) error {
	for _, dir := range layout {
		if err := os.MkdirAll(filepath.Join(dest, dir), 0o755); err != nil {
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
		if bare && credentialStore(rel) {
			continue
		}
		if err := copyFile(source, dest, rel); err != nil {
			return err
		}
	}
	for _, tree := range []string{"skills", "extensions"} {
		if fsx.IsDir(filepath.Join(source, tree)) {
			if err := copyTree(filepath.Join(source, tree), filepath.Join(dest, tree), func(rel string, entry fs.DirEntry) bool {
				return unexportable(entry) || bare && credentialStore(tree+"/"+rel)
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// Copies one file of the source's folder when it has it, a .env kept to its owner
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

// Writes a file unless something is already there
func seedFile(path, text string, mode os.FileMode) error {
	if fsx.Lexists(path) {
		return nil
	}
	return fsx.Write(path, []byte(text), mode)
}

// Files a new profile has from the start: its .env, its SOUL.md, the opt out of bundled skills and its description
func finish(dir string, r Request) error {
	if r.Soul != "" {
		if err := fsx.Write(filepath.Join(dir, "SOUL.md"), []byte(r.Soul), 0o644); err != nil {
			return err
		}
	}
	if err := seedFile(filepath.Join(dir, ".env"), "", 0o600); err != nil {
		return err
	}
	if fsx.IsFile(filepath.Join(dir, "config.yaml")) {
		os.Chmod(filepath.Join(dir, "config.yaml"), 0o600)
	}
	if err := seedFile(filepath.Join(dir, "SOUL.md"), provider.Identity+"\n", 0o644); err != nil {
		return err
	}
	if r.NoSkills {
		if err := seedFile(filepath.Join(dir, noSkillsMarker), "This profile was made without the bundled skills, so it gets only the "+
			"essential bundled skills.\nDelete this file, and the next time icebath starts it copies every bundled skill into this profile.\n",
			0o644); err != nil {
			return err
		}
	}
	if description := strings.TrimSpace(r.Description); description != "" {
		auto := false
		return WriteMeta(dir, MetaUpdate{Description: &description, DescriptionAuto: &auto})
	}
	return nil
}

// Takes the keys and sign-ins out of a copy of a profile before it is published: its keys file goes, to be made again as a new profile's
// is, and its settings file keeps everything but its credentials, told by the settings of the profile it was copied from, whose providers
// and accounts declare what theirs are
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
	stripped, err := config.Without(data, func(settings *yaml.Node) { stripSecrets(source, settings, "") })
	if err != nil {
		return err
	}
	return fsx.Write(path, stripped, 0o600)
}

// Copies the launch profile's .env into a new profile whose .env is still the stub it starts with, never over keys of its own, every line
// that sets one of the variables left behind left out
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
	var lines []string
	for _, line := range strings.SplitAfter(string(data), "\n") {
		if name, ok := config.Assigned(line); ok && slices.Contains(left, name) {
			continue
		}
		lines = append(lines, line)
	}
	return true, fsx.Write(to, []byte(strings.Join(lines, "")), 0o600)
}
