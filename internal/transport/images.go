package transport

import (
	"errors"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Words of a refusal, in lower case, that say the model takes no images
var imageRefusals = []string{
	"only 'text' content type is supported",
	"only text content type is supported",
	"image_url is not supported",
	"image content is not supported",
	"multimodal is not supported",
	"multimodal content is not supported",
	"multimodal input is not supported",
	"vision is not supported",
	"vision input is not supported",
	"does not support images",
	"does not support image input",
	"does not support multimodal",
	"does not support vision",
	"model does not support image",
	"unexpected item type in content",
	"image_url'. expected",
	"unknown variant `image_url`, expected `text`",
	"unknown variant image_url, expected text",
	"no endpoints found that support image input",
	"is not a multimodal model",
}

// Words of a refusal, in lower case, that say an image sent could not be read though the model takes images
var corruptImages = []string{
	"image data you provided does not represent a valid image",
	"failed to decode image",
}

// ImagesRefused reads the provider's words in a failed request for its images: refused when the model takes no images, so the route
// learns to send none, and corrupt when an image sent could not be read, so the request goes again without its images and nothing is
// learned. A corrupt image wins over a refusal, and a failure with a status outside 4xx is neither
func ImagesRefused(err error) (refused, corrupt bool) {
	text, ok := refusalTexts(err)
	if !ok {
		return false, false
	}
	said := func(phrase string) bool { return strings.Contains(text, phrase) }
	if slices.ContainsFunc(corruptImages, said) {
		return false, true
	}
	return slices.ContainsFunc(imageRefusals, said), false
}

// refusalTexts returns the provider's words in a failed request in lower case: the message, every text of the error body and the raw
// error. False for no failure and for one whose status is outside 4xx
func refusalTexts(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	var texts []string
	status := 0
	if failure, ok := errors.AsType[*provider.APIError](err); ok {
		status = failure.StatusCode
		texts = bodyTexts(failure.Body, texts)
		if !failure.Own {
			texts = append(texts, failure.Message)
			if failure.Err != nil {
				texts = append(texts, failure.Err.Error())
			}
		}
	} else if stream, ok := errors.AsType[*StreamError](err); ok {
		status = stream.Status
		texts = append(bodyTexts(stream.Body, texts), stream.Text)
	} else {
		texts = append(texts, err.Error())
	}
	if status != 0 && (status < 400 || status >= 500) {
		return "", false
	}
	return strings.ToLower(strings.Join(texts, "\n")), true
}

// bodyTexts appends every text a decoded error body holds, at any depth.
func bodyTexts(v any, out []string) []string {
	switch t := v.(type) {
	case string:
		return append(out, t)
	case map[string]any:
		for _, value := range t {
			out = bodyTexts(value, out)
		}
	case []any:
		for _, item := range t {
			out = bodyTexts(item, out)
		}
	}
	return out
}
