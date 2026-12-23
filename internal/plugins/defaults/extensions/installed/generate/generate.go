// Package generate registers extension-provided image and video generation services.
package generate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cast"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	generationconfig "github.com/lotekrelay/icebath/v2/internal/generation/config"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/tools/schema"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// kind identifies the ImageService extension spec.
var kind = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.ImageService{}) })

// upscaleLimit caps how long an extension upscale job may run.
const upscaleLimit = 10 * time.Minute

// modelSetting is the config key for an image service's selected model.
const modelSetting = "model"

type services struct {
	host *extensions.Extensions
	told measures
	// Registry tracking registered services by name.
	registry *generation.Registry
}

func Register(registry *generation.Registry, cfg *config.Config, kinds *extensions.Registry, metrics *monitoring.Registry, checks *doctor.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "image service", Spec: &protocolv1.ImageService{}, Faults: imageFaults,
		Private: true}, {Noun: "video service", Spec: &protocolv1.VideoService{}, Private: true}}})
	host, told := kinds.Host(), measures{host: metrics}
	s := services{host: host, told: told, registry: registry}
	registry.Register(s)
	cfg.Register(models{host: host})
	metrics.Register(told)
	checks.Register(s)
}

// Services returns image and video services from active extensions, merging matching image/video pairs from the same extension.
func (s services) Services(cfg *config.Config) []generation.Service {
	guests := s.host.Guests(cfg)
	var out []generation.Service
	// Track service slice index and owning extension by service name.
	at, of := map[string]int{}, map[string]string{}
	for _, o := range offers(guests) {
		o.host, o.told = s.host, s.told
		at[o.name], of[o.name] = len(out), o.guest.Extension().Name
		out = append(out, o.service())
	}
	for _, v := range videos(guests) {
		i, named := at[v.name]
		switch {
		case !named:
			at[v.name], of[v.name] = len(out), v.extension.Name
			out = append(out, v.service(s.host, s.told))
		case of[v.name] == v.extension.Name && out[i].Videos == nil:
			needs := slices.Concat(out[i].Setup.Needs, v.spec.GetNeeds())
			out[i].Setup.Needs = needs
			out[i].Ready = func(cfg *config.Config) bool { return cfg != nil && extensions.Unset(cfg, needs) == "" }
			out[i].Videos = v.videos(s.host, s.told)
		}
	}
	return out
}

// offer describes an image service registered by an extension.
type offer struct {
	guest *extensions.Guest
	key   string
	spec  *protocolv1.ImageService
	// Service name used in image_gen.provider and config sections.
	name string
	host *extensions.Extensions
	told measures
}

// offers returns image services from guests in order, skipping invalid or duplicate names.
func offers(guests []*extensions.Guest) []offer {
	var out []offer
	taken := map[string]bool{}
	for _, guest := range guests {
		for _, item := range extensions.Specs[protocolv1.ImageService](guest) {
			name := strings.ToLower(strings.TrimSpace(cmp.Or(item.Spec.GetName(), item.Key)))
			if !config.Named(name) || taken[name] {
				continue
			}
			taken[name] = true
			out = append(out, offer{guest: guest, key: item.Key, spec: item.Spec, name: name})
		}
	}
	return out
}

func (o offer) title() string {
	return cmp.Or(o.spec.GetTitle(), o.name)
}

// section returns the config section key for this image service under Images.
func (o offer) section() string {
	return extensionsconfig.Of(o.guest.Extension().Name, extensionsconfig.Images) + "." + o.name
}

// model returns the config key for the service's selected model.
func (o offer) model() string {
	return o.section() + "." + modelSetting
}

// argument returns the config key for a custom service argument.
func (o offer) argument(name string) string {
	return o.section() + "." + name
}

// takes returns capabilities and configured default arguments for this image service.
func (o offer) takes(cfg *config.Config) generation.ImageTakes {
	out := generation.ImageTakes{Edits: o.spec.GetEdits(), References: int(o.spec.GetReferences()), Upscale: o.spec.GetPass(),
		Style: o.spec.GetStyle(), Notes: o.spec.GetNotes()}
	for _, control := range o.spec.GetControls() {
		if slices.Contains(generation.Controls, control) && !slices.Contains(out.Controls, control) {
			out.Controls = append(out.Controls, control)
		}
	}
	for _, factor := range o.spec.GetFactors() {
		if factor >= 2 && !slices.Contains(out.Factors, int(factor)) {
			out.Factors = append(out.Factors, int(factor))
		}
	}
	if arguments := o.spec.GetArguments().AsMap(); len(arguments) > 0 {
		out.Arguments = arguments
		out.Defaults = o.defaults(cfg, out.Properties())
	}
	return out
}

// defaults reads user-configured argument overrides for this image service.
func (o offer) defaults(cfg *config.Config, properties map[string]map[string]any) map[string]any {
	if cfg == nil {
		return nil
	}
	out := map[string]any{}
	for name, property := range properties {
		key := o.argument(name)
		_, setting, ok := cfg.Setting(key)
		if !ok || !config.Named(name) {
			continue
		}
		if source, _ := cfg.Source(setting); source == config.FromDefault {
			continue
		}
		value := cfg.Get(key)
		switch property["type"] {
		case "integer":
			value = cast.ToInt(value)
		case "number":
			value = cast.ToFloat64(value)
		case "boolean":
			value = cast.ToBool(value)
		case "string":
			text := strings.TrimSpace(cast.ToString(value))
			if text == "" {
				continue
			}
			value = text
		}
		out[name] = value
	}
	return out
}

func (o offer) service() generation.Service {
	e, needs := o.guest.Extension(), o.spec.GetNeeds()
	var picks []generation.Model
	for _, model := range o.spec.GetModels() {
		picks = append(picks, generation.Model{ID: model.GetId(), Title: cmp.Or(model.GetTitle(), model.GetId()), Strengths: model.GetAbout()})
	}
	images := &generation.Images{
		About:    cmp.Or(o.spec.GetAbout(), "From "+e.Title()+" extension"),
		Section:  o.section(),
		Model:    o.model(),
		Models:   func(context.Context, *config.Config) []generation.Model { return picks },
		Default:  func(context.Context, *config.Config) string { return o.spec.GetDefaultModel() },
		Takes:    o.takes,
		Generate: o.draw,
	}
	if len(o.takes(nil).Factors) > 0 {
		images.Upscale = o.upscale
	}
	return generation.Service{Name: o.name, Title: o.title(), Setup: generation.Setup{Needs: needs},
		Ready:  func(cfg *config.Config) bool { return cfg != nil && extensions.Unset(cfg, needs) == "" },
		Images: images}
}

// structOf converts a map into a protobuf Struct, returning nil if empty.
func structOf(values map[string]any) (*structpb.Struct, error) {
	if len(values) == 0 {
		return nil, nil
	}
	return structpb.NewStruct(values)
}

// pictureExtra extracts extra fields and optional cost from a Picture proto.
func pictureExtra(picture *protocolv1.Picture) map[string]any {
	extra := map[string]any{}
	maps.Copy(extra, picture.GetExtra().AsMap())
	if picture.Cost != nil {
		extra["cost"] = picture.GetCost()
	}
	return extra
}

// draw generates or edits an image using the extension service and caches the output.
func (o offer) draw(ctx context.Context, job *generation.Job, request generation.ImageRequest) generation.Result {
	e := o.guest.Extension()
	call := generation.Call{Provider: o.name, Model: cmp.Or(request.Model, o.spec.GetDefaultModel()), Prompt: request.Prompt, Aspect: request.Aspect}
	handed := &handing{job: job, data: e.DataDir(job.Config)}
	defer handed.clean()
	image, err := handed.picture(request.Image)
	if err != nil {
		return call.Fail("Could not read source image: "+err.Error(), "invalid_image_input")
	}
	references, err := handed.pictures(request.References)
	if err != nil {
		return call.Fail("Could not read source image: "+err.Error(), "invalid_image_input")
	}
	draw := &protocolv1.Draw{Prompt: request.Prompt, Aspect: request.Aspect, Image: image, Model: request.Model, References: references,
		Upscale: request.Upscale}
	if draw.Controls, err = structOf(request.Controls); err != nil {
		return call.Fail("Creative controls must be a JSON object: "+err.Error(), "invalid_request")
	}
	if draw.Arguments, err = structOf(request.Arguments); err != nil {
		return call.Fail("Arguments must be a JSON object: "+err.Error(), "invalid_request")
	}
	var picture protocolv1.Picture
	if err := o.guest.Call(ctx, kind(), o.key, draw, &picture, 0); err != nil {
		return call.Fail(err.Error(), "provider_error")
	}
	if strings.TrimSpace(picture.GetImage()) == "" {
		return call.Fail("Extension "+e.Title()+" returned no image.", "empty_response")
	}
	saved, err := keepPicture(ctx, job, o.name, picture.GetImage())
	if err != nil {
		return call.Fail("Failed to save image from extension "+e.Title()+": "+strs.Lower(strs.Full(err.Error())), "download_failed")
	}
	modality := "text"
	if image != "" || len(references) > 0 {
		modality = "image"
	}
	result := call.Made(saved, modality, pictureExtra(&picture))
	result.Model = cmp.Or(picture.GetModel(), call.Model)
	return result
}

// upscale runs an image upscale job and records metrics.
func (o offer) upscale(ctx context.Context, job *generation.Job, request generation.UpscaleRequest) generation.Result {
	began := time.Now()
	result := o.upscaling(ctx, job, request)
	o.told.upscaled(result, time.Since(began))
	return result
}

// upscaling runs an async extension upscale job until completion, cancellation, or timeout.
func (o offer) upscaling(ctx context.Context, job *generation.Job, request generation.UpscaleRequest) generation.Result {
	e := o.guest.Extension()
	title := e.Title()
	call := generation.Call{Provider: o.name, Model: cmp.Or(request.Model, o.spec.GetDefaultModel()), Prompt: request.Prompt}
	started, err := o.host.Up(job.Config, e.Name)
	if err != nil {
		return call.Fail(err.Error(), "provider_unavailable")
	}
	handed := &handing{job: job, data: e.DataDir(job.Config)}
	defer handed.clean()
	image, err := handed.picture(request.Image)
	switch {
	case err != nil:
		return call.Fail("Could not read source image: "+err.Error(), "invalid_image_input")
	case image == "":
		return call.Fail("Specify the image to upscale.", "invalid_request")
	}
	bounded, cancel := context.WithTimeout(ctx, upscaleLimit)
	defer cancel()
	progress := &protocolv1.UpscaleProgress{}
	job.Report(-1, "Extension "+title+" is starting upscale")
	start := &protocolv1.UpscaleStart{Image: image, Factor: int32(request.Factor), Prompt: request.Prompt, Model: request.Model}
	if err := started.Call(bounded, kind(), o.key, start, progress, startLimit); err != nil {
		return call.Fail("Extension "+title+" failed to start upscale: "+strs.Lower(strs.Full(err.Error())), "provider_error")
	}
	handle := progress.GetHandle()
	for !progress.GetDone() {
		if handle == "" {
			return call.Fail("Extension "+title+" started upscale without returning a job handle.",
				"provider_error")
		}
		report(job, progress.Percent, progress.GetStatus(), "Extension "+title+" is upscaling image")
		select {
		case <-bounded.Done():
			o.cancel(job.Config, handle)
			if ctx.Err() != nil {
				return call.Fail("Upscale was cancelled before completion.", "cancelled")
			}
			return call.Fail(fmt.Sprintf("Extension %s upscale timed out after %s and was stopped.", title, strs.Span(upscaleLimit)),
				"timeout")
		case <-time.After(wait(progress.GetWait())):
		}
		guest, ok := o.host.Runs(job.Config.Profile(), e.Name)
		switch {
		case !ok:
			return call.Fail("Extension "+title+" stopped during upscale and the job was lost. Please retry.",
				"provider_error")
		case guest != started:
			o.cancel(job.Config, handle)
			return call.Fail("Extension "+title+" updated during upscale and the job was lost. Please retry.",
				"provider_error")
		}
		next := &protocolv1.UpscaleProgress{}
		err := guest.Ask(bounded, kind(), o.key, &protocolv1.UpscalePoll{Handle: handle}, next, pollLimit)
		if answered, coded := errors.AsType[*wire.Error](err); coded && answered.Code == protocolv1.Code_CODE_UNKNOWN {
			return call.Fail("Extension "+title+" lost upscale job state after restart. Please retry.",
				"provider_error")
		}
		switch {
		case err != nil && bounded.Err() != nil:
			continue
		case err != nil:
			o.cancel(job.Config, handle)
			return call.Fail("Extension "+title+" failed to report upscale status: "+strs.Lower(strs.Full(err.Error())), "provider_error")
		}
		next.Handle = cmp.Or(next.GetHandle(), handle)
		progress = next
	}
	if failure := strings.TrimSpace(progress.GetFailure()); failure != "" {
		return call.Fail("Extension "+title+" failed to upscale image: "+strs.Full(failure), cmp.Or(progress.GetKind(), "provider_error"))
	}
	picture := progress.GetPicture()
	if strings.TrimSpace(picture.GetImage()) == "" {
		return call.Fail("Extension "+title+" finished upscale without returning an image.", "empty_response")
	}
	job.Report(100, "Extension "+title+" finished upscaling image")
	saved, err := keepPicture(bounded, job, o.name+"_upscaled", picture.GetImage())
	if err != nil {
		return call.Fail("Failed to save upscaled image from extension "+title+": "+strs.Lower(strs.Full(err.Error())), "download_failed")
	}
	extra := pictureExtra(picture)
	extra["upscaled"], extra["upscale_factor"], extra["job_id"] = true, request.Factor, handle
	result := call.Made(saved, "image", extra)
	result.Model = cmp.Or(picture.GetModel(), call.Model)
	return result
}

// cancel requests cancellation of an active upscale job if the extension is running.
func (o offer) cancel(cfg *config.Config, handle string) {
	if guest, ok := o.host.Runs(cfg.Profile(), o.guest.Extension().Name); ok && handle != "" {
		guest.Ask(context.Background(), kind(), o.key, &protocolv1.UpscaleCancel{Handle: handle}, nil, cancelLimit)
	}
}

// models exposes dynamic config sections for running extension image and video services.
type models struct {
	host *extensions.Extensions
}

func (models) Prefixes() []string {
	return []string{extensionsconfig.Key}
}

func (m models) Sections(values *config.Config) []config.Section {
	var out []config.Section
	running := m.host.Running(values.Profile())
	made := map[string]bool{}
	for _, o := range offers(running) {
		e := o.guest.Extension()
		parent := extensionsconfig.Of(e.Name, extensionsconfig.Images)
		if !made[parent] {
			made[parent] = true
			out = append(out, config.Section{Key: parent, Parent: extensionsconfig.Section(e.Name), Title: "Images",
				About: "Models for " + e.Title() + " image services", Into: extensionsconfig.Key})
		}
		settings := []config.Setting{{Key: o.model(), Title: "Model", About: "Model used by " + o.title() + ".", Default: "",
			Empty: true, Picks: generationconfig.ImageModelOf(o.name)}}
		properties := generation.ImageTakes{Arguments: o.spec.GetArguments().AsMap()}.Properties()
		for _, name := range slices.Sorted(maps.Keys(properties)) {
			if setting, ok := argumentSetting(o.argument(name), name, properties[name]); ok {
				settings = append(settings, setting)
			}
		}
		out = append(out, config.Section{Key: o.section(), Parent: parent, Title: o.title(), About: "Settings for " + o.title(),
			Into: extensionsconfig.Key, Settings: settings})
	}
	for _, v := range videos(running) {
		key := extensionsconfig.Of(v.extension.Name, extensionsconfig.Videos)
		if !made[key] {
			made[key] = true
			out = append(out, config.Section{Key: key, Parent: extensionsconfig.Section(v.extension.Name), Title: "Videos",
				About: "Models for " + v.extension.Title() + " video services", Into: extensionsconfig.Key})
		}
		for i := range out {
			if out[i].Key == key {
				out[i].Settings = append(out[i].Settings, config.Setting{Key: v.model(), Title: "Model",
					About: "Model used by " + v.title() + ".", Default: "", Empty: true,
					Picks: generationconfig.VideoModelOf(v.name)})
			}
		}
	}
	return out
}

// argumentSetting builds a config.Setting from a JSON schema property, or returns false if unsupported.
func argumentSetting(key, name string, property map[string]any) (config.Setting, bool) {
	if !config.Named(name) {
		return config.Setting{}, false
	}
	title := strs.Capital(strings.ReplaceAll(name, "_", " "))
	if given := strings.TrimSpace(cast.ToString(property["title"])); given != "" {
		title = given
	}
	about := "Value for the " + name + " argument."
	if given := strs.Line(cast.ToString(property["description"])); given != "" {
		about = strs.Full(given)
	}
	setting := config.Setting{Key: key, Title: title, About: about}
	bound := func(field string) *float64 {
		if number, ok := property[field].(float64); ok {
			return &number
		}
		return nil
	}
	switch property["type"] {
	case "integer":
		setting.Default, setting.Least, setting.Most, setting.Empty = cast.ToInt(property["default"]), bound("minimum"), bound("maximum"), true
	case "number":
		setting.Default, setting.Least, setting.Most, setting.Empty = cast.ToFloat64(property["default"]), bound("minimum"), bound("maximum"), true
	case "boolean":
		setting.Default = cast.ToBool(property["default"])
	case "string":
		// Leave empty so the service applies its own default.
		setting.Default, setting.Empty = "", true
		if values, ok := property["enum"].([]any); ok && len(values) > 0 {
			var options []config.Option
			for _, value := range values {
				if text, ok := value.(string); ok && text != "" {
					options = append(options, config.Option{Value: text, Title: text})
				}
			}
			setting.Options = func() []config.Option { return options }
		}
	default:
		return config.Setting{}, false
	}
	return setting, true
}

func (s services) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "extensions.images", Title: "Extension image services", Area: doctor.AreaExtensions, Order: 66, Run: s.check}}
}

// check reports extension image services or arguments skipped due to invalid names or conflicts.
func (s services) check(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	host := s.registry.Host()
	var out []doctor.Finding
	for _, guest := range s.host.Running(cfg.Profile()) {
		e := guest.Extension()
		for _, item := range extensions.Specs[protocolv1.ImageService](guest) {
			name := strings.ToLower(strings.TrimSpace(cmp.Or(item.Spec.GetName(), item.Key)))
			title := cmp.Or(item.Spec.GetTitle(), name)
			key := e.Name + "/" + name
			if !config.Named(name) {
				out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Image service " + title + " from extension " + e.Title() +
					" was skipped: invalid config key name", Key: key,
					Fix: "Ask the author of " + e.Title() + " to use only lowercase letters, digits, -, and _ in the service name."})
				continue
			}
			o := offer{guest: guest, key: item.Key, spec: item.Spec, name: name}
			if host != nil {
				if taken, ok := host.Service(cfg, generation.Image, name); ok && taken.Images.Section != o.section() {
					out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Image service " + title + " from extension " + e.Title() +
						" was skipped: " + taken.Title + " already uses name " + name, Key: key,
						Fix: "Disable the conflicting extension with /extensions off <name>, or ask the author of " + e.Title() +
							" to rename the service."})
					continue
				}
			}
			properties := generation.ImageTakes{Arguments: item.Spec.GetArguments().AsMap()}.Properties()
			for name, property := range properties {
				if _, ok := argumentSetting(o.argument(name), name, property); !ok {
					out = append(out, doctor.Finding{Status: doctor.Note, Text: "Argument " + name + " of image service " + title +
						" cannot be configured on its settings page (unsupported name or type) and can only be passed by the agent",
						Key: key + "/" + name})
				}
			}
		}
	}
	return out, nil
}

// imageFaults validates an ImageService spec and returns any configuration warnings.
func imageFaults(spec proto.Message) []string {
	s, ok := spec.(*protocolv1.ImageService)
	if !ok {
		return nil
	}
	var out []string
	if arguments := s.GetArguments().AsMap(); len(arguments) > 0 {
		properties, _ := arguments["properties"].(map[string]any)
		if err := schema.Check(arguments); err != nil {
			out = append(out, "Arguments JSON schema is invalid ("+strings.TrimSuffix(err.Error(), ".")+"), so all arguments are ignored.")
		} else if arguments["type"] != "object" || len(properties) == 0 {
			out = append(out, "Arguments schema must be an object with properties, so all arguments are ignored.")
		}
		for _, name := range slices.Sorted(maps.Keys(properties)) {
			if generation.Shared(name) {
				out = append(out, fmt.Sprintf("Argument %s conflicts with a shared image service argument and was skipped.", name))
			}
		}
	}
	for _, factor := range s.GetFactors() {
		if factor < 2 {
			out = append(out, fmt.Sprintf("Upscale factor %d is less than 2 and was skipped.", factor))
		}
	}
	for _, control := range s.GetControls() {
		if !slices.Contains(generation.Controls, control) {
			out = append(out, fmt.Sprintf("Creative control %s is unsupported by icebath and was skipped.", control))
		}
	}
	var ids []string
	for _, model := range s.GetModels() {
		ids = append(ids, model.GetId())
	}
	if fallback := s.GetDefaultModel(); fallback != "" && len(ids) > 0 && !slices.Contains(ids, fallback) {
		out = append(out, fmt.Sprintf("Default model %s is not listed in the service models.", fallback))
	}
	return out
}
