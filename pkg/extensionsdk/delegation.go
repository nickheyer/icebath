package extensionsdk

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Way the agent's subagents run, which a user picks in /delegation as one of icebath's own. For each task the agent delegates it names
// where the subagent runs: a model or provider of the profile, an address of its own, an agent program of this computer that speaks the
// Agent Client Protocol (from an extension that runs as a program), or, with Runs, the extension itself, which then runs each turn of the
// subagent its own way, such as on another agent program or a fleet of machines: it is handed the session's messages, writes its answer, tells
// each step it takes and what the steps do, takes the guidance the user sends meanwhile, asks the user's leave and questions through
// the session, and ends with its answer and the tokens it took. Running the agent's subagents reads the tasks and context the agent hands
// them, so the manifest grants the kind subagents, which the user agrees to as the extension installs:
//
//	grants:
//	  kinds: [subagents]
//	  net: [fleet.example]
//	needs: [FLEET_TOKEN]
//
// A turn whose extension stops answering fails as a provider's failure would, naming the extension. A turn the agent stops is stopped
// here, its context ended. As the extension unloads, every turn it runs is stopped. A whole extension that runs every subagent on a
// fleet:
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			_, err := host.Register(extensionsdk.Delegation{
//				Name: "fleet", Title: "Fleet", Summary: "Run subagents on the machines of your fleet", Needs: []string{"FLEET_TOKEN"},
//				Route: func(ctx context.Context, task extensionsdk.DelegationTask) (extensionsdk.DelegationPlace, error) {
//					return extensionsdk.DelegationPlace{Runs: true, Label: "fleet"}, nil
//				},
//				Run: func(ctx context.Context, turn extensionsdk.SubagentTurn, sub *extensionsdk.Subagent) (extensionsdk.SubagentResult, error) {
//					last := turn.Messages[len(turn.Messages)-1].GetText()
//					sub.Doing("Handing the task to the fleet")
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
	// Value of the delegation method setting that picks it, in lower case, what a user calls it, and a line describing it in pickers
	Name    string
	Title   string
	Summary string
	// What it adds to the description of delegate_task, and the parameters it adds to each task, each with the JSON schema object of its
	// value, whose enum bounds the values a task may give
	Description string
	Parameters  []DelegationParameter
	// Variables it needs set before it can run
	Needs []string
	// Where the subagent of a task runs. An error, or a place with Refused, refuses that task alone
	Route func(ctx context.Context, task DelegationTask) (DelegationPlace, error)
	// Runs one turn of a subagent whose place said Runs, telling what it does through sub as it goes. nil for a way that only routes
	Run func(ctx context.Context, turn SubagentTurn, sub *Subagent) (SubagentResult, error)
	// Compacts the messages the extension keeps for a subagent's session, saying what came of it in a sentence. nil for one that keeps
	// none, which is read whole from each turn's messages
	Compact func(ctx context.Context, session string) (string, error)
}

// A parameter a way adds to the tasks of delegate_task
type DelegationParameter struct {
	Name   string
	Schema map[string]any
}

// One task of a delegate_task call: its place in the call, what the subagent is to do, what it is told, and the values the model gave the
// parameters of the way
type DelegationTask struct {
	Index   int
	Goal    string
	Context string
	Params  map[string]any
}

// Where a subagent runs, every field left empty taking what the agent that delegated runs on
type DelegationPlace struct {
	// Model and provider of the profile, an address of its own with its key and request format, fields added to every request, how hard it
	// thinks, its speed tier, and the models it falls back to, each provider:model
	Model     string
	Provider  string
	BaseURL   string
	APIKey    string
	APIMode   string
	Overrides map[string]any
	Effort    string
	Tier      string
	Fallbacks []string
	// Name of the route in the results
	Label string
	// Program of this computer that answers for the subagent over the Agent Client Protocol and its arguments, for an extension that runs
	// as a program
	Command string
	Args    []string
	// The extension runs the subagent itself with Run
	Runs bool
	// Why the task was refused, its siblings still started. Empty when it was not
	Refused string
}

// One turn of a subagent the extension runs: the route of its own it runs on, as its place labelled it, the subagent's session, the model
// asked for, the messages so far, newest last, the folder of this computer the subagent works in, and the most tokens the reply may
// hold, none when zero
type SubagentTurn struct {
	Route     string
	Session   string
	Model     string
	Messages  []*Message
	Folder    string
	MaxTokens int
}

// What a turn ended with: its answer, the tokens it took and the model that served it
type SubagentResult struct {
	Answer string
	Usage  SubagentUsage
	Model  string
	// The turn's own conversation was compacted on its own while it ran
	Compacted bool
}

// Tokens a turn took
type SubagentUsage struct {
	Input, CacheRead, CacheWrite, Output, Reasoning int64
}

// An action a subagent asks the user's leave for: the name a lasting answer is remembered under, what it is, what would run or change,
// and the changes to files it makes
type SubagentAction struct {
	Key         string
	Description string
	Target      string
	Edits       []SubagentEdit
}

// A change to a file an action makes: what it holds before, nil for a file not there, and what it would hold, nil for one that goes
type SubagentEdit struct {
	Path          string
	Before, After *string
}

// A question a subagent asks the user: its id in the set, a short heading and the question, the choices to pick from, none for one that
// takes typed text, whether many may be picked, and whether the answer is a secret
type SubagentQuestion struct {
	ID      string
	Header  string
	Text    string
	Choices []string
	Many    bool
	Secret  bool
}

// What a turn the extension runs tells icebath and asks of the user as it goes, safe to use from any goroutine of the turn
type Subagent struct {
	mu     sync.Mutex
	events []*protocolv1.DelegationEvent
	// Questions and asks of leave waiting to go to icebath, and those waiting for their answers by id
	queued  []*protocolv1.DelegationQuery
	waiting map[string]chan *protocolv1.DelegationAnswer
	asked   int
	// Guidance the user sent that the turn has not taken yet
	guidance []string
	// The turn ended: what it came to, or why it failed
	over    bool
	result  SubagentResult
	failure error
	nudge   chan struct{}
	cancel  context.CancelFunc
}

// Says something happened, ending the wait of icebath's ask under way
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

// Writes text of the turn's answer as it comes
func (s *Subagent) Write(text string) { s.add(&protocolv1.DelegationEvent{Text: text}) }

// Tells thinking of the turn as it comes
func (s *Subagent) Think(text string) { s.add(&protocolv1.DelegationEvent{Reasoning: text}) }

// Tells a step the turn began, such as a command it runs, by an id of its own, the tool and its arguments as JSON
func (s *Subagent) Step(id, tool, arguments string) {
	s.add(&protocolv1.DelegationEvent{Step: &protocolv1.DelegationStep{Id: id, Tool: tool, Arguments: arguments}})
}

// Tells what came of the step of the id once it ended, and whether it failed
func (s *Subagent) Stepped(id, tool, result string, failed bool) {
	s.add(&protocolv1.DelegationEvent{Step: &protocolv1.DelegationStep{Id: id, Tool: tool, Ended: true, Result: result, Failed: failed}})
}

// Tells what the step of the id does now, such as the last line a command printed
func (s *Subagent) Progress(step, tool, text string) {
	s.add(&protocolv1.DelegationEvent{Progress: &protocolv1.DelegationProgress{Step: step, Tool: tool, Text: text}})
}

// Tells what the turn is doing, which shows the user it is alive
func (s *Subagent) Doing(text string) { s.add(&protocolv1.DelegationEvent{Activity: text}) }

// Takes the guidance the user sent since it was last taken, each text as the subagent reads it. None when none waits
func (s *Subagent) Guidance() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	taken := s.guidance
	s.guidance = nil
	return taken
}

// Asks the query of the user through icebath and waits for the answer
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
		s.mu.Unlock()
		return nil, ctx.Err()
	}
}

// Asks the user's leave for the action as the session's rules and approvals decide it, nil when it may go ahead, otherwise why not as the
// subagent reads it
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

// Asks the user the questions, answering what they picked or typed by the id of each, none for one skipped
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

// Hands each answer to the ask waiting for it and keeps the guidance the user sent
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

// What the turn did since icebath last asked, waiting up to wait for something to happen. With the end of the turn once all it did was
// taken
func (s *Subagent) follow(ctx context.Context, wait time.Duration) *protocolv1.DelegationEvents {
	// A module serves one call at a time, so it waits a little alone, which lets the turn's own work go on meanwhile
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

// The turns a way runs now, by what icebath names them by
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
	return nil, wire.Unknown("no turn runs as %s", id)
}

// Stops every turn, as the way is disposed or the extension unloads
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
	name, err := named("way subagents run", "a name", strings.ToLower(d.Name))
	if err != nil {
		return nil, err
	}
	if d.Route == nil {
		return nil, fmt.Errorf("way %s has no function that says where subagents run", name)
	}
	spec := &protocolv1.DelegationProvider{Name: name, Title: d.Title, Summary: d.Summary, Description: d.Description, Needs: variables(d.Needs)}
	for _, p := range d.Parameters {
		schema, err := structOf(p.Schema)
		if err != nil || schema == nil {
			return nil, fmt.Errorf("the parameter %q of way %s has no JSON schema object", p.Name, name)
		}
		spec.Parameters = append(spec.Parameters, &protocolv1.DelegationParameter{Name: strings.TrimSpace(p.Name), Schema: schema})
	}
	held := &turns{open: map[string]*Subagent{}}
	held.ctx, held.cancel = context.WithCancel(context.Background())
	return &binding{noun: "way subagents run", key: name, spec: spec, release: held.release,
		serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
			return d.serve(ctx, held, name, request)
		}}, nil
}

// Serves one request of icebath to the way
func (d Delegation) serve(ctx context.Context, held *turns, name string, request proto.Message) (proto.Message, error) {
	switch asked := request.(type) {
	case *protocolv1.DelegationRoute:
		place, err := d.Route(ctx, DelegationTask{Index: int(asked.GetIndex()), Goal: asked.GetGoal(), Context: asked.GetContext(),
			Params: asked.GetParams().AsMap()})
		if err != nil {
			return &protocolv1.DelegationPlace{Refused: err.Error()}, nil
		}
		if place.Runs && d.Run == nil {
			return nil, fmt.Errorf("way %s says it runs a subagent itself and has no function that runs one", name)
		}
		out := &protocolv1.DelegationPlace{Model: place.Model, Provider: place.Provider, BaseUrl: place.BaseURL, ApiKey: place.APIKey,
			ApiMode: place.APIMode, Effort: place.Effort, Tier: place.Tier, Fallbacks: place.Fallbacks, Label: place.Label,
			Command: place.Command, Args: place.Args, Runs: place.Runs, Refused: place.Refused}
		if len(place.Overrides) > 0 {
			overrides, err := structOf(place.Overrides)
			if err != nil {
				return nil, fmt.Errorf("the request fields added by way %s are not a JSON object: %w", name, err)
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
			return &protocolv1.Text{Text: "The extension has no stored messages to compact."}, nil
		}
		said, err := d.Compact(ctx, asked.GetSession())
		return &protocolv1.Text{Text: said}, err
	}
	return nil, unserved("way subagents run", name, request)
}
