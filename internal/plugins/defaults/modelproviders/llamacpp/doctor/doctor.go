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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	llamacppconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	llamacpppackages "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/packages"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Bytes the disk of the models folder keeps free at the least before nothing more fits
const almostFull = int64(2) << 30

// Times the server may end by itself in a day before it is worth a look
const restartsWorthALook = 3

type checks struct {
	engine *engine.Engine
}

func Register(registry *doctor.Registry, e *engine.Engine) {
	registry.Register(checks{engine: e})
}

// What Doctor looks at of the local models, for a computer that uses them: models on disk, an engine installed, the server let start, or a provider of
// them in the profile
func (c checks) Checks(cfg *config.Config) []doctor.Check {
	_, own := c.engine.Own(cfg)
	if len(c.engine.Models()) == 0 && len(c.engine.Installed()) == 0 && !c.engine.Enabled() && !own {
		return nil
	}
	return []doctor.Check{
		{Name: "llamacpp.engine", Title: "Engine of local models", Area: doctor.AreaModels, Order: 60, Run: c.engineCheck},
		{Name: "llamacpp.server", Title: "Local model server", Area: doctor.AreaModels, Order: 61, Run: c.server},
		{Name: "llamacpp.models", Title: "Local models", Area: doctor.AreaModels, Order: 62, Run: c.models},
		{Name: "llamacpp.disk", Title: "Room for local models", Area: doctor.AreaStorage, Order: 60, Run: c.disk},
		{Name: "llamacpp.files", Title: "Files of local models", Area: doctor.AreaModels, Order: 63, Reach: doctor.Live, Limit: time.Hour,
			Run: c.files},
		{Name: "llamacpp.graphics", Title: "Graphics for local models", Area: doctor.AreaModels, Order: 64, Run: c.graphics},
	}
}

// Least driver of NVIDIA that runs each major version of CUDA, as NVIDIA's minor version compatibility gives it
var cudaDrivers = map[int]int{13: 580, 12: 525}

// The graphics processors as the local models see them: an installed CUDA engine the NVIDIA driver is too old for, with the driver it
// needs. Each processor no engine runs models on here and why, otherwise the engine that does. And one the settings leave unused, as they
// name an engine of the processor alone
func (c checks) graphics(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	machine := llamacpppackages.ThisMachine()
	installed := c.engine.Installed()
	var out []doctor.Finding
	for _, pick := range installed {
		want := map[string]int{"cuda": 13, "cuda12": 12}[pick.Backend.Name]
		if want == 0 {
			continue
		}
		for _, gpu := range machine.GPUs {
			if gpu.Vendor != proc.NVIDIA || gpu.CUDA == "" || gpu.CUDAMajor() >= want {
				continue
			}
			driver := cmp.Or(gpu.DriverTitle(), "The driver")
			fix := fmt.Sprintf("Install NVIDIA's driver %d or newer from nvidia.com, which runs CUDA %d.", cudaDrivers[want], want)
			if want == 13 && gpu.CUDAMajor() == 12 {
				fix += " Until then the CUDA 12 engine runs on this driver: install it in /llamacpp."
			}
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The NVIDIA driver is too old for the " + pick.Backend.Title +
				" engine installed", Detail: fmt.Sprintf("%s runs CUDA %s, and the engine needs CUDA %d", driver, gpu.CUDA, want),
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
				step.Out, step.Why = true, "It did not start here: "+strs.Sentence(failed.Reason)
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
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: gpu.Title() + " can't run local models here", Key: "unusable:" + key,
				Detail: strings.Join(why, " "), Fix: "The detail says what each engine of it lacks. Meanwhile the processor runs the models, more slowly."})
		case chosen && !choice.GPU:
			out = append(out, doctor.Finding{Status: doctor.Note, Text: gpu.Title() + " is left unused, as the settings name the " + choice.Title +
				" engine", Key: "unused:" + key, Fix: "Set the engine to automatic in /llamacpp, and " + runs.Backend.Title + " runs the models on it."})
		default:
			out = append(out, doctor.Finding{Status: doctor.Good, Text: gpu.Title() + " can run local models with " + runs.Backend.Title,
				Key: "usable:" + key, Detail: runs.Why})
		}
	}
	return out, nil
}

// The engine that runs the models: one installed that starts, otherwise why none does, each one that did not start here with why
func (c checks) engineCheck(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	installed := c.engine.Installed()
	if len(installed) == 0 {
		return []doctor.Finding{{Status: doctor.Warn, Text: "No engine of llama.cpp is installed, so no local model runs", Key: "none",
			Fix:    "Install the one for this computer in /llamacpp, or let the repair install it.",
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
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: fmt.Sprintf("The %s engine did not start on this computer", pick.Backend.Title),
			Detail: strs.Sentence(failed.Reason), Key: "failed:" + backend,
			Fix: "Automatic moves to the next engine down. Update the drivers of the graphics, then let the repair try it again.",
			Repair: func(context.Context) (string, error) {
				c.engine.Retry(backend)
				return "The engine is tried again at the next start of the server.", nil
			}})
	}
	if starts == 0 {
		return append(out, doctor.Finding{Status: doctor.Fail, Text: "No installed engine of llama.cpp starts on this computer", Key: "nothing-starts",
			Fix:    "Install another engine in /llamacpp, which picks the next one down for this computer.",
			Repair: func(ctx context.Context) (string, error) { return c.engine.InstallNow(ctx, cfg) }}), nil
	}
	if pick, ok := c.engine.Pick(); ok {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: fmt.Sprintf("The %s engine runs the local models", pick.Backend.Title),
			Detail: "build " + pick.Version, Key: "engine"})
	}
	return out, nil
}

// The server: whether the running one answers, how often it ended by itself lately, and what its supervision says
func (c checks) server(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	r, running := c.engine.Running()
	switch {
	case running:
		if _, err := c.engine.Listed(ctx, r); err != nil {
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The local model server runs and does not answer", Detail: err.Error(),
				Key: "silent", Fix: "Stop it and start it again in /llamacpp, or let the repair do it.",
				Repair: func(ctx context.Context) (string, error) {
					c.engine.Stop(cfg)
					started, err := c.engine.Start(ctx, cfg, nil)
					if err != nil {
						return "", err
					}
					return fmt.Sprintf("The server started again on port %d.", started.Port), nil
				}})
		} else {
			out = append(out, doctor.Finding{Status: doctor.Good, Text: "The local model server answers", Key: "running",
				Detail: fmt.Sprintf("port %d, %s engine", r.Port, r.Backend)})
		}
	case c.engine.Enabled():
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "The local model server starts when a session asks for a local model",
			Key: "stopped"})
	}
	restarts := 0
	for _, at := range c.engine.Deaths() {
		if time.Since(at) < 24*time.Hour {
			restarts++
		}
	}
	if restarts >= restartsWorthALook {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: fmt.Sprintf("The local model server ended by itself %s in the last day",
			strs.Counted(float64(restarts), "time")), Detail: c.engine.LogPath(), Key: "restarts",
			Fix: "Its log says why. A model too large for the graphics is a usual cause: set a smaller Context size in /llamacpp."})
	}
	if why := c.engine.Unready(); why != "" {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: strings.TrimSuffix(why, "."), Key: "unready",
			Fix: "Start the server in /llamacpp, where the engine and the models are."})
	}
	return out, nil
}

// The models of the folder: each that can't be loaded and why, each whose files are not the size they were downloaded at, each too large
// for this computer
func (c checks) models(_ context.Context, _ *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	downloads := c.engine.Downloads()
	b := c.engine.Budget(true)
	for _, m := range c.engine.Models() {
		if m.Problem != "" {
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: m.ID + " can't be loaded", Detail: strs.Sentence(m.Problem),
				Key: "broken:" + m.ID, Fix: "Delete it and download it again in /llamacpp."})
			continue
		}
		if m.Needs != "" {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: m.ID + " needs a newer engine", Key: "engine:" + m.ID,
				Detail: fmt.Sprintf("Its %s architecture needs llama.cpp %s or newer", m.Facts.Architecture, m.Needs),
				Fix:    "Update the engine in Programs."})
			continue
		}
		if record, ok := downloads[m.ID]; ok {
			for _, f := range record.Files {
				info, err := os.Stat(f.Path)
				switch {
				case err != nil:
					out = append(out, doctor.Finding{Status: doctor.Fail, Text: filepath.Base(f.Path) + " of " + m.ID + " is missing",
						Detail: f.Path, Key: "missing:" + f.Path, Fix: "Download " + m.ID + " again in /llamacpp."})
				case info.Size() != f.Size:
					out = append(out, doctor.Finding{Status: doctor.Fail, Text: filepath.Base(f.Path) + " of " + m.ID + " is not the file downloaded",
						Detail: fmt.Sprintf("%s where it was %s", engine.Size(info.Size()), engine.Size(f.Size)), Key: "changed:" + f.Path,
						Fix: "Delete " + m.ID + " and download it again in /llamacpp."})
				}
			}
		}
		if c.engine.Reach(m, b) == 0 {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: m.ID + " is too large for this computer", Key: "large:" + m.ID,
				Detail: engine.Size(m.Size), Fix: "Pick a smaller model in /llamacpp, which says what fits."})
		}
	}
	return out, nil
}

// Every file icebath downloaded of a model against the sha256 it was downloaded with, which reads every byte of every model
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
				out = append(out, doctor.Finding{Status: doctor.Fail, Text: filepath.Base(f.Path) + " of " + model + " can't be read",
					Detail: err.Error(), Key: "unreadable:" + f.Path})
			case digest != f.SHA256:
				out = append(out, doctor.Finding{Status: doctor.Fail, Text: filepath.Base(f.Path) + " of " + model + " is damaged",
					Detail: "its sha256 is not the one it was downloaded with", Key: "damaged:" + f.Path,
					Fix: "Delete " + model + " and download it again in /llamacpp."})
			}
		}
	}
	return out, nil
}

// Room on the disk of the models folder: almost full, too little for the catalog's pick for this computer, or enough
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
		return []doctor.Finding{{Status: doctor.Fail, Text: "The disk of the models folder is almost full", Key: "full",
			Detail: engine.Size(free) + " free", Fix: "Delete unused models in /llamacpp, or move the models folder to a larger disk."}}, nil
	}
	for _, f := range c.engine.Fits(ctx, cfg, false) {
		if !f.Recommended || f.Downloaded != "" {
			continue
		}
		if need := f.Size; need+almostFull > free {
			return []doctor.Finding{{Status: doctor.Warn, Text: "Not enough disk space for the recommended model",
				Key: "small", Detail: fmt.Sprintf("%s needs %s, and %s is free", f.Offer.Title(), engine.Size(need), engine.Size(free)),
				Fix: "Delete unused models in /llamacpp, or move the models folder to a larger disk."}}, nil
		}
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "The models folder has enough disk space", Key: "room",
		Detail: engine.Size(free) + " free at " + dir}}, nil
}
