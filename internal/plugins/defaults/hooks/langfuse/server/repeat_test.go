package server

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"google.golang.org/protobuf/proto"

	langfuseconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/langfuse/traces"
	langfusev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/langfuse/v1"
)

// TestATestSentAgainWithItsRequestIDSendsOneTrace verifies that LangfuseService.Test sent again with the request ID of an earlier one
// answers as the first did and sends no second test trace, and that another request ID, or none, sends one more.
func TestATestSentAgainWithItsRequestIDSendsOneTrace(t *testing.T) {
	var traced atomic.Int32
	langfuse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		traced.Add(1)
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(langfuse.Close)
	cfg := langfused(t)
	profile := cfg.In("default")
	for key, value := range map[string]string{langfuseconfig.PublicKey: "pk-lf-0123456789abcdef",
		langfuseconfig.SecretKey: "sk-lf-fedcba9876543210", langfuseconfig.BaseURL: langfuse.URL} {
		if err := profile.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	svc := &service{config: cfg, traces: traces.New(cfg, nil)}
	test := func(id string) *langfusev1.TestResponse {
		t.Helper()
		answer, err := svc.Test(t.Context(), &langfusev1.TestRequest{Profile: "default", RequestId: id})
		if err != nil {
			t.Fatalf("Test with request ID %q: %v", id, err)
		}
		return answer
	}
	first := test("test-a")
	if !first.GetOk() || traced.Load() != 1 {
		t.Fatalf("first Test = %v after %d traces, want it accepted after one trace", first, traced.Load())
	}
	if again := test("test-a"); !proto.Equal(again, first) || traced.Load() != 1 {
		t.Fatalf("Test sent again with its request ID = %v after %d traces, want the first answer after one trace", again, traced.Load())
	}
	if other := test("test-b"); !other.GetOk() || traced.Load() != 2 {
		t.Fatalf("Test with another request ID = %v after %d traces, want a second trace", other, traced.Load())
	}
	if bare := test(""); !bare.GetOk() || traced.Load() != 3 {
		t.Fatalf("Test with no request ID = %v after %d traces, want a third trace", bare, traced.Load())
	}
}
