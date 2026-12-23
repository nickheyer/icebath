package server

import (
	"cmp"
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/promise"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

const (
	// System nudge when a model promises work without calling tools.
	continueNow = "[System: Continue now. Execute the required tool calls and only send your final answer after completing the task.]"
	// System nudge when a model ends on a non-answer fragment.
	fragmentNudge = "[System: Your previous message ended the turn with a fragment that is not a usable answer. If the task is unfinished, " +
		"continue it and then give the complete answer. If that fragment WAS your complete answer, send it again exactly as before.]"
	// Max consecutive nudges before accepting a reply.
	promiseRetries = 2
	// Finish reason recorded for interim replies nudged back to work.
	sentBack = "incomplete"
)

// sendBack checks whether a toolless reply should be nudged to continue, persisting it as interim and queueing a system nudge.
func (a *Agent) sendBack(ctx context.Context, store sessions.Store, r *run, settings *config.Config, th *turning, route provider.Route,
	reply *sessionsv1.Message, asked string, history []*sessionsv1.Message, offered bool, sent *int) (bool, error) {
	if *sent >= promiseRetries {
		*sent = 0
		return false, nil
	}
	kind, nudge := a.unkept(settings, route, reply, asked, history, offered)
	if kind == "" {
		*sent = 0
		return false, nil
	}
	*sent++
	logged := log.Info()
	if kind == NudgeFragment {
		logged = log.Warn()
	}
	logged.Str("session", r.sessionID()).Str("model", route.Model).Str("kind", kind).Int("results", resultsSince(history)).
		Msgf("Reply ended on %s without a tool call, so the model is nudged (%d/%d)", endedOn(kind), *sent, promiseRetries)
	reply.FinishReason = sentBack
	words := heldInterim(r, settings, th, reply)
	if err := a.append(store, r, reply); err != nil {
		return false, err
	}
	a.interim(ctx, settings, th, route, words)
	if err := a.append(store, r, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: nudge, Display: "hidden"}); err != nil {
		return false, err
	}
	a.nudged(r, kind)
	return true, nil
}

// endedOn returns the log description of a nudge kind, or "" for a kind it does not describe.
func endedOn(kind string) string {
	switch kind {
	case NudgePromise:
		return "a promise of work"
	case NudgeTrailing:
		return "a step it announced"
	case NudgePlan:
		return "a plan that was only in its reasoning"
	case NudgeFragment:
		return "a fragment"
	}
	return ""
}

// unkept classifies a toolless reply into a nudge kind and message, or returns empty if acceptable.
func (a *Agent) unkept(settings *config.Config, route provider.Route, reply *sessionsv1.Message, asked string, history []*sessionsv1.Message,
	offered bool) (string, string) {
	scrub := transport.NewScrubber()
	shown := scrub.Feed(reply.GetText())
	hidden := scrub.Hidden()
	said := strings.TrimSpace(shown + scrub.Flush())
	thought := said == ""
	if thought {
		said = strings.TrimSpace(cmp.Or(strings.TrimSpace(reply.GetReasoning()), hidden))
	}
	if said == "" {
		return "", ""
	}
	stalls := settings.GetBool(agentconfig.StallGuards)
	mode := promise.ModeOf(settings.Get(agentconfig.IntentAck), route.Model, route.Mode == provider.ModeCodexResponses)
	results := resultsSince(history)
	switch {
	case stalls && offered && promise.Trailing(said):
		return NudgeTrailing, continueNow
	case stalls && offered && thought && promise.Planned(said):
		return NudgePlan, continueNow
	case stalls && mode != promise.Off && results > 0 && promise.Fragment(said, asked):
		return NudgeFragment, fragmentNudge
	case mode != promise.Off && offered && promise.Ack(said, asked, results, mode == promise.Workspace, a.agentNames(settings)):
		return NudgePromise, continueNow
	}
	return "", ""
}

// resultsSince counts tool results after the last user-role message.
func resultsSince(history []*sessionsv1.Message) int {
	n := 0
	for i := len(history) - 1; i >= 0; i-- {
		switch history[i].GetRole() {
		case sessionsv1.Role_ROLE_USER:
			return n
		case sessionsv1.Role_ROLE_TOOL:
			n++
		}
	}
	return n
}

// agentNames returns configured ACP provider names, titles, aliases, and commands.
func (a *Agent) agentNames(settings *config.Config) []string {
	var names []string
	add := func(more ...string) {
		for _, name := range more {
			if name = strings.TrimSpace(name); name != "" && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	program := func(command string) string {
		if command = strings.TrimSpace(command); command == "" {
			return ""
		}
		return filepath.Base(command)
	}
	// Collect ACP provider spec identifiers and process names.
	for _, spec := range a.providers.Specs() {
		if spec.Mode == provider.ModeACP || spec.ProcessCommand != "" {
			add(spec.Name, spec.DisplayName, program(spec.ProcessCommand))
			add(spec.Aliases...)
		}
	}
	for _, instance := range a.providers.Instances(settings) {
		if instance.Spec.Mode == provider.ModeACP || instance.Spec.ProcessCommand != "" {
			add(instance.ID, instance.Label(), program(instance.Settings.GetString(providerconfig.Command)))
		}
	}
	return names
}
