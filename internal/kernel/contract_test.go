package kernel

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"

	optionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/options/v1"
)

const (
	// contractPath is the client contract, relative to the module root.
	contractPath = "docs/FRONTEND_CONTRACT.md"
	// catalogBegin and catalogEnd are the lines around the catalog in section 5, which scripts/contract/catalog.py writes from the
	// protos.
	catalogBegin = "<!-- catalog:begin -->"
	catalogEnd   = "<!-- catalog:end -->"
	// rewriteCatalog is the command, run at the module root, that writes the catalog again from the protos.
	rewriteCatalog = "python3 -I scripts/contract/catalog.py " + contractPath
)

// catalogRow reads one catalog row: the route, the request and the response with "stream " before a side that streams, the
// idempotency level, the wait, and whether a client may send the call again to the server that took the settings folder over.
var catalogRow = regexp.MustCompile("^\\| \x60(/[A-Za-z0-9_.]+/[A-Za-z0-9_]+)\x60 \\| ((?:stream )?\x60[A-Za-z0-9_.]+\x60) \\| " +
	"((?:stream )?\x60[A-Za-z0-9_.]+\x60) \\| \x60(IDEMPOTENCY_UNKNOWN|NO_SIDE_EFFECTS|IDEMPOTENT)\x60 \\| (long|prompt|stream) \\| " +
	"(yes|no) \\| ")

// listing is one catalog row, cell by cell, without the route and the comment.
type listing struct {
	request, response, repeat, wait, restart string
}

func (l listing) String() string {
	return fmt.Sprintf("%s -> %s, %s, wait %s, restart %s", l.request, l.response, l.repeat, l.wait, l.restart)
}

// listed is the catalog row for md. A message in the service's package goes by its name inside that package, and any other message
// by its full name. The wait is "long" or "prompt" when the call option is set to that class, and otherwise "stream" for a streaming
// RPC and "prompt" for a unary RPC.
func listed(md protoreflect.MethodDescriptor) listing {
	pkg := md.ParentFile().Package()
	shown := func(message protoreflect.MessageDescriptor, streams bool) string {
		name := string(message.FullName())
		if message.ParentFile().Package() == pkg {
			name = strings.TrimPrefix(name, string(pkg)+".")
		}
		name = "\x60" + name + "\x60"
		if streams {
			name = "stream " + name
		}
		return name
	}
	l := listing{request: shown(md.Input(), md.IsStreamingClient()), response: shown(md.Output(), md.IsStreamingServer()),
		repeat: descriptorpb.MethodOptions_IDEMPOTENCY_UNKNOWN.String(), wait: "prompt", restart: "no"}
	if options, ok := md.Options().(*descriptorpb.MethodOptions); ok {
		l.repeat = options.GetIdempotencyLevel().String()
	}
	class, _ := proto.GetExtension(md.Options(), optionsv1.E_Call).(optionsv1.CallClass)
	switch {
	case class == optionsv1.CallClass_CALL_CLASS_LONG:
		l.wait = "long"
	case class == optionsv1.CallClass_CALL_CLASS_PROMPT:
		l.wait = "prompt"
	case md.IsStreamingClient() || md.IsStreamingServer():
		l.wait = "stream"
	}
	if restartable, _ := proto.GetExtension(md.Options(), optionsv1.E_Restartable).(bool); restartable {
		l.restart = "yes"
	}
	return l
}

// moduleRoot is the folder of go.mod, two folders above this test's own source file. A build that trims source paths leaves the
// working folder, which go test sets to this package's folder.
func moduleRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	here := filepath.Dir(file)
	if !ok || !filepath.IsAbs(file) {
		var err error
		if here, err = os.Getwd(); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Dir(filepath.Dir(here))
}

// TestTheContractListsEveryRPC verifies that the catalog in docs/FRONTEND_CONTRACT.md lists every RPC the composed server mounts, once
// and with the messages, the streaming sides and the method options its descriptor carries, and that it lists only RPCs the server
// mounts.
func TestTheContractListsEveryRPC(t *testing.T) {
	text, err := os.ReadFile(filepath.Join(moduleRoot(t), filepath.FromSlash(contractPath)))
	if err != nil {
		t.Fatalf("The client contract is missing: %v", err)
	}
	lines := strings.Split(string(text), "\n")
	begin, end := -1, -1
	for at, line := range lines {
		switch {
		case line == catalogBegin && begin < 0:
			begin = at
		case line == catalogBegin:
			t.Fatalf("%s:%d opens a second catalog, after the catalog at line %d.", contractPath, at+1, begin+1)
		case line == catalogEnd && end < 0:
			end = at
		case line == catalogEnd:
			t.Fatalf("%s:%d closes a second catalog, after the catalog that ends at line %d.", contractPath, at+1, end+1)
		}
	}
	if begin < 0 || end < begin {
		t.Fatalf("%s needs a %q line before a %q line around its catalog. %s writes the catalog.", contractPath, catalogBegin,
			catalogEnd, rewriteCatalog)
	}
	rows := map[string]int{}
	says := map[string]listing{}
	for at := begin + 1; at < end; at++ {
		line := lines[at]
		if !strings.HasPrefix(line, "| \x60/") {
			continue
		}
		found := catalogRow.FindStringSubmatch(line)
		if found == nil {
			t.Errorf("%s:%d starts like a catalog row, and its cells break the row format: %s", contractPath, at+1, line)
			continue
		}
		route := found[1]
		if first, twice := rows[route]; twice {
			t.Errorf("%s:%d lists %s again, after line %d.", contractPath, at+1, route, first)
			continue
		}
		rows[route] = at + 1
		says[route] = listing{request: found[2], response: found[3], repeat: found[4], wait: found[5], restart: found[6]}
	}
	mounted := map[string]bool{}
	for _, spec := range mountedMethods(t) {
		mounted[spec.Procedure] = true
		md, ok := spec.Schema.(protoreflect.MethodDescriptor)
		if !ok {
			t.Errorf("%s is mounted without a method descriptor, so no client learns its messages or options.", spec.Procedure)
			continue
		}
		want := listed(md)
		got, ok := says[spec.Procedure]
		switch {
		case !ok:
			t.Errorf("%s is mounted, and the catalog in %s does not list it. %s writes the catalog again.", spec.Procedure, contractPath,
				rewriteCatalog)
		case got != want:
			t.Errorf("%s:%d lists %s as %v, and its descriptor says %v. %s writes the catalog again.", contractPath, rows[spec.Procedure],
				spec.Procedure, got, want, rewriteCatalog)
		}
	}
	for route, line := range rows {
		if !mounted[route] {
			t.Errorf("%s:%d lists %s, which the composed server does not mount.", contractPath, line, route)
		}
	}
}
