package extensionsdk

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Browsers the agent drives, which a person picks in /browser as the place web pages open: a hosted browser service whose sessions the
// browser tools drive over the DevTools protocol (Create and Close), or a browser that holds pages of its own (Has and Evaluate), such as
// one with tools of its own. Running the agent's browsers sees every page it opens and what is typed into them, so the manifest grants the
// kind browser, which the person agrees to as the extension installs:
//
//	grants:
//	  kinds: [browser]
//	  net: [api.hostedbrowsers.example]
//	needs: [HOSTED_BROWSERS_KEY]
//
// The vault fills a saved account into a page that holds pages of its own only where the catalog lists the extension as official or
// verified. As the extension unloads, Cleanup closes every browser it still holds open. A whole extension:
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
//					return fmt.Errorf("Hosted Browsers answered %d: %s", response.Status, response.Body)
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
//				Cost: "Browsers cost about $0.10 for each hour they run.",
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
	// Value of the browser location setting that picks it, in lower case, what a person calls it, and what it offers, for the picker
	Name  string
	Title string
	About string
	// Keys it reads, which a person sets on its page in /browser
	Keys []BrowserKey
	// Picked by its keys alone when the profile chose no place for pages, the lowest first; never when zero
	Detect int
	// What a person pays for its browsers, whole sentences, shown beside it in /browser; empty for nothing said
	Cost string
	// Opens a browser for the task, answering it with its DevTools address, and closes the browser of an id, whether it closed
	Create func(ctx context.Context, task string) (*BrowserSession, error)
	Close  func(ctx context.Context, id string) (bool, error)
	// Closes every browser it opened that is still open, run as the extension unloads too; nil for a service whose browsers end on their
	// own
	Cleanup func(ctx context.Context) error
	// How it stands, whether browsers can open there now and the address a person watches its browser at, such as the live view of the
	// session open now; nil for one that is ready whenever its keys are set
	State func(ctx context.Context) (BrowserState, error)
	// Browsers left open on its service that outlive icebath, for an uninstall, and what closes one of them; both nil for a service that
	// leaves none
	Left   func(ctx context.Context) ([]BrowserLeftover, error)
	Remove func(ctx context.Context, id string) error
	// For a browser that holds pages of its own, in place of Create and Close: whether it holds a live page for the task, never opening
	// one, and the value of a script run on that page, any value encoding/json writes. Secret says the script carries a secret, such as a
	// saved password the vault fills
	Has      func(ctx context.Context, task string) (bool, error)
	Evaluate func(ctx context.Context, task, script string, secret bool) (any, error)
}

// A key a browser service reads: the variable that holds it, what the person is asked it as, the address it is had at, and the key of a
// setting of the extension that keeps it, which the variable sets over, empty for none
type BrowserKey struct {
	Variable string
	Prompt   string
	URL      string
	Setting  string
}

// A browser opened for a task: the id it is closed by, its label in the logs, the DevTools address the browser tools drive it through,
// when the service ends it, zero for no set end, and what the service turned on for it, such as proxies or stealth
type BrowserSession struct {
	ID       string
	Name     string
	DevTools string
	Expires  time.Time
	Features map[string]bool
}

// How a browser stands: in a few words, whether browsers can open there now, and the address a person watches it at
type BrowserState struct {
	State string
	Ready bool
	Watch string
}

// A browser left open on a service: what Remove closes it by, what it is and where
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
		return nil, fmt.Errorf("browser %s that holds pages of its own needs to say whether it holds one and to run scripts on it", name)
	case pages && (b.Create != nil || b.Close != nil):
		return nil, fmt.Errorf("browser %s either holds pages of its own or opens browsers driven over DevTools, not both", name)
	case !pages && (b.Create == nil || b.Close == nil):
		return nil, fmt.Errorf("browser %s needs to open browsers and to close them", name)
	case (b.Left == nil) != (b.Remove == nil):
		return nil, fmt.Errorf("browser %s that lists the browsers it left open needs to close them too", name)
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

// Serves one request of icebath to the browser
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
			return nil, fmt.Errorf("browser %s opened no browser with a DevTools address", name)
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
			return nil, fmt.Errorf("browser %s answered a value that encoding/json can't write: %w", name, err)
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
