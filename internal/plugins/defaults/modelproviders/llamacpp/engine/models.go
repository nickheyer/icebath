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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/gguf"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Model describes a GGUF model in the local models directory.
type Model struct {
	ID string
	// Primary file path (first part for split models) and all expected part paths.
	Path  string
	Parts []string
	// Total size on disk across existing parts in bytes.
	Size  int64
	Facts gguf.Facts
	// Load problem description (missing part, invalid GGUF, size mismatch), or empty if valid.
	Problem string
	// Minimum engine build required if the active engine rejected this architecture.
	Needs string
	// Source Hugging Face repository and quantization label.
	Repo, Quant string
	// Paths to companion image projector and draft model files, if present.
	Projector, Draft string
}

// facts caches parsed GGUF header and memory profile for a model path.
type facts struct {
	versions string
	header   *gguf.Header
	profile  Profile
	err      error
}

// read returns the GGUF header and memory profile for path, using the cache while file versions remain settled.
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

// Models returns all models in ModelsDir, skipping secondary split parts and standalone projectors.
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
	parts := gguf.SplitPart()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.EqualFold(filepath.Ext(name), ".gguf") {
			continue
		}
		if m := parts.FindStringSubmatch(name); m != nil && m[1] != "00001" {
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
			model.Problem = fmt.Sprintf("%s of %d parts missing: %s.", count(len(missing)), len(model.Parts), strings.Join(missing, ", "))
		case err != nil:
			model.Problem = "Invalid model file: " + err.Error() + "."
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

// projectorPath and draftPath return companion asset paths under assets.
func projectorPath(assets, model string) string {
	return filepath.Join(assets, "mmproj-"+model+".gguf")
}
func draftPath(assets, model string) string { return filepath.Join(assets, "draft-"+model+".gguf") }

// count formats a part count at the start of a sentence.
func count(n int) string {
	if n == 1 {
		return "One"
	}
	return fmt.Sprint(n)
}

// sized checks whether downloaded files match their expected sizes on disk.
func sized(record Downloaded) string {
	for _, f := range record.Files {
		info, err := os.Stat(f.Path)
		if err == nil && info.Size() != f.Size {
			return fmt.Sprintf("%s is %s on disk (expected %s) and may be incomplete or corrupted.", filepath.Base(f.Path),
				Size(info.Size()), Size(f.Size))
		}
	}
	return ""
}

// Model returns the local model matching id.
func (e *Engine) Model(id string) (Model, bool) {
	models := e.Models()
	if i := slices.IndexFunc(models, func(m Model) bool { return m.ID == id }); i >= 0 {
		return models[i], true
	}
	return Model{}, false
}

// FolderSize returns total bytes used across ModelsDir, including companion assets.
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

// Downloaded records metadata and sampling defaults for a downloaded model.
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

// Fetched records the path, byte size, and SHA-256 digest of a downloaded file.
type Fetched struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// DownloadsPath returns the path to models.json.
func (e *Engine) DownloadsPath() string {
	return filepath.Join(e.Dir(), "models.json")
}

// Downloads returns download metadata keyed by model ID.
func (e *Engine) Downloads() map[string]Downloaded {
	out := map[string]Downloaded{}
	if data, err := os.ReadFile(e.DownloadsPath()); err == nil {
		_ = json.Unmarshal(data, &out)
	}
	return out
}

// keepDownload saves or removes a model's entry in models.json.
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
	if err := fsx.Write(e.DownloadsPath(), data, 0o644); err != nil {
		return err
	}
	e.shift()
	e.restock()
	return nil
}

// Delete unloads the model if loaded, removes its files, companion assets, context window override, and download record.
func (e *Engine) Delete(ctx context.Context, cfg *config.Config, id string) error {
	model, ok := e.Model(id)
	if !ok {
		return fmt.Errorf("Local model %s not found.", id)
	}
	if r, running := e.Running(); running {
		if listed, err := e.Listed(ctx, r); err == nil && (resident(status(listed, id)) || status(listed, id) == "loading") {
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
	// The files are gone, or some of them, whether or not the record could be written.
	e.shift()
	e.restock()
	if err := errors.Join(failed...); err != nil {
		return fmt.Errorf("Failed to delete some files for %s: %w", id, err)
	}
	if r, running := e.Running(); running {
		e.refit(ctx, r)
	}
	return nil
}
