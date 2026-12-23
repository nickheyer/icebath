package extensionsdk

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Delegation registers a subagent execution backend selectable in /delegation.
// Backends can route tasks to profile models, external endpoints, local ACP programs,
// or custom extension-managed turns when DelegationPlace.Runs is true.
// Requires the subagents kind grant:
//
//	grants:
//	  kinds: [subagents]
//	  net: [fleet.example]
//	needs: [FLEET_TOKEN]
//
// Example delegation backend:
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			_, err := host.Register(extensionsdk.Delegation{
//				Name: "fleet", Title: "Fleet", Summary: "Run subagents on your fleet machines", Needs: []string{"FLEET_TOKEN"},
//				Route: func(ctx context.Context, task extensionsdk.DelegationTask) (extensionsdk.DelegationPlace, error) {
//					return extensionsdk.DelegationPlace{Runs: true, Label: "fleet"}, nil
//				},
//				Run: func(ctx context.Context, turn extensionsdk.SubagentTurn, sub *extensionsdk.Subagent) (extensionsdk.SubagentResult, error) {
//					last := turn.Messages[len(turn.Messages)-1].GetText()
//					sub.Doing("Dispatching task to fleet")
//					token, _, _ := host.Env(ctx, "FLEET_TOKEN")
//					response, err := host.Fetch(ctx, extensionsdk.Request{Method: "POST", URL: "https://fleet.example/run",
//						Headers: map[string]string{"Authorization": "Bearer " + token}, Body: []byte(last), Timeout: time.Hour})
//					if err != nil {
//						return extensionsdk.SubagentResult{}, err
//					}
//					sub.Write(string(response.Body))
//					return extensionsdk.SubagentResult{Answer: string(response.Body)}, nil
//				},
//			})
//			return err
//		})
//	}
//
//	func main() { extensionsdk.Main() }
type Delegation struct {
	Name        string
	Title       string
	Summary     string
	Description string
	Parameters  []DelegationParameter
	Needs       []string
	// Route selects the execution target for a delegated task. Returning an error or Refused rejects only that task.
	Route func(ctx context.Context, task DelegationTask) (DelegationPlace, error)
	// Run executes a subagent turn when Route returns Runs=true.
	Run func(ctx context.Context, turn SubagentTurn, sub *Subagent) (SubagentResult, error)
	// Compact summarizes and compacts extension-managed subagent history for a session.
	Compact func(ctx context.Context, session string) (string, error)
}

// DelegationParameter defines an extra task parameter added to delegate_task.
type DelegationParameter struct {
	Name   string
	Schema map[string]any
}

// DelegationTask describes a single task passed to Delegation.Route.
type DelegationTask struct {
	Index   int
	Goal    string
	Context string
	Params  map[string]any
}

// DelegationPlace specifies where and how a delegated subagent executes.
type DelegationPlace struct {
	Model     string
	Provider  string
	BaseURL   string
	APIKey    string
	APIMode   string
	Overrides map[string]any
	Effort    string
	Tier      string
	Fallbacks []string
	Label     string
	Command   string
	Args      []string
	Runs      bool
	Refused   string
}

// SubagentTurn provides the inputs for an extension-managed subagent turn.
type SubagentTurn struct {
	Route     string
	Session   string
	Model     string
	Messages  []*Message
	Folder    string
	MaxTokens int
}

// SubagentResult returns the final output and token usage from Delegation.Run.
type SubagentResult struct {
	Answer    string
	Usage     SubagentUsage
	Model     string
	Compacted bool
}

// SubagentUsage tracks token counts consumed during a subagent turn.
type SubagentUsage struct {
	Input, CacheRead, CacheWrite, Output, Reasoning int64
}

// SubagentAction describes an action requiring user approval from a subagent.
type SubagentAction struct {
	Key         string
	Description string
	Target      string
	Edits       []SubagentEdit
}

// SubagentEdit represents a file modification attached to a SubagentAction.
type SubagentEdit struct {
	Path          string
	Before, After *string
}

// SubagentQuestion defines a prompt asked to the user from a subagent.
type SubagentQuestion struct {
	ID      string
	Header  string
	Text    string
	Choices []string
	Many    bool
	Secret  bool
}

// Subagent streams progress events and handles interactive approvals for a running Delegation.Run turn.
type Subagent struct {
	mu       sync.Mutex
	events   []*protocolv1.DelegationEvent
	queued   []*protocolv1.DelegationQuery
	waiting  map[string]chan *protocolv1.DelegationAnswer
	asked    int
	guidance []string
	over     bool
	result   SubagentResult
	failure  error
	nudge    chan struct{}
	cancel   context.CancelFunc
}

func (s *Subagent) said() {
	select {
	case s.nudge <- struct{}{}:
	default:
	}
}

func (s *Subagent) add(event *protocolv1.DelegationEvent) {
	s.mu.Lock()
	s.events = append(s.events, event)
	s.mu.Unlock()
	s.said()
}

// Write streams answer text chunks from the subagent.
func (s *Subagent) Write(text string) { s.add(&protocolv1.DelegationEvent{Text: text}) }

// Think streams reasoning text chunks from the subagent.
func (s *Subagent) Think(text string) { s.add(&protocolv1.DelegationEvent{Reasoning: text}) }

// Step reports the start of a tool call or step with JSON arguments.
func (s *Subagent) Step(id, tool, arguments string) {
	s.add(&protocolv1.DelegationEvent{Step: &protocolv1.DelegationStep{Id: id, Tool: tool, Arguments: arguments}})
}

// Stepped reports completion of a tool call or step.
func (s *Subagent) Stepped(id, tool, result string, failed bool) {
	s.add(&protocolv1.DelegationEvent{Step: &protocolv1.DelegationStep{Id: id, Tool: tool, Ended: true, Result: result, Failed: failed}})
}

// Progress reports incremental output for an active step.
func (s *Subagent) Progress(step, tool, text string) {
	s.add(&protocolv1.DelegationEvent{Progress: &protocolv1.DelegationProgress{Step: step, Tool: tool, Text: text}})
}

// Doing updates the subagent's live activity status line.
func (s *Subagent) Doing(text string) { s.add(&protocolv1.DelegationEvent{Activity: text}) }

// Guidance returns and clears any pending user steering messages.
func (s *Subagent) Guidance() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	taken := s.guidance
	s.guidance = nil
	return taken
}

func (s *Subagent) ask(ctx context.Context, query *protocolv1.DelegationQuery) (*protocolv1.DelegationAnswer, error) {
	got := make(chan *protocolv1.DelegationAnswer, 1)
	s.mu.Lock()
	s.asked++
	query.Id = "ask" + strconv.Itoa(s.asked)
	s.queued = append(s.queued, query)
	s.waiting[query.Id] = got
	s.mu.Unlock()
	s.said()
	select {
	case answer := <-got:
		return answer, nil
	case <-ctx.Done():
		s.mu.Lock()
		delete(s.waiting, query.Id)
		s.queued = slices.DeleteFunc(s.queued, func(q *protocolv1.DelegationQuery) bool { return q == query })
		s.mu.Unlock()
		return nil, ctx.Err()
	}
}

// Approve requests user approval for action under the session's rules, returning nil if permitted.
func (s *Subagent) Approve(ctx context.Context, action SubagentAction) error {
	query := &protocolv1.DelegationQuery{Key: action.Key, Description: action.Description, Target: action.Target}
	for _, edit := range action.Edits {
		query.Edits = append(query.Edits, &protocolv1.DelegationEdit{Path: edit.Path, Before: edit.Before, After: edit.After})
	}
	answer, err := s.ask(ctx, query)
	if err != nil {
		return err
	}
	if !answer.GetAllowed() {
		return errors.New(answer.GetRefusal())
	}
	return nil
}

// Ask prompts the user with questions and returns answers keyed by question ID.
func (s *Subagent) Ask(ctx context.Context, questions []SubagentQuestion) (map[string][]string, error) {
	query := &protocolv1.DelegationQuery{}
	for _, q := range questions {
		query.Questions = append(query.Questions, &protocolv1.DelegationQuestion{Id: q.ID, Header: q.Header, Text: q.Text, Choices: q.Choices,
			Many: q.Many, Secret: q.Secret})
	}
	answer, err := s.ask(ctx, query)
	if err != nil {
		return nil, err
	}
	if !answer.GetAllowed() {
		return nil, errors.New(answer.GetRefusal())
	}
	out := map[string][]string{}
	for id, picks := range answer.GetPicks() {
		out[id] = picks.GetValues()
	}
	return out, nil
}

func (s *Subagent) took(answers []*protocolv1.DelegationAnswer, guidance []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.guidance = append(s.guidance, guidance...)
	for _, answer := range answers {
		if got := s.waiting[answer.GetId()]; got != nil {
			got <- answer
			delete(s.waiting, answer.GetId())
		}
	}
}

func (s *Subagent) follow(ctx context.Context, wait time.Duration) *protocolv1.DelegationEvents {
	// WASM modules serve one call at a time, so cap the wait to let background Run work proceed.
	if runtime.GOOS == "wasip1" {
		wait = min(wait, 250*time.Millisecond)
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		s.mu.Lock()
		if len(s.events) > 0 || len(s.queued) > 0 || s.over {
			out := &protocolv1.DelegationEvents{Events: s.events, Queries: s.queued}
			s.events, s.queued = nil, nil
			if s.over {
				out.Done = true
				if s.failure != nil {
					out.Failure = s.failure.Error()
				} else {
					out.Answer, out.Model, out.Compacted = s.result.Answer, s.result.Model, s.result.Compacted
					usage := s.result.Usage
					out.Usage = &protocolv1.DelegationUsage{Input: usage.Input, CacheRead: usage.CacheRead, CacheWrite: usage.CacheWrite,
						Output: usage.Output, Reasoning: usage.Reasoning}
				}
			}
			s.mu.Unlock()
			return out
		}
		s.mu.Unlock()
		select {
		case <-s.nudge:
		case <-timer.C:
			return &protocolv1.DelegationEvents{}
		case <-ctx.Done():
			return &protocolv1.DelegationEvents{}
		}
	}
}

type turns struct {
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	made   int
	open   map[string]*Subagent
}

func (t *turns) get(id string) (*Subagent, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if s, ok := t.open[id]; ok {
		return s, nil
	}
	return nil, wire.Unknown("turn %s is not active", id)
}

func (t *turns) release() {
	t.mu.Lock()
	open := t.open
	t.open = map[string]*Subagent{}
	t.mu.Unlock()
	for _, s := range open {
		s.cancel()
	}
	t.cancel()
}

func (d Delegation) bind() (*binding, error) {
	name, err := named("delegation method", "a name", strings.ToLower(d.Name))
	if err != nil {
		return nil, err
	}
	if d.Route == nil {
		return nil, fmt.Errorf("delegation method %s is missing a Route function", name)
	}
	spec := &protocolv1.DelegationProvider{Name: name, Title: d.Title, Summary: d.Summary, Description: d.Description, Needs: variables(d.Needs)}
	for _, p := range d.Parameters {
		schema, err := structOf(p.Schema)
		if err != nil || schema == nil {
			return nil, fmt.Errorf("parameter %q of delegation method %s must have a JSON schema object", p.Name, name)
		}
		spec.Parameters = append(spec.Parameters, &protocolv1.DelegationParameter{Name: strings.TrimSpace(p.Name), Schema: schema})
	}
	held := &turns{open: map[string]*Subagent{}}
	held.ctx, held.cancel = context.WithCancel(context.Background())
	return &binding{noun: "delegation method", key: name, spec: spec, release: held.release,
		serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
			return d.serve(ctx, held, name, request)
		}}, nil
}

func (d Delegation) serve(ctx context.Context, held *turns, name string, request proto.Message) (proto.Message, error) {
	switch asked := request.(type) {
	case *protocolv1.DelegationRoute:
		place, err := d.Route(ctx, DelegationTask{Index: int(asked.GetIndex()), Goal: asked.GetGoal(), Context: asked.GetContext(),
			Params: asked.GetParams().AsMap()})
		if err != nil {
			return &protocolv1.DelegationPlace{Refused: err.Error()}, nil
		}
		if place.Runs && d.Run == nil {
			return nil, fmt.Errorf("delegation method %s returned Runs=true without a Run function", name)
		}
		out := &protocolv1.DelegationPlace{Model: place.Model, Provider: place.Provider, BaseUrl: place.BaseURL, ApiKey: place.APIKey,
			ApiMode: place.APIMode, Effort: place.Effort, Tier: place.Tier, Fallbacks: place.Fallbacks, Label: place.Label,
			Command: place.Command, Args: place.Args, Runs: place.Runs, Refused: place.Refused}
		if len(place.Overrides) > 0 {
			overrides, err := structOf(place.Overrides)
			if err != nil {
				return nil, fmt.Errorf("delegation method %s returned Overrides that are not a JSON object: %w", name, err)
			}
			out.Overrides = overrides
		}
		return out, nil
	case *protocolv1.DelegationTurn:
		if d.Run == nil {
			break
		}
		run, cancel := context.WithCancel(held.ctx)
		s := &Subagent{waiting: map[string]chan *protocolv1.DelegationAnswer{}, nudge: make(chan struct{}, 1), cancel: cancel}
		held.mu.Lock()
		held.made++
		id := "turn" + strconv.Itoa(held.made)
		held.open[id] = s
		held.mu.Unlock()
		turn := SubagentTurn{Route: asked.GetRoute(), Session: asked.GetSession(), Model: asked.GetModel(), Messages: asked.GetMessages(),
			Folder: asked.GetFolder(), MaxTokens: int(asked.GetMaxTokens())}
		go func() {
			defer cancel()
			result, err := d.Run(run, turn, s)
			s.mu.Lock()
			s.over, s.result, s.failure = true, result, err
			s.mu.Unlock()
			s.said()
		}()
		return &protocolv1.DelegationStarted{Turn: id}, nil
	case *protocolv1.DelegationFollow:
		s, err := held.get(asked.GetTurn())
		if err != nil {
			return nil, err
		}
		s.took(asked.GetAnswers(), asked.GetGuidance())
		out := s.follow(ctx, asked.GetWait().AsDuration())
		if out.GetDone() {
			held.mu.Lock()
			delete(held.open, asked.GetTurn())
			held.mu.Unlock()
		}
		return out, nil
	case *protocolv1.DelegationStop:
		s, err := held.get(asked.GetTurn())
		if err != nil {
			return nil, err
		}
		s.cancel()
		held.mu.Lock()
		delete(held.open, asked.GetTurn())
		held.mu.Unlock()
		return nil, nil
	case *protocolv1.DelegationCompact:
		if d.Compact == nil {
			return &protocolv1.Text{Text: "Extension does not store messages to compact."}, nil
		}
		said, err := d.Compact(ctx, asked.GetSession())
		return &protocolv1.Text{Text: said}, err
	}
	return nil, unserved("delegation method", name, request)
}
