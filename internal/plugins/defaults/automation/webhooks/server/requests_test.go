package server

import (
	"context"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	webhooksv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/webhooks/v1"
)

// counting is a webhook kind that keeps subscriptions Renew refreshes, counting each renewal.
type counting struct {
	renewed *atomic.Int32
}

func (c counting) Kinds() []Kind {
	return []Kind{{Name: "counted", Title: "Counted", About: "Subscriptions kept with a service",
		Renew: func(context.Context, *config.Config, *Hook) (string, error) {
			return "Renewal " + strconv.Itoa(int(c.renewed.Add(1))) + ".", nil
		}}}
}

// TestWebhookRequestsActOncePerRequestID verifies that Save, Rotate, Test, Renew and Remove sent again with the same request ID get the
// first answer, a secret it issued included, and act once, while another request ID and a request with no request ID each act again.
func TestWebhookRequestsActOncePerRequestID(t *testing.T) {
	cfg, s, srv := saving(t)
	renewed := &atomic.Int32{}
	s.Register(counting{renewed: renewed})
	drv := newFakeDriver()
	s.host.Register(drv)
	ctx := t.Context()
	secretOf := func(name string) string {
		t.Helper()
		hooks, err := storeOf(cfg).Load()
		if err != nil || hooks[name] == nil {
			t.Fatalf("the stored webhook %s = %v, %v", name, hooks[name], err)
		}
		return hooks[name].Secret
	}

	save := &webhooksv1.SaveRequest{Hook: &webhooksv1.Hook{Name: "deploys"}, RequestId: "save-a"}
	saved, err := srv.Save(ctx, save)
	if err != nil || saved.GetSecret() == "" {
		t.Fatalf("Save with save-a = %v, %v, want the webhook made with its secret", saved, err)
	}
	if again, err := srv.Save(ctx, save); err != nil || !proto.Equal(saved, again) || secretOf("deploys") != saved.GetSecret() {
		t.Fatalf("Save sent again with save-a = %v, %v, want the first answer and the first secret kept", again, err)
	}
	for _, id := range []string{"save-b", ""} {
		if _, err := srv.Save(ctx, &webhooksv1.SaveRequest{Hook: &webhooksv1.Hook{Name: "deploys"}, RequestId: id}); connect.CodeOf(err) !=
			connect.CodeInvalidArgument {
			t.Errorf("Save with request ID %q for a webhook that exists = %v, want InvalidArgument", id, err)
		}
	}

	rotate := &webhooksv1.NameRequest{Name: "deploys", RequestId: "rotate-a"}
	rotated, err := srv.Rotate(ctx, rotate)
	if err != nil || rotated.GetSecret() == "" || rotated.GetSecret() == saved.GetSecret() {
		t.Fatalf("Rotate with rotate-a = %v, %v, want a new secret", rotated, err)
	}
	if again, err := srv.Rotate(ctx, rotate); err != nil || !proto.Equal(rotated, again) || secretOf("deploys") != rotated.GetSecret() {
		t.Fatalf("Rotate sent again with rotate-a = %v, %v, want the first answer and its secret kept", again, err)
	}
	other, err := srv.Rotate(ctx, &webhooksv1.NameRequest{Name: "deploys", RequestId: "rotate-b"})
	if err != nil || other.GetSecret() == rotated.GetSecret() || secretOf("deploys") != other.GetSecret() {
		t.Errorf("Rotate with rotate-b = %v, %v, want another secret", other, err)
	}
	if bare, err := srv.Rotate(ctx, &webhooksv1.NameRequest{Name: "deploys"}); err != nil || bare.GetSecret() == other.GetSecret() {
		t.Errorf("Rotate with no request ID = %v, %v, want another secret", bare, err)
	}

	test := &webhooksv1.TestRequest{Name: "deploys", RequestId: "test-a"}
	tested, err := srv.Test(ctx, test)
	if err != nil || tested.GetStatus() != http.StatusAccepted {
		t.Fatalf("Test with test-a = %v, %v, want the event accepted", tested, err)
	}
	drv.wait(t)
	if again, err := srv.Test(ctx, test); err != nil || !proto.Equal(tested, again) || drv.count() != 1 {
		t.Fatalf("Test sent again with test-a = %v, %v after %d runs, want the first answer and one run", again, err, drv.count())
	}
	for i, id := range []string{"test-b", ""} {
		if more, err := srv.Test(ctx, &webhooksv1.TestRequest{Name: "deploys", RequestId: id}); err != nil ||
			more.GetStatus() != http.StatusAccepted {
			t.Fatalf("Test with request ID %q = %v, %v, want the event accepted", id, more, err)
		}
		drv.wait(t)
		if runs := drv.count(); runs != i+2 {
			t.Errorf("Test with request ID %q ran the webhook %d times in all, want %d", id, runs, i+2)
		}
	}

	if _, err := srv.Save(ctx, &webhooksv1.SaveRequest{Hook: &webhooksv1.Hook{Name: "watched", Kind: "counted"}}); err != nil {
		t.Fatal(err)
	}
	renew := &webhooksv1.NameRequest{Name: "watched", RequestId: "renew-a"}
	first, err := srv.Renew(ctx, renew)
	if err != nil || first.GetSaid() != "Renewal 1." {
		t.Fatalf("Renew with renew-a = %v, %v, want the first renewal", first, err)
	}
	if again, err := srv.Renew(ctx, renew); err != nil || !proto.Equal(first, again) || renewed.Load() != 1 {
		t.Fatalf("Renew sent again with renew-a = %v, %v after %d renewals, want the first answer and one renewal", again, err,
			renewed.Load())
	}
	for i, id := range []string{"renew-b", ""} {
		if more, err := srv.Renew(ctx, &webhooksv1.NameRequest{Name: "watched", RequestId: id}); err != nil ||
			more.GetSaid() != "Renewal "+strconv.Itoa(i+2)+"." {
			t.Errorf("Renew with request ID %q = %v, %v, want renewal %d", id, more, err, i+2)
		}
	}

	remove := &webhooksv1.NameRequest{Name: "deploys", RequestId: "remove-a"}
	removed, err := srv.Remove(ctx, remove)
	if err != nil {
		t.Fatalf("Remove with remove-a = %v", err)
	}
	if again, err := srv.Remove(ctx, remove); err != nil || !proto.Equal(removed, again) {
		t.Errorf("Remove sent again with remove-a = %v, %v, want the first answer", again, err)
	}
	for _, id := range []string{"remove-b", ""} {
		if _, err := srv.Remove(ctx, &webhooksv1.NameRequest{Name: "deploys", RequestId: id}); connect.CodeOf(err) !=
			connect.CodeInvalidArgument {
			t.Errorf("Remove with request ID %q for a webhook already gone = %v, want InvalidArgument", id, err)
		}
	}
}
