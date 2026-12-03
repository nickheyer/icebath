package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/catalog"
	llamacppconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/gguf"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kinds of job
const (
	// Installs the engine this computer runs, down its ladder
	Install = "install"
	// Downloads a model
	Download = "download"
	// Makes a model the one of new sessions: the engine and the model brought first where they are missing, the server started and the model
	// loaded
	Use = "use"
	// Checks the files of a model against the sha256 they were downloaded with
	Check = "check"
	// Loads a model into the server, and starts the server
	Load  = "load"
	Serve = "serve"
)

// How a job stands
const (
	Running = "running"
	Paused  = "paused"
	Done    = "done"
	Failed  = "failed"
)

// Seconds of samples the speed of a download is measured over
const rateWindow = 8 * time.Second

// Bytes a disk keeps free beside a download
const diskMargin = int64(1) << 30

// One job of this process, as the screens show it
type Job struct {
	ID, Kind, Title string
	// Model it is for, on disk or of the catalog by its id; empty for an engine's install and a download of files of Hugging Face
	Model string
	// What it does now, and more of it
	Phase, Detail string
	// Bytes done and in all of the download under way, and their speed and the time left, 0 when not known
	Done, Total int64
	Rate        float64
	Left        time.Duration
	State       string
	// Why it failed, a sentence
	Error          string
	Started, Ended time.Time

	cancel  context.CancelFunc
	samples []sample
}

// One measure of a download: when, and the bytes done
type sample struct {
	at   time.Time
	done int64
}

// Whether a pause stops it, as a download keeps what it fetched
func (j Job) Pausable() bool {
	return j.State == Running && (j.Kind == Download || j.Kind == Use || j.Kind == Install)
}

// Starts a job in the background, its body told how far it goes through the step it is handed; the job as it starts
func (e *Engine) start(kind, title, model string, body func(ctx context.Context, step func(func(*Job))) error) Job {
	ctx, cancel := context.WithCancel(context.Background())
	j := &Job{ID: strs.Random(10), Kind: kind, Title: title, Model: model, State: Running, Started: time.Now(), cancel: cancel}
	e.mu.Lock()
	e.jobs = slices.DeleteFunc(e.jobs, func(old *Job) bool { return old.State != Running && time.Since(old.Ended) > time.Hour })
	e.jobs = append(e.jobs, j)
	view := *j
	e.mu.Unlock()
	step := func(change func(*Job)) {
		e.mu.Lock()
		change(j)
		e.mu.Unlock()
	}
	go func() {
		defer cancel()
		err := body(ctx, step)
		e.mu.Lock()
		defer e.mu.Unlock()
		j.Ended, j.Rate, j.Left = time.Now(), 0, 0
		switch {
		case err == nil:
			j.State = Done
		case (packages.IsDownload(err, packages.Paused) || errors.Is(err, context.Canceled)) && j.Pausable():
			j.State, j.Phase = Paused, "Paused"
			j.Detail = "What came down is kept, and starting it again goes on from there."
		case errors.Is(err, context.Canceled):
			j.State, j.Phase, j.Error = Failed, "Stopped", "It was stopped before it ended."
		default:
			j.State, j.Error = Failed, strs.Sentence(err.Error())
			log.Warn().Str("job", j.Title).Err(err).Msg("A job of the local models failed")
		}
	}()
	return view
}

// Every job of this process, oldest first
func (e *Engine) Jobs() []Job {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Job, len(e.jobs))
	for i, j := range e.jobs {
		out[i] = *j
		out[i].cancel, out[i].samples = nil, nil
	}
	return out
}

// Pauses a job that is running, false for one that is not
func (e *Engine) Pause(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, j := range e.jobs {
		if j.ID == id && j.State == Running && j.cancel != nil {
			j.cancel()
			return true
		}
	}
	return false
}

// Records the bytes a download has done, measuring its speed and the time it has left over the last seconds
func (j *Job) progress(done, total int64) {
	now := time.Now()
	j.Done, j.Total = done, total
	j.samples = append(j.samples, sample{at: now, done: done})
	for len(j.samples) > 1 && now.Sub(j.samples[0].at) > rateWindow {
		j.samples = j.samples[1:]
	}
	first := j.samples[0]
	elapsed := now.Sub(first.at).Seconds()
	if elapsed < 0.5 || done <= first.done {
		j.Rate, j.Left = 0, 0
		return
	}
	j.Rate = float64(done-first.done) / elapsed
	if total > done {
		j.Left = time.Duration(float64(total-done) / j.Rate * float64(time.Second))
	}
}

// Installs the engine this computer runs: each backend of the ladder in turn until one is installed and, for a backend of graphics, finds
// a device to run on; one that does not is kept as having failed here. The engine installed
func (e *Engine) installEngine(ctx context.Context, cfg *config.Config, step func(func(*Job))) (Pick, error) {
	var reasons []string
	for _, s := range e.Ladder() {
		if s.Out {
			continue
		}
		b := s.Backend
		step(func(j *Job) { j.Phase, j.Detail, j.Done, j.Total = "Installing the "+b.Title+" engine", s.Why, 0, 0 })
		_, err := e.packages.Ensure(ctx, cfg, b.Package, packages.Ensuring{Explicit: true,
			Step: func(_, stage string, done, total int64, label string) {
				step(func(j *Job) {
					switch stage {
					case "download":
						j.Phase = "Downloading the " + b.Title + " engine"
						j.progress(done, total)
					case "unpack":
						j.Phase, j.Rate, j.Left = "Unpacking the "+b.Title+" engine", 0, 0
					case "verify":
						j.Phase, j.Rate, j.Left = "Checking the "+b.Title+" engine", 0, 0
					}
					if label != "" {
						j.Detail = "File " + label
					}
				})
			}})
		if err != nil {
			if ctx.Err() != nil || packages.IsDownload(err, packages.Paused) {
				return Pick{}, err
			}
			reasons = append(reasons, b.Title+": "+strs.Sentence(err.Error()))
			e.noteFailure(b.Name, e.pinned(b), err.Error())
			continue
		}
		pick, ok := e.installed(b)
		if !ok {
			continue
		}
		if b.GPU {
			step(func(j *Job) { j.Phase, j.Detail = "Looking for graphics the "+b.Title+" engine runs on", "" })
			devices, err := Devices(pick.Binary)
			if len(devices) == 0 {
				reason := "It found no graphics device to run on"
				if err != nil {
					reason += ": " + err.Error()
				}
				e.noteFailure(b.Name, pick.Version, reason)
				reasons = append(reasons, b.Title+": "+strs.Sentence(reason))
				continue
			}
		}
		e.noteFailure(b.Name, "", "")
		return pick, nil
	}
	if len(reasons) == 0 {
		return Pick{}, errors.New("No engine of llama.cpp is built for this computer.")
	}
	return Pick{}, fmt.Errorf("No engine of llama.cpp runs on this computer. %s", strings.Join(reasons, " "))
}

// Starts the install of the engine this computer runs; a server running on another engine starts again on the new one
func (e *Engine) Install(cfg *config.Config) Job {
	return e.start(Install, "The engine of local models", "", func(ctx context.Context, step func(func(*Job))) error {
		pick, err := e.installEngine(ctx, cfg, step)
		if err != nil {
			return err
		}
		if r, ok := e.Running(); ok && (r.Backend != pick.Backend.Name || r.Version != pick.Version) {
			step(func(j *Job) { j.Phase, j.Detail = "Starting the server again on the "+pick.Backend.Title+" engine", "" })
			e.Stop(cfg)
			if _, err := e.Start(ctx, cfg, nil); err != nil {
				return err
			}
		}
		step(func(j *Job) {
			j.Phase, j.Detail = "Installed", fmt.Sprintf("The %s engine of llama.cpp, build %s, runs the local models.", pick.Backend.Title, pick.Version)
		})
		return nil
	})
}

// Installs the engine this computer runs, down its ladder, waiting for it rather than starting a job; what it did, a sentence
func (e *Engine) InstallNow(ctx context.Context, cfg *config.Config) (string, error) {
	pick, err := e.installEngine(ctx, cfg, func(func(*Job)) {})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Installed the %s engine of llama.cpp, build %s.", pick.Backend.Title, pick.Version), nil
}

// What a download brings: a model of the catalog by its id, or files of a build of a Hugging Face repository
type Wanted struct {
	Entry string
	Repo  string
	Paths []string
}

// One file a download fetches: from where, to where, and the size and sha256 it must have; a draft that only speeds a model up is optional
type row struct {
	url, dest, sha256 string
	size              int64
	optional          bool
}

// Files a download fetches and the model it brings, each with the sha256 Hugging Face keeps of it and the size the catalog gives it
func (e *Engine) rows(ctx context.Context, cfg *config.Config, wanted Wanted) ([]row, Downloaded, string, error) {
	if wanted.Entry != "" {
		entry, ok := e.Catalog().Entry(wanted.Entry)
		if !ok {
			return nil, Downloaded{}, "", fmt.Errorf("The catalog of local models has no model %s.", wanted.Entry)
		}
		if build := e.build(); build > 0 && !runs(build, entry.MinEngine) {
			return nil, Downloaded{}, "", fmt.Errorf("%s needs llama.cpp %s or newer. Update the engine in /programs first.", entry.Name,
				entry.MinEngine)
		}
		variant, _, fits := choose(entry, e.Budget(true))
		if !fits {
			return nil, Downloaded{}, "", fmt.Errorf("%s needs more memory than this computer has.", entry.Name)
		}
		var rows []row
		record := Downloaded{Entry: entry.ID, Quant: variant.Quant, Repo: entry.Repo, At: time.Now()}
		add := func(f catalog.File, dir string, optional bool) error {
			files, err := e.tree(ctx, cfg, entry.RepoOf(f), f.At())
			if err != nil {
				return err
			}
			found, ok := files[f.Path]
			switch {
			case !ok:
				return fmt.Errorf("Hugging Face has no file %s in %s, which the catalog names. The catalog may be out of date.", f.Path,
					entry.RepoOf(f))
			case found.Size != f.Size:
				return fmt.Errorf("Hugging Face holds %s of %s, and the catalog gives it %s. The catalog may be out of date.", Size(found.Size),
					f.Path, Size(f.Size))
			}
			r := row{url: resolve(entry.RepoOf(f), f.At(), f.Path), dest: filepath.Join(dir, f.Name()), sha256: found.SHA256, size: f.Size,
				optional: optional}
			rows = append(rows, r)
			record.Files = append(record.Files, Fetched{Path: r.dest, Size: r.size, SHA256: r.sha256})
			return nil
		}
		for _, f := range variant.Files {
			if err := add(f, e.ModelsDir(), false); err != nil {
				return nil, Downloaded{}, "", err
			}
		}
		for _, f := range []*catalog.File{entry.Projector, entry.MTPHead} {
			if f != nil {
				if err := add(*f, e.AssetsDir(), false); err != nil {
					return nil, Downloaded{}, "", err
				}
			}
		}
		if entry.Draft != nil {
			if err := add(*entry.Draft, e.AssetsDir(), true); err != nil {
				log.Warn().Err(err).Str("model", entry.ID).Msg("The draft of a local model is left out of its download")
			}
		}
		return rows, record, variant.Model(), nil
	}
	if wanted.Repo == "" || len(wanted.Paths) == 0 {
		return nil, Downloaded{}, "", errors.New("Name a model of the catalog, or a repository of Hugging Face with the files of one of its builds.")
	}
	files, err := e.tree(ctx, cfg, wanted.Repo, "main")
	if err != nil {
		return nil, Downloaded{}, "", err
	}
	paths := slices.Sorted(slices.Values(wanted.Paths))
	model := gguf.ModelOf(paths[0])
	record := Downloaded{Repo: wanted.Repo, Quant: quantOf(paths[0]), At: time.Now()}
	var rows []row
	for _, p := range paths {
		found, ok := files[p]
		if !ok || !strings.EqualFold(path.Ext(p), ".gguf") {
			return nil, Downloaded{}, "", fmt.Errorf("%s has no model file %s.", wanted.Repo, p)
		}
		r := row{url: resolve(wanted.Repo, "main", p), dest: filepath.Join(e.ModelsDir(), path.Base(p)), sha256: found.SHA256, size: found.Size}
		rows = append(rows, r)
		record.Files = append(record.Files, Fetched{Path: r.dest, Size: r.size, SHA256: r.sha256})
	}
	if projector := projectorOf(files); projector != "" {
		found := files[projector]
		r := row{url: resolve(wanted.Repo, "main", projector), dest: filepath.Join(e.AssetsDir(), "mmproj-"+model+".gguf"), sha256: found.SHA256,
			size: found.Size}
		rows = append(rows, r)
		record.Files = append(record.Files, Fetched{Path: r.dest, Size: r.size, SHA256: r.sha256})
	}
	return rows, record, model, nil
}

// Whether the file at the destination already is the one the row brings, by its size
func there(r row) bool {
	info, err := os.Stat(r.dest)
	return err == nil && info.Mode().IsRegular() && info.Size() == r.size
}

// Refusal of a download the disk of the folder can't hold beside the margin it keeps, nil when it holds it
func roomFor(dir string, need int64) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("The folder of the local models, %s, can't be made: %w", dir, err)
	}
	free, _, ok := fsx.Disk(dir)
	if !ok || free >= need+diskMargin {
		return nil
	}
	return fmt.Errorf("The disk of %s has %s free, and the download needs %s with room to spare. Free some space, or set Models folder in "+
		"/local to a folder on a larger disk.", dir, Size(free), Size(need))
}

// Fetches the files of the download, resumably and checked against their sha256, through the package manager's partials in the environment
// of the profile; the optional ones after the others, their failure costing the model nothing
func (e *Engine) fetch(ctx context.Context, cfg *config.Config, rows []row, step func(func(*Job))) error {
	var needed, optional []packages.Source
	var need int64
	headers := hubHeaders(cfg)
	for _, r := range rows {
		if there(r) {
			continue
		}
		source := packages.Source{URL: r.url, Dest: r.dest, SHA256: r.sha256, Headers: headers}
		if r.optional {
			optional = append(optional, source)
		} else {
			needed = append(needed, source)
		}
		need += r.size
	}
	if err := roomFor(e.ModelsDir(), need); err != nil {
		return err
	}
	if err := os.MkdirAll(e.AssetsDir(), 0o755); err != nil {
		return err
	}
	progress := func(done, total int64, _ []packages.Coverage) error {
		step(func(j *Job) { j.progress(done, total) })
		return nil
	}
	if len(needed) > 0 {
		if _, err := e.packages.Download(cfg.Getenv, needed).Run(ctx, progress); err != nil {
			return err
		}
	}
	if len(optional) > 0 {
		step(func(j *Job) { j.Phase, j.Done, j.Total = "Downloading the draft model that speeds it up", 0, 0 })
		if _, err := e.packages.Download(cfg.Getenv, optional).Run(ctx, progress); err != nil {
			if ctx.Err() != nil {
				return err
			}
			log.Warn().Err(err).Msg("The draft of a local model did not download, and the model runs without it")
		}
	}
	return nil
}

// Brings a model onto the computer: its files and companions downloaded and checked, the record of the download kept, and a running server
// told of it. The model id
func (e *Engine) download(ctx context.Context, cfg *config.Config, wanted Wanted, step func(func(*Job))) (string, error) {
	step(func(j *Job) { j.Phase = "Looking up the files" })
	rows, record, model, err := e.rows(ctx, cfg, wanted)
	if err != nil {
		return "", err
	}
	step(func(j *Job) { j.Phase = "Downloading " + model })
	if err := e.fetch(ctx, cfg, rows, step); err != nil {
		return "", err
	}
	if err := e.keepDownload(model, &record); err != nil {
		log.Warn().Err(err).Msg("What a download of a local model brought could not be recorded")
	}
	if r, ok := e.Running(); ok {
		step(func(j *Job) { j.Phase, j.Rate, j.Left = "Telling the server of it", 0, 0 })
		e.refit(ctx, r)
		if err := e.reload(ctx, r); err != nil {
			log.Warn().Err(err).Str("model", model).Msg("The local model server was not told of a model downloaded, and reads it as it loads")
		}
	}
	return model, nil
}

// Starts a download of a model
func (e *Engine) Download(cfg *config.Config, wanted Wanted) Job {
	title := wanted.Entry
	if entry, ok := e.Catalog().Entry(wanted.Entry); ok {
		title = entry.Name
	} else if wanted.Repo != "" {
		title = wanted.Repo
	}
	return e.start(Download, title, wanted.Entry, func(ctx context.Context, step func(func(*Job))) error {
		model, err := e.download(ctx, cfg, wanted, step)
		if err == nil {
			step(func(j *Job) {
				j.Phase, j.Detail = "Downloaded", model+" is on this computer. Use it in /local to make it the model of new sessions."
			})
		}
		return err
	})
}

// Makes a model the one of new sessions of the profile: the engine installed and the model downloaded where they are missing, the server let
// start by itself, a provider of the local models added to the profile where it has none, the model set for new sessions, the server started
// and the model loaded. The model is one on disk by its id, or one of the catalog by its id
func (e *Engine) Use(cfg *config.Config, model string) Job {
	title := model
	if entry, ok := e.Catalog().Entry(model); ok {
		title = entry.Name
	}
	return e.start(Use, title, model, func(ctx context.Context, step func(func(*Job))) error {
		if _, ok := e.Pick(); !ok {
			if _, err := e.installEngine(ctx, cfg, step); err != nil {
				return err
			}
		}
		id := model
		if _, ok := e.Model(model); !ok {
			if _, known := e.Catalog().Entry(model); !known {
				return fmt.Errorf("There is no local model %s on this computer or in the catalog.", model)
			}
			downloaded, err := e.download(ctx, cfg, Wanted{Entry: model}, step)
			if err != nil {
				return err
			}
			id = downloaded
		}
		step(func(j *Job) { j.Phase, j.Model, j.Rate, j.Left = "Making it the model of new sessions", id, 0, 0 })
		said, err := e.Choose(cfg, id)
		if err != nil {
			return err
		}
		step(func(j *Job) { j.Phase = "Starting the local model server" })
		r, err := e.Start(ctx, cfg, func(line string) { step(func(j *Job) { j.Detail = line }) })
		if err != nil {
			return err
		}
		if err := e.Load(ctx, r, id, func(p Progress) {
			step(func(j *Job) { j.Phase, j.Detail = p.Line(id), "" })
		}); err != nil {
			return err
		}
		step(func(j *Job) { j.Phase, j.Detail = "Ready", said })
		return nil
	})
}

// The provider of the profile that reaches icebath's own server, as opposed to a llama.cpp server a person runs; false when it has none
func (e *Engine) Own(cfg *config.Config) (provider.Instance, bool) {
	for _, instance := range e.providers.Instances(cfg) {
		if instance.Spec.Name == llamacppconfig.Name && (instance.Spec.BaseURL == "" || e.Managed(instance.Spec.BaseURL)) {
			return instance, true
		}
	}
	return provider.Instance{}, false
}

// Makes a model on disk the one of new sessions of the profile: the server let start by itself, a provider of the local models added where
// the profile has none, and the provider and model of new sessions set to it. What it did, a sentence
func (e *Engine) Choose(cfg *config.Config, model string) (string, error) {
	if _, ok := e.Model(model); !ok {
		return "", fmt.Errorf("There is no local model %s on this computer. Download it in /local.", model)
	}
	if err := cfg.Set(llamacppconfig.Enabled, true); err != nil {
		return "", err
	}
	instance, ok := e.Own(cfg)
	if !ok {
		var err error
		if instance, err = e.providers.Add(cfg, llamacppconfig.Name, "", "", ""); err != nil {
			return "", err
		}
	}
	providerKey, modelKey, owned := e.providers.Primary()
	if !owned {
		return fmt.Sprintf("%s is ready on %s, whose models every session can pick.", model, instance.Label()), nil
	}
	if err := cfg.Set(providerKey, instance.ID); err != nil {
		return "", err
	}
	if err := cfg.Set(modelKey, model); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s is the model of new sessions, run on this computer.", model), nil
}

// Starts a check of the files of a model against the sha256 they were downloaded with
func (e *Engine) Check(model string) Job {
	return e.start(Check, model, model, func(ctx context.Context, step func(func(*Job))) error {
		record, ok := e.Downloads()[model]
		if !ok {
			return fmt.Errorf("%s was not downloaded by icebath, so there is no sha256 to check it against.", model)
		}
		var total int64
		for _, f := range record.Files {
			total += f.Size
		}
		var done int64
		for _, f := range record.Files {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			step(func(j *Job) { j.Phase = "Checking " + filepath.Base(f.Path) })
			digest, err := fsx.Digest(f.Path)
			if err != nil {
				return fmt.Errorf("%s can't be read: %w", f.Path, err)
			}
			if f.SHA256 != "" && digest != f.SHA256 {
				return fmt.Errorf("%s is not the file that was downloaded: its bytes changed. Delete the model and download it again in /local.",
					filepath.Base(f.Path))
			}
			done += f.Size
			step(func(j *Job) { j.progress(done, total) })
		}
		step(func(j *Job) { j.Phase, j.Detail = "Whole", "Every file of "+model+" is the one that was downloaded." })
		return nil
	})
}

// Starts a load of a model on disk into the server, the server started first where it is not running
func (e *Engine) Warm(cfg *config.Config, model string) Job {
	return e.start(Load, model, model, func(ctx context.Context, step func(func(*Job))) error {
		if _, ok := e.Model(model); !ok {
			return fmt.Errorf("There is no local model %s on this computer. Download it in /local.", model)
		}
		step(func(j *Job) { j.Phase = "Starting the local model server" })
		r, err := e.Start(ctx, cfg, func(line string) { step(func(j *Job) { j.Detail = line }) })
		if err != nil {
			return err
		}
		if err := e.Load(ctx, r, model, func(p Progress) {
			step(func(j *Job) { j.Phase, j.Detail, j.Done, j.Total = p.Line(model), "", int64(p.Percent), 100 })
		}); err != nil {
			return err
		}
		e.touch(model)
		step(func(j *Job) { j.Phase, j.Detail = "Loaded", model+" is in memory and answers at once." })
		return nil
	})
}

// Starts the server of the settings folder where it is not running
func (e *Engine) Serve(cfg *config.Config) Job {
	return e.start(Serve, "Local model server", "", func(ctx context.Context, step func(func(*Job))) error {
		step(func(j *Job) { j.Phase = "Starting the local model server" })
		r, err := e.Start(ctx, cfg, func(line string) { step(func(j *Job) { j.Detail = line }) })
		if err != nil {
			return err
		}
		step(func(j *Job) {
			j.Phase, j.Detail = "Running", fmt.Sprintf("The server runs on port %d with the %s engine, build %s.", r.Port, r.Backend, r.Version)
		})
		return nil
	})
}
