package server

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	hub "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/skills/skills"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	staged "github.com/lotekrelay/icebath/v2/internal/skills/pending"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	skillsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
)

// repeats sends call with the request ID request-a twice and fails unless the work took effect once, as effects counts it, and the
// second answer equals the first. It then sends call with the request ID request-b and with no request ID, and fails unless again
// reports from each answer, and from whether effects grew, that the work ran again.
func repeats[T proto.Message](t *testing.T, what string, call func(id string) (T, error), effects func() int,
	again func(answer T, err error, grew bool) bool) {
	t.Helper()
	before := effects()
	first, err := call("request-a")
	if err != nil {
		t.Fatalf("%s with a request ID = %v", what, err)
	}
	if done := effects() - before; done != 1 {
		t.Fatalf("%s with a request ID took effect %d times, want once", what, done)
	}
	repeat, err := call("request-a")
	if err != nil || !proto.Equal(first, repeat) {
		t.Fatalf("%s sent again with the same request ID = %v, %v, want the first answer %v", what, repeat, err, first)
	}
	if done := effects() - before; done != 1 {
		t.Fatalf("%s sent again with the same request ID took effect again, %d times in all, want once", what, done)
	}
	for _, id := range []string{"request-b", ""} {
		was := effects()
		answer, err := call(id)
		if !again(answer, err, effects() > was) {
			t.Errorf("%s with the request ID %q = %v, %v, want the work done again", what, id, answer, err)
		}
	}
}

// refusedWith returns an again for repeats that reports a later call did the work again and was refused with code, because the first
// call had already done it.
func refusedWith[T proto.Message](code connect.Code) func(T, error, bool) bool {
	return func(_ T, err error, grew bool) bool {
		return !grew && connect.CodeOf(err) == code
	}
}

// TestBundleChangesWithARequestIDAreMadeOnce verifies that SaveBundle and DeleteBundle sent again with the same request ID answer as the
// first request did without changing the bundles again, and that the same request with another request ID or with none changes them
// again, which is refused because the first request already made the change.
func TestBundleChangesWithARequestIDAreMadeOnce(t *testing.T) {
	s := bundling(t)
	ctx := t.Context()
	reviews := func() int {
		n := 0
		for _, b := range listed(t, s) {
			if b.GetSlug() == "review" {
				n++
			}
		}
		return n
	}
	repeats(t, "SaveBundle", func(id string) (*skillsv1.SaveBundleResponse, error) {
		return s.SaveBundle(ctx, &skillsv1.SaveBundleRequest{Name: "review", Skills: []string{"notes"}, RequestId: id})
	}, reviews, refusedWith[*skillsv1.SaveBundleResponse](connect.CodeAlreadyExists))
	repeats(t, "DeleteBundle", func(id string) (*skillsv1.DeleteBundleResponse, error) {
		return s.DeleteBundle(ctx, &skillsv1.DeleteBundleRequest{Name: "review", RequestId: id})
	}, func() int { return 1 - reviews() }, refusedWith[*skillsv1.DeleteBundleResponse](connect.CodeNotFound))
}

// TestAnUninstallWithARequestIDRemovesOnce verifies that Uninstall sent again with the same request ID answers as the first request did,
// and that the same request with another request ID or with none runs the uninstall again, which finds no hub skill of that name.
func TestAnUninstallWithARequestIDRemovesOnce(t *testing.T) {
	s := bundling(t)
	ctx := t.Context()
	s.hub = hub.Register(s.skills, &terminal.Registry{})
	scope := s.skills.Scope(s.config, "")
	folder := filepath.Join(scope.Dir(), "notes")
	if err := scope.UpdateLock(ctx, func(lock *skills.Lock) (bool, error) {
		lock.Installed["notes"] = &skills.Installed{Source: "official", Identifier: "official/notes", Trust: "builtin",
			InstallPath: "notes"}
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	gone := func() int {
		if fsx.Exists(folder) {
			return 0
		}
		return 1
	}
	repeats(t, "Uninstall", func(id string) (*skillsv1.UninstallResponse, error) {
		return s.Uninstall(ctx, &skillsv1.UninstallRequest{Name: "notes", RequestId: id})
	}, gone, func(answer *skillsv1.UninstallResponse, err error, grew bool) bool {
		return err == nil && !grew && !answer.GetOk()
	})
}

// TestAnAnswerWithARequestIDSettlesTheWriteOnce verifies that Answer sent again with the same request ID answers as the first request
// did, and that the same request with another request ID or with none answers the queued write again, which is gone.
func TestAnAnswerWithARequestIDSettlesTheWriteOnce(t *testing.T) {
	s := bundling(t)
	ctx := t.Context()
	queue := s.skills.Scope(s.config, "").Queue()
	queued, err := queue.Stage(ctx, staged.Record{Subsystem: staged.Skills, Action: "create", Summary: "Adds a skill.",
		Payload: json.RawMessage(`{"action": "create", "name": "drafts"}`)})
	if err != nil {
		t.Fatal(err)
	}
	settled := func() int {
		if _, err := queue.Get(queued.ID); err != nil {
			return 1
		}
		return 0
	}
	repeats(t, "Answer", func(id string) (*skillsv1.AnswerResponse, error) {
		return s.Answer(ctx, &skillsv1.AnswerRequest{Id: queued.ID, Approve: false, RequestId: id})
	}, settled, refusedWith[*skillsv1.AnswerResponse](connect.CodeNotFound))
}

// TestASecretAnswerWithARequestIDIsDeliveredOnce verifies that AnswerSecret sent again with the same request ID answers as the first
// request did, the secret delivered, and that the same request with another request ID or with none answers the prompt again, which is
// gone.
func TestASecretAnswerWithARequestIDIsDeliveredOnce(t *testing.T) {
	s := bundling(t)
	ctx := t.Context()
	profile := s.config.Profile()
	// A client listening for the profile's secret prompts is what lets a skill ask for one.
	events, stop := s.skills.SecretAsks(profile, nil)
	t.Cleanup(stop)
	asked := make(chan string, 1)
	go func() {
		value, _ := s.skills.AskSecret(ctx, s.config, "", "notes", skills.Variable{Name: "NOTES_KEY", Prompt: "The notes key."})
		asked <- value
	}()
	id := ""
	for id == "" {
		event, open := <-events
		if !open {
			t.Fatal("the secret prompt stream ended before the prompt opened")
		}
		id = event.Ask.ID
	}
	// A prompt that settled is reported settled to a listener that says it still shows it.
	answered := func() int {
		look, done := s.skills.SecretAsks(profile, []string{id})
		defer done()
		for len(look) > 0 {
			if event := <-look; event.Settled == id {
				return 1
			}
		}
		return 0
	}
	repeats(t, "AnswerSecret", func(request string) (*skillsv1.AnswerSecretResponse, error) {
		return s.AnswerSecret(ctx, &skillsv1.AnswerSecretRequest{Id: id, Value: "key-value", RequestId: request})
	}, answered, func(answer *skillsv1.AnswerSecretResponse, err error, grew bool) bool {
		return err == nil && !grew && answer.GetGone()
	})
	if value := <-asked; value != "key-value" {
		t.Errorf("the skill asking for the secret got %q, want the value answered once", value)
	}
}
