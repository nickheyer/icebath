package status

import (
	"github.com/nickheyer/icebath/internal/install"
	"github.com/nickheyer/icebath/internal/status"
)

// Rows of the image icebath runs from, as its provenance marker names it: the image, the version and commit it was built with, the part of
// icebath it carries, and the tag a newer one is pulled by
func image() []status.Row {
	marker, there, err := install.Marker()
	switch {
	case !there:
		return []status.Row{{Label: "Image", Value: "Not built from icebath's Dockerfile", Mark: status.Warn,
			Notes: []string{"The image carries no provenance marker, so updates and uninstalls leave icebath to whoever builds it."}}}
	case err != nil:
		return []status.Row{{Label: "Image", Value: "Its provenance marker does not read", Mark: status.Warn, Notes: []string{err.Error()}}}
	}
	rows := []status.Row{{Label: "Image", Value: marker.Image}}
	if marker.Version != "" {
		rows = append(rows, status.Row{Label: "Image version", Value: marker.Version})
	}
	if marker.Revision != "" {
		rows = append(rows, status.Row{Label: "Image commit", Value: marker.Revision})
	}
	if marker.Tier != "" {
		rows = append(rows, status.Row{Label: "Image tier", Value: string(marker.Tier)})
	}
	return append(rows, status.Row{Label: "Newer image", Value: marker.Image + ":" + marker.Tag()})
}
