package status

import (
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/status"
)

// image returns status rows describing the running container image from its provenance marker.
func image() []status.Row {
	marker, there, err := install.Marker()
	switch {
	case !there:
		return []status.Row{{Label: "Image", Value: "Custom container (no official provenance)", Mark: status.Warn,
			Notes: []string{"The image carries no provenance marker, so whoever built the image updates and removes icebath in it."}}}
	case err != nil:
		return []status.Row{{Label: "Image", Value: "Unreadable provenance marker", Mark: status.Warn, Notes: []string{err.Error()}}}
	}
	rows := []status.Row{{Label: "Image", Value: marker.Image}}
	if marker.Version != "" {
		rows = append(rows, status.Row{Label: "Image version", Value: marker.Version})
	}
	if marker.Revision != "" {
		rows = append(rows, status.Row{Label: "Image commit", Value: marker.Revision})
	}
	return append(rows, status.Row{Label: "Newer image", Value: marker.Image + ":" + marker.Tag()})
}
