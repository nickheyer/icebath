package server

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	llamacppconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	llamacpppackages "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/packages"
	"github.com/lotekrelay/icebath/v2/internal/server"
	llamacppv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/llamacpp/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Verbs is the one verb layer of local models: LocalModelsService and /llamacpp both call it, so a verb checks, does and says the same
// through either. A refusal is a Connect error whose code says what kind of refusal it is and whose message is the sentence a person
// reads.
type Verbs struct {
	engine *engine.Engine
}

func NewVerbs(e *engine.Engine) *Verbs {
	return &Verbs{engine: e}
}

// invalid refuses a call that lacks what it needs, in the sentence why.
func invalid(why string) error {
	return server.Refuse(connect.CodeInvalidArgument, errors.New(why))
}

// refuse refuses a call the state of local models does not allow.
func refuse(err error) error {
	return server.Refuse(connect.CodeFailedPrecondition, err)
}

// unreachable refuses a call that needs Hugging Face when it cannot be reached.
func unreachable(err error) error {
	return server.Refuse(connect.CodeUnavailable, err)
}

// gone refuses a call about a job this server does not hold.
func gone() error {
	return server.Refuse(connect.CodeNotFound, engine.ErrGone)
}

// Overview reads the state of local models for cfg.
func (v *Verbs) Overview(ctx context.Context, cfg *config.Config) engine.Overview {
	return v.engine.Overview(ctx, cfg)
}

// Catalog judges the catalog against this computer, fetching it from Hugging Face first when none is kept.
func (v *Verbs) Catalog(ctx context.Context, cfg *config.Config) []engine.Fit {
	return v.engine.Fits(ctx, cfg, true)
}

// Refresh fetches the catalog from Hugging Face again.
func (v *Verbs) Refresh(ctx context.Context, cfg *config.Config) (string, error) {
	if err := v.engine.RefreshOffers(ctx, cfg); err != nil {
		return "", unreachable(err)
	}
	return "Refreshed the local models catalog from Hugging Face.", nil
}

// Search finds GGUF repositories on Hugging Face that match words, most downloaded first.
func (v *Verbs) Search(ctx context.Context, cfg *config.Config, words string) ([]engine.Repo, error) {
	if strings.TrimSpace(words) == "" {
		return nil, invalid("Give the words to search Hugging Face for.")
	}
	repos, err := v.engine.Search(ctx, cfg, words)
	if err != nil {
		return nil, unreachable(err)
	}
	return repos, nil
}

// Files lists the runnable builds of repo with how each fits this computer, and the license its model card names.
func (v *Verbs) Files(ctx context.Context, cfg *config.Config, repo string) ([]engine.HubBuild, string, error) {
	if repo = strings.TrimSpace(repo); repo == "" {
		return nil, "", invalid("Give a Hugging Face repository, such as one /llamacpp search finds.")
	}
	builds, err := v.engine.Files(ctx, cfg, repo)
	if err != nil {
		return nil, "", unreachable(err)
	}
	return builds, v.engine.License(ctx, cfg, repo), nil
}

// License reads the license repo's model card names, empty when it names none or cannot be read.
func (v *Verbs) License(ctx context.Context, cfg *config.Config, repo string) (string, error) {
	if repo = strings.TrimSpace(repo); repo == "" {
		return "", invalid("Give a Hugging Face repository, such as one /llamacpp search finds.")
	}
	return v.engine.License(ctx, cfg, repo), nil
}

// Servers finds the other llama.cpp servers on this computer.
func (v *Verbs) Servers(ctx context.Context, cfg *config.Config) []engine.Server {
	return v.engine.Servers(ctx, cfg)
}

// AddServer adds the llama.cpp server on port to the profile as a model provider.
func (v *Verbs) AddServer(ctx context.Context, cfg *config.Config, port int) (string, error) {
	if port < 1 || port > 65535 {
		return "", invalid("Give the port of a server /llamacpp servers found, from 1 to 65535.")
	}
	found, ok := engine.OnPort(v.engine.Servers(ctx, cfg), port)
	if !ok {
		return "", refuse(fmt.Errorf("No llama.cpp server responded on localhost port %d. See /llamacpp servers.", port))
	}
	instance, err := v.engine.AddServer(cfg, found)
	if err != nil {
		return "", refuse(err)
	}
	return fmt.Sprintf("Added %s provider %s to the profile. Select its models in /model.", found.Kind, instance.ID), nil
}

// Install starts a job that installs the best engine for this computer.
func (v *Verbs) Install(cfg *config.Config) engine.Job {
	return v.engine.Install(cfg)
}

// Download starts a job that downloads repo: the build whose files paths names, or the build that fits best when paths is empty.
func (v *Verbs) Download(cfg *config.Config, repo string, paths []string) (engine.Job, error) {
	if repo = strings.TrimSpace(repo); repo == "" {
		return engine.Job{}, invalid("Specify a Hugging Face repository to download.")
	}
	return v.engine.Download(cfg, engine.Wanted{Repo: repo, Paths: paths}), nil
}

// Use starts a job that makes model the default for new sessions, downloading a repository first and starting the server and loading
// the model as needed.
func (v *Verbs) Use(cfg *config.Config, model string) (engine.Job, error) {
	if model = strings.TrimSpace(model); model == "" {
		return engine.Job{}, invalid("Specify a model to use.")
	}
	return v.engine.Use(cfg, model), nil
}

// Choose makes the downloaded model the default for new sessions without starting the server.
func (v *Verbs) Choose(cfg *config.Config, model string) (string, error) {
	if model = strings.TrimSpace(model); model == "" {
		return "", invalid("Specify a downloaded model to choose, such as one /llamacpp models lists.")
	}
	said, err := v.engine.Choose(cfg, model)
	if err != nil {
		return "", refuse(err)
	}
	return said, nil
}

// Check starts a job that verifies the files of model against their recorded checksums.
func (v *Verbs) Check(model string) (engine.Job, error) {
	if model = strings.TrimSpace(model); model == "" {
		return engine.Job{}, invalid("Specify a downloaded model to check, such as one /llamacpp models lists.")
	}
	return v.engine.Check(model), nil
}

// Load starts a job that loads model into the server, starting the server first when it is stopped.
func (v *Verbs) Load(cfg *config.Config, model string) (engine.Job, error) {
	if model = strings.TrimSpace(model); model == "" {
		return engine.Job{}, invalid("Specify a downloaded model to load, such as one /llamacpp models lists.")
	}
	return v.engine.Warm(cfg, model), nil
}

// Unload unloads model from the server's memory.
func (v *Verbs) Unload(ctx context.Context, model string) (string, error) {
	if model = strings.TrimSpace(model); model == "" {
		return "", invalid("Specify a loaded model to unload, such as one /llamacpp status shows.")
	}
	r, ok := v.engine.Running()
	if !ok {
		return "", refuse(errors.New("Local model server is not running."))
	}
	if err := v.engine.Unload(ctx, r, model); err != nil {
		return "", refuse(err)
	}
	return "Unloaded " + model + ".", nil
}

// Delete unloads model and deletes its files.
func (v *Verbs) Delete(ctx context.Context, cfg *config.Config, model string) (string, error) {
	if model = strings.TrimSpace(model); model == "" {
		return "", invalid("Specify a downloaded model to delete, such as one /llamacpp models lists.")
	}
	found, ok := v.engine.Model(model)
	if !ok {
		return "", server.Refuse(connect.CodeNotFound, fmt.Errorf("Local model %s not found. See /llamacpp models.", model))
	}
	if err := v.engine.Delete(ctx, cfg, found.ID); err != nil {
		return "", refuse(err)
	}
	return fmt.Sprintf("Deleted %s (%s freed).", found.ID, engine.Size(found.Size)), nil
}

// Start starts a job that starts the server.
func (v *Verbs) Start(cfg *config.Config) engine.Job {
	return v.engine.Serve(cfg)
}

// Stop stops the server.
func (v *Verbs) Stop(cfg *config.Config) string {
	if !v.engine.Stop(cfg) {
		return "Local model server is not running."
	}
	return "Stopped local model server."
}

// Retry clears the startup failure of the engine backend names, so the next server start tries it again.
func (v *Verbs) Retry(backend string) (string, error) {
	b, ok := llamacpppackages.Named(backend)
	if !ok {
		return "", invalid(fmt.Sprintf("%s is not a llama.cpp engine. Engines: %s.", strs.Typed(backend), strs.And(names())))
	}
	if _, failed := v.engine.Failures()[b.Name]; !failed {
		return fmt.Sprintf("The %s engine has no startup failure to clear.", b.Title), nil
	}
	v.engine.Retry(b.Name)
	return fmt.Sprintf("Cleared the startup failure of the %s engine. The next server start tries it again.", b.Title), nil
}

// Jobs lists the jobs of this server, oldest first.
func (v *Verbs) Jobs() []engine.Job {
	return v.engine.Jobs()
}

// Pause pauses the running job id, or stops it when it is not a download, use or install job.
func (v *Verbs) Pause(id string) (string, error) {
	if id = strings.TrimSpace(id); id == "" {
		return "", invalid("Specify a job ID from /llamacpp jobs.")
	}
	j, ok := v.engine.Job(id)
	if !ok {
		return "", gone()
	}
	if !v.engine.Pause(id) {
		return "", refuse(fmt.Errorf("Job %s is not running. See /llamacpp jobs.", id))
	}
	if j.Pausable() {
		return fmt.Sprintf("Pausing job %s. Partial downloads are kept, and /llamacpp resume %s continues it.", id, id), nil
	}
	return fmt.Sprintf("Stopping job %s. /llamacpp resume %s starts it again.", id, id), nil
}

// Resume starts the paused or failed job id again under the same ID, with cfg.
func (v *Verbs) Resume(cfg *config.Config, id string) (engine.Job, error) {
	if id = strings.TrimSpace(id); id == "" {
		return engine.Job{}, invalid("Specify a job ID from /llamacpp jobs.")
	}
	j, err := v.engine.Resume(cfg, id)
	switch {
	case errors.Is(err, engine.ErrGone):
		return engine.Job{}, gone()
	case err != nil:
		return engine.Job{}, refuse(err)
	}
	return j, nil
}

// Ladder returns the engine ladder of this computer, best first, with what is installed, what failed and the package of each engine.
func (v *Verbs) Ladder() []*llamacppv1.Rung {
	return Rungs(v.engine.Ladder(), v.engine.Installed(), v.engine.Failures())
}

// Engine sets the engine new servers start on, for every profile: auto for the best working engine of this computer, or an engine
// name. It says what is left to do when that engine is not installed or the server runs on another one.
func (v *Verbs) Engine(cfg *config.Config, name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	title := "the best working engine for this computer"
	if name != llamacpppackages.Auto {
		b, ok := llamacpppackages.Named(name)
		if !ok {
			return "", invalid(fmt.Sprintf("%s is not a llama.cpp engine. Choose %s or %s.", strs.Typed(name), llamacpppackages.Auto,
				strs.Or(names())))
		}
		name, title = b.Name, "the "+b.Title+" engine"
	}
	if err := cfg.Set(llamacppconfig.Backend, name); err != nil {
		return "", refuse(err)
	}
	said := "New servers start on " + title + "."
	pick, picked := v.engine.Pick()
	r, running := v.engine.Running()
	switch {
	case !picked && name == llamacpppackages.Auto:
		said += " No engine that runs on this computer is installed. Run /llamacpp install to install one."
	case !picked:
		said += " It is not installed. Run /llamacpp install to install it."
	case running && r.Backend != pick.Backend.Name:
		said += fmt.Sprintf(" The server still runs on %s. Run /llamacpp install to restart it on %s.", r.Backend, pick.Backend.Title)
	}
	return said, nil
}

// names returns the name of every llama.cpp engine.
func names() []string {
	var out []string
	for _, b := range llamacpppackages.Backends() {
		out = append(out, b.Name)
	}
	return out
}
