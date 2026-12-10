package generate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kind of the video services of extensions, as a call names it
var videoKind = extensions.KindOf(&protocolv1.VideoService{})

const (
	// Longest the start of a video may take at the extension, one ask of how it stands, and the whole video
	startLimit = 2 * time.Minute
	pollLimit  = 30 * time.Second
	videoLimit = 30 * time.Minute
	// Wait between two asks when the extension names none, and the least and most it may name
	firstWait = 2 * time.Second
	leastWait = time.Second
	mostWait  = 30 * time.Second
	// Longest the extension is given to let go of a video icebath stopped
	cancelLimit = 5 * time.Second
	// Largest picture of this computer handed to the extension as data
	pictureLimit = 20 << 20
)

// Endings of the files of videos by their types, mp4 for one of none of them
var videoEndings = map[string]string{"video/mp4": "mp4", "video/webm": "webm", "video/quicktime": "mov", "video/x-matroska": "mkv"}

// One video service an extension registered
type video struct {
	extension *extensions.Extension
	key       string
	spec      *protocolv1.VideoService
	// As video_gen.provider names it, and as the key of its model setting does
	name string
}

// Video services the guests registered, in their order: a name once, and only a name a setting's key can hold
func videos(guests []*extensions.Guest) []video {
	var out []video
	taken := map[string]bool{}
	for _, guest := range guests {
		for _, item := range extensions.Specs[protocolv1.VideoService](guest) {
			name := strings.ToLower(strings.TrimSpace(cmp.Or(item.Spec.GetName(), item.Key)))
			if !config.Named(name) || taken[name] {
				continue
			}
			taken[name] = true
			out = append(out, video{extension: guest.Extension(), key: item.Key, spec: item.Spec, name: name})
		}
	}
	return out
}

func (v video) title() string {
	return cmp.Or(v.spec.GetTitle(), v.name)
}

// Setting of the model the service makes videos with
func (v video) model() string {
	return extensionsconfig.Of(v.extension.Name, extensionsconfig.Videos) + "." + v.name
}

// What a video model takes as the service or the model says it, text alone when it names nothing it makes videos from
func takes(given *protocolv1.VideoTakes) generation.VideoTakes {
	out := generation.VideoTakes{Modalities: given.GetModalities(), Aspects: given.GetAspects(), Resolutions: given.GetResolutions(),
		MinDuration: int(given.GetMinDuration()), MaxDuration: int(given.GetMaxDuration()), Audio: given.GetAudio(),
		AudioAlways: given.GetAudioAlways(), Negative: given.GetNegative(), Seed: given.GetSeed(), Upscale: given.GetUpscale(),
		References: int(given.GetReferences()), Notes: given.GetNotes()}
	if len(out.Modalities) == 0 {
		out.Modalities = []string{"text"}
	}
	return out
}

// How a video an extension was asked for ended, as monitoring counts it
const (
	videoMade    = "made"
	videoFailed  = "failed"
	videoStopped = "stopped"
	videoTimeout = "timeout"
)

// Kinds of event of a video an extension was asked for, and of an upscale, as each ended
const (
	videoEnded   = "icebath.extensions.video"
	upscaleEnded = "icebath.extensions.upscale"
)

// What the videos and the upscales of extensions measure: each as it ends, counted by how it ended
type measures struct {
	host *monitoring.Registry
}

func (m measures) Happenings() []monitoring.Happening {
	outcomes := []monitoring.Label{{Name: "outcome", Values: []string{videoMade, videoFailed, videoStopped, videoTimeout}}}
	return []monitoring.Happening{
		{Name: videoEnded, About: "A video a video service of an extension was asked for ended", Labels: outcomes, Values: []string{"duration"}},
		{Name: upscaleEnded, About: "An upscale an image service of an extension was asked for ended", Labels: outcomes,
			Values: []string{"duration"}},
	}
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.extensions.videos", About: "Videos the video services of extensions were asked for, by how each ended", Unit: "{video}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "outcome"}}, From: videoEnded},
		{Name: "icebath.extensions.video.duration", About: "How long the video services of extensions took to make a video", Unit: "s",
			Kind: monitoring.Histogram, From: videoEnded, Value: "duration"},
		{Name: "icebath.extensions.upscales", About: "Pictures the image services of extensions were asked to upscale, by how each ended",
			Unit: "{picture}", Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "outcome"}}, From: upscaleEnded},
		{Name: "icebath.extensions.upscale.duration", About: "How long the image services of extensions took to upscale a picture", Unit: "s",
			Kind: monitoring.Histogram, From: upscaleEnded, Value: "duration"},
	}
}

// Tells monitoring how one video ended and how long it took
func (m measures) ended(result generation.Result, took time.Duration) {
	m.tell(videoEnded, result, took)
}

// Tells monitoring how one upscale ended and how long it took
func (m measures) upscaled(result generation.Result, took time.Duration) {
	m.tell(upscaleEnded, result, took)
}

// Tells monitoring how one job of the kind of event ended and how long it took
func (m measures) tell(event string, result generation.Result, took time.Duration) {
	host := m.host.Host()
	if host == nil {
		return
	}
	outcome := videoFailed
	switch {
	case result.OK:
		outcome = videoMade
	case result.Type == "cancelled":
		outcome = videoStopped
	case result.Type == "timeout":
		outcome = videoTimeout
	}
	host.Tell(monitoring.Event{Name: event, Labels: map[string]string{"outcome": outcome}, Values: map[string]float64{"duration": took.Seconds()}})
}

// Videos of the service: its models, what the model in use takes, and the making of one video, told to monitoring as it ends
func (v video) videos(host *extensions.Extensions, told measures) *generation.Videos {
	var picks []generation.Model
	for _, model := range v.spec.GetModels() {
		pick := generation.Model{ID: model.GetId(), Title: cmp.Or(model.GetTitle(), model.GetId()), Strengths: model.GetAbout(),
			Speed: model.GetSpeed(), Price: model.GetPrice()}
		if model.GetTakes() != nil {
			made := takes(model.GetTakes())
			pick.Modalities, pick.MinDuration, pick.MaxDuration = made.Modalities, made.MinDuration, made.MaxDuration
		}
		picks = append(picks, pick)
	}
	return &generation.Videos{
		About:   cmp.Or(v.spec.GetAbout(), "From the extension "+v.extension.Title()),
		Section: extensionsconfig.Section(v.extension.Name),
		Model:   v.model(),
		Models:  func(context.Context, *config.Config) []generation.Model { return picks },
		Default: func(context.Context, *config.Config) string { return v.spec.GetDefaultModel() },
		Takes: func(cfg *config.Config) generation.VideoTakes {
			chosen := cmp.Or(strings.TrimSpace(cfg.GetString(v.model())), v.spec.GetDefaultModel())
			for _, model := range v.spec.GetModels() {
				if model.GetId() == chosen && model.GetTakes() != nil {
					return takes(model.GetTakes())
				}
			}
			return takes(v.spec.GetTakes())
		},
		Generate: func(ctx context.Context, job *generation.Job, request generation.VideoRequest) generation.Result {
			began := time.Now()
			result := v.generate(ctx, host, job, request)
			told.ended(result, time.Since(began))
			return result
		},
	}
}

// The service as the generation host lists it, making videos alone
func (v video) service(host *extensions.Extensions, told measures) generation.Service {
	needs := v.spec.GetNeeds()
	return generation.Service{Name: v.name, Title: v.title(), Setup: generation.Setup{Needs: needs},
		Ready:  func(cfg *config.Config) bool { return cfg != nil && extensions.Unset(cfg, needs) == "" },
		Videos: v.videos(host, told)}
}

// What the video was made from: a still, reference pictures alone, or text
func modality(request generation.VideoRequest) string {
	switch {
	case strings.TrimSpace(request.Image) != "":
		return "image"
	case len(request.References) > 0:
		return "reference"
	}
	return "text"
}

// start builds the video start request for the extension, with its pictures passed through handing, so the extension does not need a
// grant to read files on this computer
func (v video) start(handed *handing, request generation.VideoRequest) (*protocolv1.VideoStart, error) {
	image, err := handed.picture(request.Image)
	if err != nil {
		return nil, err
	}
	references, err := handed.pictures(request.References)
	if err != nil {
		return nil, err
	}
	start := &protocolv1.VideoStart{Prompt: request.Prompt, Model: request.Model, Image: image, References: references, Aspect: request.Aspect,
		Resolution: request.Resolution, Negative: request.Negative, Audio: request.Audio, Upscale: request.Upscale}
	if request.Duration != nil {
		start.Duration = new(int32(*request.Duration))
	}
	if request.Seed != nil {
		start.Seed = new(int64(*request.Seed))
	}
	return start, nil
}

// How long to wait before asking again, as the extension asks within its bounds
func wait(asked *durationpb.Duration) time.Duration {
	length := asked.AsDuration()
	if length <= 0 {
		return firstWait
	}
	return min(max(length, leastWait), mostWait)
}

// Tells whoever watches the call how far a job of the extension got, as the extension says it, what it is doing when it says nothing
func report(job *generation.Job, percent *float64, status, doing string) {
	done := -1.0
	if percent != nil {
		done = max(*percent, 0)
	}
	job.Report(done, cmp.Or(strings.TrimSpace(status), doing))
}

// Lets the extension go of a video icebath stopped, so it does not go on making it, while its code still runs
func (v video) cancel(host *extensions.Extensions, cfg *config.Config, handle string) {
	if guest, ok := host.Runs(cfg.Profile(), v.extension.Name); ok && handle != "" {
		guest.Ask(context.Background(), videoKind, v.key, &protocolv1.VideoCancel{Handle: handle}, nil, cancelLimit)
	}
}

// Makes one video with the extension's service: the job started at the extension, asked how it stands until it is done, what it says of
// how far it got told to whoever watches the call, and the video kept in the profile's cache of videos. The job is cancelled at the
// extension when the call is stopped or runs out of time. An extension that stops, or is updated, while it makes the video fails the call
// in words, as its new code knows nothing of the video
func (v video) generate(ctx context.Context, host *extensions.Extensions, job *generation.Job, request generation.VideoRequest) generation.Result {
	call := generation.Call{Provider: v.name, Model: cmp.Or(request.Model, v.spec.GetDefaultModel()), Prompt: request.Prompt,
		Aspect: request.Aspect}
	title := v.extension.Title()
	started, err := host.Up(job.Config, v.extension.Name)
	if err != nil {
		return call.Fail(err.Error(), "provider_unavailable")
	}
	handed := &handing{job: job, data: v.extension.DataDir(job.Config)}
	defer handed.clean()
	start, err := v.start(handed, request)
	if err != nil {
		return call.Fail(err.Error(), "invalid_request")
	}
	bounded, cancel := context.WithTimeout(ctx, videoLimit)
	defer cancel()
	progress := &protocolv1.VideoProgress{}
	job.Report(-1, "The extension "+title+" is starting the video")
	if err := started.Call(bounded, videoKind, v.key, start, progress, startLimit); err != nil {
		return call.Fail("The extension "+title+" did not start the video: "+strs.Lower(strs.Full(err.Error())), "provider_error")
	}
	handle := progress.GetHandle()
	for !progress.GetDone() {
		if handle == "" {
			return call.Fail("The extension "+title+" started the video but gave no handle to ask how it stands by, so it can't be followed.",
				"provider_error")
		}
		report(job, progress.Percent, progress.GetStatus(), "The extension "+title+" is making the video")
		select {
		case <-bounded.Done():
			v.cancel(host, job.Config, handle)
			if ctx.Err() != nil {
				return call.Fail("The video was stopped before it was made.", "cancelled")
			}
			return call.Fail(fmt.Sprintf("The extension %s did not make the video within %s, so it was stopped.", title, strs.Span(videoLimit)),
				"timeout")
		case <-time.After(wait(progress.GetWait())):
		}
		guest, ok := host.Runs(job.Config.Profile(), v.extension.Name)
		switch {
		case !ok:
			return call.Fail("The extension "+title+" stopped while it made the video, so the video is lost. Ask for it again.", "provider_error")
		case guest != started:
			v.cancel(host, job.Config, handle)
			return call.Fail("The extension "+title+" was updated while it made the video, so the video is lost. Ask for it again.",
				"provider_error")
		}
		next := &protocolv1.VideoProgress{}
		err := guest.Ask(bounded, videoKind, v.key, &protocolv1.VideoPoll{Handle: handle}, next, pollLimit)
		if answered, coded := errors.AsType[*wire.Error](err); coded && answered.Code == protocolv1.Code_CODE_UNKNOWN {
			return call.Fail("The extension "+title+" no longer knows the video it was making, as its code started again. Ask for it again.",
				"provider_error")
		}
		switch {
		case err != nil && bounded.Err() != nil:
			continue
		case err != nil:
			v.cancel(host, job.Config, handle)
			return call.Fail("The extension "+title+" could not say how the video stands: "+strs.Lower(strs.Full(err.Error())), "provider_error")
		}
		next.Handle = cmp.Or(next.GetHandle(), handle)
		progress = next
	}
	if failure := strings.TrimSpace(progress.GetFailure()); failure != "" {
		return call.Fail("The extension "+title+" could not make the video: "+strs.Full(failure), cmp.Or(progress.GetKind(), "provider_error"))
	}
	made := progress.GetVideo()
	if made == nil {
		return call.Fail("The extension "+title+" ended the job without a video.", "empty_response")
	}
	job.Report(100, "The extension "+title+" made the video")
	saved, err := v.keep(bounded, job, made)
	if err != nil {
		return call.Fail("The video the extension "+title+" made could not be kept: "+strs.Lower(strs.Full(err.Error())), "download_failed")
	}
	extra := made.GetExtra().AsMap()
	extra["job_id"] = handle
	if made.Cost != nil {
		extra["cost"] = made.GetCost()
	}
	result := call.Made(saved, modality(request), extra)
	result.Model = cmp.Or(made.GetModel(), call.Model)
	result.Aspect = cmp.Or(made.GetAspect(), request.Aspect)
	result.Duration = int(made.GetDuration())
	if result.Duration == 0 && request.Duration != nil {
		result.Duration = *request.Duration
	}
	return result
}

// Keeps the video made in the profile's cache of videos: downloaded from its address, its bytes saved, or copied from the file of this
// computer the extension wrote it to
func (v video) keep(ctx context.Context, job *generation.Job, made *protocolv1.VideoMade) (string, error) {
	switch {
	case made.GetUrl() != "":
		return job.Download(ctx, generation.Video, made.GetUrl(), generation.Fetch{Prefix: v.name, Strict: true})
	case len(made.GetData()) > 0:
		return job.Save(generation.Video, made.GetData(), v.name, cmp.Or(videoEndings[strings.ToLower(made.GetMime())], "mp4"))
	case made.GetPath() != "":
		path := fsx.ExpandHome(made.GetPath())
		if refusal := job.Unreadable(path); refusal != "" {
			return "", errors.New(refusal)
		}
		if !fsx.IsFile(path) {
			return "", fmt.Errorf("there is no file at %s", made.GetPath())
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		ending := strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
		if !slices.Contains([]string{"mp4", "webm", "mov", "mkv"}, ending) {
			ending = cmp.Or(videoEndings[strings.ToLower(made.GetMime())], "mp4")
		}
		return job.Save(generation.Video, data, v.name, ending)
	}
	return "", errors.New("it named no address, path or bytes of the video")
}
