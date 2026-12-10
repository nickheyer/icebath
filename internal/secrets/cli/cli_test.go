package cli

import (
	"context"
	"errors"
	"reflect"
	"testing"

	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
)

// listing mocks ConfigServiceClient.Get for testing written reference extraction.
type listing struct {
	configv1connect.ConfigServiceClient
	shown map[string]string
}

func (l listing) Get(_ context.Context, request *configv1.GetRequest) (*configv1.GetResponse, error) {
	shown, ok := l.shown[request.GetKey()]
	if !ok {
		return nil, errors.New("no such setting")
	}
	return &configv1.GetResponse{Setting: &configv1.Setting{Key: request.GetKey(), Shown: shown}}, nil
}

func TestReferencesAreSaidAsWritten(t *testing.T) {
	settings := listing{shown: map[string]string{"a.enabled": "${A_ON}", "a.cache": "5 minutes", "a.override": "On"}}
	got := References(context.Background(), settings, "", "a.enabled", "a.cache", "a.override", "a.missing")
	if !reflect.DeepEqual(got, map[string]string{"a.enabled": "${A_ON}"}) {
		t.Fatalf("got references %v, want %v", got, map[string]string{"a.enabled": "${A_ON}"})
	}
}
