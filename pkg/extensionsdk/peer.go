package extensionsdk

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// How the extension reaches icebath, over the standard input and output of its program or the calls of its module
type link interface {
	call(ctx context.Context, request *protocolv1.Frame, result proto.Message) error
	notify(notice *protocolv1.Frame)
}

// The extension's side of the protocol: what it registered, and the requests of icebath it serves
type peer struct {
	mu       sync.Mutex
	register func(Host) error
	link     link
	info     Info
	loaded   bool
	entries  []*entry
	unload   []func() error
	// What hears the calls each fork the extension started makes of its tools, by the fork's id
	forks map[string]func(ctx context.Context, tool, arguments string)
	// Starts of forks that hear their calls under way, and the notices of forks not known yet that came meanwhile
	forking int
	early   []*protocolv1.ForkTool
	// Held through a load, so icebath loads the extension once
	loading sync.Mutex
	// Held while the set of registrations is read and sent, so the last set icebath reads is the latest
	telling sync.Mutex
}

// One registration as icebath knows it: its kind by the full name of its spec's type, its key, and its spec as it travels
type entry struct {
	kind     string
	key      string
	spec     *anypb.Any
	binding  *binding
	released bool
}

// The one extension this process is
var self = &peer{}

// Link to icebath, refused before the extension was started by Main or as a module
func (p *peer) connection() (link, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.link == nil {
		return nil, errors.New("icebath is not connected yet. Call Main from main, and reach icebath once it loaded the extension")
	}
	return p.link, nil
}

// Position of the registration of the kind and key, -1 when there is none, read under mu
func (p *peer) find(kind, key string) int {
	return slices.IndexFunc(p.entries, func(e *entry) bool { return e.kind == kind && e.key == key })
}

// Keeps one registration in the order it came, icebath told when it comes after the extension loaded
func (p *peer) add(r Registration) (*Handle, error) {
	if r == nil {
		return nil, errors.New("there is nothing to register")
	}
	b, err := r.bind()
	if err != nil {
		return nil, err
	}
	spec, err := anypb.New(b.spec)
	if err != nil {
		return nil, err
	}
	kind := string(b.spec.ProtoReflect().Descriptor().FullName())
	p.mu.Lock()
	key := b.key
	if p.find(kind, key) >= 0 {
		if !b.numbered {
			p.mu.Unlock()
			return nil, fmt.Errorf("%s %s is registered already", b.noun, key)
		}
		for n := 2; p.find(kind, key) >= 0; n++ {
			key = b.key + " " + strconv.Itoa(n)
		}
	}
	added := &entry{kind: kind, key: key, spec: spec, binding: b}
	p.entries = append(p.entries, added)
	late := p.loaded
	p.mu.Unlock()
	if late {
		p.changed()
	}
	return &Handle{peer: p, entry: added}, nil
}

// Removes a registration, letting go of what it holds, icebath told when it loaded the extension, and one removed already left as it is
func (p *peer) dispose(gone *entry) {
	p.mu.Lock()
	at := slices.Index(p.entries, gone)
	if at < 0 {
		p.mu.Unlock()
		return
	}
	p.entries = slices.Delete(p.entries, at, at+1)
	release := gone.take()
	late := p.loaded
	p.mu.Unlock()
	if release != nil {
		release()
	}
	if late {
		p.changed()
	}
}

// What lets go of what the registration holds, answered once and under mu
func (e *entry) take() func() {
	if e.released {
		return nil
	}
	e.released = true
	return e.binding.release
}

// Every registration in the order they came, read under mu
func (p *peer) registrations() *protocolv1.Registrations {
	out := &protocolv1.Registrations{Protocol: wire.Version}
	for _, e := range p.entries {
		out.Registrations = append(out.Registrations, &protocolv1.Registration{Key: e.key, Spec: e.spec})
	}
	return out
}

// Tells icebath the whole set of registrations again
func (p *peer) changed() {
	link, err := p.connection()
	if err != nil {
		return
	}
	p.telling.Lock()
	defer p.telling.Unlock()
	p.mu.Lock()
	regs := p.registrations()
	p.mu.Unlock()
	link.notify(&protocolv1.Frame{Body: &protocolv1.Frame_Changed{Changed: &protocolv1.Changed{Registrations: regs}}})
}

// Serves one request of icebath
func (p *peer) serve(ctx context.Context, frame *protocolv1.Frame) (proto.Message, error) {
	switch body := frame.GetBody().(type) {
	case *protocolv1.Frame_Load:
		return p.load(body.Load)
	case *protocolv1.Frame_Unload:
		return nil, p.unloading()
	case *protocolv1.Frame_Call:
		return p.call(ctx, body.Call)
	}
	return nil, wire.Unknown("the extension does not serve that request")
}

// Runs the register function once, answering what it registered
func (p *peer) load(load *protocolv1.Load) (*protocolv1.Registrations, error) {
	if load.GetProtocol() != wire.Version {
		return nil, fmt.Errorf("icebath speaks version %d of the protocol and this extension speaks %d. Build it again with the "+
			"extensionsdk from this icebath", load.GetProtocol(), wire.Version)
	}
	p.loading.Lock()
	defer p.loading.Unlock()
	p.mu.Lock()
	if p.loaded {
		defer p.mu.Unlock()
		return p.registrations(), nil
	}
	p.info = Info{Name: load.GetName(), Version: load.GetVersion(), Dir: load.GetDir(), Data: load.GetData(), Profile: load.GetProfile()}
	register := p.register
	p.mu.Unlock()
	if register == nil {
		return nil, errors.New("the extension registers nothing. Call extensionsdk.Register from an init function")
	}
	if err := register(&host{peer: p}); err != nil {
		// What it registered before it failed is let go of and its unload callbacks run, since icebath ends an extension that fails to load
		// and a module it ends never runs them, so a load again starts from nothing
		err = errors.Join(err, p.unloading())
		p.mu.Lock()
		p.entries = nil
		p.mu.Unlock()
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.loaded = true
	return p.registrations(), nil
}

// Lets go of what the registrations hold, such as open detectors of wake engines, then runs the unload callbacks, the last added first
func (p *peer) unloading() error {
	p.mu.Lock()
	callbacks := p.unload
	p.unload, p.forks = nil, nil
	var releases []func()
	for _, e := range p.entries {
		if release := e.take(); release != nil {
			releases = append(releases, release)
		}
	}
	p.mu.Unlock()
	for _, release := range releases {
		release()
	}
	var errs []error
	for _, fn := range slices.Backward(callbacks) {
		errs = append(errs, fn())
	}
	return errors.Join(errs...)
}

// Hands a request of icebath to the registration of its kind and key
func (p *peer) call(ctx context.Context, call *protocolv1.Call) (proto.Message, error) {
	// A fork's call of a tool is told to what the fork was started with, whatever registration icebath asks it of
	if notice := new(protocolv1.ForkTool); call.GetRequest() != nil && call.GetRequest().MessageIs(notice) {
		if err := call.GetRequest().UnmarshalTo(notice); err != nil {
			return nil, err
		}
		p.forkTool(ctx, notice)
		return nil, nil
	}
	p.mu.Lock()
	var b *binding
	if at := p.find(call.GetKind(), call.GetKey()); at >= 0 {
		b = p.entries[at].binding
	}
	p.mu.Unlock()
	if b == nil {
		return nil, wire.Unknown("the extension has no %s called %s", protoreflect.FullName(call.GetKind()).Name(), call.GetKey())
	}
	if call.GetRequest() == nil {
		return nil, wire.Unknown("the call has no request")
	}
	request, err := call.GetRequest().UnmarshalNew()
	if errors.Is(err, protoregistry.NotFound) {
		return nil, wire.Unknown("the extension does not know the request %s", call.GetRequest().GetTypeUrl())
	}
	if err != nil {
		return nil, err
	}
	return b.serve(ctx, request)
}

// Failure of a request its registration does not serve
func unserved(noun, name string, request proto.Message) error {
	return wire.Unknown("%s %s does not answer %s", noun, name, request.ProtoReflect().Descriptor().Name())
}
