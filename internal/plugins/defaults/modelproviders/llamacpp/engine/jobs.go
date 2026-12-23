package engine

import (
	"cmp"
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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	llamacppconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Job kinds.
const (
	// Install downloads and verifies the best supported llama.cpp engine.
	Install = "install"
	// Download fetches a model and its auxiliary files.
	Download = "download"
	// Use ensures the engine and model are installed, selects the model, starts the server, and loads it.
	Use = "use"
	// Check verifies local model files against recorded SHA-256 digests.
	Check = "check"
	// Load and Serve load a model or start the managed server.
	Load  = "load"
	Serve = "serve"
)

// Job states.
const (
	Running = "running"
	Paused  = "paused"
	Done    = "done"
	Failed  = "failed"
)

// rateWindow is the sliding window for download speed estimation.
const rateWindow = 8 * time.Second

// diskMargin is the minimum free disk space required beyond a download's size.
const diskMargin = int64(1) << 30

// Job tracks a background llama.cpp operation.
type Job struct {
	ID, Kind, Title string
	// Target model ID or Hugging Face repository. Empty for engine installation.
	Model string
	// Current stage label and secondary detail.
	Phase, Detail string
	// Progress bytes, transfer rate in bytes/sec, and estimated remaining time.
	Done, Total int64
	Rate        float64
	Left        time.Duration
	State       string
	// Failure message, if failed.
	Error          string
	Started, Ended time.Time

	cancel  context.CancelFunc
	samples []sample
	// Repository and files a download job fetches, which Resume fetches again.
	wanted Wanted
	// runs counts the runs of the job, so a step left over from a run that ended changes nothing.
	runs int
}

// sample records a byte count at a point in time for rate calculation.
type sample struct {
	at   time.Time
	done int64
}

// ErrGone says this process holds no job with the ID asked for. Jobs live in the server's memory, so a restart forgets them.
var ErrGone = errors.New("The job is gone because the server restarted. Start it again.")

// Pausable reports whether the running job supports pausing.
func (j Job) Pausable() bool {
	return j.State == Running && (j.Kind == Download || j.Kind == Use || j.Kind == Install)
}

// Resumable reports whether Resume starts the job again: it paused, or it failed or stopped and holds what it needs to run again.
func (j Job) Resumable() bool {
	switch {
	case j.State != Paused && j.State != Failed:
		return false
	case j.Kind == Download:
		return j.wanted.Repo != ""
	case j.Kind == Use || j.Kind == Check || j.Kind == Load:
		return j.Model != ""
	}
	return j.Kind == Install || j.Kind == Serve
}

// work is what a job does. It reports each change of the job through step, which applies it under the engine lock.
type work func(ctx context.Context, step func(func(*Job))) error

// start adds j to the jobs of this process and runs body for it in the background, returning how j looks once it runs.
func (e *Engine) start(j *Job, body work) Job {
	j.ID, j.Started = strs.Random(10), time.Now()
	e.mu.Lock()
	defer e.mu.Unlock()
	// A job that ended more than an hour ago goes, apart from a paused one, which waits for Resume as long as the server runs.
	e.jobs = slices.DeleteFunc(e.jobs, func(old *Job) bool {
		return old.State != Running && old.State != Paused && time.Since(old.Ended) > time.Hour
	})
	e.jobs = append(e.jobs, j)
	return e.run(j, body)
}

// run sets j running and runs body for it in the background, returning how j looks once it runs. The caller holds e.mu.
func (e *Engine) run(j *Job, body work) Job {
	ctx, cancel := context.WithCancel(context.Background())
	j.runs++
	at := j.runs
	j.State, j.Phase, j.Detail, j.Error, j.Ended, j.cancel = Running, "", "", "", time.Time{}, cancel
	j.Done, j.Total, j.Rate, j.Left, j.samples = 0, 0, 0, 0, nil
	e.notify()
	step := func(change func(*Job)) {
		e.mu.Lock()
		defer e.mu.Unlock()
		// A paused job keeps the phase Pause gave it, and a run that ended keeps how it ended.
		if j.runs != at || j.State != Running || ctx.Err() != nil {
			return
		}
		change(j)
		e.notify()
	}
	go func() {
		defer cancel()
		err := body(ctx, step)
		e.mu.Lock()
		defer e.mu.Unlock()
		// Pause cancels the context, which some steps report as an error of their own words, so the cancelled context decides.
		stopped := ctx.Err() != nil || errors.Is(err, context.Canceled)
		j.Ended, j.Rate, j.Left, j.cancel = time.Now(), 0, 0, nil
		switch {
		case err == nil:
			j.State = Done
		case (packages.IsDownload(err, packages.Paused) || stopped) && j.Pausable():
			j.State, j.Phase = Paused, "Paused"
			j.Detail = "Partial download saved. Resume the job to continue it."
		case stopped:
			j.State, j.Phase, j.Error = Failed, "Stopped", "Stopped before completion."
		default:
			j.State, j.Error = Failed, strs.Sentence(err.Error())
			log.Warn().Str("job", j.Title).Err(err).Msg("Local models job failed")
		}
		e.notify()
		// A job that ended may have added a model or an engine, or made a model the default.
		wake(&e.shifted)
		wake(&e.restocked)
	}()
	return view(j)
}

// view returns a copy of j that shares nothing a running job changes.
func view(j *Job) Job {
	out := *j
	out.cancel, out.samples = nil, nil
	return out
}

// Jobs returns snapshots of active and recent jobs, oldest first.
func (e *Engine) Jobs() []Job {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Job, len(e.jobs))
	for i, j := range e.jobs {
		out[i] = view(j)
	}
	return out
}

// Job returns a snapshot of the job with id, or false when this process holds no such job.
func (e *Engine) Job(id string) (Job, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, j := range e.jobs {
		if j.ID == id {
			return view(j), true
		}
	}
	return Job{}, false
}

// Pause stops a running job by ID. A download, use or install job keeps its partial downloads and pauses, and any other job stops.
func (e *Engine) Pause(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, j := range e.jobs {
		if j.ID == id && j.State == Running && j.cancel != nil {
			j.Phase, j.Rate, j.Left = "Stopping", 0, 0
			if j.Pausable() {
				j.Phase = "Pausing"
			}
			j.cancel()
			e.notify()
			return true
		}
	}
	return false
}

// Resume starts a paused or failed job again under the same ID, with cfg: a download fetches the build it was given, a use job prepares
// its model, and an install, check, load or serve job does its work again. A job this process does not hold returns ErrGone.
func (e *Engine) Resume(cfg *config.Config, id string) (Job, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	i := slices.IndexFunc(e.jobs, func(j *Job) bool { return j.ID == id })
	if i < 0 {
		return Job{}, ErrGone
	}
	j := e.jobs[i]
	switch {
	case j.State == Running:
		return Job{}, fmt.Errorf("Job %s is still running, so there is nothing to resume.", id)
	case j.State == Done:
		return Job{}, fmt.Errorf("Job %s is done, so there is nothing to resume.", id)
	case !j.Resumable():
		return Job{}, fmt.Errorf("Job %s cannot be resumed. Start it again.", id)
	}
	return e.run(j, e.again(cfg, j)), nil
}

// again returns what j does when it runs again.
func (e *Engine) again(cfg *config.Config, j *Job) work {
	switch j.Kind {
	case Install:
		return e.installing(cfg)
	case Download:
		return e.downloading(cfg, j.wanted)
	case Use:
		return e.using(cfg, j.Model)
	case Check:
		return e.checking(j.Model)
	case Load:
		return e.warming(cfg, j.Model)
	}
	return e.serve(cfg)
}

// progress updates transferred bytes, rate, and estimated time remaining.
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

// installEngine tries each non-excluded backend on the hardware ladder until one installs and detects compute devices.
func (e *Engine) installEngine(ctx context.Context, cfg *config.Config, step func(func(*Job))) (Pick, error) {
	var reasons []string
	for _, s := range e.Ladder() {
		if s.Out {
			continue
		}
		b := s.Backend
		step(func(j *Job) { j.Phase, j.Detail, j.Done, j.Total = "Installing "+b.Title+" engine", s.Why, 0, 0 })
		_, err := e.packages.Ensure(ctx, cfg, b.Package, packages.Ensuring{Explicit: true,
			Step: func(_, stage string, done, total int64, label string) {
				step(func(j *Job) {
					switch stage {
					case "download":
						j.Phase = "Downloading " + b.Title + " engine"
						j.progress(done, total)
					case "unpack":
						j.Phase, j.Rate, j.Left = "Unpacking "+b.Title+" engine", 0, 0
					case "verify":
						j.Phase, j.Rate, j.Left = "Verifying "+b.Title+" engine", 0, 0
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
			step(func(j *Job) { j.Phase, j.Detail = "Probing GPUs for "+b.Title+" engine", "" })
			devices, err := Devices(pick.Binary)
			if len(devices) == 0 {
				reason := "No compatible GPU device found"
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
		return Pick{}, errors.New("No llama.cpp engine build is available for this platform.")
	}
	return Pick{}, fmt.Errorf("No llama.cpp engine could run on this system. %s", strings.Join(reasons, " "))
}

// Install installs the best supported engine and restarts the server if the active backend changed.
func (e *Engine) Install(cfg *config.Config) Job {
	return e.start(&Job{Kind: Install, Title: "Local models engine"}, e.installing(cfg))
}

// installing is the work of an install job.
func (e *Engine) installing(cfg *config.Config) work {
	return func(ctx context.Context, step func(func(*Job))) error {
		pick, err := e.installEngine(ctx, cfg, step)
		if err != nil {
			return err
		}
		if r, ok := e.Running(); ok && (r.Backend != pick.Backend.Name || r.Version != pick.Version) {
			step(func(j *Job) { j.Phase, j.Detail = "Restarting server on "+pick.Backend.Title+" engine", "" })
			e.Stop(cfg)
			if _, err := e.Start(ctx, cfg, nil); err != nil {
				return err
			}
		}
		step(func(j *Job) {
			j.Phase, j.Detail = "Installed", fmt.Sprintf("Installed llama.cpp %s engine (build %s).", pick.Backend.Title, pick.Version)
		})
		return nil
	}
}

// InstallNow installs the best supported engine synchronously and returns a status summary.
func (e *Engine) InstallNow(ctx context.Context, cfg *config.Config) (string, error) {
	pick, err := e.installEngine(ctx, cfg, func(func(*Job)) {})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Installed llama.cpp %s engine (build %s).", pick.Backend.Title, pick.Version), nil
}

// Wanted specifies a Hugging Face repository and optional file paths to download.
type Wanted struct {
	Repo  string
	Paths []string
}

// row describes a single file download entry.
type row struct {
	url, dest, sha256 string
	size              int64
	optional          bool
}

// rowOf constructs a download row for a repository file.
func rowOf(repo, revision string, f HubFile, dest string, optional bool) row {
	return row{url: resolve(repo, revision, f.Path), dest: dest, sha256: f.SHA256, size: f.Size, optional: optional}
}

// wantedBuild selects the requested build paths or the best-fitting build for the hardware.
func (e *Engine) wantedBuild(ctx context.Context, cfg *config.Config, s *Study, paths []string) (remoteFile, error) {
	if len(paths) > 0 {
		wanted := slices.Sorted(slices.Values(paths))
		for _, f := range s.Builds {
			if slices.Equal(slices.Sorted(slices.Values(f.Paths)), wanted) {
				return f, nil
			}
		}
		for _, p := range wanted {
			if _, ok := s.Files[p]; !ok || !strings.EqualFold(path.Ext(p), ".gguf") {
				return remoteFile{}, fmt.Errorf("%s does not contain model file %s.", s.Repo, p)
			}
		}
		f := remoteFile{Repo: s.Repo, Revision: s.Revision, Paths: wanted}
		for _, p := range wanted {
			f.Digests, f.Size = append(f.Digests, s.Files[p].SHA256), f.Size+s.Files[p].Size
		}
		return f, nil
	}
	if len(s.Builds) == 0 {
		return remoteFile{}, fmt.Errorf("%s contains no runnable GGUF model files.", s.Repo)
	}
	b := e.Budget(true)
	network, known := e.networkSketch(ctx, cfg, s, b)
	o := Offer{Repo: Repo{ID: s.Repo}, Builds: s.Builds, Projector: s.Projector()}
	if known {
		o.Sketch = &network
	}
	c, _ := e.choose(o, readHeaders(cfg).Sketches, b, e.Architectures(), e.specs()["draft-mtp"])
	if c.plan.Decision == nil {
		return remoteFile{}, fmt.Errorf("%s exceeds available memory even in its smallest build.", s.Repo)
	}
	return c.build, nil
}

// draftFor searches related Hugging Face repositories for a smaller compatible draft model sharing the target vocabulary.
func (e *Engine) draftFor(ctx context.Context, cfg *config.Config, s *Study, model Sketch) (remoteFile, bool) {
	if model.Vocab == "" {
		return remoteFile{}, false
	}
	c, _ := e.card(ctx, cfg, s.Repo)
	bases := slices.Clone(c.Base)
	for _, repo := range model.Repos {
		if !slices.Contains(bases, repo) {
			bases = append(bases, repo)
		}
	}
	studies := []*Study{s}
	for i, repo := range related(ctx, cfg, s.Repo, bases) {
		if i >= 6 {
			break
		}
		if other, err := e.study(ctx, cfg, repo); err == nil {
			studies = append(studies, other)
		}
	}
	var candidates []remoteFile
	for _, study := range studies {
		groups := map[string][]remoteFile{}
		var order []string
		for _, f := range append(slices.Clone(study.Builds), study.Others...) {
			if f.Head.Projector || f.Head.Network == "" || f.Head.Network == model.Head.Network || f.Size >= model.Size {
				continue
			}
			if _, seen := groups[f.Head.Network]; !seen {
				order = append(order, f.Head.Network)
			}
			groups[f.Head.Network] = append(groups[f.Head.Network], f)
		}
		for _, network := range order {
			candidates = append(candidates, draftBuild(groups[network], model.Size))
		}
	}
	for i, f := range candidates {
		if i >= 6 {
			break
		}
		if sk, err := e.sketch(ctx, cfg, f); err == nil && sk.Vocab == model.Vocab {
			return f, true
		}
	}
	return remoteFile{}, false
}

// draftBuild selects the largest draft build at most 1/8 the target model size, or the smallest available.
func draftBuild(builds []remoteFile, model int64) remoteFile {
	var best *remoteFile
	for i := range builds {
		f := &builds[i]
		if f.Size <= model/8 && (best == nil || f.Size > best.Size) {
			best = f
		}
	}
	if best != nil {
		return *best
	}
	return slices.MinFunc(builds, func(x, y remoteFile) int { return cmp.Compare(x.Size, y.Size) })
}

// rows resolves the download plan (model parts, projector, optional draft, and sampling defaults) for wanted.
func (e *Engine) rows(ctx context.Context, cfg *config.Config, wanted Wanted) ([]row, Downloaded, string, error) {
	if wanted.Repo == "" {
		return nil, Downloaded{}, "", errors.New("Specify a Hugging Face repository to download.")
	}
	s, err := e.study(ctx, cfg, wanted.Repo)
	if err != nil {
		return nil, Downloaded{}, "", err
	}
	build, err := e.wantedBuild(ctx, cfg, s, wanted.Paths)
	if err != nil {
		return nil, Downloaded{}, "", err
	}
	model := build.Model()
	sketch, err := e.sketch(ctx, cfg, build)
	if err != nil {
		return nil, Downloaded{}, "", err
	}
	if needs := e.Architectures()[sketch.Head.Architecture].Needs(e.build()); needs != "" {
		return nil, Downloaded{}, "", fmt.Errorf("%s requires llama.cpp %s or newer for the %s architecture. Update the engine with /programs update first.",
			wanted.Repo, needs, sketch.Head.Architecture)
	}
	c, _ := e.card(ctx, cfg, wanted.Repo)
	record := Downloaded{Repo: wanted.Repo, Quant: cmp.Or(build.Head.Quant, sketch.Head.Quant), Revision: c.SHA, At: time.Now()}
	var rows []row
	add := func(r row) {
		rows = append(rows, r)
		record.Files = append(record.Files, Fetched{Path: r.dest, Size: r.size, SHA256: r.sha256})
	}
	for _, p := range build.Paths {
		add(rowOf(wanted.Repo, s.Revision, s.Files[p], filepath.Join(e.ModelsDir(), path.Base(p)), false))
	}
	if projector := s.Projector(); projector != nil {
		record.Projector = projectorPath(e.AssetsDir(), model)
		add(rowOf(wanted.Repo, s.Revision, s.Files[projector.Paths[0]], record.Projector, false))
	}
	if draft, ok := e.draftFor(ctx, cfg, s, sketch); ok && len(draft.Paths) == 1 {
		files, err := e.tree(ctx, cfg, draft.Repo, draft.Revision)
		if f, listed := files[draft.Paths[0]]; err == nil && listed {
			record.Draft, record.DraftRepo = draftPath(e.AssetsDir(), model), draft.Repo
			add(rowOf(draft.Repo, draft.Revision, f, record.Draft, true))
		}
	}
	for _, repo := range append(slices.Clone(c.Base), sketch.Repos...) {
		if record.Sampling = generation(ctx, cfg, repo); len(record.Sampling) > 0 {
			break
		}
	}
	return rows, record, model, nil
}

// there reports whether r.dest already exists with the expected size.
func there(r row) bool {
	info, err := os.Stat(r.dest)
	return err == nil && info.Mode().IsRegular() && info.Size() == r.size
}

// roomFor checks that dir has enough free disk space for need plus diskMargin.
func roomFor(dir string, need int64) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("Cannot create models folder %s: %w", dir, err)
	}
	free, _, ok := fsx.Disk(dir)
	if !ok || free >= need+diskMargin {
		return nil
	}
	return fmt.Errorf("Insufficient disk space in %s: %s free, %s required. Free space, or change Models folder in /settings llamacpp.",
		dir, Size(free), Size(need))
}

// fetch downloads required model files and optional draft files with resume and SHA-256 verification.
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
		step(func(j *Job) { j.Phase, j.Done, j.Total = "Downloading optional draft model", 0, 0 })
		if _, err := e.packages.Download(cfg.Getenv, optional).Run(ctx, progress); err != nil {
			if ctx.Err() != nil {
				return err
			}
			log.Warn().Err(err).Msg("Optional draft model download failed, continuing without it")
		}
	}
	return nil
}

// download resolves, fetches, verifies, and registers a model from Hugging Face, then reloads any running server.
func (e *Engine) download(ctx context.Context, cfg *config.Config, wanted Wanted, step func(func(*Job))) (string, error) {
	step(func(j *Job) { j.Phase = "Resolving repository files" })
	rows, record, model, err := e.rows(ctx, cfg, wanted)
	if err != nil {
		return "", err
	}
	step(func(j *Job) { j.Phase = "Downloading " + model })
	if err := e.fetch(ctx, cfg, rows, step); err != nil {
		return "", err
	}
	for _, r := range rows {
		if r.optional && !there(r) {
			record.Files = slices.DeleteFunc(record.Files, func(f Fetched) bool { return f.Path == r.dest })
			if record.Draft == r.dest {
				record.Draft, record.DraftRepo = "", ""
			}
		}
	}
	if err := e.keepDownload(model, &record); err != nil {
		log.Warn().Err(err).Msg("Failed to save model download record")
	}
	if r, ok := e.Running(); ok {
		step(func(j *Job) { j.Phase, j.Rate, j.Left = "Reloading server models", 0, 0 })
		e.refit(ctx, r)
		if err := e.reload(ctx, r); err != nil {
			log.Warn().Err(err).Str("model", model).Msg("Failed to notify running server of downloaded model")
		}
	}
	return model, nil
}

// Download starts a background Hugging Face model download of the build wanted names, or of the build that fits best when it names
// no paths.
func (e *Engine) Download(cfg *config.Config, wanted Wanted) Job {
	wanted.Paths = slices.Clone(wanted.Paths)
	return e.start(&Job{Kind: Download, Title: wanted.Repo, Model: wanted.Repo, wanted: wanted}, e.downloading(cfg, wanted))
}

// downloading is the work of a download job.
func (e *Engine) downloading(cfg *config.Config, wanted Wanted) work {
	return func(ctx context.Context, step func(func(*Job))) error {
		model, err := e.download(ctx, cfg, wanted, step)
		if err == nil {
			step(func(j *Job) {
				j.Phase, j.Detail = "Downloaded", model+" downloaded. Run /llamacpp use "+model+" to make it the default for new sessions."
			})
		}
		return err
	}
}

// notDownloaded says model is not among the downloaded models.
func notDownloaded(model string) error {
	return fmt.Errorf("llama.cpp model %s is not downloaded. Pick one from /llamacpp models, or download one with /llamacpp download "+
		"<repository>.", model)
}

// Use ensures the engine and model are installed, sets the model as default for new sessions, starts the server, and loads it.
func (e *Engine) Use(cfg *config.Config, model string) Job {
	return e.start(&Job{Kind: Use, Title: model, Model: model}, e.using(cfg, model))
}

// using is the work of a use job.
func (e *Engine) using(cfg *config.Config, model string) work {
	return func(ctx context.Context, step func(func(*Job))) error {
		if _, ok := e.Pick(); !ok {
			if _, err := e.installEngine(ctx, cfg, step); err != nil {
				return err
			}
		}
		id := model
		if _, ok := e.Model(model); !ok {
			if !strings.Contains(model, "/") {
				return fmt.Errorf("llama.cpp model %s is not downloaded. Specify a model from /llamacpp models or a Hugging Face repository "+
					"from /llamacpp catalog.", model)
			}
			downloaded, err := e.download(ctx, cfg, Wanted{Repo: model}, step)
			if err != nil {
				return err
			}
			id = downloaded
		}
		step(func(j *Job) { j.Phase, j.Model, j.Rate, j.Left = "Setting default model", id, 0, 0 })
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
	}
}

// Own returns the configured provider instance for icebath's managed llama.cpp server.
func (e *Engine) Own(cfg *config.Config) (provider.Instance, bool) {
	for _, instance := range e.providers.Instances(cfg) {
		if instance.Spec.Name == llamacppconfig.Name && (instance.Spec.BaseURL == "" || e.Managed(instance.Spec.BaseURL)) {
			return instance, true
		}
	}
	return provider.Instance{}, false
}

// Choose enables autostart, registers the managed provider if needed, and sets model as the default.
func (e *Engine) Choose(cfg *config.Config, model string) (string, error) {
	if _, ok := e.Model(model); !ok {
		return "", notDownloaded(model)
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
		return fmt.Sprintf("%s is ready on %s.", model, instance.Label()), nil
	}
	if err := cfg.Set(providerKey, instance.ID); err != nil {
		return "", err
	}
	if err := cfg.Set(modelKey, model); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s is now the default local model for new sessions.", model), nil
}

// Check verifies downloaded model files against their recorded SHA-256 digests.
func (e *Engine) Check(model string) Job {
	return e.start(&Job{Kind: Check, Title: model, Model: model}, e.checking(model))
}

// checking is the work of a check job.
func (e *Engine) checking(model string) work {
	return func(ctx context.Context, step func(func(*Job))) error {
		record, ok := e.Downloads()[model]
		if !ok {
			return fmt.Errorf("%s was not downloaded by icebath and has no recorded SHA-256 digest.", model)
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
				return fmt.Errorf("Cannot read %s: %w", f.Path, err)
			}
			if f.SHA256 != "" && digest != f.SHA256 {
				return fmt.Errorf("%s checksum mismatch. Run /llamacpp delete %s and download it again.", filepath.Base(f.Path), model)
			}
			done += f.Size
			step(func(j *Job) { j.progress(done, total) })
		}
		step(func(j *Job) {
			j.Phase, j.Detail = "Verified", "All files for "+model+" match their recorded checksums."
		})
		return nil
	}
}

// Warm starts the server if needed and preloads a local model into memory.
func (e *Engine) Warm(cfg *config.Config, model string) Job {
	return e.start(&Job{Kind: Load, Title: model, Model: model}, e.warming(cfg, model))
}

// warming is the work of a load job.
func (e *Engine) warming(cfg *config.Config, model string) work {
	return func(ctx context.Context, step func(func(*Job))) error {
		if _, ok := e.Model(model); !ok {
			return notDownloaded(model)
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
		step(func(j *Job) { j.Phase, j.Detail = "Loaded", model+" is loaded and ready." })
		return nil
	}
}

// Serve starts the managed llama.cpp server in the background.
func (e *Engine) Serve(cfg *config.Config) Job {
	return e.start(&Job{Kind: Serve, Title: "Local model server"}, e.serve(cfg))
}

// serve is the work of a serve job.
func (e *Engine) serve(cfg *config.Config) work {
	return func(ctx context.Context, step func(func(*Job))) error {
		step(func(j *Job) { j.Phase = "Starting the local model server" })
		r, err := e.Start(ctx, cfg, func(line string) { step(func(j *Job) { j.Detail = line }) })
		if err != nil {
			return err
		}
		step(func(j *Job) {
			j.Phase, j.Detail = "Running", fmt.Sprintf("Server running on port %d (%s engine, build %s).", r.Port, r.Backend, r.Version)
		})
		return nil
	}
}
