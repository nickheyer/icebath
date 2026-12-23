package extensionsdk

import (
	"context"
	"encoding/binary"
	"fmt"
	"strconv"
	"sync"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// WebBackend registers a web search and/or URL content extraction service.
type WebBackend struct {
	Name    string
	Title   string
	About   string
	Needs   []string
	Search  func(ctx context.Context, query string, limit int) ([]Hit, error)
	Extract func(ctx context.Context, urls []string, format string) ([]Page, error)
}

// Hit represents a single web search result.
type Hit struct {
	Title       string
	URL         string
	Description string
}

// Page represents extracted content (or an extraction error) for a URL.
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
		return nil, fmt.Errorf("web backend %s must provide Search, Extract, or both", name)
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

// SecretStore registers an external secret provider for resolving profile environment variables.
type SecretStore struct {
	Name  string
	Title string
	About string
	// Fetch resolves the requested variable names, or all available variables when names is empty.
	Fetch func(ctx context.Context, names []string) (map[string]string, error)
}

func (s SecretStore) bind() (*binding, error) {
	name, err := named("secret store", "a name", s.Name)
	if err != nil {
		return nil, err
	}
	if s.Fetch == nil {
		return nil, fmt.Errorf("secret store %s is missing a Fetch function", name)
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

// WakeEngine registers a 16 kHz mono wake-word detector backend.
type WakeEngine struct {
	Name  string
	Title string
	About string
	Needs []string
	// Open indicates the detector accepts arbitrary phrases rather than fixed model files.
	Open bool
	New  func(ctx context.Context, wake Wake) (Hotword, error)
}

// Wake configures wake-word detection parameters for WakeEngine.New.
type Wake struct {
	Phrase      string
	Sensitivity float64
	Frames      int
	Profiles    []WakePhrase
}

// WakePhrase pairs a profile name with its wake phrase.
type WakePhrase struct {
	Profile string
	Phrase  string
}

// Hotword detects wake words across fixed-length 16 kHz PCM frames.
type Hotword interface {
	FrameLength() int
	Process(frame []int16) (fired bool, phrase, profile string, err error)
	Reset() error
	Close()
}

func (e WakeEngine) bind() (*binding, error) {
	name, err := named("wake engine", "a name", e.Name)
	if err != nil {
		return nil, err
	}
	if e.New == nil {
		return nil, fmt.Errorf("wake engine %s is missing a New function", name)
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
					return nil, fmt.Errorf("wake engine %s returned a nil detector", name)
				}
				// Close detectors rejected before registration because icebath will not track them.
				frames := detector.FrameLength()
				if frames <= 0 {
					detector.Close()
					return nil, fmt.Errorf("detector from wake engine %s returned non-positive FrameLength %d", name, frames)
				}
				if err := ctx.Err(); err != nil {
					detector.Close()
					return nil, err
				}
				handle, ok := made.add(detector)
				if !ok {
					return nil, fmt.Errorf("wake engine %s was disposed or extension unloaded", name)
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

type detectors struct {
	mu     sync.Mutex
	made   int
	open   map[string]Hotword
	closed bool
}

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
	return nil, wire.Unknown("detector %s is not open", handle)
}

func (d *detectors) take(handle string) (Hotword, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	detector, ok := d.open[handle]
	if !ok {
		return nil, wire.Unknown("detector %s is not open", handle)
	}
	delete(d.open, handle)
	return detector, nil
}

func (d *detectors) close() {
	d.mu.Lock()
	open := d.open
	d.open, d.closed = map[string]Hotword{}, true
	d.mu.Unlock()
	for _, detector := range open {
		detector.Close()
	}
}
