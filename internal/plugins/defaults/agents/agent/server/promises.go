package server

import (
	"cmp"
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/promise"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

const (
	// Told the model whose reply only said what it will do, or ended on a step or a plan it did not take
	continueNow = "[System: Continue now. Execute the required tool calls and only send your final answer after completing the task.]"
	// Told the model whose reply ended the work on a fragment that is no answer
	fragmentNudge = "[System: Your previous message ended the turn with a fragment that is not a usable answer. If the task is unfinished, " +
		"continue it and then give the complete answer. If that fragment WAS your complete answer, send it again exactly as before.]"
	// Times in a row a reply is sent back to work before one stands as it is
	promiseRetries = 2
	// Finish reason of a reply kept as interim while the turn goes on after it was sent back to work
	sentBack = "incomplete"
)

// Sends a reply that calls no tool back to work when it only says what the model will do, ends on a step it announced, gives a plan in its
// reasoning alone or ends the work on a fragment: the reply stays in the transcript as an interim answer the user reads, the nudge goes to
// the model as a message the user is not shown, and the turn goes on. true then. At most promiseRetries times in a row, the count
// starting over once a reply stands. Sent counts them over the turn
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
		Msgf("The reply ended on %s without a tool call, asking the model to act (%d/%d)", endedOn[kind], *sent, promiseRetries)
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

// What each kind of reply sent back ended on, for the log
var endedOn = map[string]string{
	NudgePromise:  "a promise of work",
	NudgeTrailing: "a step it announced",
	NudgePlan:     "a plan that was only in its reasoning",
	NudgeFragment: "a fragment",
}

// Why a reply that calls no tool is sent back to work, and what the model is told. Empty when it stands. What the reply says is its text
// as the user reads it, or its reasoning when it shows no text. A step it announced at its end or a plan of its reasoning go back while
// Stop when stuck is on and the turn offers tools. A fragment after the turn's tools gave results while Stop when stuck is on and Continue
// after intent is not off for the model. A reply that only promises work while Continue after intent is on for it and the turn offers
// tools, one about the workspace alone where that is all it is on for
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

// Tool results the session got since the last message the model was sent as the user's, the user's own or one icebath added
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

// Names a model may give an agent that runs as a provider here when it says it starts work on one: each such kind by its name, title,
// aliases and program, and each provider of the profile of such a kind by its name, title and the program it is set to start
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
	// A kind that runs as an agent program here names the program it starts
	for _, spec := range a.providers.Specs() {
		if spec.Mode == provider.ModeACP {
			add(spec.Name, spec.DisplayName, program(spec.ProcessCommand))
			add(spec.Aliases...)
		}
	}
	for _, instance := range a.providers.Instances(settings) {
		if instance.Spec.Mode == provider.ModeACP {
			add(instance.ID, instance.Label(), program(instance.Settings.GetString(providerconfig.Command)))
		}
	}
	return names
}
