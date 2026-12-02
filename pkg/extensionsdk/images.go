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

	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Service that draws pictures for the agent beside icebath's own, picked under Images. It may take arguments of its own beyond those every
// service shares, declared as a JSON schema of an object: image_generate offers each to the model, its page under Images offers each to a
// person, and a call is checked against the schema before it reaches Generate, so what Generate is handed fits it. With Factors and
// Upscale it enlarges pictures, which image_upscale offers: an upscale takes a while, so icebath starts it, asks how it stands every
// second or two and stops it by ending the context Upscale is handed. A picture it is handed is an address, a data URL, or for one larger
// than 20 MB a path of the extension's data folder, read with Host.ReadFile and removed once it answered. A whole extension:
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			_, err := host.Register(extensionsdk.ImageService{Name: "painter", Title: "Painter", Needs: []string{"PAINTER_KEY"},
//				Arguments: map[string]any{"type": "object", "properties": map[string]any{
//					"steps": map[string]any{"type": "integer", "minimum": 1, "maximum": 50, "description": "Steps the model takes, more for detail."},
//					"style": map[string]any{"type": "string", "enum": []any{"ink", "oil", "pixel"}, "description": "The painter's own style."},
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
//						progress(job.Percent, "Painter is enlarging the picture")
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
	Name  string
	Title string
	About string
	Needs []string
	// It changes the pictures it is handed besides drawing from text, and takes this many pictures at most, the main one and its references
	Edits      bool
	References int
	// Models a person can pick, and the one it draws with when none is picked
	Models  []ImageModel
	Default string
	// It takes the high resolution pass of image_generate's upscale, and these of icebath's creative controls: creativity, thinking,
	// resolution, intensity, complexity, movement
	Pass     bool
	Controls []string
	// The pictures it is handed give the look only, they are not edited
	Style bool
	// Lines its page and image_generate say of it
	Notes []string
	// Arguments of its own as a JSON schema of an object, nil for none; a property of a name every service shares is left out
	Arguments map[string]any
	// The picture made
	Generate func(ctx context.Context, request ImageRequest) (Picture, error)
	// Factors it enlarges a picture by, the first taken when a call names none, and the upscale, telling how far it got through progress, a
	// percent from 0 to 100 or below 0 when not known, and what it does now; none for a service that upscales nothing
	Factors []int
	Upscale func(ctx context.Context, request UpscaleRequest, progress func(percent float64, status string)) (Picture, error)
}

// Model of an image service: its id, the name a person knows it by, and what it is good at
type ImageModel struct {
	ID    string
	Title string
	About string
}

// One picture to draw
type ImageRequest struct {
	Prompt string
	// landscape, square or portrait
	Aspect string
	// Picture to change, empty for a new one, and the pictures after it that guide it
	Image      string
	References []string
	// Model picked, empty for the default
	Model string
	// The high resolution pass asked for, nil for the service's own default
	Upscale *bool
	// Creative controls the call gave of those it takes, and its own arguments, the call's over the person's, each fitting its schema
	Controls  map[string]any
	Arguments map[string]any
}

// One picture to enlarge by one of the service's factors, what it shows, which some upscalers sharpen by, and the model picked
type UpscaleRequest struct {
	Image  string
	Factor int
	Prompt string
	Model  string
}

// A picture made: a URL, a data URL or a path of this computer such as a file of the extension's data folder; the model that made it, the
// dollars it cost where known, and fields the agent reads, such as the prompt as the service revised it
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
		return nil, fmt.Errorf("image service %s has no generate function", name)
	case (len(s.Factors) > 0) != (s.Upscale != nil):
		return nil, fmt.Errorf("image service %s needs both factors and an upscale function to upscale", name)
	}
	arguments, err := structOf(s.Arguments)
	if err != nil {
		return nil, fmt.Errorf("the arguments of image service %s are no JSON object: %w", name, err)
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

// A picture as the protocol carries it
func pictureOf(picture Picture) (*protocolv1.Picture, error) {
	extra, err := structOf(picture.Extra)
	if err != nil {
		return nil, fmt.Errorf("the fields of the picture are no JSON object: %w", err)
	}
	return &protocolv1.Picture{Image: picture.Image, Model: picture.Model, Cost: picture.Cost, Extra: extra}, nil
}

// How long a poll of icebath waits for an upscale to end or say how far it got before it answers how it stands, during which the upscale
// runs on in a module too
const upscaleHold = 2 * time.Second

// Upscales a service makes now, by handle
type upscales struct {
	mu      sync.Mutex
	made    int
	running map[string]*upscaling
	// The service was disposed or the extension unloaded, so an upscale asked for late is refused
	closed bool
}

// One upscale being made: how far it got, what it does now, and once it ended the picture or why it failed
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

// Starts the upscale on a context of its own, which icebath's cancel ends, and answers its handle
func (u *upscales) start(upscale func(context.Context, UpscaleRequest, func(float64, string)) (Picture, error),
	request UpscaleRequest) (*protocolv1.UpscaleProgress, error) {
	ctx, cancel := context.WithCancel(context.Background())
	job := &upscaling{cancel: cancel, changed: make(chan struct{}, 1)}
	u.mu.Lock()
	if u.closed {
		u.mu.Unlock()
		cancel()
		return nil, errors.New("the image service was disposed or the extension unloaded")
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

// Notes how far the upscale got, waking a poll that waits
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

// How the upscale of the handle stands, once it ended or said how far it got or the hold ran out; an ended upscale is let go of once told
func (u *upscales) poll(ctx context.Context, handle string) (*protocolv1.UpscaleProgress, error) {
	u.mu.Lock()
	job := u.running[handle]
	u.mu.Unlock()
	if job == nil {
		return nil, wire.Unknown("no upscale is being made as %s", handle)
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

// Stops the upscale of the handle and lets go of it
func (u *upscales) cancel(handle string) {
	u.mu.Lock()
	job := u.running[handle]
	delete(u.running, handle)
	u.mu.Unlock()
	if job != nil {
		job.cancel()
	}
}

// Stops every upscale being made, as the service is disposed or the extension unloads
func (u *upscales) close() {
	u.mu.Lock()
	running := u.running
	u.running, u.closed = map[string]*upscaling{}, true
	u.mu.Unlock()
	for _, job := range running {
		job.cancel()
	}
}
