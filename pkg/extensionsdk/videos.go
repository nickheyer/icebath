package extensionsdk

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// VideoService registers a video generation backend selectable under Videos.
// Generation runs asynchronously while icebath polls progress and cancels ctx on abort.
// The manifest must declare required network hosts (grants.net) and environment variables.
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			_, err := host.Register(extensionsdk.VideoService{Name: "clipper", Title: "Clipper", Needs: []string{"CLIPPER_KEY"},
//				Takes: extensionsdk.VideoTakes{Modalities: []string{"text", "image"}, Aspects: []string{"16:9", "9:16"},
//					MinDuration: 4, MaxDuration: 10},
//				Generate: func(ctx context.Context, request extensionsdk.VideoRequest,
//					progress func(percent float64, status string)) (extensionsdk.Video, error) {
//					key, _, err := host.Env(ctx, "CLIPPER_KEY")
//					if err != nil {
//						return extensionsdk.Video{}, err
//					}
//					job, err := submit(ctx, host, key, request)
//					for err == nil && !job.Done {
//						progress(job.Percent, "Clipper is rendering the video")
//						time.Sleep(5 * time.Second)
//						job, err = check(ctx, host, key, job.ID)
//					}
//					if err != nil {
//						return extensionsdk.Video{}, err
//					}
//					return extensionsdk.Video{URL: job.URL, Duration: job.Seconds}, nil
//				}})
//			return err
//		})
//	}
//
//	func main() { extensionsdk.Main() }
type VideoService struct {
	Name     string
	Title    string
	About    string
	Needs    []string
	Takes    VideoTakes
	Models   []VideoModel
	Default  string
	Generate func(ctx context.Context, request VideoRequest, progress func(percent float64, status string)) (Video, error)
}

// VideoTakes describes supported input modalities and parameters for video generation.
type VideoTakes struct {
	Modalities               []string
	Aspects, Resolutions     []string
	MinDuration, MaxDuration int
	Audio                    bool
	AudioAlways              bool
	Negative                 bool
	Seed                     bool
	Upscale                  bool
	References               int
	Notes                    []string
}

// VideoModel describes a selectable model offered by a VideoService.
type VideoModel struct {
	ID, Title, About, Speed, Price string
	Takes                          *VideoTakes
}

// VideoRequest specifies inputs for VideoService.Generate.
type VideoRequest struct {
	Prompt, Model, Image         string
	References                   []string
	Duration                     *int
	Aspect, Resolution, Negative string
	Audio                        *bool
	Seed                         *int64
	Upscale                      *bool
}

// Video contains the generated video output (URL, file path, or raw bytes) and metadata.
type Video struct {
	URL, Path     string
	Data          []byte
	Mime          string
	Model, Aspect string
	Duration      int
	Cost          *float64
	Extra         map[string]any
}

const videoHold = 2 * time.Second

func (s VideoService) bind() (*binding, error) {
	name, err := named("video service", "a name", s.Name)
	if err != nil {
		return nil, err
	}
	if s.Generate == nil {
		return nil, fmt.Errorf("video service %s is missing a Generate function", name)
	}
	spec := &protocolv1.VideoService{Name: name, Title: s.Title, About: s.About, Needs: variables(s.Needs), Takes: videoTakes(s.Takes),
		DefaultModel: s.Default}
	for _, model := range s.Models {
		kept := &protocolv1.VideoModel{Id: model.ID, Title: model.Title, About: model.About, Speed: model.Speed, Price: model.Price}
		if model.Takes != nil {
			kept.Takes = videoTakes(*model.Takes)
		}
		spec.Models = append(spec.Models, kept)
	}
	made := &videoJobs{running: map[string]*videoJob{}}
	return &binding{noun: "video service", key: name, spec: spec, release: made.close,
		serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
			switch asked := request.(type) {
			case *protocolv1.VideoStart:
				return made.start(s.Generate, asked)
			case *protocolv1.VideoPoll:
				return made.poll(ctx, asked.GetHandle())
			case *protocolv1.VideoCancel:
				made.cancel(asked.GetHandle())
				return nil, nil
			}
			return nil, unserved("video service", name, request)
		}}, nil
}

func videoTakes(t VideoTakes) *protocolv1.VideoTakes {
	return &protocolv1.VideoTakes{Modalities: t.Modalities, Aspects: t.Aspects, Resolutions: t.Resolutions, MinDuration: count(t.MinDuration),
		MaxDuration: count(t.MaxDuration), Audio: t.Audio, AudioAlways: t.AudioAlways, Negative: t.Negative, Seed: t.Seed, Upscale: t.Upscale,
		References: count(t.References), Notes: t.Notes}
}

type videoJobs struct {
	mu      sync.Mutex
	made    int
	running map[string]*videoJob
	closed  bool
}

type videoJob struct {
	cancel  context.CancelFunc
	changed chan struct{}
	mu      sync.Mutex
	percent *float64
	status  string
	done    bool
	video   Video
	err     error
}

func (j *videoJobs) start(generate func(context.Context, VideoRequest, func(float64, string)) (Video, error),
	asked *protocolv1.VideoStart) (*protocolv1.VideoProgress, error) {
	request := VideoRequest{Prompt: asked.GetPrompt(), Model: asked.GetModel(), Image: asked.GetImage(), References: asked.GetReferences(),
		Aspect: asked.GetAspect(), Resolution: asked.GetResolution(), Negative: asked.GetNegative(), Audio: asked.Audio, Seed: asked.Seed,
		Upscale: asked.Upscale}
	if asked.Duration != nil {
		request.Duration = new(int(asked.GetDuration()))
	}
	ctx, cancel := context.WithCancel(context.Background())
	job := &videoJob{cancel: cancel, changed: make(chan struct{}, 1)}
	j.mu.Lock()
	if j.closed {
		j.mu.Unlock()
		cancel()
		return nil, fmt.Errorf("video service was disposed or extension unloaded")
	}
	j.made++
	handle := strconv.Itoa(j.made)
	j.running[handle] = job
	j.mu.Unlock()
	go func() {
		video, err := generate(ctx, request, job.progress)
		job.mu.Lock()
		job.done, job.video, job.err = true, video, err
		job.mu.Unlock()
		job.touch()
	}()
	return &protocolv1.VideoProgress{Handle: handle, Wait: durationpb.New(time.Second)}, nil
}

func (v *videoJob) progress(percent float64, status string) {
	v.mu.Lock()
	if percent >= 0 {
		v.percent = new(min(percent, 100))
	}
	v.status = status
	v.mu.Unlock()
	v.touch()
}

func (v *videoJob) touch() {
	select {
	case v.changed <- struct{}{}:
	default:
	}
}

func (j *videoJobs) poll(ctx context.Context, handle string) (*protocolv1.VideoProgress, error) {
	j.mu.Lock()
	job := j.running[handle]
	j.mu.Unlock()
	if job == nil {
		return nil, wire.Unknown("video %s is not active", handle)
	}
	timer := time.NewTimer(videoHold)
	defer timer.Stop()
	select {
	case <-job.changed:
	case <-timer.C:
	case <-ctx.Done():
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	out := &protocolv1.VideoProgress{Handle: handle, Done: job.done, Percent: job.percent, Status: job.status, Wait: durationpb.New(time.Second)}
	if !job.done {
		return out, nil
	}
	j.mu.Lock()
	delete(j.running, handle)
	j.mu.Unlock()
	job.cancel()
	if job.err != nil {
		out.Failure, out.Kind = job.err.Error(), "provider_error"
		return out, nil
	}
	made := &protocolv1.VideoMade{Url: job.video.URL, Path: job.video.Path, Data: job.video.Data, Mime: job.video.Mime, Model: job.video.Model,
		Aspect: job.video.Aspect, Duration: count(job.video.Duration), Cost: job.video.Cost}
	extra, err := structOf(job.video.Extra)
	if err != nil {
		out.Failure, out.Kind = "video Extra fields must be a JSON object: "+err.Error(), "provider_error"
		return out, nil
	}
	made.Extra = extra
	out.Video = made
	return out, nil
}

func (j *videoJobs) cancel(handle string) {
	j.mu.Lock()
	job := j.running[handle]
	delete(j.running, handle)
	j.mu.Unlock()
	if job != nil {
		job.cancel()
	}
}

func (j *videoJobs) close() {
	j.mu.Lock()
	running := j.running
	j.running, j.closed = map[string]*videoJob{}, true
	j.mu.Unlock()
	for _, job := range running {
		job.cancel()
	}
}
