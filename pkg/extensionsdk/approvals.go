package extensionsdk

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// ApprovalTransport delivers approval prompts to users and returns their decisions
// (for example via push notifications, a pager, or an external approval service).
// Users select it in /approvals as the active channel, and it requires the approvals kind grant:
//
//	grants:
//	  kinds: [approvals]
//	  net: [approve.example]
//	needs: [APPROVE_TOKEN]
//
// If a prompt is answered elsewhere, expires, or is withdrawn when a turn ends,
// Present's context is canceled and Settled is called to clean up the UI.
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
//				Name: "approve", Title: "Approve", About: "Requests approval from your organization's approvers",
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
	Name    string
	Title   string
	About   string
	Present func(ctx context.Context, prompt ApprovalPrompt) (ApprovalAnswer, error)
	Settled func(ctx context.Context, prompt ApprovalPrompt, settlement ApprovalSettlement) error
}

// ApprovalPrompt describes an approval request presented to a user.
type ApprovalPrompt struct {
	ID          string
	Title       string
	Command     string
	Description string
	Keys        []string
	// Kind is ApprovalCommands, ApprovalCode, or ApprovalActions.
	Kind     string
	Choices  []ApprovalChoice
	Deadline time.Time
	// SmartDenied indicates the smart reviewer flagged the action as dangerous.
	SmartDenied bool
	// Edits lists file modifications proposed by the action, if any.
	Edits   []ApprovalEdit
	Session string
	Profile string
	Source  string
	digest  string
}

// ApprovalChoice defines an available response option (ApprovalOnce, ApprovalSession, ApprovalAlways, or ApprovalDeny).
type ApprovalChoice struct {
	Value string
	Label string
}

// ApprovalEdit represents a proposed file modification (Before is nil for new files, After is nil for deletions).
type ApprovalEdit struct {
	Path          string
	Before, After *string
}

// ApprovalAnswer contains the user's selected choice, identity, and optional denial reason.
type ApprovalAnswer struct {
	Choice string
	By     string
	Reason string
}

// ApprovalSettlement describes how a prompt was resolved outside this transport.
type ApprovalSettlement struct {
	How    string
	Choice string
	Where  string
}

// Approval response values.
const (
	ApprovalOnce    = "once"
	ApprovalSession = "session"
	ApprovalAlways  = "always"
	ApprovalDeny    = "deny"
)

// Approval prompt categories.
const (
	ApprovalCommands = "commands"
	ApprovalCode     = "code"
	ApprovalActions  = "actions"
)

// External approval settlement outcomes.
const (
	ApprovalElsewhere = "elsewhere"
	ApprovalExpired   = "expired"
	ApprovalWithdrawn = "withdrawn"
)

const presentWait = 250 * time.Millisecond

type showing struct {
	prompt ApprovalPrompt
	cancel context.CancelFunc
	done   chan struct{}
	answer ApprovalAnswer
	failed error
}

type shown struct {
	ctx     context.Context
	cancel  context.CancelFunc
	mu      sync.Mutex
	prompts map[string]*showing
}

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
				w.failed = fmt.Errorf("presenting approval prompt panicked: %v", p)
			}
		}()
		w.answer, w.failed = present(ctx, prompt)
	}()
	return w
}

func (s *shown) get(id string) (*showing, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.prompts[id]; w != nil {
		return w, nil
	}
	return nil, wire.Unknown("prompt %s is not active", id)
}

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

func (s *shown) release() {
	s.mu.Lock()
	s.prompts = map[string]*showing{}
	s.mu.Unlock()
	s.cancel()
}

func (s *shown) answered(ctx context.Context, w *showing, wait time.Duration) (*protocolv1.ApprovalAnswer, error) {
	// WASM modules serve one call at a time, so cap the wait to let background Present work proceed.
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
		return nil, fmt.Errorf("prompt %s answered with empty choice", w.prompt.ID)
	}
	return &protocolv1.ApprovalAnswer{Id: w.prompt.ID, Digest: w.prompt.digest, Choice: choice, By: w.answer.By, Reason: w.answer.Reason}, nil
}

func (a ApprovalTransport) bind() (*binding, error) {
	name, err := named("approval transport", "a name", strings.ToLower(a.Name))
	if err != nil {
		return nil, err
	}
	if a.Present == nil {
		return nil, fmt.Errorf("approval transport %s is missing a Present function", name)
	}
	spec := &protocolv1.ApprovalTransport{Name: name, Title: a.Title, About: a.About}
	ctx, cancel := context.WithCancel(context.Background())
	held := &shown{ctx: ctx, cancel: cancel, prompts: map[string]*showing{}}
	return &binding{noun: "approval transport", key: name, spec: spec, release: held.release,
		serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
			return a.serve(ctx, held, name, request)
		}}, nil
}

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
	return nil, unserved("approval transport", name, request)
}
