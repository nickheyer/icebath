package slash

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	llamacppconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	llamacpppackages "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/packages"
	llamacppserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const usage = "[status|models|catalog|servers|jobs|search <words>|files <repository>|license <repository>|use <model>|choose <model>|" +
	"download <repository> [<path>...]|load <model>|unload <model>|delete <model>|check <model>|install|start|stop|pause <job>|" +
	"resume <job>|retry <engine>|refresh|engine [auto|<engine>]|add <port>]"

// catalogWait is the timeout for the initial Hugging Face catalog fetch.
const catalogWait = 90 * time.Second

// reading lists the verbs that change nothing, which a chat user whose commands are restricted may run. engine with no argument reads
// too.
var reading = []string{"status", "models", "catalog", "servers", "jobs", "search", "files", "license"}

// guarded lists the verbs that make a model the default for new sessions or add a model provider, which a sender who may not lower a
// protection is refused (tools.GuardOf), as LocalModelsService and ProviderService hold them. A resumed job may be a use job.
var guarded = []string{"use", "choose", "resume", "add"}

// bare lists the verbs that take nothing after them.
var bare = []string{"status", "models", "catalog", "servers", "jobs", "install", "start", "stop", "refresh"}

type commands struct {
	engine *engine.Engine
	verbs  *llamacppserver.Verbs
}

func Register(registry *slash.Registry, e *engine.Engine, verbs *llamacppserver.Verbs) {
	registry.Register(commands{engine: e, verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "llamacpp", Usage: usage, Help: "Manage llama.cpp server and models", Run: c.local}}
}

// local dispatches /llamacpp subcommands against the session profile.
func (c commands) local(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return "", err
	}
	verb := "status"
	if len(words) > 0 {
		verb, words = strings.ToLower(words[0].Text), words[1:]
	}
	if slash.Helping(verb) || slash.Asked(words, 0) {
		return guide, nil
	}
	given, err := slash.Parse("llamacpp", verb, usage, slash.Options{}, call.Argument, words)
	if err != nil {
		return slash.Answered("", err)
	}
	reads := slices.Contains(reading, verb) || verb == "engine" && len(given.Words) == 0
	if call.Commands != nil && !reads {
		return "", fmt.Errorf("Only command admins can run /llamacpp %s because it changes local models on the server's computer. "+
			"Allowed commands: %s.", strs.Typed(verb), strs.And(prefixed(reading)))
	}
	if why := tools.GuardOf(ctx); why != "" && slices.Contains(guarded, verb) {
		return "", errors.New("/llamacpp " + verb + " changes the models new sessions use, so it was not run. " + why)
	}
	return slash.Answered(c.run(ctx, call.Config, verb, given))
}

// run executes one /llamacpp verb with the words given after it.
func (c commands) run(ctx context.Context, cfg *config.Config, verb string, given slash.Given) (string, error) {
	if slices.Contains(bare, verb) && len(given.Words) > 0 {
		return "", slash.Wrong("llamacpp", verb, "/llamacpp "+verb+" takes nothing after it.")
	}
	switch verb {
	case "status":
		return c.status(ctx, cfg), nil
	case "models":
		return c.models(), nil
	case "catalog":
		return c.catalog(ctx, cfg), nil
	case "servers":
		return c.servers(ctx, cfg), nil
	case "jobs":
		return c.jobs(), nil
	case "search":
		words := given.Rest(0)
		if words == "" {
			return "", slash.Wrong("llamacpp", "search <words>", "Give the words to search Hugging Face for.")
		}
		return c.search(ctx, cfg, words)
	case "files":
		repo, err := one(given, "files <repository>", "Give one Hugging Face repository, such as one /llamacpp search finds.")
		if err != nil {
			return "", err
		}
		return c.files(ctx, cfg, repo)
	case "license":
		repo, err := one(given, "license <repository>", "Give one Hugging Face repository, such as one /llamacpp search finds.")
		if err != nil {
			return "", err
		}
		return c.license(ctx, cfg, repo)
	case "use":
		model, err := one(given, "use <model>", "Specify a model from /llamacpp models, or a Hugging Face repository to download first.")
		if err != nil {
			return "", err
		}
		return started(c.verbs.Use(cfg, model))
	case "choose":
		model, err := one(given, "choose <model>", "Specify a downloaded model from /llamacpp models.")
		if err != nil {
			return "", err
		}
		return c.verbs.Choose(cfg, model)
	case "download":
		if len(given.Words) == 0 {
			return "", slash.Wrong("llamacpp", "download <repository> [<path>...]",
				"Specify a Hugging Face repository, and the paths of one build from /llamacpp files <repository> to choose it.")
		}
		return started(c.verbs.Download(cfg, given.Words[0], given.Words[1:]))
	case "load":
		model, err := one(given, "load <model>", "Specify a downloaded model from /llamacpp models.")
		if err != nil {
			return "", err
		}
		return started(c.verbs.Load(cfg, model))
	case "unload":
		model, err := one(given, "unload <model>", "Specify a loaded model from /llamacpp status.")
		if err != nil {
			return "", err
		}
		return c.verbs.Unload(ctx, model)
	case "delete":
		model, err := one(given, "delete <model>", "Specify a downloaded model from /llamacpp models.")
		if err != nil {
			return "", err
		}
		return c.verbs.Delete(ctx, cfg, model)
	case "check":
		model, err := one(given, "check <model>", "Specify a downloaded model from /llamacpp models.")
		if err != nil {
			return "", err
		}
		return started(c.verbs.Check(model))
	case "install":
		return started(c.verbs.Install(cfg), nil)
	case "start":
		return started(c.verbs.Start(cfg), nil)
	case "stop":
		return c.verbs.Stop(cfg), nil
	case "pause":
		id, err := one(given, "pause <job>", "Specify a job ID from /llamacpp jobs.")
		if err != nil {
			return "", err
		}
		return c.verbs.Pause(id)
	case "resume":
		id, err := one(given, "resume <job>", "Specify a paused or failed job ID from /llamacpp jobs.")
		if err != nil {
			return "", err
		}
		return started(c.verbs.Resume(cfg, id))
	case "retry":
		backend, err := one(given, "retry <engine>", "Specify an engine whose start failed, from /llamacpp engine.")
		if err != nil {
			return "", err
		}
		return c.verbs.Retry(backend)
	case "refresh":
		return c.verbs.Refresh(ctx, cfg)
	case "engine":
		switch len(given.Words) {
		case 0:
			return c.engines(cfg), nil
		case 1:
			return c.verbs.Engine(cfg, given.Words[0])
		}
		return "", slash.Wrong("llamacpp", "engine [auto|<engine>]", "Give one engine name from /llamacpp engine, or auto.")
	case "add":
		text, err := one(given, "add <port>", "Specify a server port from /llamacpp servers.")
		if err != nil {
			return "", err
		}
		port, err := strconv.Atoi(text)
		if err != nil {
			return "", slash.Wrong("llamacpp", "add <port>", strs.Typed(text)+" is not a port. Specify a server port from /llamacpp servers.")
		}
		return c.verbs.AddServer(ctx, cfg, port)
	}
	return "", slash.Wrong("llamacpp", usage, fmt.Sprintf("Unknown /llamacpp subcommand: %s.", strs.Typed(verb)))
}

// one returns the single word given after a verb, or a usage error for form that says why.
func one(given slash.Given, form, why string) (string, error) {
	if len(given.Words) != 1 {
		return "", slash.Wrong("llamacpp", form, why)
	}
	return given.Words[0], nil
}

// started says that a job started, or why it did not.
func started(j engine.Job, err error) (string, error) {
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Started job %s: %s. Check progress with /llamacpp jobs.", j.ID, j.Title), nil
}

// prefixed formats subcommand names with the /llamacpp prefix.
func prefixed(verbs []string) []string {
	out := make([]string, len(verbs))
	for i, verb := range verbs {
		out[i] = "/llamacpp " + verb
	}
	return out
}

// status formats an overview of the local engine, server, models, and jobs.
func (c commands) status(ctx context.Context, cfg *config.Config) string {
	o := c.verbs.Overview(ctx, cfg)
	var lines []string
	if o.Picked {
		lines = append(lines, fmt.Sprintf("Engine: %s, build %s.", o.Pick.Backend.Title, o.Pick.Version))
	} else {
		lines = append(lines, "Engine: none installed. Run /llamacpp install to install an engine.")
	}
	switch {
	case o.Running:
		lines = append(lines, fmt.Sprintf("Server: running on port %d since %s.", o.Server.Port, o.Server.Since.Format(time.Kitchen)))
	case o.Enabled:
		lines = append(lines, "Server: stopped (starts automatically when a llama.cpp model is used).")
	default:
		lines = append(lines, "Server: stopped. Run /llamacpp start to start it.")
	}
	for _, l := range o.Loaded {
		line := fmt.Sprintf("Loaded: %s, %s, %dK context", l.ID, engine.Size(l.Memory), max(l.Granted, l.Window)/1024)
		if l.Status != "loaded" {
			line = l.Progress.Line(l.ID)
		}
		lines = append(lines, strings.TrimSuffix(line, ".")+".")
	}
	lines = append(lines, fmt.Sprintf("Models: %d in %s (%s total, %s free on disk).", len(o.Models), o.Folder, engine.Size(o.FolderSize),
		engine.Size(o.Free)))
	if o.Primary != "" {
		lines = append(lines, "Default model: "+o.Primary+".")
	}
	for _, j := range o.Jobs {
		if j.State == engine.Running {
			lines = append(lines, "Job "+j.ID+": "+jobLine(j))
		}
	}
	if o.Unready != "" {
		lines = append(lines, o.Unready)
	}
	return strings.Join(lines, "\n")
}

// models lists downloaded models and their maximum supported context windows.
func (c commands) models() string {
	all := c.engine.Models()
	if len(all) == 0 {
		return "No llama.cpp models downloaded. Browse available models with /llamacpp catalog."
	}
	b := c.engine.Budget(true)
	var lines []string
	for _, m := range all {
		if m.Problem != "" {
			lines = append(lines, fmt.Sprintf("%s: %s", m.ID, m.Problem))
			continue
		}
		line := fmt.Sprintf("%s: %s", m.ID, engine.Size(m.Size))
		if window := c.engine.Reach(m, b); window > 0 {
			line += fmt.Sprintf(", up to %dK context", window/1024)
		} else {
			line += ", exceeds available memory"
		}
		lines = append(lines, line+".")
	}
	return strings.Join(lines, "\n") + "\nRun /llamacpp use <model> to make one the default for new sessions and load it, or /llamacpp " +
		"choose <model> to make it the default without loading it."
}

// catalog lists popular Hugging Face GGUF chat models with hardware fit and license details.
func (c commands) catalog(ctx context.Context, cfg *config.Config) string {
	ctx, cancel := context.WithTimeout(ctx, catalogWait)
	defer cancel()
	var lines []string
	for _, f := range c.verbs.Catalog(ctx, cfg) {
		line := fmt.Sprintf("%s (%s, %s, %s): %s", f.Offer.Repo.ID, f.Offer.Title(), f.Build.Head.Quant, engine.Size(f.Size), strs.Full(f.Why))
		if f.Offer.License != "" {
			line += " License: " + f.Offer.License + "."
		}
		if f.Needs != "" {
			line += fmt.Sprintf(" Requires llama.cpp %s or newer, which /programs update installs.", f.Needs)
		}
		if f.Recommended {
			line += " Recommended."
		}
		if f.Downloaded != "" {
			line += " Downloaded."
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return "Failed to fetch GGUF catalog from Hugging Face. Check your connection and retry /llamacpp catalog."
	}
	return strings.Join(lines, "\n") + "\nRun /llamacpp use <repository> to download and enable a model, or /llamacpp files <repository> " +
		"to choose one of its builds."
}

// servers lists discovered unmanaged llama.cpp servers.
func (c commands) servers(ctx context.Context, cfg *config.Config) string {
	found := c.verbs.Servers(ctx, cfg)
	if len(found) == 0 {
		return "No other llama.cpp servers found."
	}
	var lines []string
	for _, s := range found {
		line := s.Kind + " " + s.Where()
		switch {
		case s.Keyed:
			line += " (requires API key)"
		case len(s.Models) > 0:
			line += ": " + strs.And(s.Models)
		}
		if s.Provider != "" {
			line += ", provider " + s.Provider
		} else {
			line += fmt.Sprintf(". Run /llamacpp add %d to register", s.Port)
		}
		lines = append(lines, line+".")
	}
	return strings.Join(lines, "\n")
}

// search lists the Hugging Face repositories that match words.
func (c commands) search(ctx context.Context, cfg *config.Config, words string) (string, error) {
	repos, err := c.verbs.Search(ctx, cfg, words)
	if err != nil {
		return "", err
	}
	if len(repos) == 0 {
		return "No GGUF models found on Hugging Face matching " + words + ".", nil
	}
	var lines []string
	for _, r := range repos {
		line := fmt.Sprintf("%s: %s downloads, %s likes", r.ID, strs.Thousands(r.Downloads), strs.Thousands(r.Likes))
		if r.Gated {
			line += ", requires accepting its terms on Hugging Face"
		}
		lines = append(lines, line+".")
	}
	return strings.Join(lines, "\n") + "\nRun /llamacpp files <repository> to see its builds and how each fits this computer.", nil
}

// files lists the builds of repo, how each fits this computer, and its license.
func (c commands) files(ctx context.Context, cfg *config.Config, repo string) (string, error) {
	builds, license, err := c.verbs.Files(ctx, cfg, repo)
	if err != nil {
		return "", err
	}
	if len(builds) == 0 {
		return repo + " has no compatible GGUF model files.", nil
	}
	var lines []string
	for _, b := range builds {
		lines = append(lines, fmt.Sprintf("%s, %s, %s: %s", b.Quant, engine.Size(b.Size), strs.Lower(strs.Filled(b.Fit, "fit unknown")),
			strings.Join(b.Paths, " ")))
	}
	lines = append(lines, licensed(repo, license), "Run /llamacpp download "+repo+" <path>... with the paths of one build to download it.")
	return strings.Join(lines, "\n"), nil
}

// license says the license of repo.
func (c commands) license(ctx context.Context, cfg *config.Config, repo string) (string, error) {
	license, err := c.verbs.License(ctx, cfg, repo)
	if err != nil {
		return "", err
	}
	return licensed(repo, license), nil
}

// licensed says the license repo's model card names and where to review it.
func licensed(repo, license string) string {
	if license == "" {
		return repo + " names no license. Review huggingface.co/" + repo + " before using this model."
	}
	return "License: " + license + ". Review it on huggingface.co/" + repo + " before using this model."
}

// engines describes the engine setting and the engine ladder of this computer, with the package that installs each engine.
func (c commands) engines(cfg *config.Config) string {
	choice := cfg.GetString(llamacppconfig.Backend)
	lines := []string{"Engine: automatic, the best working engine for this computer."}
	if b, ok := llamacpppackages.Named(choice); ok {
		lines[0] = "Engine: " + b.Title + "."
	}
	for _, r := range c.verbs.Ladder() {
		line := r.GetTitle() + " (" + r.GetBackend() + ")"
		if r.GetOut() {
			line += ", cannot run here"
		}
		if r.GetInstalled() != "" {
			line += ", installed build " + r.GetInstalled()
		}
		line += "."
		if why := strs.Full(r.GetWhy()); why != "" {
			line += " " + why
		}
		if r.GetFailed() != "" {
			line += " Failed to start: " + strs.Full(r.GetFailed()) + " Run /llamacpp retry " + r.GetBackend() + " to try it again."
		}
		if r.GetPackage() != "" {
			line += " Package " + r.GetPackage() + ": /programs show " + r.GetPackage() + "."
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n") + "\nRun /llamacpp engine <name> to choose an engine, or /llamacpp engine auto for the best working " +
		"one, then /llamacpp install."
}

// jobs lists active and recent background jobs, newest first, with what each can do next.
func (c commands) jobs() string {
	all := c.verbs.Jobs()
	if len(all) == 0 {
		return "No recent local model jobs."
	}
	var lines []string
	for _, j := range slices.Backward(all) {
		line := j.ID + ": " + jobLine(j)
		switch {
		case j.Pausable():
			line += " Pause it with /llamacpp pause " + j.ID + "."
		case j.Resumable():
			line += " Resume it with /llamacpp resume " + j.ID + "."
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// jobLine formats a single-line status summary for j.
func jobLine(j engine.Job) string {
	line := j.Title + ", " + strs.Lower(strs.Filled(j.Phase, j.State))
	if j.Total > 0 && j.State == engine.Running {
		line += fmt.Sprintf(", %d%%", int(float64(j.Done)*100/float64(j.Total)))
	}
	switch {
	case j.Error != "":
		line += ". " + strs.Full(j.Error)
	case j.Detail != "":
		line += ". " + strs.Full(j.Detail)
	default:
		line += "."
	}
	return line
}

const guide = `/llamacpp manages llama.cpp on the server's computer.
/llamacpp status: show the engine, server, loaded models and active jobs.
/llamacpp models: list downloaded models and their context windows.
/llamacpp catalog: browse GGUF models on Hugging Face and see how well they fit.
/llamacpp search <words>: search Hugging Face for GGUF models.
/llamacpp files <repository>: list the builds of a repository, how each fits, and its license.
/llamacpp license <repository>: show the license of a repository.
/llamacpp refresh: fetch the catalog from Hugging Face again.
/llamacpp servers: find other llama.cpp servers running on the server's computer.
/llamacpp add <port>: add a llama.cpp server as a provider for this profile.
/llamacpp use <model or repository>: download a model if needed, make it the default for new sessions and load it.
/llamacpp choose <model>: make a downloaded model the default for new sessions without loading it.
/llamacpp download <repository> [<path>...]: download a repository, the build of the paths given or the one that fits best.
/llamacpp load <model>, unload <model>, delete <model>, check <model>: manage a downloaded model.
/llamacpp jobs: show download and installation progress.
/llamacpp pause <job>: pause a download without losing progress.
/llamacpp resume <job>: continue a paused job, or try a failed one again.
/llamacpp engine [auto|<engine>]: show the engines for this computer, or choose the one new servers start on.
/llamacpp retry <engine>: clear an engine's startup failure so it is tried again.
/llamacpp install, start, stop: install the engine, start or stop the server.`
