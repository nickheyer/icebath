package app

import (
	"context"
	"encoding/json"

	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
)

// Text a setting or a variable of the profile holds as it is kept, a credential unmasked. Empty when nothing holds it. A value that is no
// text comes back as its JSON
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
