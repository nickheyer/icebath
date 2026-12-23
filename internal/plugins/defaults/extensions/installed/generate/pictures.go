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

	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// handedFolder is the subdirectory in an extension's data dir used for staging oversized input images.
const handedFolder = "icebath-pictures"

// handing: stages input images for an extension call, inlining files up to pictureLimit and copying larger files to the extension's data directory.
type handing struct {
	job *generation.Job
	// Extension data directory and temporary copies created for cleanup.
	data   string
	copies []string
}

// picture converts source into an HTTP URL, data URL, or temporary file path for the extension.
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
		// Avoid printing raw binary data URLs in error messages.
		named := source
		if strings.HasPrefix(lower, "data:") {
			named = "The data URL"
		}
		return "", fmt.Errorf("%s is not a supported image format", named)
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

// pictures converts every source image, dropping empty entries.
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

// clean deletes temporary staged image files.
func (h *handing) clean() {
	for _, path := range h.copies {
		os.Remove(path)
	}
	h.copies = nil
}

// ending returns the file extension for a MIME subtype, defaulting to png.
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

// keepPicture stores an extension-generated image in the profile cache from a URL, data URL, or local file.
func keepPicture(ctx context.Context, job *generation.Job, prefix, image string) (string, error) {
	image = strings.TrimSpace(image)
	lower := strings.ToLower(image)
	switch {
	case image == "":
		return "", errors.New("empty image response")
	case strings.HasPrefix(lower, "data:"):
		return job.Download(ctx, generation.Image, image, generation.Fetch{Prefix: prefix})
	case generation.Remote(image):
		saved, err := job.Download(ctx, generation.Image, image, generation.Fetch{Prefix: prefix})
		if err != nil {
			log.Warn().Msgf("Failed to download image from %s (%v), keeping original URL", image, err)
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
		return "", fmt.Errorf("file %s is not a supported image format", image)
	}
	return job.Save(generation.Image, data, prefix, cmp.Or(ending(kind), "png"))
}
