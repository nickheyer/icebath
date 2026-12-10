// Picture and video services the code of the extensions of a profile registers, an image service and a video service of one name and
// extension being one service that makes both. The page of each under Images and Videos shows what it is set with: the model it draws or
// makes videos with, and the arguments of its own an image service declares, each a setting of its extension's own under
// extensions.<name>.images.<service> and extensions.<name>.videos. A video and an upscale take minutes: icebath starts them at the
// extension, asks how they stand every few seconds and says how far they got to whoever watches
package generate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cast"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	generationconfig "github.com/nickheyer/icebath/v2/internal/generation/config"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/tools/schema"
	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kind of the image services of extensions, as a call names it
var kind = extensions.KindOf(&protocolv1.ImageService{})

// Longest a whole upscale may take at the extension
const upscaleLimit = 10 * time.Minute

// Setting of the model an image service draws with, under its own section
const modelSetting = "model"

type services struct {
	host *extensions.Extensions
	told measures
	// Registry the services are registered in, whose host says which service took a name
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

// Image and video services of the extensions of the profile, each started first: a video service whose name an image service of its
// extension has makes videos as part of that service, one whose name another's has is left out
func (s services) Services(cfg *config.Config) []generation.Service {
	guests := s.host.Guests(cfg)
	var out []generation.Service
	// Place of each service by name, and the extension it is of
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

// One image service an extension registered
type offer struct {
	guest *extensions.Guest
	key   string
	spec  *protocolv1.ImageService
	// As image_gen.provider names it, and as the key of its section of settings does
	name string
	host *extensions.Extensions
	told measures
}

// Image services the guests registered, in their order: a name once, and only a name a setting's key can hold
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

// Section of the settings of what the service draws with, its page under Images
func (o offer) section() string {
	return extensionsconfig.Of(o.guest.Extension().Name, extensionsconfig.Images) + "." + o.name
}

// Setting of the model the service draws with
func (o offer) model() string {
	return o.section() + "." + modelSetting
}

// Setting of one argument of the service's own a user sets on its page
func (o offer) argument(name string) string {
	return o.section() + "." + name
}

// What the service takes: the pictures it edits, the high resolution pass, the creative controls of icebath's it takes, its own arguments
// with what the user set of them, and the factors it upscales by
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

// Values of the service's own arguments a person set on its page, each read as its property takes it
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
		About:    cmp.Or(o.spec.GetAbout(), "From the extension "+e.Title()),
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

// Protocol form of values of JSON, nil for none
func structOf(values map[string]any) (*structpb.Struct, error) {
	if len(values) == 0 {
		return nil, nil
	}
	return structpb.NewStruct(values)
}

// Fields of a picture the extension made that the agent reads, with what it cost where it said
func pictureExtra(picture *protocolv1.Picture) map[string]any {
	extra := map[string]any{}
	maps.Copy(extra, picture.GetExtra().AsMap())
	if picture.Cost != nil {
		extra["cost"] = picture.GetCost()
	}
	return extra
}

// Draws one picture with the extension's service: the pictures it is handed by address, inline or as a copy in its data folder, its own
// arguments checked already, and the picture it made kept in the profile's cache of pictures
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
		return call.Fail("The creative controls of the call are no JSON object: "+err.Error(), "invalid_request")
	}
	if draw.Arguments, err = structOf(request.Arguments); err != nil {
		return call.Fail("The arguments of the call are no JSON object: "+err.Error(), "invalid_request")
	}
	var picture protocolv1.Picture
	if err := o.guest.Call(ctx, kind, o.key, draw, &picture, 0); err != nil {
		return call.Fail(err.Error(), "provider_error")
	}
	if strings.TrimSpace(picture.GetImage()) == "" {
		return call.Fail("The extension "+e.Title()+" made no picture.", "empty_response")
	}
	saved, err := keepPicture(ctx, job, o.name, picture.GetImage())
	if err != nil {
		return call.Fail("The picture the extension "+e.Title()+" made could not be kept: "+strs.Lower(strs.Full(err.Error())), "download_failed")
	}
	modality := "text"
	if image != "" || len(references) > 0 {
		modality = "image"
	}
	result := call.Made(saved, modality, pictureExtra(&picture))
	result.Model = cmp.Or(picture.GetModel(), call.Model)
	return result
}

// Upscales one picture with the extension's service, told to monitoring as it ends
func (o offer) upscale(ctx context.Context, job *generation.Job, request generation.UpscaleRequest) generation.Result {
	began := time.Now()
	result := o.upscaling(ctx, job, request)
	o.told.upscaled(result, time.Since(began))
	return result
}

// Upscales one picture as a job of the extension: started there with the picture handed by address, inline or as a copy in its data
// folder, asked how it stands until it is done, what it says of how far it got told to whoever watches, the picture kept in the profile's
// cache. The job is cancelled at the extension when the call is stopped or runs out of time. An extension that stops, or is updated, while
// it upscales fails the call in words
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
		return call.Fail("Name the picture to upscale.", "invalid_request")
	}
	bounded, cancel := context.WithTimeout(ctx, upscaleLimit)
	defer cancel()
	progress := &protocolv1.UpscaleProgress{}
	job.Report(-1, "The extension "+title+" is starting the upscale")
	start := &protocolv1.UpscaleStart{Image: image, Factor: int32(request.Factor), Prompt: request.Prompt, Model: request.Model}
	if err := started.Call(bounded, kind, o.key, start, progress, startLimit); err != nil {
		return call.Fail("The extension "+title+" did not start the upscale: "+strs.Lower(strs.Full(err.Error())), "provider_error")
	}
	handle := progress.GetHandle()
	for !progress.GetDone() {
		if handle == "" {
			return call.Fail("The extension "+title+" started the upscale but gave no handle to ask how it stands by, so it can't be followed.",
				"provider_error")
		}
		report(job, progress.Percent, progress.GetStatus(), "The extension "+title+" is upscaling the picture")
		select {
		case <-bounded.Done():
			o.cancel(job.Config, handle)
			if ctx.Err() != nil {
				return call.Fail("The upscale was stopped before it was done.", "cancelled")
			}
			return call.Fail(fmt.Sprintf("The extension %s did not upscale the picture within %s, so it was stopped.", title, strs.Span(upscaleLimit)),
				"timeout")
		case <-time.After(wait(progress.GetWait())):
		}
		guest, ok := o.host.Runs(job.Config.Profile(), e.Name)
		switch {
		case !ok:
			return call.Fail("The extension "+title+" stopped while it upscaled the picture, so the upscale is lost. Ask for it again.",
				"provider_error")
		case guest != started:
			o.cancel(job.Config, handle)
			return call.Fail("The extension "+title+" was updated while it upscaled the picture, so the upscale is lost. Ask for it again.",
				"provider_error")
		}
		next := &protocolv1.UpscaleProgress{}
		err := guest.Ask(bounded, kind, o.key, &protocolv1.UpscalePoll{Handle: handle}, next, pollLimit)
		if answered, coded := errors.AsType[*wire.Error](err); coded && answered.Code == protocolv1.Code_CODE_UNKNOWN {
			return call.Fail("The extension "+title+" no longer knows the upscale it was making, as its code started again. Ask for it again.",
				"provider_error")
		}
		switch {
		case err != nil && bounded.Err() != nil:
			continue
		case err != nil:
			o.cancel(job.Config, handle)
			return call.Fail("The extension "+title+" could not say how the upscale stands: "+strs.Lower(strs.Full(err.Error())), "provider_error")
		}
		next.Handle = cmp.Or(next.GetHandle(), handle)
		progress = next
	}
	if failure := strings.TrimSpace(progress.GetFailure()); failure != "" {
		return call.Fail("The extension "+title+" could not upscale the picture: "+strs.Full(failure), cmp.Or(progress.GetKind(), "provider_error"))
	}
	picture := progress.GetPicture()
	if strings.TrimSpace(picture.GetImage()) == "" {
		return call.Fail("The extension "+title+" ended the upscale without a picture.", "empty_response")
	}
	job.Report(100, "The extension "+title+" upscaled the picture")
	saved, err := keepPicture(bounded, job, o.name+"_upscaled", picture.GetImage())
	if err != nil {
		return call.Fail("The picture the extension "+title+" upscaled could not be kept: "+strs.Lower(strs.Full(err.Error())), "download_failed")
	}
	extra := pictureExtra(picture)
	extra["upscaled"], extra["upscale_factor"], extra["job_id"] = true, request.Factor, handle
	result := call.Made(saved, "image", extra)
	result.Model = cmp.Or(picture.GetModel(), call.Model)
	return result
}

// Lets go of an upscale icebath stopped at the extension, so it does not go on with it, while its code still runs
func (o offer) cancel(cfg *config.Config, handle string) {
	if guest, ok := o.host.Runs(cfg.Profile(), o.guest.Extension().Name); ok && handle != "" {
		guest.Ask(context.Background(), kind, o.key, &protocolv1.UpscaleCancel{Handle: handle}, nil, cancelLimit)
	}
}

// Sections of what the image and video services of a profile's extensions draw and make videos with, under the settings of each extension
// that has any: a section of each image service holding its model and the arguments of its own a user sets, and one of the models of its
// video services. They are made while settings are read, so only the extensions running already are asked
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
		settings := []config.Setting{{Key: o.model(), Title: "Model", About: "The model " + o.title() + " draws with.", Default: "",
			Empty: true, Picks: generationconfig.ImageModelOf(o.name)}}
		properties := generation.ImageTakes{Arguments: o.spec.GetArguments().AsMap()}.Properties()
		for _, name := range slices.Sorted(maps.Keys(properties)) {
			if setting, ok := argumentSetting(o.argument(name), name, properties[name]); ok {
				settings = append(settings, setting)
			}
		}
		out = append(out, config.Section{Key: o.section(), Parent: parent, Title: o.title(), About: "What " + o.title() + " draws with",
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
					About: "The model " + v.title() + " makes videos with.", Default: "", Empty: true,
					Picks: generationconfig.VideoModelOf(v.name)})
			}
		}
	}
	return out
}

// Setting a user sets an argument of a service's own with on its page, as its property describes it. false for a property of a kind no
// setting holds, such as a list, or a name a key can't hold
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
		// Left empty, the service takes its own default, which only it knows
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
	return []doctor.Check{{Name: "extensions.images", Title: "Image services of extensions", Area: doctor.AreaExtensions, Order: 66, Run: s.check}}
}

// Image services the running extensions of the profile registered that the profile can't take whole: one whose name can't be part of a
// setting's key or that another service has, which is left out, and an argument of its own a user can't set on its page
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
				out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The image service " + title + " of the extension " + e.Title() +
					" is left out: its name can't be part of a setting's key", Key: key,
					Fix: "Ask whoever wrote " + e.Title() + " to name the service with lower case letters, digits, - and _."})
				continue
			}
			o := offer{guest: guest, key: item.Key, spec: item.Spec, name: name}
			if host != nil {
				if taken, ok := host.Service(cfg, generation.Image, name); ok && taken.Images.Section != o.section() {
					out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The image service " + title + " of the extension " + e.Title() +
						" is left out: " + taken.Title + " has the name " + name, Key: key,
						Fix: "Turn off the other in /extensions, or ask whoever wrote " + e.Title() + " to rename the service."})
					continue
				}
			}
			properties := generation.ImageTakes{Arguments: item.Spec.GetArguments().AsMap()}.Properties()
			for name, property := range properties {
				if _, ok := argumentSetting(o.argument(name), name, property); !ok {
					out = append(out, doctor.Finding{Status: doctor.Note, Text: "The argument " + name + " of the image service " + title +
						" can't be set on its page, only by the agent: its name or its kind holds no setting", Key: key + "/" + name})
				}
			}
		}
	}
	return out, nil
}

// What is wrong with an image service an extension registers that its spec reading does not say
func imageFaults(spec proto.Message) []string {
	s, ok := spec.(*protocolv1.ImageService)
	if !ok {
		return nil
	}
	var out []string
	if arguments := s.GetArguments().AsMap(); len(arguments) > 0 {
		properties, _ := arguments["properties"].(map[string]any)
		if err := schema.Check(arguments); err != nil {
			out = append(out, "Its arguments are no JSON schema icebath can read ("+strings.TrimSuffix(err.Error(), ".")+"), so none of them is "+
				"passed.")
		} else if arguments["type"] != "object" || len(properties) == 0 {
			out = append(out, "Its arguments are no schema of an object with properties, so none of them is offered.")
		}
		for _, name := range slices.Sorted(maps.Keys(properties)) {
			if generation.Shared(name) {
				out = append(out, fmt.Sprintf("Its argument %s has the name of one every image service shares, so it is left out.", name))
			}
		}
	}
	for _, factor := range s.GetFactors() {
		if factor < 2 {
			out = append(out, fmt.Sprintf("It enlarges pictures %d times, which enlarges nothing, so that factor is left out.", factor))
		}
	}
	for _, control := range s.GetControls() {
		if !slices.Contains(generation.Controls, control) {
			out = append(out, fmt.Sprintf("It takes the creative control %s, which icebath does not have, so it is left out.", control))
		}
	}
	var ids []string
	for _, model := range s.GetModels() {
		ids = append(ids, model.GetId())
	}
	if fallback := s.GetDefaultModel(); fallback != "" && len(ids) > 0 && !slices.Contains(ids, fallback) {
		out = append(out, fmt.Sprintf("Its default model %s is none of the models it names.", fallback))
	}
	return out
}
