package generate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Folder of an extension's data folder that pictures too large to hand inline are copied to while it reads them
const handedFolder = "icebath-pictures"

// Pictures a call hands an extension: an address as it is, a picture of this computer or a data URL as a data URL up to pictureLimit, and
// a larger one copied into the extension's own data folder and handed as that path, which the extension reads without a grant and which
// is removed once it answered. A picture is never inlined beyond the bound
type handing struct {
	job *generation.Job
	// The extension's data folder, and the copies made in it
	data   string
	copies []string
}

// One picture as the extension is handed it, empty for none
func (h *handing) picture(source string) (string, error) {
	source = strings.TrimSpace(source)
	lower := strings.ToLower(source)
	if source == "" || strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return source, nil
	}
	var data []byte
	var err error
	if strings.HasPrefix(lower, "data:") {
		data, _, err = generation.Inline(source)
	} else {
		data, err = h.job.Local(source)
	}
	if err != nil {
		return "", err
	}
	kind := generation.Sniff(data)
	switch {
	case kind == "":
		// A data address is named as one rather than by its bytes, which are not text
		named := source
		if strings.HasPrefix(lower, "data:") {
			named = "The data address"
		}
		return "", fmt.Errorf("%s is not a picture of a kind icebath knows.", named)
	case len(data) <= pictureLimit:
		return generation.DataURL(kind, data), nil
	}
	dir := filepath.Join(h.data, handedFolder)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, strs.Random(12)+"."+ending(kind))
	if err := fsx.Write(path, data, 0o600); err != nil {
		return "", err
	}
	h.copies = append(h.copies, path)
	return path, nil
}

// Every picture as the extension is handed it, the empty ones left out
func (h *handing) pictures(sources []string) ([]string, error) {
	var out []string
	for _, source := range sources {
		handed, err := h.picture(source)
		if err != nil {
			return nil, err
		}
		if handed != "" {
			out = append(out, handed)
		}
	}
	return out, nil
}

// Removes the copies made for the extension, which it answered
func (h *handing) clean() {
	for _, path := range h.copies {
		os.Remove(path)
	}
	h.copies = nil
}

// Ending of the file of a picture of the kind, png for one of none
func ending(kind string) string {
	_, subtype, _ := strings.Cut(kind, "/")
	switch subtype = strings.TrimSuffix(subtype, "+xml"); subtype {
	case "jpeg":
		return "jpg"
	case "":
		return "png"
	}
	return subtype
}

// Keeps a picture an extension made in the profile's cache of pictures: an address downloaded, a data URL decoded, a file of this computer,
// such as one of the extension's data folder, copied. An address that could not be downloaded handed on as it is
func keepPicture(ctx context.Context, job *generation.Job, prefix, image string) (string, error) {
	image = strings.TrimSpace(image)
	lower := strings.ToLower(image)
	switch {
	case image == "":
		return "", errors.New("it did not give a picture")
	case strings.HasPrefix(lower, "data:"):
		return job.Download(ctx, generation.Image, image, generation.Fetch{Prefix: prefix})
	case generation.Remote(image):
		saved, err := job.Download(ctx, generation.Image, image, generation.Fetch{Prefix: prefix})
		if err != nil {
			log.Warn().Msgf("The picture at %s could not be saved (%v), so its address is used instead", image, err)
			return image, nil
		}
		return saved, nil
	}
	data, err := job.Local(image)
	if err != nil {
		return "", err
	}
	kind := generation.Sniff(data)
	if kind == "" {
		return "", fmt.Errorf("the file %s does not contain a picture of a kind icebath knows", image)
	}
	return job.Save(generation.Image, data, prefix, cmp.Or(ending(kind), "png"))
}
