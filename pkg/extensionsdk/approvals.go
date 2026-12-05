package extensionsdk

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Way approval prompts reach a person and their answers come back, such as a push notification, a pager or a company's approval system,
// which a user picks as the channel of approvals in /approvals: in place of the session, or beside it with the first answer taken, and
// alone where nobody watches, such as a scheduled job whose approvals setting is Channel. A prompt comes with everything the session shows
// of it, and Present answers it with one of its choices and who answered. icebath takes an answer only for the prompt it was asked for,
// among its choices and before its deadline. It hands the channel only the kinds of approval the person lets through it, and an answer that
// lasts past that one time only where the user allows it. It can't tell whether a person or the extension itself gave an answer, so the
// manifest grants the kind approvals, which the user agrees to as the extension installs:
//
//	grants:
//	  kinds: [approvals]
//	  net: [approve.example]
//	needs: [APPROVE_TOKEN]
//
// A prompt answered elsewhere first, out of time, or withdrawn as the turn stopped ends Present's context, and Settled is told which so the
// extension takes back what it showed. A whole extension that asks a company's approval service and waits for its answer:
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			call := func(ctx context.Context, method, path string, body, out any) error {
//				token, _, _ := host.Env(ctx, "APPROVE_TOKEN")
//				data, _ := json.Marshal(body)
//				response, err := host.Fetch(ctx, extensionsdk.Request{Method: method, URL: "https://approve.example" + path,
//					Headers: map[string]string{"Authorization": "Bearer " + token}, Body: data})
//				if err != nil {
//					return err
//				}
//				if out == nil {
//					return nil
//				}
//				return json.Unmarshal(response.Body, out)
//			}
//			_, err := host.Register(extensionsdk.ApprovalTransport{
//				Name: "approve", Title: "Approve", About: "Asks the approvers of your company",
//				Present: func(ctx context.Context, prompt extensionsdk.ApprovalPrompt) (extensionsdk.ApprovalAnswer, error) {
//					if err := call(ctx, "POST", "/requests", map[string]any{"id": prompt.ID, "title": prompt.Command,
//						"detail": prompt.Description, "choices": prompt.Choices, "until": prompt.Deadline}, nil); err != nil {
//						return extensionsdk.ApprovalAnswer{}, err
//					}
//					for {
//						var state struct{ Choice, Approver, Note string }
//						if err := call(ctx, "GET", "/requests/"+prompt.ID+"?wait=30", nil, &state); err != nil {
//							return extensionsdk.ApprovalAnswer{}, err
//						}
//						if state.Choice != "" {
//							return extensionsdk.ApprovalAnswer{Choice: state.Choice, By: state.Approver, Reason: state.Note}, nil
//						}
//					}
//				},
//				Settled: func(ctx context.Context, prompt extensionsdk.ApprovalPrompt, settlement extensionsdk.ApprovalSettlement) error {
//					return call(ctx, "DELETE", "/requests/"+prompt.ID, nil, nil)
//				},
//			})
//			return err
//		})
//	}
//
//	func main() { extensionsdk.Main() }
type ApprovalTransport struct {
	// Value of the channel setting that picks it, in lower case, what a user calls it, and what it is, for the picker
	Name  string
	Title string
	About string
	// Shows the prompt to a person and waits for their answer, until ctx ends at the prompt's deadline or once it was answered elsewhere
	Present func(ctx context.Context, prompt ApprovalPrompt) (ApprovalAnswer, error)
	// Takes back what was shown of a prompt the transport did not answer. nil for a transport with nothing to take back
	Settled func(ctx context.Context, prompt ApprovalPrompt, settlement ApprovalSettlement) error
}

// A prompt to show a person, with everything the session shows of it
type ApprovalPrompt struct {
	ID string
	// Heading of a prompt that is no approval of a command, empty for the usual one. What would run or change. What it was flagged as
	Title       string
	Command     string
	Description string
	// Names a lasting answer is remembered under
	Keys []string
	// ApprovalCommands, ApprovalCode or ApprovalActions
	Kind string
	// Answers it takes, deny last, each with the words shown for it
	Choices []ApprovalChoice
	// When it stops waiting and counts as denied
	Deadline time.Time
	// The smart reviewer judged it dangerous, so allowing it overrides that verdict
	SmartDenied bool
	// Edits lists the action's file changes. It is empty when the action does not change any files
	Edits []ApprovalEdit
	// Session it is asked in, its profile, and where the session runs, such as tui or telegram
	Session string
	Profile string
	Source  string
	// Digest icebath binds the answer to with the id
	digest string
}

// One answer a prompt takes: its value, one of the ApprovalOnce, ApprovalSession, ApprovalAlways and ApprovalDeny, and the words shown for
// it
type ApprovalChoice struct {
	Value string
	Label string
}

// A change to a file an action makes: what it holds before, nil for a file not there, and what it would hold, nil for one that goes
type ApprovalEdit struct {
	Path          string
	Before, After *string
}

// What a user answered: one of the prompt's choices, who answered as the extension knows them, such as a name or an address, and what
// they said denying it
type ApprovalAnswer struct {
	Choice string
	By     string
	Reason string
}

// What became of a prompt the transport did not answer: ApprovalElsewhere, with the answer given and where, ApprovalExpired, or
// ApprovalWithdrawn
type ApprovalSettlement struct {
	How    string
	Choice string
	Where  string
}

// Answers a prompt takes
const (
	ApprovalOnce    = "once"
	ApprovalSession = "session"
	ApprovalAlways  = "always"
	ApprovalDeny    = "deny"
)

// Kinds of approval: the agent's risky commands, code a tool runs that reaches past the command checks, and actions a tool flagged
const (
	ApprovalCommands = "commands"
	ApprovalCode     = "code"
	ApprovalActions  = "actions"
)

// Ways a prompt the transport did not answer ended: answered elsewhere first, out of time, or withdrawn as the turn stopped
const (
	ApprovalElsewhere = "elsewhere"
	ApprovalExpired   = "expired"
	ApprovalWithdrawn = "withdrawn"
)

// Longest the first answer to a prompt waits for Present, so one that answers at once is answered in the same call
const presentWait = 250 * time.Millisecond

// A prompt the transport shows: Present runs on it behind icebath's calls until it answers, fails, or the prompt is taken back
type showing struct {
	prompt ApprovalPrompt
	cancel context.CancelFunc
	done   chan struct{}
	answer ApprovalAnswer
	failed error
}

// Prompts the transport shows, by their ids, until their answer was taken or they were taken back
type shown struct {
	ctx     context.Context
	cancel  context.CancelFunc
	mu      sync.Mutex
	prompts map[string]*showing
}

// Shows the prompt, Present run behind the call, letting go of prompts nobody asked about since a while past their deadline
func (s *shown) show(present func(ctx context.Context, prompt ApprovalPrompt) (ApprovalAnswer, error), prompt ApprovalPrompt) *showing {
	ctx, cancel := context.WithCancel(s.ctx)
	w := &showing{prompt: prompt, cancel: cancel, done: make(chan struct{})}
	s.mu.Lock()
	for id, old := range s.prompts {
		if time.Since(old.prompt.Deadline) > time.Hour {
			old.cancel()
			delete(s.prompts, id)
		}
	}
	if old := s.prompts[prompt.ID]; old != nil {
		old.cancel()
	}
	s.prompts[prompt.ID] = w
	s.mu.Unlock()
	go func() {
		defer close(w.done)
		defer cancel()
		defer func() {
			if p := recover(); p != nil {
				w.failed = fmt.Errorf("showing the prompt failed: %v", p)
			}
		}()
		w.answer, w.failed = present(ctx, prompt)
	}()
	return w
}

// The prompt the transport shows under the id
func (s *shown) get(id string) (*showing, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.prompts[id]; w != nil {
		return w, nil
	}
	return nil, wire.Unknown("no prompt %s is shown", id)
}

// The prompt of the id, no longer shown and its Present ended. One with the id alone when it was not shown
func (s *shown) take(id string) ApprovalPrompt {
	s.mu.Lock()
	w := s.prompts[id]
	delete(s.prompts, id)
	s.mu.Unlock()
	if w == nil {
		return ApprovalPrompt{ID: id}
	}
	w.cancel()
	return w.prompt
}

// Ends every prompt shown, as the transport is disposed or the extension unloads
func (s *shown) release() {
	s.mu.Lock()
	s.prompts = map[string]*showing{}
	s.mu.Unlock()
	s.cancel()
}

// The answer to the prompt once Present gave it, waiting up to wait. Empty while nobody answered, the prompt let go of once it is answered
func (s *shown) answered(ctx context.Context, w *showing, wait time.Duration) (*protocolv1.ApprovalAnswer, error) {
	// A module serves one call at a time, so it waits a little alone, which lets Present's own work go on meanwhile
	if runtime.GOOS == "wasip1" {
		wait = min(wait, presentWait)
	}
	timer := time.NewTimer(max(wait, 0))
	defer timer.Stop()
	select {
	case <-w.done:
	case <-timer.C:
		return &protocolv1.ApprovalAnswer{Id: w.prompt.ID, Digest: w.prompt.digest}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	s.take(w.prompt.ID)
	if w.failed != nil {
		return nil, w.failed
	}
	choice := strings.TrimSpace(w.answer.Choice)
	if choice == "" {
		return nil, fmt.Errorf("the prompt %s was answered with no choice", w.prompt.ID)
	}
	return &protocolv1.ApprovalAnswer{Id: w.prompt.ID, Digest: w.prompt.digest, Choice: choice, By: w.answer.By, Reason: w.answer.Reason}, nil
}

func (a ApprovalTransport) bind() (*binding, error) {
	name, err := named("way approvals are asked", "a name", strings.ToLower(a.Name))
	if err != nil {
		return nil, err
	}
	if a.Present == nil {
		return nil, fmt.Errorf("way %s of asking approvals has no function that shows a prompt", name)
	}
	spec := &protocolv1.ApprovalTransport{Name: name, Title: a.Title, About: a.About}
	ctx, cancel := context.WithCancel(context.Background())
	held := &shown{ctx: ctx, cancel: cancel, prompts: map[string]*showing{}}
	return &binding{noun: "way approvals are asked", key: name, spec: spec, release: held.release,
		serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
			return a.serve(ctx, held, name, request)
		}}, nil
}

// Serves one request of icebath to the transport, the answer bound to the prompt it answers
func (a ApprovalTransport) serve(ctx context.Context, held *shown, name string, request proto.Message) (proto.Message, error) {
	switch asked := request.(type) {
	case *protocolv1.ApprovalPresent:
		prompt := ApprovalPrompt{ID: asked.GetId(), Title: asked.GetTitle(), Command: asked.GetCommand(), Description: asked.GetDescription(),
			Keys: asked.GetKeys(), Kind: asked.GetKind(), Deadline: time.UnixMilli(asked.GetDeadline()), SmartDenied: asked.GetSmartDenied(),
			Session: asked.GetSession(), Profile: asked.GetProfile(), Source: asked.GetSource(), digest: asked.GetDigest()}
		for _, choice := range asked.GetChoices() {
			prompt.Choices = append(prompt.Choices, ApprovalChoice{Value: choice.GetValue(), Label: choice.GetLabel()})
		}
		for _, edit := range asked.GetEdits() {
			prompt.Edits = append(prompt.Edits, ApprovalEdit{Path: edit.GetPath(), Before: edit.Before, After: edit.After})
		}
		return held.answered(ctx, held.show(a.Present, prompt), presentWait)
	case *protocolv1.ApprovalPoll:
		w, err := held.get(asked.GetId())
		if err != nil {
			return nil, err
		}
		return held.answered(ctx, w, time.Duration(asked.GetWait())*time.Millisecond)
	case *protocolv1.ApprovalSettled:
		prompt := held.take(asked.GetId())
		if a.Settled == nil {
			return nil, nil
		}
		return nil, a.Settled(ctx, prompt, ApprovalSettlement{How: asked.GetHow(), Choice: asked.GetChoice(), Where: asked.GetWhere()})
	}
	return nil, unserved("way approvals are asked", name, request)
}
