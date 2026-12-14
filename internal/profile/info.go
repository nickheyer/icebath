package profile

import (
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Info summarizes a profile's configuration, state, and distribution metadata.
type Info struct {
	Name string
	Path string
	// True for the built-in default profile.
	Default bool
	// True if new terminals open with this profile by default.
	Sticky   bool
	Model    string
	Provider string
	Skills   int
	HasEnv   bool
	HasSoul  bool
	// Distribution name if installed from a distribution, empty otherwise.
	Distribution        string
	DistributionVersion string
	DistributionSource  string
	// Bundled enables all bundled skills; SyncImports keeps agent imports synced.
	Bundled, SyncImports bool
	// Reason the profile directory cannot be opened (for example, an invalid directory name), or empty if usable.
	Unusable string
	// HasAvatar is true when the profile stores an avatar image.
	HasAvatar bool
	// Away is why this host does not run the profile because a plugin runs it elsewhere, or empty.
	Away string
	// Alias is the shell command that opens the profile and AliasPath its script, or empty.
	Alias, AliasPath string
	// Served is true when a live icebath process runs the profile's schedules and chat apps.
	Served bool
	// Unsettled describes unfinished delete or rename cleanup recorded for this name.
	Unsettled []string
	// Shared lists, by title, chat apps whose connecting credential is identical to the default profile's; the bot can belong to only
	// one profile, so a server serving both parks one of them.
	Shared []string
	Meta
}

// SharedWarning is the warning for profile name, whose credentials for the chat apps in shared are identical to those profile other
// holds: two profiles holding one bot fight over its messages.
func SharedWarning(name, other string, shared []string) string {
	return "Profile " + name + " shares its " + strs.And(shared) + " credential with profile " + other + ", and a bot can belong to " +
		"only one profile. Give " + name + " its own bot in its chat app settings, or remove the copied token from it."
}

// Info returns metadata and summary details for profile name, including directories with invalid names marked unusable.
func (p *Profiles) Info(name string) (Info, error) {
	aliases, _ := p.Aliases()
	return p.info(name, aliases)
}

// info returns Info for name with shell commands looked up in aliases (profile name to command).
func (p *Profiles) info(name string, aliases map[string]string) (Info, error) {
	canon, err := Canon(name)
	unusable := ""
	if err != nil {
		if !p.config.Exists(name) {
			return Info{}, err
		}
		canon, unusable = name, strs.Sentence(err.Error())+" Rename it to use it."
	}
	if !p.Exists(canon) {
		return Info{}, unknown(canon)
	}
	dir := p.Dir(canon)
	summary := p.Summarize(p.config.In(canon))
	info := Info{Name: canon, Path: dir, Default: canon == Default, Sticky: canon == p.Opening(), Model: summary.Model,
		Provider: summary.Provider, Skills: len(summary.Skills), HasEnv: fsx.Exists(filepath.Join(dir, ".env")),
		HasSoul: fsx.Exists(filepath.Join(dir, "SOUL.md")), Bundled: bundled(dir), SyncImports: syncing(dir), Unusable: unusable,
		Meta: ReadMeta(dir), HasAvatar: hasAvatar(dir), Served: p.Served(canon), Unsettled: p.Unsettled(canon)}
	if away := AwayAt(dir); away != nil {
		info.Away = away.Error()
	}
	if canon != Default && unusable == "" {
		info.Shared = p.Shares(canon, Default)
	}
	if alias := aliases[canon]; alias != "" {
		info.Alias = alias
		if path, err := AliasPath(alias); err == nil {
			info.AliasPath = path
		}
	}
	manifest, err := keptManifests.of(filepath.Join(dir, ManifestFile), func() (*Manifest, error) { return ReadManifest(dir) })
	if err == nil && manifest != nil {
		info.Distribution, info.DistributionVersion, info.DistributionSource = manifest.Name, manifest.Version, manifest.Source
	}
	return info, nil
}

// keptManifests caches parsed distribution manifests until the underlying file changes.
var keptManifests kept[*Manifest]

// describing limits concurrent profile info reads.
const describing = 8

// Infos returns summary details for all profiles, with the default profile first.
func (p *Profiles) Infos() ([]Info, error) {
	names, err := p.List()
	if err != nil {
		return nil, err
	}
	aliases, _ := p.Aliases()
	out := make([]Info, len(names))
	errs := make([]error, len(names))
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(len(names), describing) {
		wg.Go(func() {
			for i := int(next.Add(1)) - 1; i < len(names); i = int(next.Add(1)) - 1 {
				out[i], errs[i] = p.info(names[i], aliases)
			}
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// SetDescription stores a description of what the profile name is good at, or removes it when text is empty. Generated marks one the
// profile describer wrote, which a later generated description may replace without asking.
func (p *Profiles) SetDescription(name, text string, generated bool) error {
	canon, err := Canon(name)
	if err != nil {
		return err
	}
	p.acting.Lock()
	defer p.acting.Unlock()
	if !p.Exists(canon) {
		return missing(canon)
	}
	return WriteMeta(p.Dir(canon), MetaUpdate{Description: &text, Generated: &generated})
}

// SetGeneratedDescription atomically stores a helper-generated description for profile name if the profile still exists and does not
// hold a user-written description unless overwrite is set.
func (p *Profiles) SetGeneratedDescription(name, text string, overwrite bool) error {
	canon, err := Canon(name)
	if err != nil {
		return err
	}
	p.acting.Lock()
	defer p.acting.Unlock()
	if !p.Exists(canon) {
		return &NotFoundError{"The profile does not exist."}
	}
	dir := p.Dir(canon)
	if existing := ReadMeta(dir); existing.Description != "" && !existing.Generated && !overwrite {
		return &ValueError{"The profile already has a description written by the user. Allow overwriting to replace it."}
	}
	generated := true
	return WriteMeta(dir, MetaUpdate{Description: &text, Generated: &generated})
}
