package extensionsdk

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"google.golang.org/protobuf/proto"

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Prefix a person writes after an @ in a message, such as @jira:PROJ-12, which attaches what Expand gives for the value written after it.
// icebath reads the references of every message the person writes, sends the model what each attaches after the message and tells the
// person of each that attached nothing and why; in the composer, it completes a value typed after the prefix with Complete and offers the
// references a word typed after an @ alone matches with Match. A whole extension:
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			_, err := host.Register(extensionsdk.Reference{
//				Prefix: "jira", About: "An issue of Jira", Example: "@jira:PROJ-12", Needs: []string{"JIRA_TOKEN"},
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
//						return "", fmt.Errorf("Jira answered %d for %s", response.Status, asked.Value)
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
// with a manifest that grants the host it reads and names the variable it needs:
//
//	grants:
//	  net: [example.atlassian.net]
//	needs: [JIRA_TOKEN]
type Reference struct {
	// Word after the @: a lower case letter, then lower case letters, digits, dashes and underscores
	Prefix string
	// What a reference with it attaches, a short phrase completion shows beside it
	About string
	// The prefix as a person types it, such as @jira:PROJ-12; @prefix: when empty
	Example string
	// Written alone, with no value after a colon
	Bare bool
	// Takes a line range after its value, as @file:main.go:10-20 does, which Referenced carries
	Lines bool
	// Variables it needs set before its references attach anything
	Needs []string
	// What the block it attaches holds, which marks it as icebath's own are: file, folder, git or page; any other for none of those
	Sign string
	// The text the reference attaches for the model, empty for nothing; an error says why it attaches nothing, which the person is told. A
	// text longer than the Budget it is asked with is cut to it
	Expand func(ctx context.Context, asked Referenced) (string, error)
	// Values that complete what is typed after the prefix, at most the limit; nil for a prefix that completes none. Answered within three
	// seconds, as the composer waits on it
	Complete func(ctx context.Context, asked Completing) ([]Completion, error)
	// References a word typed after an @ with no prefix matches, such as the issues whose titles hold it, each by the value written after
	// the prefix; nil for none
	Match func(ctx context.Context, asked Completing) ([]Completion, error)
}

// A reference as icebath asks for what it attaches
type Referenced struct {
	// What follows the prefix, its quotes taken off; empty for a bare prefix
	Value     string
	SessionID string
	// Folder the session works in, and the surface the person wrote on, such as tui or telegram
	Cwd, Surface string
	// The reference as the person wrote it
	Raw string
	// First and last line of the range it names, 0 for none, of a prefix with Lines
	Start, End int
	// A person wrote it in a chat app, so what it attaches is to be held to what that person may reach
	Chat bool
	// Tokens the session's model takes in at once, and the most the reference may attach
	Window, Budget int
}

// What is typed, as icebath asks what completes it or what it matches
type Completing struct {
	Typed     string
	SessionID string
	// Folder the session works in
	Cwd string
	// The person types in a chat app
	Chat  bool
	Limit int
}

// One value that completes what is typed after a prefix: what is written after its colon, what the row shows, what is shown beside it
type Completion struct {
	Value, Display, Meta string
}

// Words a prefix is written with
var prefixWord = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// Completions as the protocol carries them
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
	if !prefixWord.MatchString(prefix) {
		return nil, fmt.Errorf("reference prefix %s is not a lower case letter followed by lower case letters, digits, dashes and "+
			"underscores", prefix)
	}
	if r.Expand == nil {
		return nil, fmt.Errorf("reference prefix %s has no expand function", prefix)
	}
	if r.Bare && (r.Lines || r.Complete != nil || r.Match != nil) {
		return nil, fmt.Errorf("reference prefix %s is written alone, so it takes no value to complete, match or take lines after", prefix)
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
