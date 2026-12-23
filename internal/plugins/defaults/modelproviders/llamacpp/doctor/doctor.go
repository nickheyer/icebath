package doctor

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	llamacppconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	llamacpppackages "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/packages"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Minimum free disk space required in the models folder.
const almostFull = int64(2) << 30

// Maximum unexpected server restarts per day before reporting a warning.
const restartsWorthALook = 3

// roomless says how to free room on the disk of the models folder.
const roomless = "Delete unused models with /llamacpp delete <model>, or move Models folder in /settings llamacpp to a larger disk."

// again says how to replace a damaged model: delete it, then download it from repo again.
func again(model, repo string) string {
	return "Run /llamacpp delete " + model + ", then " + strs.Lower(fetch(repo))
}

// fetch says how to download the model of repo again, with a placeholder for the repository when repo is empty.
func fetch(repo string) string {
	if repo == "" {
		return "Download it again with /llamacpp download <repository>."
	}
	return "Download it again with /llamacpp download " + repo + "."
}

type checks struct {
	engine *engine.Engine
}

func Register(registry *doctor.Registry, e *engine.Engine) {
	registry.Register(checks{engine: e})
}

// Checks returns doctor checks for local llama.cpp models when models, engines, autostart, or a configured provider are present.
func (c checks) Checks(cfg *config.Config) []doctor.Check {
	_, own := c.engine.Own(cfg)
	if len(c.engine.Models()) == 0 && len(c.engine.Installed()) == 0 && !c.engine.Enabled() && !own {
		return nil
	}
	return []doctor.Check{
		{Name: "llamacpp.engine", Title: "Local model engine", Area: doctor.AreaModels, Order: 60, Run: c.engineCheck},
		{Name: "llamacpp.server", Title: "Local model server", Area: doctor.AreaModels, Order: 61, Run: c.server},
		{Name: "llamacpp.models", Title: "Local models", Area: doctor.AreaModels, Order: 62, Run: c.models},
		{Name: "llamacpp.disk", Title: "Local model disk space", Area: doctor.AreaStorage, Order: 60, Run: c.disk},
		{Name: "llamacpp.files", Title: "Local model files", Area: doctor.AreaModels, Order: 63, Reach: doctor.Live, Limit: time.Hour,
			Run: c.files},
		{Name: "llamacpp.graphics", Title: "Local model GPUs", Area: doctor.AreaModels, Order: 64, Run: c.graphics},
	}
}

// cudaDriver returns the minimum NVIDIA driver major version required for a CUDA major version, or 0 for an unknown one.
func cudaDriver(cuda int) int {
	switch cuda {
	case 13:
		return 580
	case 12:
		return 525
	}
	return 0
}

// cudaMajor returns the CUDA major version an engine backend is built for, or 0 for a backend that does not use CUDA.
func cudaMajor(backend string) int {
	switch backend {
	case "cuda":
		return 13
	case "cuda12":
		return 12
	}
	return 0
}

// graphics checks GPU compatibility, installed CUDA driver requirements, and whether configured backend settings leave GPUs unused.
func (c checks) graphics(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	machine := llamacpppackages.ThisMachine()
	installed := c.engine.Installed()
	var out []doctor.Finding
	for _, pick := range installed {
		want := cudaMajor(pick.Backend.Name)
		if want == 0 {
			continue
		}
		for _, gpu := range machine.GPUs {
			if gpu.Vendor != proc.NVIDIA || gpu.CUDA == "" || gpu.CUDAMajor() >= want {
				continue
			}
			driver := cmp.Or(gpu.DriverTitle(), "The driver")
			fix := fmt.Sprintf("Install NVIDIA driver %d or newer from nvidia.com for CUDA %d support.", cudaDriver(want), want)
			if want == 13 && gpu.CUDAMajor() == 12 {
				fix += " Until then the CUDA 12 engine runs on this driver: run /llamacpp engine cuda12, then /llamacpp install."
			}
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "NVIDIA driver is too old for the installed " + pick.Backend.Title +
				" engine", Detail: fmt.Sprintf("%s supports CUDA %s, but the engine requires CUDA %d", driver, gpu.CUDA, want),
				Key: "old-driver:" + pick.Backend.Name, Fix: fix})
			break
		}
	}
	failures := c.engine.Failures()
	choice, chosen := llamacpppackages.Named(cfg.GetString(llamacppconfig.Backend))
	for i, gpu := range machine.GPUs {
		alone := machine
		alone.GPUs = []proc.GPU{gpu}
		var runs *llamacpppackages.Step
		var why []string
		for _, step := range llamacpppackages.Ladder(llamacpppackages.Auto, alone) {
			if !step.Backend.GPU {
				continue
			}
			failed, ok := failures[step.Backend.Name]
			if !step.Out && ok && failed.Reason != "" && slices.ContainsFunc(installed, func(p engine.Pick) bool {
				return p.Backend.Name == step.Backend.Name && p.Version == failed.Version
			}) {
				step.Out, step.Why = true, "Startup failed: "+strs.Sentence(failed.Reason)
			}
			if !step.Out {
				runs = &step
				break
			}
			why = append(why, step.Backend.Title+": "+step.Why)
		}
		key := strconv.Itoa(i)
		switch {
		case runs == nil:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: gpu.Title() + " cannot run local models", Key: "unusable:" + key,
				Detail: strings.Join(why, " "), Fix: "See details for why each backend is unsupported. Models will run on the CPU instead."})
		case chosen && !choice.GPU:
			out = append(out, doctor.Finding{Status: doctor.Note, Text: gpu.Title() + " is unused because settings select the " + choice.Title +
				" engine", Key: "unused:" + key, Fix: "Run /llamacpp engine auto, then /llamacpp install, to use " + runs.Backend.Title +
				" on this GPU."})
		default:
			out = append(out, doctor.Finding{Status: doctor.Good, Text: gpu.Title() + " can run local models with " + runs.Backend.Title,
				Key: "usable:" + key, Detail: runs.Why})
		}
	}
	return out, nil
}

// engineCheck verifies that an installed llama.cpp backend is present and can start.
func (c checks) engineCheck(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	installed := c.engine.Installed()
	if len(installed) == 0 {
		return []doctor.Finding{{Status: doctor.Warn, Text: "No llama.cpp engine is installed", Key: "none",
			Fix:    "Run /llamacpp install, or run repair.",
			Repair: func(ctx context.Context) (string, error) { return c.engine.InstallNow(ctx, cfg) }}}, nil
	}
	failures := c.engine.Failures()
	starts := 0
	for _, pick := range installed {
		failed, ok := failures[pick.Backend.Name]
		if !ok || failed.Reason == "" || failed.Version != pick.Version {
			starts++
			continue
		}
		backend := pick.Backend.Name
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: fmt.Sprintf("The %s engine failed to start", pick.Backend.Title),
			Detail: strs.Sentence(failed.Reason), Key: "failed:" + backend,
			Fix: "Automatic mode falls back to the next backend. Update GPU drivers, then run repair or /llamacpp retry " + backend +
				" to try it again.",
			Repair: func(context.Context) (string, error) {
				c.engine.Retry(backend)
				return "Cleared failure state. The engine will be retried on next server start.", nil
			}})
	}
	if starts == 0 {
		return append(out, doctor.Finding{Status: doctor.Fail, Text: "No installed llama.cpp engine starts on this machine", Key: "nothing-starts",
			Fix:    "Choose another engine with /llamacpp engine <name>, then run /llamacpp install.",
			Repair: func(ctx context.Context) (string, error) { return c.engine.InstallNow(ctx, cfg) }}), nil
	}
	if pick, ok := c.engine.Pick(); ok {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: fmt.Sprintf("Using %s engine for local models", pick.Backend.Title),
			Detail: "build " + pick.Version, Key: "engine"})
	}
	return out, nil
}

// server checks whether the local model server is responsive, crash frequency, and supervisor readiness.
func (c checks) server(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	r, running := c.engine.Running()
	switch {
	case running:
		if _, err := c.engine.Listed(ctx, r); err != nil {
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Local model server is running but unresponsive", Detail: err.Error(),
				Key: "silent", Fix: "Run /llamacpp stop, then /llamacpp start, or run repair.",
				Repair: func(ctx context.Context) (string, error) {
					c.engine.Stop(cfg)
					started, err := c.engine.Start(ctx, cfg, nil)
					if err != nil {
						return "", err
					}
					return fmt.Sprintf("Restarted server on port %d.", started.Port), nil
				}})
		} else {
			out = append(out, doctor.Finding{Status: doctor.Good, Text: "Local model server is healthy", Key: "running",
				Detail: fmt.Sprintf("port %d, %s engine", r.Port, r.Backend)})
		}
	case c.engine.Enabled():
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Local model server is configured to start on demand",
			Key: "stopped"})
	}
	restarts := 0
	for _, at := range c.engine.Deaths() {
		if time.Since(at) < 24*time.Hour {
			restarts++
		}
	}
	if restarts >= restartsWorthALook {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: fmt.Sprintf("Local model server crashed %s in the last 24 hours",
			strs.Counted(float64(restarts), "time")), Detail: c.engine.LogPath(), Key: "restarts",
			Fix: "Check the server log for details. If a model exceeds GPU memory, set a smaller Context size in /settings llamacpp."})
	}
	if why := c.engine.Unready(); why != "" {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: strings.TrimSuffix(why, "."), Key: "unready",
			Fix: "Run /llamacpp start."})
	}
	return out, nil
}

// models checks downloaded local models for load errors, missing or altered files, engine version requirements, and memory fit.
func (c checks) models(_ context.Context, _ *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	downloads := c.engine.Downloads()
	b := c.engine.Budget(true)
	for _, m := range c.engine.Models() {
		if m.Problem != "" {
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: m.ID + " cannot be loaded", Detail: strs.Sentence(m.Problem),
				Key: "broken:" + m.ID, Fix: again(m.ID, m.Repo)})
			continue
		}
		if m.Needs != "" {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: m.ID + " needs a newer engine", Key: "engine:" + m.ID,
				Detail: fmt.Sprintf("Its %s architecture needs llama.cpp %s or newer", m.Facts.Architecture, m.Needs),
				Fix:    "Update the engine with /programs update."})
			continue
		}
		if record, ok := downloads[m.ID]; ok {
			for _, f := range record.Files {
				info, err := os.Stat(f.Path)
				switch {
				case err != nil:
					out = append(out, doctor.Finding{Status: doctor.Fail, Text: fmt.Sprintf("%s: missing file %s", m.ID, filepath.Base(f.Path)),
						Detail: f.Path, Key: "missing:" + f.Path, Fix: fetch(record.Repo)})
				case info.Size() != f.Size:
					out = append(out, doctor.Finding{Status: doctor.Fail, Text: fmt.Sprintf("%s: file size mismatch for %s", m.ID, filepath.Base(f.Path)),
						Detail: fmt.Sprintf("found %s, expected %s", engine.Size(info.Size()), engine.Size(f.Size)), Key: "changed:" + f.Path,
						Fix: again(m.ID, record.Repo)})
				}
			}
		}
		if c.engine.Reach(m, b) == 0 {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: m.ID + " exceeds available memory", Key: "large:" + m.ID,
				Detail: engine.Size(m.Size), Fix: "Pick a smaller model from /llamacpp catalog."})
		}
	}
	return out, nil
}

// files verifies SHA-256 checksums for all downloaded model files.
func (c checks) files(ctx context.Context, _ *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for model, record := range c.engine.Downloads() {
		for _, f := range record.Files {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			if f.SHA256 == "" || !fsx.IsFile(f.Path) {
				continue
			}
			digest, err := fsx.Digest(f.Path)
			switch {
			case err != nil:
				out = append(out, doctor.Finding{Status: doctor.Fail, Text: fmt.Sprintf("%s: cannot read %s", model, filepath.Base(f.Path)),
					Detail: err.Error(), Key: "unreadable:" + f.Path})
			case digest != f.SHA256:
				out = append(out, doctor.Finding{Status: doctor.Fail, Text: fmt.Sprintf("%s: checksum mismatch for %s", model, filepath.Base(f.Path)),
					Detail: "SHA-256 digest does not match downloaded record", Key: "damaged:" + f.Path,
					Fix: again(model, record.Repo)})
			}
		}
	}
	return out, nil
}

// disk checks whether the models directory has enough free space for downloads.
func (c checks) disk(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	dir := c.engine.ModelsDir()
	at := dir
	for !fsx.IsDir(at) && filepath.Dir(at) != at {
		at = filepath.Dir(at)
	}
	free, _, ok := fsx.Disk(at)
	if !ok {
		return nil, nil
	}
	if free < almostFull {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Disk for the models folder is almost full", Key: "full",
			Detail: engine.Size(free) + " free", Fix: roomless}}, nil
	}
	for _, f := range c.engine.Fits(ctx, cfg, false) {
		if !f.Recommended || f.Downloaded != "" {
			continue
		}
		if need := f.Size; need+almostFull > free {
			return []doctor.Finding{{Status: doctor.Warn, Text: "Not enough disk space for the recommended model",
				Key: "small", Detail: fmt.Sprintf("%s needs %s, and %s is free", f.Offer.Title(), engine.Size(need), engine.Size(free)),
				Fix: roomless}}, nil
		}
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "The models folder has enough disk space", Key: "room",
		Detail: engine.Size(free) + " free at " + dir}}, nil
}
