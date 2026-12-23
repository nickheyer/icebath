package doctor

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/install"
)

// Recovery advice for tampered or unreadable container images.
const pullAgain = "Pull ghcr.io/lotekrelay/icebath again and recreate the container (for example docker compose up -d --force-recreate)."

// image verifies the container image provenance marker when running inside a container.
func image(_ context.Context, _ *config.Config) ([]doctor.Finding, error) {
	marker, there, err := install.Marker()
	in := install.Current()
	switch {
	case !there && !install.Contained():
		return nil, nil
	case !there:
		finding := doctor.Finding{Status: doctor.Note, Text: "icebath is running in a container not built from its official Dockerfile",
			Detail: in.Program, Key: "unmarked"}
		if in.Method == install.Image {
			finding.Status = doctor.Warn
			finding.Fix = "Updates and uninstalls are managed by whoever builds this container image. Run ghcr.io/lotekrelay/icebath, " +
				"or build FROM it, so icebath can identify the image."
		}
		return []doctor.Finding{finding}, nil
	case err != nil:
		return []doctor.Finding{{Status: doctor.Warn, Text: "Container image provenance marker is unreadable", Detail: doctor.Said(err),
			Key: "unreadable", Fix: "Updates and uninstalls cannot identify the image without a valid marker. " + pullAgain}}, nil
	case !marker.Describes(in.Program):
		return []doctor.Finding{{Status: doctor.Note, Text: "icebath is running a replaced binary inside container image " + named(marker),
			Detail: in.Program + " (expected " + marker.Program + ")", Key: "foreign"}}, nil
	}
	running := install.Running()
	version := strings.TrimPrefix(running.Version, "v")
	var built string
	switch {
	case marker.Revision != "" && running.Commit != "" && marker.Revision != running.Commit:
		built = short(marker.Revision)
	case marker.Version != "" && version != "" && install.Compare(marker.Version, version) != 0:
		built = marker.Version
	default:
		return []doctor.Finding{{Status: doctor.Good, Text: "icebath matches container image " + named(marker), Detail: marker.Program}}, nil
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "Container binary was replaced", Key: "replaced",
		Detail: "Image built with " + built + ", running " + running.Line(),
		Fix:    "Changes inside a container are lost when it is recreated, and container updates arrive as new images. " + pullAgain}}, nil
}

// named formats the image name and version for display.
func named(marker install.Provenance) string {
	name := marker.Image
	if name == "" {
		name = "icebath"
	}
	if marker.Version != "" {
		name += " " + marker.Version
	}
	return name
}

// short returns the first 7 characters of a commit hash.
func short(commit string) string {
	return commit[:min(len(commit), 7)]
}
