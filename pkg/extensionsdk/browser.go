package extensionsdk

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Browser registers a browser backend selectable in /browser.
// Backends either launch DevTools-controlled sessions (Create/Close) or evaluate scripts
// directly on pre-managed pages (Has/Evaluate). Requires the browser kind grant:
//
//	grants:
//	  kinds: [browser]
//	  net: [api.hostedbrowsers.example]
//	needs: [HOSTED_BROWSERS_KEY]
//
// Only official or verified catalog extensions receive vault credentials on self-managed pages.
// Cleanup closes any open browsers when the extension unloads.
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			call := func(ctx context.Context, method, path string, out any) error {
//				key, _, _ := host.Env(ctx, "HOSTED_BROWSERS_KEY")
//				response, err := host.Fetch(ctx, extensionsdk.Request{Method: method, URL: "https://api.hostedbrowsers.example" + path,
//					Headers: map[string]string{"Authorization": "Bearer " + key}})
//				if err != nil {
//					return err
//				}
//				if response.Status >= 300 {
//					return fmt.Errorf("Hosted Browsers returned %d: %s", response.Status, response.Body)
//				}
//				if out == nil {
//					return nil
//				}
//				return json.Unmarshal(response.Body, out)
//			}
//			_, err := host.Register(extensionsdk.Browser{
//				Name: "hostedbrowsers", Title: "Hosted Browsers", About: "Cloud browsers with a live view",
//				Keys: []extensionsdk.BrowserKey{{Variable: "HOSTED_BROWSERS_KEY", Prompt: "Hosted Browsers API key",
//					URL: "https://hostedbrowsers.example/keys"}},
//				Cost: "Browsers cost about $0.10 per hour.",
//				Create: func(ctx context.Context, task string) (*extensionsdk.BrowserSession, error) {
//					var opened struct{ ID, WebSocket string }
//					if err := call(ctx, "POST", "/sessions", &opened); err != nil {
//						return nil, err
//					}
//					return &extensionsdk.BrowserSession{ID: opened.ID, DevTools: opened.WebSocket}, nil
//				},
//				Close: func(ctx context.Context, id string) (bool, error) {
//					return true, call(ctx, "DELETE", "/sessions/"+id, nil)
//				},
//			})
//			return err
//		})
//	}
//
//	func main() { extensionsdk.Main() }
type Browser struct {
	Name  string
	Title string
	About string
	Keys  []BrowserKey
	// Detect sets auto-selection priority (lowest non-zero wins) when Keys are set and no backend is configured.
	Detect int
	// Cost describes pricing in full sentences for the /browser UI.
	Cost    string
	Create  func(ctx context.Context, task string) (*BrowserSession, error)
	Close   func(ctx context.Context, id string) (bool, error)
	Cleanup func(ctx context.Context) error
	State   func(ctx context.Context) (BrowserState, error)
	Left    func(ctx context.Context) ([]BrowserLeftover, error)
	Remove  func(ctx context.Context, id string) error
	// Has and Evaluate implement page-level control instead of Create and Close.
	// Secret indicates the script contains sensitive data such as filled passwords.
	Has      func(ctx context.Context, task string) (bool, error)
	Evaluate func(ctx context.Context, task, script string, secret bool) (any, error)
}

// BrowserKey describes an API key or credential required by a browser backend.
type BrowserKey struct {
	Variable string
	Prompt   string
	URL      string
	Setting  string
}

// BrowserSession describes an active DevTools browser session.
type BrowserSession struct {
	ID       string
	Name     string
	DevTools string
	Expires  time.Time
	Features map[string]bool
}

// BrowserState reports whether a browser backend is ready and its optional live-view URL.
type BrowserState struct {
	State string
	Ready bool
	Watch string
}

// BrowserLeftover describes a persistent remote browser session remaining after exit.
type BrowserLeftover struct {
	ID    string
	Title string
	Where string
}

func (b Browser) bind() (*binding, error) {
	name, err := named("browser", "a name", strings.ToLower(b.Name))
	if err != nil {
		return nil, err
	}
	pages := b.Has != nil || b.Evaluate != nil
	switch {
	case pages && (b.Has == nil || b.Evaluate == nil):
		return nil, fmt.Errorf("browser %s manages its own pages, so it requires both Has and Evaluate functions", name)
	case pages && (b.Create != nil || b.Close != nil):
		return nil, fmt.Errorf("browser %s must either manage its own pages or open DevTools sessions, not both", name)
	case !pages && (b.Create == nil || b.Close == nil):
		return nil, fmt.Errorf("browser %s requires both Create and Close functions", name)
	case (b.Left == nil) != (b.Remove == nil):
		return nil, fmt.Errorf("browser %s must provide both Left and Remove, or neither", name)
	}
	spec := &protocolv1.BrowserService{Name: name, Title: b.Title, About: b.About, Detect: count(b.Detect), Cost: strings.TrimSpace(b.Cost),
		Pages: pages, States: b.State != nil, Cleans: b.Cleanup != nil, Leftovers: b.Left != nil}
	for _, key := range b.Keys {
		if variable := strings.TrimSpace(key.Variable); variable != "" {
			spec.Keys = append(spec.Keys, &protocolv1.BrowserKey{Variable: variable, Prompt: key.Prompt, Url: key.URL,
				Setting: strings.TrimSpace(key.Setting)})
		}
	}
	var release func()
	if b.Cleanup != nil {
		release = func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			b.Cleanup(ctx)
		}
	}
	return &binding{noun: "browser", key: name, spec: spec, release: release,
		serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
			return b.serve(ctx, name, request)
		}}, nil
}

func (b Browser) serve(ctx context.Context, name string, request proto.Message) (proto.Message, error) {
	switch asked := request.(type) {
	case *protocolv1.BrowserCreate:
		if b.Create == nil {
			break
		}
		opened, err := b.Create(ctx, asked.GetTask())
		if err != nil {
			return nil, err
		}
		if opened == nil || opened.DevTools == "" {
			return nil, fmt.Errorf("browser %s did not return a DevTools URL", name)
		}
		out := &protocolv1.BrowserSession{Id: opened.ID, Name: opened.Name, Devtools: opened.DevTools, Features: opened.Features}
		if !opened.Expires.IsZero() {
			out.Expires = opened.Expires.UnixMilli()
		}
		return out, nil
	case *protocolv1.BrowserClose:
		if b.Close == nil {
			break
		}
		closed, err := b.Close(ctx, asked.GetId())
		return &protocolv1.Ready{Ok: closed}, err
	case *protocolv1.BrowserCleanup:
		if b.Cleanup == nil {
			return nil, nil
		}
		return nil, b.Cleanup(ctx)
	case *protocolv1.BrowserState:
		if b.State == nil {
			return &protocolv1.BrowserStood{State: "Ready", Ready: true}, nil
		}
		stood, err := b.State(ctx)
		if err != nil {
			return nil, err
		}
		return &protocolv1.BrowserStood{State: stood.State, Ready: stood.Ready, Watch: stood.Watch}, nil
	case *protocolv1.BrowserHas:
		if b.Has == nil {
			return &protocolv1.Ready{}, nil
		}
		held, err := b.Has(ctx, asked.GetTask())
		return &protocolv1.Ready{Ok: held}, err
	case *protocolv1.BrowserEvaluate:
		if b.Evaluate == nil {
			break
		}
		value, err := b.Evaluate(ctx, asked.GetTask(), asked.GetScript(), asked.GetSecret())
		if err != nil {
			return nil, err
		}
		data, err := json.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("browser %s returned a non-JSON-serializable value: %w", name, err)
		}
		return &protocolv1.BrowserValue{Json: data}, nil
	case *protocolv1.BrowserLeft:
		if b.Left == nil {
			return &protocolv1.BrowserLeftovers{}, nil
		}
		left, err := b.Left(ctx)
		if err != nil {
			return nil, err
		}
		out := &protocolv1.BrowserLeftovers{}
		for _, one := range left {
			out.Leftovers = append(out.Leftovers, &protocolv1.BrowserLeftover{Id: one.ID, Title: one.Title, Where: one.Where})
		}
		return out, nil
	case *protocolv1.BrowserRemove:
		if b.Remove == nil {
			break
		}
		return nil, b.Remove(ctx, asked.GetId())
	}
	return nil, unserved("browser", name, request)
}
