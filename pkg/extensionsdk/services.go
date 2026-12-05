package extensionsdk

import (
	"context"
	"encoding/binary"
	"fmt"
	"strconv"
	"sync"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Service that answers web searches, reads pages, or both
type WebBackend struct {
	// As the web search setting names it
	Name  string
	Title string
	About string
	// Variables it needs set before it counts as set up
	Needs   []string
	Search  func(ctx context.Context, query string, limit int) ([]Hit, error)
	Extract func(ctx context.Context, urls []string, format string) ([]Page, error)
}

// One result of a search
type Hit struct {
	Title       string
	URL         string
	Description string
}

// One page read, or why it could not be
type Page struct {
	URL     string
	Title   string
	Content string
	Error   string
}

func (b WebBackend) bind() (*binding, error) {
	name, err := named("web backend", "a name", b.Name)
	if err != nil {
		return nil, err
	}
	if b.Search == nil && b.Extract == nil {
		return nil, fmt.Errorf("web backend %s neither searches nor reads pages", name)
	}
	spec := &protocolv1.WebBackend{Name: name, Title: b.Title, About: b.About, Search: b.Search != nil, Extract: b.Extract != nil,
		Needs: variables(b.Needs)}
	return &binding{noun: "web backend", key: name, spec: spec, serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
		switch asked := request.(type) {
		case *protocolv1.Search:
			if b.Search == nil {
				break
			}
			hits, err := b.Search(ctx, asked.GetQuery(), int(asked.GetLimit()))
			if err != nil {
				return nil, err
			}
			out := &protocolv1.Hits{Hits: make([]*protocolv1.Hit, len(hits))}
			for i, hit := range hits {
				out.Hits[i] = &protocolv1.Hit{Title: hit.Title, Url: hit.URL, Description: hit.Description}
			}
			return out, nil
		case *protocolv1.Extract:
			if b.Extract == nil {
				break
			}
			pages, err := b.Extract(ctx, asked.GetUrls(), asked.GetFormat())
			if err != nil {
				return nil, err
			}
			out := &protocolv1.Pages{Pages: make([]*protocolv1.Page, len(pages))}
			for i, page := range pages {
				out.Pages[i] = &protocolv1.Page{Url: page.URL, Title: page.Title, Content: page.Content, Error: page.Error}
			}
			return out, nil
		}
		return nil, unserved("web backend", name, request)
	}}, nil
}

// Store the variables of a profile can come from
type SecretStore struct {
	Name  string
	Title string
	About string
	// Values by variable of the names a profile asks for, every one it has when none are named
	Fetch func(ctx context.Context, names []string) (map[string]string, error)
}

func (s SecretStore) bind() (*binding, error) {
	name, err := named("secret store", "a name", s.Name)
	if err != nil {
		return nil, err
	}
	if s.Fetch == nil {
		return nil, fmt.Errorf("secret store %s has no fetch function", name)
	}
	spec := &protocolv1.SecretStore{Name: name, Title: s.Title, About: s.About}
	return &binding{noun: "secret store", key: name, spec: spec, serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
		asked, ok := request.(*protocolv1.SecretFetch)
		if !ok {
			return nil, unserved("secret store", name, request)
		}
		values, err := s.Fetch(ctx, asked.GetNames())
		return &protocolv1.Secrets{Values: values}, err
	}}, nil
}

// Engine that hears a wake word in 16 kHz mono speech
type WakeEngine struct {
	Name  string
	Title string
	About string
	Needs []string
	// Hears any phrase it is given, rather than those of its own model files
	Open bool
	// Detector of the wake settings, closed when icebath closes it, the engine is disposed or the extension unloads
	New func(ctx context.Context, wake Wake) (Hotword, error)
}

// Wake settings a detector is made with
type Wake struct {
	Phrase string
	// From 0 to 1, higher catching more
	Sensitivity float64
	// Frames over threshold in a row that fire
	Frames int
	// Phrases of the other profiles that listen, each heard too
	Profiles []WakePhrase
}

type WakePhrase struct {
	Profile string
	Phrase  string
}

// Detector of a wake word over frames of 16 kHz samples
type Hotword interface {
	// Samples of each frame it hears
	FrameLength() int
	// Whether the frame completes the wake word, and the phrase and profile it heard when it does
	Process(frame []int16) (fired bool, phrase, profile string, err error)
	// Forgets what it heard
	Reset() error
	Close()
}

func (e WakeEngine) bind() (*binding, error) {
	name, err := named("wake engine", "a name", e.Name)
	if err != nil {
		return nil, err
	}
	if e.New == nil {
		return nil, fmt.Errorf("wake engine %s has no function that makes its detector", name)
	}
	spec := &protocolv1.WakeEngine{Name: name, Title: e.Title, About: e.About, Open: e.Open, Needs: variables(e.Needs)}
	made := &detectors{open: map[string]Hotword{}}
	return &binding{noun: "wake engine", key: name, spec: spec, release: made.close,
		serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
			switch asked := request.(type) {
			case *protocolv1.WakeOpen:
				profiles := make([]WakePhrase, len(asked.GetProfiles()))
				for i, phrase := range asked.GetProfiles() {
					profiles[i] = WakePhrase{Profile: phrase.GetProfile(), Phrase: phrase.GetPhrase()}
				}
				detector, err := e.New(ctx, Wake{Phrase: asked.GetPhrase(), Sensitivity: asked.GetSensitivity(), Frames: int(asked.GetFrames()),
					Profiles: profiles})
				if err != nil {
					return nil, err
				}
				if detector == nil {
					return nil, fmt.Errorf("wake engine %s did not return a detector", name)
				}
				// A detector icebath refuses or stopped waiting for is never closed by icebath, so it is closed here
				frames := detector.FrameLength()
				if frames <= 0 {
					detector.Close()
					return nil, fmt.Errorf("the detector from wake engine %s has no frame length", name)
				}
				if err := ctx.Err(); err != nil {
					detector.Close()
					return nil, err
				}
				handle, ok := made.add(detector)
				if !ok {
					return nil, fmt.Errorf("wake engine %s was disposed or the extension unloaded", name)
				}
				return &protocolv1.Detector{Handle: handle, FrameLength: count(frames)}, nil
			case *protocolv1.WakeFrame:
				detector, err := made.get(asked.GetHandle())
				if err != nil {
					return nil, err
				}
				pcm := asked.GetPcm()
				frame := make([]int16, len(pcm)/2)
				for i := range frame {
					frame[i] = int16(binary.LittleEndian.Uint16(pcm[2*i:]))
				}
				fired, phrase, profile, err := detector.Process(frame)
				return &protocolv1.WakeHeard{Fired: fired, Phrase: phrase, Profile: profile}, err
			case *protocolv1.WakeReset:
				detector, err := made.get(asked.GetHandle())
				if err != nil {
					return nil, err
				}
				return nil, detector.Reset()
			case *protocolv1.WakeClose:
				detector, err := made.take(asked.GetHandle())
				if err != nil {
					return nil, err
				}
				detector.Close()
				return nil, nil
			}
			return nil, unserved("wake engine", name, request)
		}}, nil
}

// Detectors a wake engine made, by handle
type detectors struct {
	mu   sync.Mutex
	made int
	open map[string]Hotword
	// The engine was disposed or the extension unloaded, so a detector made late is closed at once
	closed bool
}

// Keeps a detector under a handle of its own, false when the detectors were closed and it was closed with them
func (d *detectors) add(detector Hotword) (string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		detector.Close()
		return "", false
	}
	d.made++
	handle := strconv.Itoa(d.made)
	d.open[handle] = detector
	return handle, true
}

func (d *detectors) get(handle string) (Hotword, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if detector, ok := d.open[handle]; ok {
		return detector, nil
	}
	return nil, wire.Unknown("no detector is open as %s", handle)
}

// Detector of the handle, no longer kept
func (d *detectors) take(handle string) (Hotword, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	detector, ok := d.open[handle]
	if !ok {
		return nil, wire.Unknown("no detector is open as %s", handle)
	}
	delete(d.open, handle)
	return detector, nil
}

// Closes every detector open
func (d *detectors) close() {
	d.mu.Lock()
	open := d.open
	d.open, d.closed = map[string]Hotword{}, true
	d.mu.Unlock()
	for _, detector := range open {
		detector.Close()
	}
}
