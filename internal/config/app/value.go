package app

import (
	"context"
	"encoding/json"

	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
)

// Raw returns the stored text for a setting or a profile variable, with credentials unmasked. It returns an empty string when nothing is
// stored under the key. A value that is not text comes back as JSON
func Raw(ctx context.Context, service configv1connect.ConfigServiceClient, key, profile string) (string, error) {
	response, err := service.Value(ctx, &configv1.ValueRequest{Key: key, Profile: profile, Raw: true})
	if err != nil || !response.GetFound() {
		return "", err
	}
	var text string
	if json.Unmarshal([]byte(response.GetJson()), &text) != nil {
		return response.GetJson(), nil
	}
	return text, nil
}
