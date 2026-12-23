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

	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

type link interface {
	call(ctx context.Context, request *protocolv1.Frame, result proto.Message) error
	notify(notice *protocolv1.Frame)
}

type peer struct {
	mu       sync.Mutex
	register func(Host) error
	link     link
	info     Info
	loaded   bool
	entries  []*entry
	unload   []func() error
	// Active tool-call callbacks for forked sessions, keyed by fork ID.
	forks   map[string]func(ctx context.Context, tool, arguments string)
	forking int
	early   []*protocolv1.ForkTool
	loading sync.Mutex
	// Serializes registration updates so icebath always receives the latest snapshot.
	telling sync.Mutex
}

type entry struct {
	kind     string
	key      string
	spec     *anypb.Any
	binding  *binding
	released bool
}

var self = &peer{}

func (p *peer) connection() (link, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.link == nil {
		p.link = builtinLink()
	}
	if p.link == nil {
		return nil, errors.New("icebath is not connected yet. Call Main from main and access the host after loading")
	}
	return p.link, nil
}

// find returns the index of the matching registration under p.mu, or -1 if absent.
func (p *peer) find(kind, key string) int {
	return slices.IndexFunc(p.entries, func(e *entry) bool { return e.kind == kind && e.key == key })
}

func (p *peer) add(r Registration) (*Handle, error) {
	if r == nil {
		return nil, errors.New("registration is nil")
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
			return nil, fmt.Errorf("%s %s is already registered", b.noun, key)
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

// take returns the release callback once under p.mu.
func (e *entry) take() func() {
	if e.released {
		return nil
	}
	e.released = true
	return e.binding.release
}

// registrations returns all active registrations in registration order under p.mu.
func (p *peer) registrations() *protocolv1.Registrations {
	out := &protocolv1.Registrations{Protocol: wire.Version}
	for _, e := range p.entries {
		out.Registrations = append(out.Registrations, &protocolv1.Registration{Key: e.key, Spec: e.spec})
	}
	return out
}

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

func (p *peer) serve(ctx context.Context, frame *protocolv1.Frame) (proto.Message, error) {
	switch body := frame.GetBody().(type) {
	case *protocolv1.Frame_Load:
		return p.load(body.Load)
	case *protocolv1.Frame_Unload:
		return nil, p.unloading()
	case *protocolv1.Frame_Call:
		return p.call(ctx, body.Call)
	}
	return nil, wire.Unknown("unsupported frame request")
}

func (p *peer) load(load *protocolv1.Load) (*protocolv1.Registrations, error) {
	if load.GetProtocol() != wire.Version {
		return nil, fmt.Errorf("protocol version mismatch: icebath uses %d, extension uses %d. Rebuild with matching extensionsdk",
			load.GetProtocol(), wire.Version)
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
		return nil, errors.New("extension is missing a Register callback. Call extensionsdk.Register in init")
	}
	if err := register(&host{peer: p}); err != nil {
		// Clean up partial registrations and run unload hooks since failed loads terminate the process.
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

func (p *peer) call(ctx context.Context, call *protocolv1.Call) (proto.Message, error) {
	// Fork tool-call notifications dispatch directly to the registered fork handler.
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
		return nil, wire.Unknown("extension does not define %s %q", protoreflect.FullName(call.GetKind()).Name(), call.GetKey())
	}
	if call.GetRequest() == nil {
		return nil, wire.Unknown("call request is missing")
	}
	request, err := call.GetRequest().UnmarshalNew()
	if errors.Is(err, protoregistry.NotFound) {
		return nil, wire.Unknown("unknown request type %s", call.GetRequest().GetTypeUrl())
	}
	if err != nil {
		return nil, err
	}
	return b.serve(ctx, request)
}

func unserved(noun, name string, request proto.Message) error {
	return wire.Unknown("%s %s does not handle %s", noun, name, request.ProtoReflect().Descriptor().Name())
}
