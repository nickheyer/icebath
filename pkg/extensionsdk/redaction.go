package extensionsdk

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"google.golang.org/protobuf/proto"

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// A pattern added to what icebath masks in its logs, its debug reports and what leaves this computer, such as the keys of a service only
// the extension knows. It runs after what icebath masks itself, so it only ever masks more, and stays in force while the extension is
// installed and on, from icebath's start on and through restarts of the extension's code. Adding one is a matter of trust, as it can hide
// parts of what icebath writes down, so the manifest grants the kind:
//
//	grants:
//	  kinds: [redaction]
//
// Expr is a regular expression of Go's syntax at most 256 characters long, every match of which starts with the same 3 characters or more,
// which icebath looks for before it runs the pattern. A match is masked only from 8 to 512 bytes long and holding no space. A pattern
// icebath refuses is listed in the doctor with why. A whole extension that masks the keys of a build service:
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			_, err := host.Register(extensionsdk.RedactionPattern{Name: "build-keys", Title: "Key of the build service",
//				Expr: `bld_[A-Za-z0-9]{24,}`})
//			return err
//		})
//	}
//
//	func main() { extensionsdk.Main() }
type RedactionPattern struct {
	// Name of the pattern among those of the extension, and what it masks as a user reads it
	Name, Title string
	Expr        string
}

func (r RedactionPattern) bind() (*binding, error) {
	name, err := named("redaction pattern", "a name", r.Name)
	if err != nil {
		return nil, err
	}
	expr := strings.TrimSpace(r.Expr)
	if expr == "" || len(expr) > 256 {
		return nil, fmt.Errorf("redaction pattern %s needs an expression of at most 256 characters", name)
	}
	compiled, err := regexp.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("redaction pattern %s is not a regular expression: %w", name, err)
	}
	if prefix, _ := compiled.LiteralPrefix(); len(prefix) < 3 {
		return nil, fmt.Errorf("every match of redaction pattern %s must start with the same 3 characters or more", name)
	}
	spec := &protocolv1.RedactionPattern{Expr: expr, Title: strings.TrimSpace(r.Title)}
	serve := func(_ context.Context, request proto.Message) (proto.Message, error) {
		return nil, unserved("redaction pattern", name, request)
	}
	return &binding{noun: "redaction pattern", key: name, spec: spec, serve: serve}, nil
}
