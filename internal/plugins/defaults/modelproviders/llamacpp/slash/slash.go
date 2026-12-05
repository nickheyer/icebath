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
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const usage = "[status|models|catalog|servers|jobs|use|download|load|unload|delete|start|stop|install|check|pause|add ...]"

// catalogWait is the time limit for a first read of the catalog from Hugging Face.
const catalogWait = 90 * time.Second

// Verbs that only read, which a person a chat app limits to some of its commands may run
var reading = []string{"status", "models", "catalog", "servers", "jobs"}

type commands struct {
	engine *engine.Engine
}

func Register(registry *slash.Registry, e *engine.Engine) {
	registry.Register(commands{engine: e})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "local", Usage: usage, Help: "See and run this computer's models", Run: c.local}}
}

// Runs the words after /local on the local models as the profile of the session: what stands and what fits are read by anyone, while a
// download, an install, a start of the server and the rest that use the computer are refused to a person a chat app limits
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
		return "", fmt.Errorf("Only the command admins can run /local %s here, because it uses this computer. You can run %s.", verb,
			strs.And(prefixed(reading)))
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
			return slash.Answered("", slash.Wrong("local", verb+" <model>", "Give the model after "+verb+"."))
		}
	case "pause":
		if rest == "" {
			return slash.Answered("", slash.Wrong("local", "pause <job>", "Give the job after pause, from the /local jobs list."))
		}
	case "add":
		if _, err := strconv.Atoi(rest); err != nil {
			return slash.Answered("", slash.Wrong("local", "add <port>", "Give the server's port after add, from the /local servers list."))
		}
	case "start", "stop", "install":
	default:
		return slash.Answered("", slash.Wrong("local", usage, fmt.Sprintf("%s is not a /local verb.", strs.Typed(verb))))
	}
	return c.act(ctx, cfg, verb, rest)
}

// Runs a verb that changes something: a job started, whose progress /local jobs tells, or an action done at once
func (c commands) act(ctx context.Context, cfg *config.Config, verb, rest string) (string, error) {
	started := func(j engine.Job) (string, error) {
		return fmt.Sprintf("%s: %s. /local jobs shows its progress.", strs.Sentence(j.Title), strs.Lower(strs.Filled(j.Phase, "started"))), nil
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
			return "", errors.New("The local model server is not running, so no model is loaded.")
		}
		if err := c.engine.Unload(ctx, r, rest); err != nil {
			return "", err
		}
		return rest + " was unloaded, and its memory is free.", nil
	case "delete":
		model, ok := c.engine.Model(rest)
		if !ok {
			return "", fmt.Errorf("There is no local model %s on this computer.", rest)
		}
		if err := c.engine.Delete(ctx, cfg, model.ID); err != nil {
			return "", err
		}
		return fmt.Sprintf("%s was deleted, which freed %s.", model.ID, engine.Size(model.Size)), nil
	case "stop":
		if !c.engine.Stop(cfg) {
			return "The local model server was not running.", nil
		}
		return "The local model server stopped, and its models' memory is free.", nil
	case "pause":
		if !c.engine.Pause(rest) {
			return "", errors.New("That job is not running. /local jobs lists the jobs.")
		}
		return "The job stops, and a download keeps what came down.", nil
	}
	port, _ := strconv.Atoi(rest)
	if s, ok := engine.OnPort(c.engine.Servers(ctx, cfg), port); ok {
		instance, err := c.engine.AddServer(cfg, s)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s is now a provider in the profile, named %s. Pick its models with /model.", s.Kind, instance.ID), nil
	}
	return "", fmt.Errorf("No model server answers on this computer's port %d or at OLLAMA_HOST.", port)
}

// The reading verbs as a user types them
func prefixed(verbs []string) []string {
	out := make([]string, len(verbs))
	for i, verb := range verbs {
		out[i] = "/local " + verb
	}
	return out
}

// How the local models stand: the engine, the server and what it holds, the folder, the model of new sessions and the jobs under way
func (c commands) status(ctx context.Context, cfg *config.Config) string {
	o := c.engine.Overview(ctx, cfg)
	var lines []string
	if o.Picked {
		lines = append(lines, fmt.Sprintf("Engine: %s, build %s.", o.Pick.Backend.Title, o.Pick.Version))
	} else {
		lines = append(lines, "Engine: none installed. /local install brings the one for this computer.")
	}
	switch {
	case o.Running:
		lines = append(lines, fmt.Sprintf("Server: running on port %d since %s.", o.Server.Port, o.Server.Since.Format(time.Kitchen)))
	case o.Enabled:
		lines = append(lines, "Server: stopped, and it starts when a session asks for a local model.")
	default:
		lines = append(lines, "Server: stopped. /local start starts it.")
	}
	for _, l := range o.Loaded {
		line := fmt.Sprintf("Loaded: %s, %s, a window of %dK", l.ID, engine.Size(l.Memory), max(l.Granted, l.Window)/1024)
		if l.Status != "loaded" {
			line = l.Progress.Line(l.ID)
		}
		lines = append(lines, strings.TrimSuffix(line, ".")+".")
	}
	lines = append(lines, fmt.Sprintf("Models: %d in %s, %s, with %s free on its disk.", len(o.Models), o.Folder, engine.Size(o.FolderSize),
		engine.Size(o.Free)))
	if o.Primary != "" {
		lines = append(lines, "New sessions' model: "+o.Primary+".")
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

// Models of the folder with the window each can grow to here, or why it can't be loaded
func (c commands) models() string {
	all := c.engine.Models()
	if len(all) == 0 {
		return "There is no local model on this computer. /local catalog lists those that fit it."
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
			line += fmt.Sprintf(", up to a window of %dK here", window/1024)
		} else {
			line += ", too large for this computer"
		}
		lines = append(lines, line+".")
	}
	return strings.Join(lines, "\n")
}

// catalog lists the most downloaded GGUF chat models on Hugging Face with how each fits this computer and its licence.
func (c commands) catalog(ctx context.Context, cfg *config.Config) string {
	ctx, cancel := context.WithTimeout(ctx, catalogWait)
	defer cancel()
	var lines []string
	for _, f := range c.engine.Fits(ctx, cfg, true) {
		line := fmt.Sprintf("%s (%s, %s, %s): %s", f.Offer.Repo.ID, f.Offer.Title(), f.Build.Head.Quant, engine.Size(f.Size), strs.Full(f.Why))
		if f.Offer.License != "" {
			line += " Licence: " + f.Offer.License + "."
		}
		if f.Needs != "" {
			line += fmt.Sprintf(" It needs llama.cpp %s or newer: update the engine in /programs.", f.Needs)
		}
		if f.Recommended {
			line += " The pick for this computer."
		}
		if f.Downloaded != "" {
			line += " On this computer."
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return "Hugging Face's GGUF models could not be read. Check the connection, then run /local catalog again."
	}
	return strings.Join(lines, "\n") + "\n/local use <repository> downloads the build that fits and makes it the model of new sessions."
}

// Other servers of models on this computer, and the Ollama OLLAMA_HOST names on another
func (c commands) servers(ctx context.Context, cfg *config.Config) string {
	found := c.engine.Servers(ctx, cfg)
	if len(found) == 0 {
		return "No other model server answers on this computer or at OLLAMA_HOST."
	}
	var lines []string
	for _, s := range found {
		line := s.Kind + " " + s.Where()
		switch {
		case s.Keyed:
			line += ", which asks for a key"
		case len(s.Models) > 0:
			line += ": " + strs.And(s.Models)
		}
		if s.Provider != "" {
			line += ", the provider " + s.Provider
		} else {
			line += fmt.Sprintf(". /local add %d makes it a provider", s.Port)
		}
		lines = append(lines, line+".")
	}
	return strings.Join(lines, "\n")
}

// Jobs of the server, newest first
func (c commands) jobs() string {
	all := c.engine.Jobs()
	if len(all) == 0 {
		return "No local model jobs ran recently."
	}
	var lines []string
	for _, j := range slices.Backward(all) {
		lines = append(lines, j.ID+": "+jobLine(j))
	}
	return strings.Join(lines, "\n")
}

// What a job is and how far it is, a line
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

const guide = `/local runs models on this computer with llama.cpp.
/local status: show the engine, server, loaded models and active jobs.
/local models: list downloaded models and their context windows.
/local catalog: browse the most downloaded models on Hugging Face and see how well they fit this computer.
/local servers: find other local model servers, such as LM Studio or Ollama.
/local jobs: show download and installation progress.
/local use <model or repository>: download a model if needed and make it the default for new sessions.
/local download <repository>, load <model>, unload <model>, delete <model>, check <model>: manage a model.
/local install, start, stop: manage the engine and server.
/local pause <job>: pause a download without losing progress.
/local add <port>: add a local model server as a provider for this profile.`
