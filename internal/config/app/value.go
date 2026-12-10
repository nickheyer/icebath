package app

import (
	"context"
	"encoding/json"

	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
)

// Raw returns the unmasked text value for a setting or profile variable,
// returning "" if unset or JSON for non-string values.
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
