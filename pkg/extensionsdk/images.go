package extensionsdk

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// ImageService registers an image generation and optional upscaling backend under Images.
// Custom Arguments are validated against the provided JSON schema before reaching Generate.
// Input image references over 20 MB are passed as paths inside the extension's data directory.
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			_, err := host.Register(extensionsdk.ImageService{Name: "painter", Title: "Painter", Needs: []string{"PAINTER_KEY"},
//				Arguments: map[string]any{"type": "object", "properties": map[string]any{
//					"steps": map[string]any{"type": "integer", "minimum": 1, "maximum": 50, "description": "Sampling steps (higher adds detail)."},
//					"style": map[string]any{"type": "string", "enum": []any{"ink", "oil", "pixel"}, "description": "Rendering style."},
//				}},
//				Factors: []int{2, 4},
//				Generate: func(ctx context.Context, request extensionsdk.ImageRequest) (extensionsdk.Picture, error) {
//					address, cost, err := paint(ctx, host, request.Prompt, request.Arguments["steps"], request.Arguments["style"])
//					return extensionsdk.Picture{Image: address, Cost: &cost}, err
//				},
//				Upscale: func(ctx context.Context, request extensionsdk.UpscaleRequest,
//					progress func(percent float64, status string)) (extensionsdk.Picture, error) {
//					job, err := enlarge(ctx, host, request.Image, request.Factor)
//					for err == nil && !job.Done {
//						progress(job.Percent, "Painter is upscaling the image")
//						time.Sleep(2 * time.Second)
//						job, err = check(ctx, host, job.ID)
//					}
//					return extensionsdk.Picture{Image: job.URL}, err
//				}})
//			return err
//		})
//	}
//
//	func main() { extensionsdk.Main() }
type ImageService struct {
	Name       string
	Title      string
	About      string
	Needs      []string
	Edits      bool
	References int
	Models     []ImageModel
	Default    string
	Pass       bool
	// Controls lists supported creative parameters (creativity, thinking, resolution, intensity, complexity, movement).
	Controls  []string
	Style     bool
	Notes     []string
	Arguments map[string]any
	Generate  func(ctx context.Context, request ImageRequest) (Picture, error)
	Factors   []int
	Upscale   func(ctx context.Context, request UpscaleRequest, progress func(percent float64, status string)) (Picture, error)
}

// ImageModel describes a selectable model offered by an ImageService.
type ImageModel struct {
	ID    string
	Title string
	About string
}

// ImageRequest specifies inputs for ImageService.Generate.
type ImageRequest struct {
	Prompt     string
	Aspect     string
	Image      string
	References []string
	Model      string
	Upscale    *bool
	Controls   map[string]any
	Arguments  map[string]any
}

// UpscaleRequest specifies inputs for ImageService.Upscale.
type UpscaleRequest struct {
	Image  string
	Factor int
	Prompt string
	Model  string
}

// Picture contains a generated or upscaled image location (URL, data URL, or file path) and metadata.
type Picture struct {
	Image string
	Model string
	Cost  *float64
	Extra map[string]any
}

func (s ImageService) bind() (*binding, error) {
	name, err := named("image service", "a name", s.Name)
	if err != nil {
		return nil, err
	}
	switch {
	case s.Generate == nil:
		return nil, fmt.Errorf("image service %s is missing a Generate function", name)
	case (len(s.Factors) > 0) != (s.Upscale != nil):
		return nil, fmt.Errorf("image service %s requires both Factors and an Upscale function", name)
	}
	arguments, err := structOf(s.Arguments)
	if err != nil {
		return nil, fmt.Errorf("image service %s arguments must be a JSON object: %w", name, err)
	}
	spec := &protocolv1.ImageService{Name: name, Title: s.Title, About: s.About, Needs: variables(s.Needs), Edits: s.Edits,
		References: count(s.References), DefaultModel: s.Default, Pass: s.Pass, Controls: s.Controls, Style: s.Style, Notes: s.Notes,
		Arguments: arguments}
	for _, model := range s.Models {
		spec.Models = append(spec.Models, &protocolv1.ImageModel{Id: model.ID, Title: model.Title, About: model.About})
	}
	for _, factor := range s.Factors {
		spec.Factors = append(spec.Factors, count(factor))
	}
	made := &upscales{running: map[string]*upscaling{}}
	return &binding{noun: "image service", key: name, spec: spec, release: made.close,
		serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
			switch asked := request.(type) {
			case *protocolv1.Draw:
				picture, err := s.Generate(ctx, ImageRequest{Prompt: asked.GetPrompt(), Aspect: asked.GetAspect(), Image: asked.GetImage(),
					References: asked.GetReferences(), Model: asked.GetModel(), Upscale: asked.Upscale, Controls: asked.GetControls().AsMap(),
					Arguments: asked.GetArguments().AsMap()})
				if err != nil {
					return nil, err
				}
				return pictureOf(picture)
			case *protocolv1.UpscaleStart:
				if s.Upscale == nil {
					break
				}
				return made.start(s.Upscale, UpscaleRequest{Image: asked.GetImage(), Factor: int(asked.GetFactor()), Prompt: asked.GetPrompt(),
					Model: asked.GetModel()})
			case *protocolv1.UpscalePoll:
				return made.poll(ctx, asked.GetHandle())
			case *protocolv1.UpscaleCancel:
				made.cancel(asked.GetHandle())
				return nil, nil
			}
			return nil, unserved("image service", name, request)
		}}, nil
}

func pictureOf(picture Picture) (*protocolv1.Picture, error) {
	extra, err := structOf(picture.Extra)
	if err != nil {
		return nil, fmt.Errorf("picture Extra fields must be a JSON object: %w", err)
	}
	return &protocolv1.Picture{Image: picture.Image, Model: picture.Model, Cost: picture.Cost, Extra: extra}, nil
}

const upscaleHold = 2 * time.Second

type upscales struct {
	mu      sync.Mutex
	made    int
	running map[string]*upscaling
	closed  bool
}

type upscaling struct {
	cancel  context.CancelFunc
	changed chan struct{}
	mu      sync.Mutex
	percent *float64
	status  string
	done    bool
	picture Picture
	err     error
}

func (u *upscales) start(upscale func(context.Context, UpscaleRequest, func(float64, string)) (Picture, error),
	request UpscaleRequest) (*protocolv1.UpscaleProgress, error) {
	ctx, cancel := context.WithCancel(context.Background())
	job := &upscaling{cancel: cancel, changed: make(chan struct{}, 1)}
	u.mu.Lock()
	if u.closed {
		u.mu.Unlock()
		cancel()
		return nil, errors.New("image service was disposed or extension unloaded")
	}
	u.made++
	handle := strconv.Itoa(u.made)
	u.running[handle] = job
	u.mu.Unlock()
	go func() {
		picture, err := upscale(ctx, request, job.progress)
		job.mu.Lock()
		job.done, job.picture, job.err = true, picture, err
		job.mu.Unlock()
		job.touch()
	}()
	return &protocolv1.UpscaleProgress{Handle: handle, Wait: durationpb.New(time.Second)}, nil
}

func (j *upscaling) progress(percent float64, status string) {
	j.mu.Lock()
	if percent >= 0 {
		j.percent = new(min(percent, 100))
	}
	j.status = status
	j.mu.Unlock()
	j.touch()
}

func (j *upscaling) touch() {
	select {
	case j.changed <- struct{}{}:
	default:
	}
}

func (u *upscales) poll(ctx context.Context, handle string) (*protocolv1.UpscaleProgress, error) {
	u.mu.Lock()
	job := u.running[handle]
	u.mu.Unlock()
	if job == nil {
		return nil, wire.Unknown("upscale %s is not active", handle)
	}
	timer := time.NewTimer(upscaleHold)
	defer timer.Stop()
	select {
	case <-job.changed:
	case <-timer.C:
	case <-ctx.Done():
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	out := &protocolv1.UpscaleProgress{Handle: handle, Done: job.done, Percent: job.percent, Status: job.status, Wait: durationpb.New(time.Second)}
	if !job.done {
		return out, nil
	}
	u.cancel(handle)
	if job.err != nil {
		out.Failure, out.Kind = job.err.Error(), "provider_error"
		return out, nil
	}
	picture, err := pictureOf(job.picture)
	if err != nil {
		out.Failure, out.Kind = err.Error(), "provider_error"
		return out, nil
	}
	out.Picture = picture
	return out, nil
}

func (u *upscales) cancel(handle string) {
	u.mu.Lock()
	job := u.running[handle]
	delete(u.running, handle)
	u.mu.Unlock()
	if job != nil {
		job.cancel()
	}
}

func (u *upscales) close() {
	u.mu.Lock()
	running := u.running
	u.running, u.closed = map[string]*upscaling{}, true
	u.mu.Unlock()
	for _, job := range running {
		job.cancel()
	}
}
