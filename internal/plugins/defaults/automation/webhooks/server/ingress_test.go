package server

import (
	"cmp"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
)

// TestAWebhookRunIsAdmittedForItsRoute verifies that webhook runs use the route principal without a request ID.
func TestAWebhookRunIsAdmittedForItsRoute(t *testing.T) {
	s := &Service{}
	for _, deliver := range []string{"", "telegram:42"} {
		request := s.request(&arrival{profile: "default", hook: &Hook{Name: "deploys"}, event: "push", deliver: deliver}, "Pushed.")
		if request.Principal != authority.PrincipalWebhook.With("deploys") || request.Principal.Kind() != authority.PrincipalWebhook ||
			request.Principal.Subject() != "deploys" || request.RequestID != "" {
			t.Fatalf("webhook deploys admitted for %q with request ID %q", request.Principal, request.RequestID)
		}
		if err := request.Principal.Check(); err != nil {
			t.Fatalf("webhook deploys principal rejected: %v", err)
		}
		want := cmp.Or(deliver, runner.Local)
		if request.Profile != "default" || request.Source != Source || request.Origin != "deploys" || request.Deliver != want ||
			request.Failure != want || !request.Unattended {
			t.Fatalf("unexpected request for webhook deploys: %+v", request)
		}
	}
}
