package generation

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// A picture service of the test's own, as one of an extension reaches the host: arguments of its own under a schema, values a person set,
// and an upscale by two or four
type enlarger struct {
	asked *UpscaleRequest
}

// What the service declares it takes
func enlargerTakes() ImageTakes {
	return ImageTakes{
		Arguments: map[string]any{"type": "object", "properties": map[string]any{
			"steps":  map[string]any{"type": "integer", "minimum": 1, "maximum": 50},
			"style":  map[string]any{"type": "string", "enum": []any{"ink", "oil"}},
			"seed":   map[string]any{"type": "integer"},
			"prompt": map[string]any{"type": "string"},
		}},
		Defaults: map[string]any{"steps": 20, "missing": true},
		Factors:  []int{2, 4},
	}
}

func (e enlarger) Services(*config.Config) []Service {
	return []Service{{Name: "enlarger", Title: "Enlarger", Images: &Images{Section: "extensions.test.images.enlarger",
		Model: "extensions.test.images.enlarger.model", Takes: func(*config.Config) ImageTakes { return enlargerTakes() },
		Upscale: func(_ context.Context, _ *Job, request UpscaleRequest) Result {
			*e.asked = request
			return Call{Provider: "enlarger"}.Made("/cache/enlarged.png", "image", map[string]any{"upscale_factor": request.Factor})
		}}}}
}

func TestArgumentsCheckedAgainstTheSchema(t *testing.T) {
	takes := enlargerTakes()
	if _, ok := takes.Properties()["prompt"]; ok {
		t.Fatal("an argument of a name every service shares is offered as the service's own")
	}
	got, err := takes.Checked("Enlarger", map[string]any{"style": "ink", "seed": 7})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got["steps"] != 20 || got["style"] != "ink" || got["seed"] != 7 {
		t.Fatalf("checked arguments %v, want the user's steps beside the call's style and seed", got)
	}
	if got, err := takes.Checked("Enlarger", map[string]any{"steps": 30}); err != nil || got["steps"] != 30 {
		t.Fatalf("the call's own steps did not replace the user's: %v, %v", got, err)
	}
	var refused *Refusal
	_, err = takes.Checked("Enlarger", map[string]any{"steps": 80})
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), "steps is 80, above the maximum of 50") {
		t.Fatalf("steps past the schema's most refused as %v", err)
	}
	_, err = takes.Checked("Enlarger", map[string]any{"style": "watercolour"})
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), `style is "watercolour", expected one of "ink", "oil"`) {
		t.Fatalf("a style of none of the schema's refused as %v", err)
	}
	_, err = takes.Checked("Enlarger", map[string]any{"guidance": 7.5})
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), "takes no argument guidance") ||
		!strings.Contains(err.Error(), "seed, steps and style") {
		t.Fatalf("an argument the service does not declare was passed or refused as %v", err)
	}
	if _, err := (ImageTakes{}).Checked("Plain", map[string]any{"steps": 1}); err == nil {
		t.Fatal("an argument went to a service that takes none")
	}
	if got, err := (ImageTakes{}).Checked("Plain", nil); got != nil || err != nil {
		t.Fatalf("a call with no arguments to a service that takes none gave %v, %v", got, err)
	}
	unread := ImageTakes{Arguments: map[string]any{"type": "object", "properties": map[string]any{"steps": map[string]any{"type": "never"}}}}
	if _, err := unread.Checked("Broken", map[string]any{"steps": 1}); err == nil || !strings.Contains(err.Error(), "can't be read") {
		t.Fatalf("arguments under a schema that does not read refused as %v", err)
	}
}

func TestUpscaleTakesTheServicesFactors(t *testing.T) {
	var asked UpscaleRequest
	r := &Registry{}
	r.Register(enlarger{asked: &asked})
	services := r.Services(nil)
	if len(services) != 1 || services[0].Images.Upscale == nil {
		t.Fatal("the service's upscale is not offered")
	}
	takes := services[0].Images.Takes(nil)
	if factor, err := takes.Factor("Enlarger", 0); err != nil || factor != 2 {
		t.Fatalf("no factor asked came to %d, %v, want the first the service takes", factor, err)
	}
	if factor, err := takes.Factor("Enlarger", 4); err != nil || factor != 4 {
		t.Fatalf("a factor the service takes came to %d, %v", factor, err)
	}
	if _, err := takes.Factor("Enlarger", 3); err == nil || err.Error() != "Enlarger enlarges pictures 2 or 4 times, not 3." {
		t.Fatalf("a factor the service does not take refused as %v", err)
	}
	if _, err := (ImageTakes{}).Factor("Plain", 2); err == nil {
		t.Fatal("a service that upscales nothing took a factor")
	}
	result := services[0].Images.Upscale(context.Background(), &Job{}, UpscaleRequest{Image: "https://example.com/cat.png", Factor: 4})
	if !result.OK || asked.Factor != 4 || asked.Image != "https://example.com/cat.png" {
		t.Fatalf("the upscale was asked %+v and made %+v", asked, result)
	}
	if envelope := result.Envelope(Image); envelope["image"] != "/cache/enlarged.png" || envelope["upscale_factor"] != 4 {
		t.Fatalf("the model reads %v", envelope)
	}
}
