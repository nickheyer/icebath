package doctor

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/install"
)

// What a person does about an image whose marker can't be trusted: the published image, pulled again, made into a new container
const pullAgain = "Pull ghcr.io/nickheyer/icebath again and make the container anew, such as with docker compose up -d --force-recreate."

// Whether the container icebath runs in is icebath's image as its provenance marker says, the marker naming the program that runs; nothing
// to say outside a container
func image(_ context.Context, _ *config.Config) ([]doctor.Finding, error) {
	marker, there, err := install.Marker()
	in := install.Current()
	switch {
	case !there && !install.Contained():
		return nil, nil
	case !there:
		finding := doctor.Finding{Status: doctor.Note, Text: "icebath runs in a container that was not built from its Dockerfile",
			Detail: in.Program, Key: "unmarked"}
		if in.Method == install.Image {
			finding.Status = doctor.Warn
			finding.Fix = "Updates and uninstalls leave this icebath to whoever builds the image it runs in. Run icebath from the image " +
				"ghcr.io/nickheyer/icebath, or build yours FROM it, so icebath knows how it came here."
		}
		return []doctor.Finding{finding}, nil
	case err != nil:
		return []doctor.Finding{{Status: doctor.Warn, Text: "The provenance marker of the image does not read", Detail: doctor.Said(err),
			Key: "unreadable", Fix: "Updates and uninstalls can't name the image without it. " + pullAgain}}, nil
	case !marker.Describes(in.Program):
		return []doctor.Finding{{Status: doctor.Note, Text: "icebath runs a program of its own inside the image " + named(marker),
			Detail: in.Program + ", not " + marker.Program, Key: "foreign"}}, nil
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
		return []doctor.Finding{{Status: doctor.Good, Text: "icebath runs as the image " + named(marker) + " built it", Detail: marker.Program}}, nil
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "The program of the image was replaced", Key: "replaced",
		Detail: "The image was built with " + built + ", the program runs " + running.Line(),
		Fix:    "A program changed inside a container goes with the container, and updates of an image come as a new image. " + pullAgain}}, nil
}

// The image as a person reads it: its name and the version it was built with
func named(marker install.Provenance) string {
	name := marker.Image
	if name == "" {
		name = "of icebath"
	}
	if marker.Version != "" {
		name += " " + marker.Version
	}
	return name
}

// Commit cut to the seven digits a person reads
func short(commit string) string {
	return commit[:min(len(commit), 7)]
}
