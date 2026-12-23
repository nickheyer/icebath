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
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// videoKind identifies the VideoService extension spec.
var videoKind = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.VideoService{}) })

const (
	// Timeouts for starting, polling, and completing extension video jobs.
	startLimit = 2 * time.Minute
	pollLimit  = 30 * time.Second
	videoLimit = 30 * time.Minute
	// Polling interval bounds when the extension does not specify a wait duration.
	firstWait = 2 * time.Second
	leastWait = time.Second
	mostWait  = 30 * time.Second
	// Timeout for cancelling a stopped video job.
	cancelLimit = 5 * time.Second
	// Maximum local image size inlined as a data URL.
	pictureLimit = 20 << 20
)

// videoEndings maps video MIME types to file extensions, built on first use.
var videoEndings = sync.OnceValue(func() map[string]string {
	return map[string]string{"video/mp4": "mp4", "video/webm": "webm", "video/quicktime": "mov", "video/x-matroska": "mkv"}
})

// video describes a video service registered by an extension.
type video struct {
	extension *extensions.Extension
	key       string
	spec      *protocolv1.VideoService
	// Service name used in video_gen.provider and config keys.
	name string
}

// videos returns video services from guests in order, skipping invalid or duplicate names.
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

// model returns the config key for the service's selected model.
func (v video) model() string {
	return extensionsconfig.Of(v.extension.Name, extensionsconfig.Videos) + "." + v.name
}

// takes converts a proto VideoTakes spec, defaulting modalities to ["text"].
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

// Monitoring outcome labels for extension video and upscale jobs.
const (
	videoMade    = "made"
	videoFailed  = "failed"
	videoStopped = "stopped"
	videoTimeout = "timeout"
)

// Monitoring event names for extension video and upscale jobs.
const (
	videoEnded   = "icebath.extensions.video"
	upscaleEnded = "icebath.extensions.upscale"
)

// measures emits monitoring events and metrics for extension video and upscale jobs.
type measures struct {
	host *monitoring.Registry
}

func (m measures) Happenings() []monitoring.Happening {
	outcomes := []monitoring.Label{{Name: "outcome", Values: []string{videoMade, videoFailed, videoStopped, videoTimeout}}}
	return []monitoring.Happening{
		{Name: videoEnded, About: "Extension video generation job finished", Labels: outcomes, Values: []string{"duration"}},
		{Name: upscaleEnded, About: "Extension image upscale job finished", Labels: outcomes,
			Values: []string{"duration"}},
	}
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.extensions.videos", About: "Extension video generation jobs by outcome", Unit: "{video}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "outcome"}}, From: videoEnded},
		{Name: "icebath.extensions.video.duration", About: "Duration of extension video generation jobs", Unit: "s",
			Kind: monitoring.Histogram, From: videoEnded, Value: "duration"},
		{Name: "icebath.extensions.upscales", About: "Extension image upscale jobs by outcome",
			Unit: "{picture}", Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "outcome"}}, From: upscaleEnded},
		{Name: "icebath.extensions.upscale.duration", About: "Duration of extension image upscale jobs", Unit: "s",
			Kind: monitoring.Histogram, From: upscaleEnded, Value: "duration"},
	}
}

// ended records metrics for a finished video generation job.
func (m measures) ended(result generation.Result, took time.Duration) {
	m.tell(videoEnded, result, took)
}

// upscaled records metrics for a finished image upscale job.
func (m measures) upscaled(result generation.Result, took time.Duration) {
	m.tell(upscaleEnded, result, took)
}

// tell emits a monitoring event for a finished generation job.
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

// videos builds a generation.Videos service descriptor.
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
		About:   cmp.Or(v.spec.GetAbout(), "From "+v.extension.Title()+" extension"),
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

// service wraps a standalone video service as a generation.Service.
func (v video) service(host *extensions.Extensions, told measures) generation.Service {
	needs := v.spec.GetNeeds()
	return generation.Service{Name: v.name, Title: v.title(), Setup: generation.Setup{Needs: needs},
		Ready:  func(cfg *config.Config) bool { return cfg != nil && extensions.Unset(cfg, needs) == "" },
		Videos: v.videos(host, told)}
}

// modality infers the video generation input modality from request.
func modality(request generation.VideoRequest) string {
	switch {
	case strings.TrimSpace(request.Image) != "":
		return "image"
	case len(request.References) > 0:
		return "reference"
	}
	return "text"
}

// start builds a VideoStart request, staging image inputs via handing.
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

// wait clamps a requested poll interval within [leastWait, mostWait].
func wait(asked *durationpb.Duration) time.Duration {
	length := asked.AsDuration()
	if length <= 0 {
		return firstWait
	}
	return min(max(length, leastWait), mostWait)
}

// report updates job progress using the extension status or fallback doing text.
func report(job *generation.Job, percent *float64, status, doing string) {
	done := -1.0
	if percent != nil {
		done = max(*percent, 0)
	}
	job.Report(done, cmp.Or(strings.TrimSpace(status), doing))
}

// cancel requests cancellation of an active video job if the extension is running.
func (v video) cancel(host *extensions.Extensions, cfg *config.Config, handle string) {
	if guest, ok := host.Runs(cfg.Profile(), v.extension.Name); ok && handle != "" {
		guest.Ask(context.Background(), videoKind(), v.key, &protocolv1.VideoCancel{Handle: handle}, nil, cancelLimit)
	}
}

// generate runs an async extension video job until completion, cancellation, or timeout.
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
	job.Report(-1, "Extension "+title+" is starting video generation")
	if err := started.Call(bounded, videoKind(), v.key, start, progress, startLimit); err != nil {
		return call.Fail("Extension "+title+" failed to start video generation: "+strs.Lower(strs.Full(err.Error())), "provider_error")
	}
	handle := progress.GetHandle()
	for !progress.GetDone() {
		if handle == "" {
			return call.Fail("Extension "+title+" started video generation without returning a job handle.",
				"provider_error")
		}
		report(job, progress.Percent, progress.GetStatus(), "Extension "+title+" is generating video")
		select {
		case <-bounded.Done():
			v.cancel(host, job.Config, handle)
			if ctx.Err() != nil {
				return call.Fail("Video generation was cancelled before completion.", "cancelled")
			}
			return call.Fail(fmt.Sprintf("Extension %s video generation timed out after %s and was stopped.", title, strs.Span(videoLimit)),
				"timeout")
		case <-time.After(wait(progress.GetWait())):
		}
		guest, ok := host.Runs(job.Config.Profile(), v.extension.Name)
		switch {
		case !ok:
			return call.Fail("Extension "+title+" stopped during video generation and the job was lost. Please retry.", "provider_error")
		case guest != started:
			v.cancel(host, job.Config, handle)
			return call.Fail("Extension "+title+" updated during video generation and the job was lost. Please retry.",
				"provider_error")
		}
		next := &protocolv1.VideoProgress{}
		err := guest.Ask(bounded, videoKind(), v.key, &protocolv1.VideoPoll{Handle: handle}, next, pollLimit)
		if answered, coded := errors.AsType[*wire.Error](err); coded && answered.Code == protocolv1.Code_CODE_UNKNOWN {
			return call.Fail("Extension "+title+" lost video job state after restart. Please retry.",
				"provider_error")
		}
		switch {
		case err != nil && bounded.Err() != nil:
			continue
		case err != nil:
			v.cancel(host, job.Config, handle)
			return call.Fail("Extension "+title+" failed to report video status: "+strs.Lower(strs.Full(err.Error())), "provider_error")
		}
		next.Handle = cmp.Or(next.GetHandle(), handle)
		progress = next
	}
	if failure := strings.TrimSpace(progress.GetFailure()); failure != "" {
		return call.Fail("Extension "+title+" failed to generate video: "+strs.Full(failure), cmp.Or(progress.GetKind(), "provider_error"))
	}
	made := progress.GetVideo()
	if made == nil {
		return call.Fail("Extension "+title+" finished without returning a video.", "empty_response")
	}
	job.Report(100, "Extension "+title+" generated video")
	saved, err := v.keep(bounded, job, made)
	if err != nil {
		return call.Fail("Failed to save video from extension "+title+": "+strs.Lower(strs.Full(err.Error())), "download_failed")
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

// keep saves a generated video from a URL, raw bytes, or local file into the profile cache.
func (v video) keep(ctx context.Context, job *generation.Job, made *protocolv1.VideoMade) (string, error) {
	switch {
	case made.GetUrl() != "":
		return job.Download(ctx, generation.Video, made.GetUrl(), generation.Fetch{Prefix: v.name, Strict: true})
	case len(made.GetData()) > 0:
		return job.Save(generation.Video, made.GetData(), v.name, cmp.Or(videoEndings()[strings.ToLower(made.GetMime())], "mp4"))
	case made.GetPath() != "":
		path := fsx.ExpandHome(made.GetPath())
		if refusal := job.Unreadable(path); refusal != "" {
			return "", errors.New(refusal)
		}
		if !fsx.IsFile(path) {
			return "", fmt.Errorf("file does not exist: %s", made.GetPath())
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		ending := strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
		if !slices.Contains([]string{"mp4", "webm", "mov", "mkv"}, ending) {
			ending = cmp.Or(videoEndings()[strings.ToLower(made.GetMime())], "mp4")
		}
		return job.Save(generation.Video, data, v.name, ending)
	}
	return "", errors.New("video response contained no URL, path, or data")
}
