package extensionsdk

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Service that makes videos for the agent beside icebath's own, picked under Videos, the sibling of ImageService. A video takes minutes:
// icebath starts it, asks how it stands every few seconds and stops it by ending the context Generate is handed, which runs on in the
// extension between those asks. A whole extension:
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
//
// The manifest names the hosts it reaches (grants.net) and the variables it needs; a video made is answered as an address icebath fetches
// it from, a file the extension wrote in its data folder, or its bytes
type VideoService struct {
	Name  string
	Title string
	About string
	// Variables it needs set before it can make videos
	Needs []string
	// What its models take when a model says nothing of its own
	Takes VideoTakes
	// Models a person can pick, and the one it makes videos with when none is picked
	Models  []VideoModel
	Default string
	// Makes one video, telling how far it got through progress, a percent from 0 to 100 or below 0 when not known, and what it does now
	Generate func(ctx context.Context, request VideoRequest, progress func(percent float64, status string)) (Video, error)
}

// What a video model takes, which shapes the arguments icebath's video tool offers the model
type VideoTakes struct {
	// What it makes videos from: text, image, reference; text alone when none
	Modalities []string
	// Aspect ratios such as 16:9 and resolutions such as 720p it makes, icebath's own when none
	Aspects, Resolutions []string
	// Shortest and longest video in seconds, not known when zero
	MinDuration, MaxDuration int
	// It takes the audio switch, makes audio with every video whatever is asked, takes a negative prompt, a seed and the upscale pass
	Audio, AudioAlways, Negative, Seed, Upscale bool
	// Most reference pictures it takes
	References int
	// Lines icebath's video tool and pickers add for it
	Notes []string
}

// Model of a video service: its id, the name a person knows it by, what it is good at, how fast it is, what it costs, and what it takes
// when that differs from the service's own
type VideoModel struct {
	ID, Title, About, Speed, Price string
	Takes                          *VideoTakes
}

// One video to make: the prompt, the model picked (the default when empty), a still to animate and reference pictures, each an address or a
// data URL, and what the call asked of its length in seconds, shape and sound, nil where it asked nothing
type VideoRequest struct {
	Prompt, Model, Image         string
	References                   []string
	Duration                     *int
	Aspect, Resolution, Negative string
	Audio                        *bool
	Seed                         *int64
	Upscale                      *bool
}

// A video made: at an address, at a path of this computer such as a file of the extension's data folder, or as its bytes of the type Mime;
// with the model and aspect it was made with, its length in seconds, what it cost in dollars where known and fields the agent reads
type Video struct {
	URL, Path     string
	Data          []byte
	Mime          string
	Model, Aspect string
	Duration      int
	Cost          *float64
	Extra         map[string]any
}

// How long a poll of icebath waits for a video to end or say how far it got before it answers how it stands, during which the video runs
// on in a module too
const videoHold = 2 * time.Second

func (s VideoService) bind() (*binding, error) {
	name, err := named("video service", "a name", s.Name)
	if err != nil {
		return nil, err
	}
	if s.Generate == nil {
		return nil, fmt.Errorf("video service %s has no generate function", name)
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

// What a model takes as the protocol carries it
func videoTakes(t VideoTakes) *protocolv1.VideoTakes {
	return &protocolv1.VideoTakes{Modalities: t.Modalities, Aspects: t.Aspects, Resolutions: t.Resolutions, MinDuration: count(t.MinDuration),
		MaxDuration: count(t.MaxDuration), Audio: t.Audio, AudioAlways: t.AudioAlways, Negative: t.Negative, Seed: t.Seed, Upscale: t.Upscale,
		References: count(t.References), Notes: t.Notes}
}

// Videos a service makes now, by handle
type videoJobs struct {
	mu      sync.Mutex
	made    int
	running map[string]*videoJob
	// The service was disposed or the extension unloaded, so a video asked for late is refused
	closed bool
}

// One video being made: how far it got, what it does now, and once it ended the video or why it failed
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

// Starts making the video on a context of its own, which icebath's cancel ends, and answers its handle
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
		return nil, fmt.Errorf("the video service was disposed or the extension unloaded")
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

// Notes how far the video got, waking a poll that waits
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

// How the video of the handle stands, once it ended or said how far it got or the hold ran out; an ended video is let go of once told
func (j *videoJobs) poll(ctx context.Context, handle string) (*protocolv1.VideoProgress, error) {
	j.mu.Lock()
	job := j.running[handle]
	j.mu.Unlock()
	if job == nil {
		return nil, wire.Unknown("no video is being made as %s", handle)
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
		out.Failure, out.Kind = "the fields of the video are no JSON object: "+err.Error(), "provider_error"
		return out, nil
	}
	made.Extra = extra
	out.Video = made
	return out, nil
}

// Stops making the video of the handle and lets go of it
func (j *videoJobs) cancel(handle string) {
	j.mu.Lock()
	job := j.running[handle]
	delete(j.running, handle)
	j.mu.Unlock()
	if job != nil {
		job.cancel()
	}
}

// Stops every video being made, as the service is disposed or the extension unloads
func (j *videoJobs) close() {
	j.mu.Lock()
	running := j.running
	j.running, j.closed = map[string]*videoJob{}, true
	j.mu.Unlock()
	for _, job := range running {
		job.cancel()
	}
}
