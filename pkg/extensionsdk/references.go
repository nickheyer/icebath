package extensionsdk

import (
	"context"
	"fmt"
	"strings"

	"google.golang.org/protobuf/proto"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Reference registers an @prefix:<value> expansion and autocomplete provider for user messages.
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			_, err := host.Register(extensionsdk.Reference{
//				Prefix: "jira", About: "Jira issue", Example: "@jira:PROJ-12", Needs: []string{"JIRA_TOKEN"},
//				Expand: func(ctx context.Context, asked extensionsdk.Referenced) (string, error) {
//					token, _, err := host.Env(ctx, "JIRA_TOKEN")
//					if err != nil {
//						return "", err
//					}
//					response, err := host.Fetch(ctx, extensionsdk.Request{URL: "https://example.atlassian.net/rest/api/2/issue/" + asked.Value,
//						Headers: map[string]string{"Authorization": "Bearer " + token}})
//					if err != nil {
//						return "", err
//					}
//					if response.Status != 200 {
//						return "", fmt.Errorf("Jira returned %d for %s", response.Status, asked.Value)
//					}
//					return string(response.Body), nil
//				},
//				Complete: func(ctx context.Context, asked extensionsdk.Completing) ([]extensionsdk.Completion, error) {
//					return []extensionsdk.Completion{{Value: strings.ToUpper(asked.Typed), Meta: "issue"}}, nil
//				},
//			})
//			return err
//		})
//	}
//
//	func main() { extensionsdk.Main() }
//
// Manifest permissions for the extension:
//
//	grants:
//	  net: [example.atlassian.net]
//	needs: [JIRA_TOKEN]
type Reference struct {
	Prefix   string
	About    string
	Example  string
	Bare     bool
	Lines    bool
	Needs    []string
	Sign     string
	Expand   func(ctx context.Context, asked Referenced) (string, error)
	Complete func(ctx context.Context, asked Completing) ([]Completion, error)
	Match    func(ctx context.Context, asked Completing) ([]Completion, error)
}

// Referenced describes an @reference token being expanded for a user message.
type Referenced struct {
	Value          string
	SessionID      string
	Cwd, Surface   string
	Raw            string
	Start, End     int
	Chat           bool
	Window, Budget int
}

// Completing describes a partial @reference input for autocomplete or search matching.
type Completing struct {
	Typed     string
	SessionID string
	Cwd       string
	Chat      bool
	Limit     int
}

// Completion represents a single autocomplete suggestion for a reference prefix.
type Completion struct {
	Value, Display, Meta string
}

// prefixWord matches a reference prefix, compiled on first use.
var prefixWord = lazyRegexp(`^[a-z][a-z0-9_-]*$`)

func offered(values []Completion) *protocolv1.ReferenceOffers {
	out := &protocolv1.ReferenceOffers{Offers: make([]*protocolv1.ReferenceOffer, len(values))}
	for i, value := range values {
		out.Offers[i] = &protocolv1.ReferenceOffer{Value: value.Value, Display: value.Display, Meta: value.Meta}
	}
	return out
}

func (r Reference) bind() (*binding, error) {
	prefix, err := named("reference prefix", "a prefix", strings.ToLower(r.Prefix))
	if err != nil {
		return nil, err
	}
	if !prefixWord().MatchString(prefix) {
		return nil, fmt.Errorf("reference prefix %s must start with a lowercase letter followed by lowercase letters, digits, dashes, or underscores", prefix)
	}
	if r.Expand == nil {
		return nil, fmt.Errorf("reference prefix %s is missing an Expand function", prefix)
	}
	if r.Bare && (r.Lines || r.Complete != nil || r.Match != nil) {
		return nil, fmt.Errorf("bare reference prefix %s cannot define Complete, Match, or Lines", prefix)
	}
	spec := &protocolv1.Reference{Prefix: prefix, About: r.About, Example: r.Example, Bare: r.Bare, Complete: r.Complete != nil, Lines: r.Lines,
		Matches: r.Match != nil, Needs: variables(r.Needs), Sign: strings.ToLower(strings.TrimSpace(r.Sign))}
	return &binding{noun: "reference prefix", key: prefix, spec: spec, serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
		switch asked := request.(type) {
		case *protocolv1.ReferenceExpand:
			text, err := r.Expand(ctx, Referenced{Value: asked.GetValue(), SessionID: asked.GetSession(), Cwd: asked.GetCwd(),
				Surface: asked.GetSurface(), Raw: asked.GetRaw(), Start: int(asked.GetStart()), End: int(asked.GetEnd()), Chat: asked.GetChat(),
				Window: int(asked.GetWindow()), Budget: int(asked.GetBudget())})
			return &protocolv1.Text{Text: text}, err
		case *protocolv1.ReferenceComplete:
			if r.Complete == nil {
				break
			}
			values, err := r.Complete(ctx, Completing{Typed: asked.GetTyped(), SessionID: asked.GetSession(), Cwd: asked.GetCwd(),
				Chat: asked.GetChat(), Limit: int(asked.GetLimit())})
			if err != nil {
				return nil, err
			}
			return offered(values), nil
		case *protocolv1.ReferenceMatch:
			if r.Match == nil {
				break
			}
			values, err := r.Match(ctx, Completing{Typed: asked.GetTyped(), SessionID: asked.GetSession(), Cwd: asked.GetCwd(),
				Chat: asked.GetChat(), Limit: int(asked.GetLimit())})
			if err != nil {
				return nil, err
			}
			return offered(values), nil
		}
		return nil, unserved("reference prefix", prefix, request)
	}}, nil
}
