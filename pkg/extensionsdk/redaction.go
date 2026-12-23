package extensionsdk

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"google.golang.org/protobuf/proto"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// RedactionPattern registers a custom secret-masking regex for logs, debug bundles, and outbound payloads.
// Requires the redaction kind grant:
//
//	grants:
//	  kinds: [redaction]
//
// Expr must be valid Go regex syntax up to 256 characters with a literal prefix of at least 3 characters.
// Only whitespace-free matches between 8 and 512 bytes are redacted.
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			_, err := host.Register(extensionsdk.RedactionPattern{Name: "build-keys", Title: "Build service API key",
//				Expr: `bld_[A-Za-z0-9]{24,}`})
//			return err
//		})
//	}
//
//	func main() { extensionsdk.Main() }
type RedactionPattern struct {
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
		return nil, fmt.Errorf("redaction pattern %s requires an expression between 1 and 256 characters", name)
	}
	compiled, err := regexp.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("redaction pattern %s has invalid regex syntax: %w", name, err)
	}
	if prefix, _ := compiled.LiteralPrefix(); len(prefix) < 3 {
		return nil, fmt.Errorf("redaction pattern %s must start with a literal prefix of at least 3 characters", name)
	}
	spec := &protocolv1.RedactionPattern{Expr: expr, Title: strings.TrimSpace(r.Title)}
	serve := func(_ context.Context, request proto.Message) (proto.Message, error) {
		return nil, unserved("redaction pattern", name, request)
	}
	return &binding{noun: "redaction pattern", key: name, spec: spec, serve: serve}, nil
}
