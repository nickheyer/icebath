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
	Meta
}

// Info returns metadata and summary details for profile name, including directories with invalid names marked unusable.
func (p *Profiles) Info(name string) (Info, error) {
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
		Meta: ReadMeta(dir)}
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
	out := make([]Info, len(names))
	errs := make([]error, len(names))
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(len(names), describing) {
		wg.Go(func() {
			for i := int(next.Add(1)) - 1; i < len(names); i = int(next.Add(1)) - 1 {
				out[i], errs[i] = p.Info(names[i])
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
