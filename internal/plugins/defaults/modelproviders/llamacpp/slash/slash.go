package slash

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const usage = "[status|models|catalog|servers|jobs|use|download|load|unload|delete|start|stop|install|check|pause|add ...]"

// catalogWait is the timeout for the initial Hugging Face catalog fetch.
const catalogWait = 90 * time.Second

// reading lists read-only subcommands permitted for restricted chat users.
var reading = []string{"status", "models", "catalog", "servers", "jobs"}

type commands struct {
	engine *engine.Engine
}

func Register(registry *slash.Registry, e *engine.Engine) {
	registry.Register(commands{engine: e})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "llamacpp", Usage: usage, Help: "Manage llama.cpp server and models", Run: c.local}}
}

// local dispatches /llamacpp subcommands against the session profile.
func (c commands) local(ctx context.Context, call *slash.Call) (string, error) {
	words := strings.Fields(call.Argument)
	verb, rest := "status", ""
	if len(words) > 0 {
		verb, rest = strings.ToLower(words[0]), strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(call.Argument), words[0]))
	}
	if slash.Helping(verb) {
		return guide, nil
	}
	if call.Commands != nil && !slices.Contains(reading, verb) {
		return "", fmt.Errorf("Only command admins can run /llamacpp %s because it modifies host state. Allowed commands: %s.", verb,
			strs.And(prefixed(reading)))
	}
	// Using a model makes it the default for new sessions and adding a server adds a model provider, which a sender who may not lower a
	// protection is refused (tools.GuardOf), as LocalModelsService and ProviderService hold them.
	if why := tools.GuardOf(ctx); why != "" && (verb == "use" || verb == "add") {
		return "", errors.New("/llamacpp " + verb + " changes the models new sessions use, so it was not run. " + why)
	}
	cfg := call.Config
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
	case "use", "download", "load", "unload", "delete", "check":
		if rest == "" {
			return slash.Answered("", slash.Wrong("llamacpp", verb+" <model>", "Specify a model after "+verb+"."))
		}
	case "pause":
		if rest == "" {
			return slash.Answered("", slash.Wrong("llamacpp", "pause <job>", "Specify a job ID from /llamacpp jobs."))
		}
	case "add":
		if _, err := strconv.Atoi(rest); err != nil {
			return slash.Answered("", slash.Wrong("llamacpp", "add <port>", "Specify a server port from /llamacpp servers."))
		}
	case "start", "stop", "install":
	default:
		return slash.Answered("", slash.Wrong("llamacpp", usage, fmt.Sprintf("Unknown /llamacpp subcommand: %s.", strs.Typed(verb))))
	}
	return c.act(ctx, cfg, verb, rest)
}

// act executes state-modifying /llamacpp subcommands.
func (c commands) act(ctx context.Context, cfg *config.Config, verb, rest string) (string, error) {
	started := func(j engine.Job) (string, error) {
		return fmt.Sprintf("%s: %s. Check progress with /llamacpp jobs.", strs.Sentence(j.Title), strs.Lower(strs.Filled(j.Phase, "started"))), nil
	}
	switch verb {
	case "use":
		return started(c.engine.Use(cfg, rest))
	case "download":
		return started(c.engine.Download(cfg, engine.Wanted{Repo: rest}))
	case "load":
		return started(c.engine.Warm(cfg, rest))
	case "check":
		return started(c.engine.Check(rest))
	case "install":
		return started(c.engine.Install(cfg))
	case "start":
		return started(c.engine.Serve(cfg))
	case "unload":
		r, ok := c.engine.Running()
		if !ok {
			return "", errors.New("Local model server is not running.")
		}
		if err := c.engine.Unload(ctx, r, rest); err != nil {
			return "", err
		}
		return "Unloaded " + rest + ".", nil
	case "delete":
		model, ok := c.engine.Model(rest)
		if !ok {
			return "", fmt.Errorf("Local model %s not found.", rest)
		}
		if err := c.engine.Delete(ctx, cfg, model.ID); err != nil {
			return "", err
		}
		return fmt.Sprintf("Deleted %s (%s freed).", model.ID, engine.Size(model.Size)), nil
	case "stop":
		if !c.engine.Stop(cfg) {
			return "Local model server is not running.", nil
		}
		return "Stopped local model server.", nil
	case "pause":
		if !c.engine.Pause(rest) {
			return "", errors.New("Job is not running. See /llamacpp jobs.")
		}
		return "Pausing job. Partial downloads are preserved.", nil
	}
	port, _ := strconv.Atoi(rest)
	if s, ok := engine.OnPort(c.engine.Servers(ctx, cfg), port); ok {
		instance, err := c.engine.AddServer(cfg, s)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Added %s provider %s to the profile. Select its models with /model.", s.Kind, instance.ID), nil
	}
	return "", fmt.Errorf("No llama.cpp server responded on localhost port %d.", port)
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
	o := c.engine.Overview(ctx, cfg)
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
			lines = append(lines, "Job: "+jobLine(j))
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
	return strings.Join(lines, "\n")
}

// catalog lists popular Hugging Face GGUF chat models with hardware fit and license details.
func (c commands) catalog(ctx context.Context, cfg *config.Config) string {
	ctx, cancel := context.WithTimeout(ctx, catalogWait)
	defer cancel()
	var lines []string
	for _, f := range c.engine.Fits(ctx, cfg, true) {
		line := fmt.Sprintf("%s (%s, %s, %s): %s", f.Offer.Repo.ID, f.Offer.Title(), f.Build.Head.Quant, engine.Size(f.Size), strs.Full(f.Why))
		if f.Offer.License != "" {
			line += " License: " + f.Offer.License + "."
		}
		if f.Needs != "" {
			line += fmt.Sprintf(" Requires llama.cpp %s or newer (update in /programs).", f.Needs)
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
	return strings.Join(lines, "\n") + "\nRun /llamacpp use <repository> to download and enable a model."
}

// servers lists discovered unmanaged llama.cpp servers.
func (c commands) servers(ctx context.Context, cfg *config.Config) string {
	found := c.engine.Servers(ctx, cfg)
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

// jobs lists active and recent background jobs, newest first.
func (c commands) jobs() string {
	all := c.engine.Jobs()
	if len(all) == 0 {
		return "No recent local model jobs."
	}
	var lines []string
	for _, j := range slices.Backward(all) {
		lines = append(lines, j.ID+": "+jobLine(j))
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

const guide = `/llamacpp manages llama.cpp on this computer.
/llamacpp status: show the engine, server, loaded models and active jobs.
/llamacpp models: list downloaded models and their context windows.
/llamacpp catalog: browse GGUF models on Hugging Face and see how well they fit.
/llamacpp servers: find other llama.cpp servers running on this computer.
/llamacpp jobs: show download and installation progress.
/llamacpp use <model or repository>: download a model if needed and make it the default for new sessions.
/llamacpp download <repository>, load <model>, unload <model>, delete <model>, check <model>: manage a model.
/llamacpp install, start, stop: manage the engine and server.
/llamacpp pause <job>: pause a download without losing progress.
/llamacpp add <port>: add a llama.cpp server as a provider for this profile.`
