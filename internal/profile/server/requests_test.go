package server

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	profilev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
)

// sentOnce verifies that a request sent twice with the same request ID takes effect once and gets the first answer the second time, and
// that the same request with another request ID, and with none, takes effect again. undo puts back what a request that took effect
// changed, so every request that runs takes effect again and one answered from its receipt leaves what undo put back. effects counts
// what the requests did, or tells whether the change they make is in place.
func sentOnce[T proto.Message](t *testing.T, what string, send func(id string) (T, error), effects func() int, undo func()) {
	t.Helper()
	before := effects()
	first, err := send("request-a")
	if err != nil {
		t.Fatalf("%s: the first request = %v", what, err)
	}
	if effects() == before {
		t.Fatalf("%s: the first request took no effect", what)
	}
	undo()
	held := effects()
	again, err := send("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", what, again, err, first)
	}
	if effects() != held {
		t.Fatalf("%s: the request sent again with its request ID took effect again", what)
	}
	for _, id := range []string{"request-b", ""} {
		held := effects()
		if _, err := send(id); err != nil {
			t.Fatalf("%s: the request with request ID %q = %v, want it run again", what, id, err)
		}
		if effects() == held {
			t.Fatalf("%s: the request with request ID %q took no effect, want it run again", what, id)
		}
		undo()
	}
}

// answeredOnce verifies that a request sent twice with the same request ID gets the first answer the second time, also after change
// took away what the request acts on, and that the same request with another request ID, and with none, runs again and is answered for
// what change left. It is for calls whose effect a test cannot count.
func answeredOnce[T proto.Message](t *testing.T, what string, send func(id string) (T, error), change func()) {
	t.Helper()
	first, err := send("request-a")
	if err != nil {
		t.Fatalf("%s: the first request = %v", what, err)
	}
	change()
	again, err := send("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", what, again, err, first)
	}
	for _, id := range []string{"request-b", ""} {
		if answer, err := send(id); err == nil && proto.Equal(answer, first) {
			t.Errorf("%s: the request with request ID %q answered %v as the first one did, want it run again", what, id, answer)
		}
	}
}

// failing fails the first cleanup of a deleted profile, so the deletion is left unsettled for Settle to finish.
type failing struct{ failed bool }

func (f *failing) Delete(string) error {
	if f.failed {
		return nil
	}
	f.failed = true
	return errors.New("the saved data is in use")
}

// requestsIn returns a profile service and an in-process client of it for a settings folder holding the profiles default and spare,
// with a note in spare so its archive has one top-level folder. registrants are told of every deleted profile.
func requestsIn(t *testing.T, registrants ...profile.Registrant) (*service, profilev1connect.ProfileServiceClient, *profile.Profiles) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	profiles := profile.New(cfg)
	t.Cleanup(func() { _ = profiles.Close() })
	for _, registrant := range registrants {
		profiles.Register(registrant)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{profile.Default, "spare"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(cfg.ProfileDir("spare"), "notes.md"), []byte("Spare notes.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use(profile.Default); err != nil {
		t.Fatal(err)
	}
	s := &service{profiles: profiles}
	services := connect.NewServer()
	profilev1connect.RegisterProfileServiceHandler(services, s)
	return s, profilev1connect.NewProfileServiceClient(connect.NewClient(connectinprocess.New(services))), profiles
}

// uploaded sends data through Upload in two parts, the first carrying the request ID id, and returns the answer.
func uploaded(ctx context.Context, c profilev1connect.ProfileServiceClient, data []byte, id string) (*profilev1.UploadResponse, error) {
	stream, err := c.Upload(ctx)
	if err != nil {
		return nil, err
	}
	half := len(data) / 2
	for _, part := range []*profilev1.UploadRequest{{Chunk: data[:half], RequestId: id}, {Chunk: data[half:]}} {
		if err := stream.Send(part); errors.Is(err, io.EOF) {
			// A server that answered before it read every part ended the stream, and the answer is read below.
			break
		} else if err != nil {
			return nil, err
		}
	}
	return stream.CloseAndReceive()
}

// counted returns how many files folder holds, the parts of unfinished uploads left out, and 0 for a folder that does not exist.
func counted(t *testing.T, folder string) int {
	t.Helper()
	entries, err := os.ReadDir(folder)
	if errors.Is(err, fs.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".part") {
			count++
		}
	}
	return count
}

// TestProfileChangesAnswerARepeatOnce verifies, for every ProfileService call that takes a request ID, that a request sent again with
// the same request ID gets the first answer and does nothing twice, also after what it changed was put back, and that the same request
// with another request ID, and with none, acts again.
func TestProfileChangesAnswerARepeatOnce(t *testing.T) {
	s, c, profiles := requestsIn(t)
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// exists reports 1 while the profile name exists.
	exists := func(name string) func() int {
		return func() int {
			if profiles.Exists(name) {
				return 1
			}
			return 0
		}
	}
	// deleted deletes the profile name.
	deleted := func(name string) func() {
		return func() {
			_, err := s.Delete(ctx, &profilev1.DeleteRequest{Name: name})
			must(err)
		}
	}
	archive, _, err := profiles.Export("spare")
	must(err)

	sentOnce(t, "Describe", func(id string) (*profilev1.DescribeResponse, error) {
		return s.Describe(ctx, &profilev1.DescribeRequest{Name: "spare", Text: "Spare work.", RequestId: id})
	}, func() int {
		info, err := profiles.Info("spare")
		must(err)
		if info.Description == "Spare work." {
			return 1
		}
		return 0
	}, func() {
		_, err := s.Describe(ctx, &profilev1.DescribeRequest{Name: "spare", Clear: true})
		must(err)
	})

	_, err = s.Alias(ctx, &profilev1.AliasRequest{Name: "spare"})
	must(err)
	sentOnce(t, "Alias", func(id string) (*profilev1.AliasResponse, error) {
		return s.Alias(ctx, &profilev1.AliasRequest{Name: "spare", Remove: true, RequestId: id})
	}, func() int {
		aliases, err := profiles.Aliases()
		must(err)
		if aliases["spare"] == "" {
			return 1
		}
		return 0
	}, func() {
		_, err := s.Alias(ctx, &profilev1.AliasRequest{Name: "spare"})
		must(err)
	})

	_, err = s.Elsewhere(ctx, &profilev1.ElsewhereRequest{Name: "spare", Plugin: "remote"})
	must(err)
	sentOnce(t, "Elsewhere", func(id string) (*profilev1.ElsewhereResponse, error) {
		return s.Elsewhere(ctx, &profilev1.ElsewhereRequest{Name: "spare", Plugin: "remote", Clear: true, RequestId: id})
	}, func() int {
		if profile.AwayFrom(profiles.Config().Dir(), "spare") == nil {
			return 1
		}
		return 0
	}, func() {
		_, err := s.Elsewhere(ctx, &profilev1.ElsewhereRequest{Name: "spare", Plugin: "remote"})
		must(err)
	})
	// The last request put the marker back, and the calls below run on spare here.
	_, err = s.Elsewhere(ctx, &profilev1.ElsewhereRequest{Name: "spare", Plugin: "remote", Clear: true})
	must(err)

	sentOnce(t, "CollapsePaste", func(id string) (*profilev1.CollapsePasteResponse, error) {
		return s.CollapsePaste(ctx, &profilev1.CollapsePasteRequest{Profile: "spare", Text: "first line\nsecond line", RequestId: id})
	}, func() int { return counted(t, filepath.Join(profiles.Dir("spare"), "pastes")) }, func() {})

	sentOnce(t, "Rename", func(id string) (*profilev1.RenameResponse, error) {
		return s.Rename(ctx, &profilev1.RenameRequest{Old: "spare", New: "kept", RequestId: id})
	}, exists("kept"), func() {
		_, err := s.Rename(ctx, &profilev1.RenameRequest{Old: "kept", New: "spare"})
		must(err)
	})

	sentOnce(t, "Create", func(id string) (*profilev1.CreateResponse, error) {
		return s.Create(ctx, &profilev1.CreateRequest{Name: "fresh", RequestId: id})
	}, exists("fresh"), deleted("fresh"))

	sentOnce(t, "Delete", func(id string) (*profilev1.DeleteResponse, error) {
		return s.Delete(ctx, &profilev1.DeleteRequest{Name: "spare", RequestId: id})
	}, func() int { return 1 - exists("spare")() }, func() {
		_, err := s.Create(ctx, &profilev1.CreateRequest{Name: "spare"})
		must(err)
	})

	sentOnce(t, "Import", func(id string) (*profilev1.ImportResponse, error) {
		return s.Import(ctx, &profilev1.ImportRequest{Archive: archive, Name: "copy", RequestId: id})
	}, exists("copy"), deleted("copy"))

	dist := packed(t, "", map[string]string{profile.ManifestFile: "name: research\n", "SOUL.md": "Research persona.\n"})
	sentOnce(t, "Install", func(id string) (*profilev1.InstallResponse, error) {
		return s.Install(ctx, &profilev1.InstallRequest{Archive: dist, RequestId: id})
	}, exists("research"), deleted("research"))

	folder := t.TempDir()
	manifest := filepath.Join(folder, profile.ManifestFile)
	must(os.WriteFile(manifest, []byte("name: shelf\nversion: 1.0.0\n"), 0o644))
	_, err = s.Install(ctx, &profilev1.InstallRequest{Source: folder})
	must(err)
	answeredOnce(t, "Update", func(id string) (*profilev1.UpdateResponse, error) {
		return s.Update(ctx, &profilev1.UpdateRequest{Name: "shelf", RequestId: id})
	}, func() { must(os.WriteFile(manifest, []byte("name: shelf\nversion: 2.0.0\n"), 0o644)) })

	data := []byte("an archive sent in two parts")
	sentOnce(t, "Upload", func(id string) (*profilev1.UploadResponse, error) {
		return uploaded(ctx, c, data, id)
	}, func() int { return counted(t, filepath.Join(profiles.Config().Dir(), profile.UploadsFolder)) }, func() {})
}

// TestSettleAnswersARepeatOnce verifies that Settle sent again with the same request ID gets the first answer, the cleanup it finished,
// and that the same request with another request ID, and with none, runs again and finds nothing left to finish.
func TestSettleAnswersARepeatOnce(t *testing.T) {
	s, _, profiles := requestsIn(t, &failing{})
	ctx := t.Context()
	removed, err := s.Delete(ctx, &profilev1.DeleteRequest{Name: "spare"})
	if err != nil || len(removed.GetFailed()) == 0 {
		t.Fatalf("Delete = %v, %v, want a cleanup step that failed", removed, err)
	}
	if len(profiles.Gone()["spare"]) == 0 {
		t.Fatalf("unfinished cleanup = %v, want the deletion of spare", profiles.Gone())
	}
	answeredOnce(t, "Settle", func(id string) (*profilev1.SettleResponse, error) {
		return s.Settle(ctx, &profilev1.SettleRequest{Name: "spare", RequestId: id})
	}, func() {})
	if gone := profiles.Gone(); len(gone["spare"]) > 0 {
		t.Errorf("unfinished cleanup after Settle = %v, want none", gone)
	}
}
