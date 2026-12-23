package provider

import "github.com/lotekrelay/icebath/v2/internal/config"

// regions returns the supported Vertex AI regions, with global first.
func regions() []config.Option {
	options := make([]config.Option, 0, len(vertexRegions))
	for _, region := range vertexRegions {
		options = append(options, config.Option{Value: region[0], Title: region[0], About: region[1]})
	}
	return options
}

// vertexRegions maps Vertex AI region IDs to human-readable location labels.
var vertexRegions = [][2]string{
	{"global", "Google picks the region"}, {"us", "Google picks a region in the United States"},
	{"eu", "Google picks a region in the European Union"}, {"us-central1", "Iowa"}, {"us-east1", "South Carolina"}, {"us-east4", "Northern Virginia"},
	{"us-east5", "Columbus"}, {"us-south1", "Dallas"}, {"us-west1", "Oregon"}, {"us-west4", "Las Vegas"},
	{"northamerica-northeast1", "Montreal"}, {"southamerica-east1", "Sao Paulo"}, {"europe-west1", "Belgium"}, {"europe-west2", "London"},
	{"europe-west3", "Frankfurt"}, {"europe-west4", "Netherlands"}, {"europe-west6", "Zurich"}, {"europe-west8", "Milan"},
	{"europe-west9", "Paris"}, {"europe-north1", "Finland"}, {"europe-southwest1", "Madrid"}, {"europe-central2", "Warsaw"},
	{"asia-east1", "Taiwan"}, {"asia-east2", "Hong Kong"}, {"asia-northeast1", "Tokyo"}, {"asia-northeast3", "Seoul"},
	{"asia-south1", "Mumbai"}, {"asia-southeast1", "Singapore"}, {"australia-southeast1", "Sydney"}, {"me-central1", "Doha"},
	{"me-central2", "Dammam"}, {"me-west1", "Tel Aviv"},
}
