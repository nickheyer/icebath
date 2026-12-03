package profile

import (
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// One profile as its listing and details show it
type Info struct {
	Name string
	Path string
	// The profile that is always there
	Default bool
	// The profile a new icebath opens with
	Sticky   bool
	Model    string
	Provider string
	Skills   int
	HasEnv   bool
	HasSoul  bool
	// Distribution it was installed from, empty for one made here
	Distribution        string
	DistributionVersion string
	DistributionSource  string
	// It gets every skill that comes with icebath, and keeps pulling what another profile imports from other agents
	Bundled, SyncImports bool
	// Why no window can be on it, such as a folder made by hand under a name no profile can have; empty when one can
	Unusable string
	Meta
}

// What a profile is: where, what it runs and what tells about it; an error for one that is not there. A folder whose name breaks the rule
// of names is told of too, with why no window can be on it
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

// Manifests of the profiles' folders as their listing reads them, kept until a file changes; only read, never changed
var keptManifests kept[*Manifest]

// Most profiles whose details a listing reads at once
const describing = 8

// Every profile, the default one first, their details read side by side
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
