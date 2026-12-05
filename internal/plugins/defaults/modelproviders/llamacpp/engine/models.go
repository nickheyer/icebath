package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/gguf"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// One model of the folder the server serves
type Model struct {
	ID string
	// Its file, the first part of a split, and every part it needs, those missing too
	Path  string
	Parts []string
	// Bytes of its parts on disk
	Size  int64
	Facts gguf.Facts
	// Why it can't be loaded, a sentence: a part missing, a header that does not read, a file not the size it was downloaded at. Empty when
	// it can
	Problem string
	// Needs is the engine build its architecture needs, newer than the build that refused it. It is empty when the build in use runs it.
	Needs string
	// Repo is the Hugging Face repository it was downloaded from, and Quant its quantization. Repo is empty for a model icebath did not
	// download.
	Repo, Quant string
	// Projector and Draft are the projector of images and the draft model kept beside it. Each is empty when there is none.
	Projector, Draft string
}

// Facts of a model file as last read, kept while the versions of the file and its parts stay what they were just before (fsx.Settled)
type facts struct {
	versions string
	header   *gguf.Header
	profile  Profile
	err      error
}

// Header and profile of a model file, read again only once it or one of its parts changed, and on each read while one changed a moment
// ago, as a change right after it may keep its version
func (e *Engine) read(path string) (*gguf.Header, Profile, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, Profile{}, err
	}
	version, settled := fsx.Settled(path)
	versions := version
	for _, part := range gguf.Wanted(path) {
		partVersion, partSettled := fsx.Settled(part)
		versions, settled = versions+"\x00"+partVersion, settled && partSettled
	}
	e.mu.Lock()
	held, ok := e.facts[path]
	e.mu.Unlock()
	if ok && settled && held.versions == versions {
		return held.header, withArch(held.profile, e.Architectures()), held.err
	}
	header, err := gguf.Read(path)
	var profile Profile
	if err == nil {
		profile = ProfileOf(header)
	}
	e.mu.Lock()
	if settled {
		e.facts[path] = facts{versions: versions, header: header, profile: profile, err: err}
	} else {
		delete(e.facts, path)
	}
	e.mu.Unlock()
	return header, withArch(profile, e.Architectures()), err
}

// Every model of the folder in the order of its files: each split once by its first part, companions and what is no model left out
func (e *Engine) Models() []Model {
	dir := e.ModelsDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	downloads := e.Downloads()
	archs := e.Architectures()
	build := 0
	for _, a := range archs {
		if a.Refused > 0 {
			build = e.build()
			break
		}
	}
	var out []Model
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.EqualFold(filepath.Ext(name), ".gguf") {
			continue
		}
		if m := gguf.SplitPart.FindStringSubmatch(name); m != nil && m[1] != "00001" {
			continue
		}
		path := filepath.Join(dir, name)
		model := Model{ID: gguf.ModelOf(path), Path: path, Parts: gguf.Wanted(path)}
		var missing []string
		for _, part := range model.Parts {
			info, err := os.Stat(part)
			if err != nil {
				missing = append(missing, filepath.Base(part))
				continue
			}
			model.Size += info.Size()
		}
		header, _, err := e.read(path)
		switch {
		case len(missing) > 0:
			model.Problem = fmt.Sprintf("%s of its %d parts are missing: %s.", count(len(missing)), len(model.Parts), strings.Join(missing, ", "))
		case err != nil:
			model.Problem = "Its file is not a valid model: " + err.Error() + "."
		case header.Projector():
			continue
		default:
			model.Facts = header.Facts()
			model.Needs = archs[model.Facts.Architecture].Needs(build)
		}
		record, downloaded := downloads[model.ID]
		if downloaded {
			model.Repo, model.Quant = record.Repo, record.Quant
			if model.Problem == "" {
				model.Problem = sized(record)
			}
		}
		if model.Quant == "" {
			model.Quant = model.Facts.Quant
		}
		for _, companion := range []struct {
			kept, own string
			into      *string
		}{{record.Projector, projectorPath(e.AssetsDir(), model.ID), &model.Projector}, {record.Draft, draftPath(e.AssetsDir(), model.ID),
			&model.Draft}} {
			for _, candidate := range []string{companion.kept, companion.own} {
				if candidate != "" && fsx.IsFile(candidate) && *companion.into == "" {
					*companion.into = candidate
				}
			}
		}
		model.Facts.Projector = model.Projector != ""
		out = append(out, model)
	}
	return out
}

// projectorPath and draftPath return where the projector of images and the draft model of a model are kept.
func projectorPath(assets, model string) string {
	return filepath.Join(assets, "mmproj-"+model+".gguf")
}
func draftPath(assets, model string) string { return filepath.Join(assets, "draft-"+model+".gguf") }

// Words of a count of parts that starts a sentence
func count(n int) string {
	if n == 1 {
		return "One"
	}
	return fmt.Sprint(n)
}

// sized returns why a downloaded model's files in the folder are not the sizes they were downloaded at. It is empty when they are.
func sized(record Downloaded) string {
	for _, f := range record.Files {
		info, err := os.Stat(f.Path)
		if err == nil && info.Size() != f.Size {
			return fmt.Sprintf("%s has %s where it was downloaded at %s, so it is damaged or cut short.", filepath.Base(f.Path),
				Size(info.Size()), Size(f.Size))
		}
	}
	return ""
}

// The model of the folder with the id, false for one it does not hold
func (e *Engine) Model(id string) (Model, bool) {
	models := e.Models()
	if i := slices.IndexFunc(models, func(m Model) bool { return m.ID == id }); i >= 0 {
		return models[i], true
	}
	return Model{}, false
}

// Bytes the folder of the models holds, companions included
func (e *Engine) FolderSize() int64 {
	var total int64
	filepath.WalkDir(e.ModelsDir(), func(path string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

// Downloaded is what a download saved of the files it brought, which a check of a model reads and a backup saves as the record of what
// was chosen: the repository, quantization and revision, the files, the projector and draft model kept beside the model, and the sampling
// defaults the hub states for the model.
type Downloaded struct {
	Repo      string         `json:"repo"`
	Quant     string         `json:"quant,omitempty"`
	Revision  string         `json:"revision,omitempty"`
	Files     []Fetched      `json:"files"`
	Projector string         `json:"projector,omitempty"`
	Draft     string         `json:"draft,omitempty"`
	DraftRepo string         `json:"draft_repo,omitempty"`
	Sampling  []gguf.Setting `json:"sampling,omitempty"`
	At        time.Time      `json:"at"`
}

// One file a download brought: where it is kept, and the size and sha256 Hugging Face gave it
type Fetched struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// File of the record of the downloads, by model id
func (e *Engine) DownloadsPath() string {
	return filepath.Join(e.Dir(), "models.json")
}

// Record of the downloads, by model id
func (e *Engine) Downloads() map[string]Downloaded {
	out := map[string]Downloaded{}
	if data, err := os.ReadFile(e.DownloadsPath()); err == nil {
		_ = json.Unmarshal(data, &out)
	}
	return out
}

// Keeps what a download of the model brought, or forgets the model with nothing
func (e *Engine) keepDownload(model string, d *Downloaded) error {
	unlock, err := fsx.Lock(context.Background(), e.DownloadsPath()+".lock", 5*time.Second)
	if err != nil {
		return err
	}
	defer unlock()
	all := e.Downloads()
	if d == nil {
		delete(all, model)
	} else {
		all[model] = *d
	}
	data, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(e.DownloadsPath(), data, 0o644)
}

// Delete removes a model from the folder: it unloads the model first when the server has it loaded, then removes every part, its
// projector of images and its draft model, the context window it grew to and its download record.
func (e *Engine) Delete(ctx context.Context, cfg *config.Config, id string) error {
	model, ok := e.Model(id)
	if !ok {
		return fmt.Errorf("There is no local model %s on this computer.", id)
	}
	if r, running := e.Running(); running {
		if listed, err := e.Listed(ctx, r); err == nil && (resident[status(listed, id)] || status(listed, id) == "loading") {
			if err := e.Unload(ctx, r, id); err != nil {
				return err
			}
		}
	}
	var failed []error
	for _, part := range model.Parts {
		if err := fsx.Retry(func() error { return os.Remove(part) }); err != nil && !errors.Is(err, os.ErrNotExist) {
			failed = append(failed, err)
		}
	}
	for _, companion := range []string{model.Projector, model.Draft, projectorPath(e.AssetsDir(), id), draftPath(e.AssetsDir(), id)} {
		if companion != "" && fsx.Within(companion, e.AssetsDir()) {
			_ = os.Remove(companion)
		}
	}
	e.setWindow(id, 0)
	failed = append(failed, e.keepDownload(id, nil))
	if err := errors.Join(failed...); err != nil {
		return fmt.Errorf("Some %s files could not be removed: %w", id, err)
	}
	if r, running := e.Running(); running {
		e.refit(ctx, r)
	}
	return nil
}
