package server

import (
	"cmp"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
)

// A run a webhook starts is admitted for the webhook by its route, which is its name, and under no request id of its own: the list of
// events folds a delivery sent twice before the run starts, so each run is an input of its own
func TestAWebhookRunIsAdmittedForItsRoute(t *testing.T) {
	s := &Service{}
	for _, deliver := range []string{"", "telegram:42"} {
		request := s.request(&arrival{profile: "default", hook: &Hook{Name: "deploys"}, event: "push", deliver: deliver}, "Pushed.")
		if request.Principal != authority.PrincipalWebhook.With("deploys") || request.Principal.Kind() != authority.PrincipalWebhook ||
			request.Principal.Subject() != "deploys" || request.RequestID != "" {
			t.Fatalf("the run of the webhook deploys is admitted for %q under the request id %q", request.Principal, request.RequestID)
		}
		if err := request.Principal.Check(); err != nil {
			t.Fatalf("the principal of the webhook deploys is refused: %v", err)
		}
		want := cmp.Or(deliver, runner.Local)
		if request.Profile != "default" || request.Source != Source || request.Origin != "deploys" || request.Deliver != want ||
			request.Failure != want || !request.Unattended {
			t.Fatalf("the run of the webhook deploys: %+v", request)
		}
	}
}
