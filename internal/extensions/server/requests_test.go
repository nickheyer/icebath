package server

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	extensionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1"
)

// sourced writes an extension folder named name outside every profile, which Inspect reads as a local folder source, and returns its path.
func sourced(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, extensions.ManifestFile), []byte("name: "+name+"\ntitle: Sample\nversion: 1.0.0\n"),
		0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// recorded writes r as the install record of the extension name in cfg's profile.
func recorded(t *testing.T, cfg *config.Config, name string, r extensions.Record) {
	t.Helper()
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extensions.Folder(cfg), name, ".icebath-install.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// noteCounter is a registrant that counts the notes extensions give the open sessions of a profile.
type noteCounter struct {
	notes atomic.Int32
}

func (*noteCounter) Runtimes() []extensions.Runtime { return nil }
func (*noteCounter) Kinds() []extensions.Kind       { return nil }

// NoteOpen counts the note and reports that one open session took it.
func (n *noteCounter) NoteOpen(context.Context, *config.Config, string) int {
	n.notes.Add(1)
	return 1
}

// current returns the connection of the extension process the runtime started last.
func (r *broadcastRuntime) current() *wire.Conn {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.conn
}

// TestInspectAndInstallAnswerARepeatOnce verifies that Inspect and Install sent again with the same request ID get the first answer
// without staging or installing again, and that a request with another request ID or none stages or installs again.
func TestInspectAndInstallAnswerARepeatOnce(t *testing.T) {
	cfg, host, _, _, client := newExtensionHarness(t)
	seedCatalog(t, cfg)
	dir := sourced(t, "sample")
	ctx := t.Context()
	inspect := func(id string) *extensionsv1.Review {
		t.Helper()
		staged, err := client.Inspect(ctx, &extensionsv1.InspectRequest{Profile: "default", Source: dir, RequestId: id})
		if err != nil {
			t.Fatalf("Inspect with request ID %q: %v", id, err)
		}
		return staged
	}
	first := inspect("inspect-a")
	if again := inspect("inspect-a"); !proto.Equal(again, first) {
		t.Errorf("Inspect sent again with the same request ID = %v, want the first answer %v", again, first)
	}
	if other := inspect("inspect-b"); other.GetToken() == first.GetToken() {
		t.Errorf("Inspect with another request ID answered the first review %s, want a review of its own", first.GetToken())
	}
	if bare := inspect(""); bare.GetToken() == first.GetToken() {
		t.Errorf("Inspect with no request ID answered the first review %s, want a review of its own", first.GetToken())
	}
	install := func(id string) (*extensionsv1.InstallResponse, error) {
		return client.Install(ctx, &extensionsv1.InstallRequest{Profile: "default", Token: first.GetToken(), RequestId: id})
	}
	installed, err := install("install-a")
	if err != nil || !host.Has(cfg, "sample") {
		t.Fatalf("Install = %v, %v with sample installed %v, want it installed", installed, err, host.Has(cfg, "sample"))
	}
	if again, err := install("install-a"); err != nil || !proto.Equal(again, installed) {
		t.Errorf("Install sent again with the same request ID = %v, %v, want the first answer %v", again, err, installed)
	}
	// The first Install took the review, so a request that installs again finds no review to install.
	for _, id := range []string{"install-b", ""} {
		if _, err := install(id); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Errorf("Install of the taken review with request ID %q = %v, want FailedPrecondition from a second install", id, err)
		}
	}
}

// TestUpdateAndUpdateAllAnswerARepeatOnce verifies that Update and UpdateAll sent again with the same request ID get the first answer
// without staging or applying again, and that a request with another request ID or none stages or applies again.
func TestUpdateAndUpdateAllAnswerARepeatOnce(t *testing.T) {
	cfg, _, _, _, client := newExtensionHarness(t)
	seedCatalog(t, cfg)
	dir := sourced(t, "sample")
	place(t, cfg, "sample", "name: sample\ntitle: Sample\nversion: 0.9.0\n")
	recorded(t, cfg, "sample", extensions.Record{Source: extensions.FromFolder, URL: dir, Digest: "digest-a"})
	ctx := t.Context()
	stage := func(id string) *extensionsv1.Review {
		t.Helper()
		staged, err := client.Update(ctx, &extensionsv1.UpdateRequest{Profile: "default", Name: "sample", RequestId: id})
		if err != nil {
			t.Fatalf("Update with request ID %q: %v", id, err)
		}
		return staged
	}
	first := stage("update-a")
	if again := stage("update-a"); !proto.Equal(again, first) {
		t.Errorf("Update sent again with the same request ID = %v, want the first answer %v", again, first)
	}
	for _, id := range []string{"update-b", ""} {
		if other := stage(id); other.GetToken() == first.GetToken() {
			t.Errorf("Update with request ID %q answered the first review %s, want a review of its own", id, first.GetToken())
		}
	}
	apply := func(id string) *extensionsv1.UpdateAllResponse {
		t.Helper()
		moved, err := client.UpdateAll(ctx, &extensionsv1.UpdateAllRequest{Profile: "default", Apply: true, RequestId: id})
		if err != nil {
			t.Fatalf("UpdateAll with request ID %q: %v", id, err)
		}
		return moved
	}
	applied := apply("all-a")
	if len(applied.GetOutcomes()) != 1 || applied.GetOutcomes()[0].GetStatus() != extensions.OutcomeUpdated {
		t.Fatalf("UpdateAll = %v, want sample updated", applied)
	}
	if again := apply("all-a"); !proto.Equal(again, applied) {
		t.Errorf("UpdateAll sent again with the same request ID = %v, want the first answer %v", again, applied)
	}
	// The first UpdateAll applied the update, so a request that applies again finds sample current.
	for _, id := range []string{"all-b", ""} {
		if other := apply(id); len(other.GetOutcomes()) != 0 || other.GetCurrent() != 1 {
			t.Errorf("UpdateAll with request ID %q = %v, want a second run that finds sample current", id, other)
		}
	}
}

// TestTurnAnswersARepeatOnce verifies that Turn sent again with the same request ID gets the first answer without telling the open
// sessions a second time that the extension went live, and that a request with another request ID or none tells them again.
func TestTurnAnswersARepeatOnce(t *testing.T) {
	counter := &noteCounter{}
	cfg, _, _, _, client := newExtensionHarness(t, counter)
	seedCatalog(t, cfg)
	place(t, cfg, "skilled", "name: skilled\ntitle: Skilled\nversion: 1.0.0\nskills: [skills]\n")
	if err := os.MkdirAll(filepath.Join(extensions.Folder(cfg), "skilled", "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	turn := func(id string) *extensionsv1.TurnResponse {
		t.Helper()
		turned, err := client.Turn(ctx, &extensionsv1.TurnRequest{Profile: "default", Name: "skilled", On: true, RequestId: id})
		if err != nil {
			t.Fatalf("Turn with request ID %q: %v", id, err)
		}
		return turned
	}
	first := turn("turn-a")
	if first.GetActivation().GetNotice() == "" || counter.notes.Load() != 1 {
		t.Fatalf("Turn on = %v after %d notes, want the open sessions told once", first, counter.notes.Load())
	}
	if again := turn("turn-a"); !proto.Equal(again, first) || counter.notes.Load() != 1 {
		t.Errorf("Turn sent again with the same request ID = %v after %d notes, want the first answer and one note", again,
			counter.notes.Load())
	}
	turn("turn-b")
	turn("")
	if got := counter.notes.Load(); got != 3 {
		t.Errorf("Turn with another request ID and with none gave %d notes in all, want 3", got)
	}
}

// TestRemoveAnswersARepeatOnce verifies that Remove sent again with the same request ID gets the first answer, where removing again would
// fail because the extension is gone, and that a request with another request ID or none removes again and fails.
func TestRemoveAnswersARepeatOnce(t *testing.T) {
	cfg, host, _, _, client := newExtensionHarness(t)
	seedCatalog(t, cfg)
	place(t, cfg, "sample", "name: sample\ntitle: Sample\nversion: 1.0.0\n")
	ctx := t.Context()
	remove := func(id string) error {
		_, err := client.Remove(ctx, &extensionsv1.RemoveRequest{Profile: "default", Name: "sample", RequestId: id})
		return err
	}
	if err := remove("remove-a"); err != nil || host.Has(cfg, "sample") {
		t.Fatalf("Remove = %v with sample installed %v, want it removed", err, host.Has(cfg, "sample"))
	}
	if err := remove("remove-a"); err != nil {
		t.Errorf("Remove sent again with the same request ID = %v, want the first answer", err)
	}
	for _, id := range []string{"remove-b", ""} {
		if err := remove(id); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Errorf("Remove of the removed extension with request ID %q = %v, want FailedPrecondition from a second removal", id, err)
		}
	}
}

// TestRestartAnswersARepeatOnce verifies that Restart sent again with the same request ID gets the first answer without starting the
// extension again, and that a request with another request ID or none starts it again.
func TestRestartAnswersARepeatOnce(t *testing.T) {
	rt := &broadcastRuntime{}
	cfg, host, _, _, client := newExtensionHarness(t, extensions.Parts{Run: []extensions.Runtime{rt}})
	seedCatalog(t, cfg)
	place(t, cfg, "emitter", "name: emitter\ntitle: Emitter\nruntime: program\nentry: [run.bin]\n")
	if err := cfg.Set(extensionsconfig.Of("emitter", extensionsconfig.Enabled), true); err != nil {
		t.Fatal(err)
	}
	if _, ok := host.Guest(cfg, "emitter"); !ok {
		t.Fatal("emitter did not start")
	}
	ctx := t.Context()
	restart := func(id string) *wire.Conn {
		t.Helper()
		if _, err := client.Restart(ctx, &extensionsv1.RestartRequest{Profile: "default", Name: "emitter", RequestId: id}); err != nil {
			t.Fatalf("Restart with request ID %q: %v", id, err)
		}
		return rt.current()
	}
	started := rt.current()
	first := restart("restart-a")
	if first == started {
		t.Fatal("Restart left the first process running, want a new one")
	}
	if again := restart("restart-a"); again != first {
		t.Error("Restart sent again with the same request ID started the extension again")
	}
	before := first
	for _, id := range []string{"restart-b", ""} {
		now := restart(id)
		if now == before {
			t.Errorf("Restart with request ID %q did not start the extension again", id)
		}
		before = now
	}
}

// TestPacksAnswerARepeatOnce verifies that ShowPack, InstallPack and RemovePack sent again with the same request ID get the first answer
// without reviewing, installing or removing again, and that a request with another request ID or none does the work again.
func TestPacksAnswerARepeatOnce(t *testing.T) {
	cfg, host, _, _, client := newExtensionHarness(t)
	seedCatalog(t, cfg)
	const commit = "0123456789abcdef0123456789abcdef01234567"
	place(t, cfg, "sample", "name: sample\ntitle: Sample\nversion: 1.0.0\n")
	recorded(t, cfg, "sample", extensions.Record{Source: extensions.FromCatalog, Entry: "sample", Commit: commit})
	file := filepath.Join(t.TempDir(), "pack-a.yaml")
	if err := os.WriteFile(file, []byte("name: pack-a\nplugins:\n  - name: sample\n    ref: "+commit+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	show := func(id string) *extensionsv1.PackReview {
		t.Helper()
		shown, err := client.ShowPack(ctx, &extensionsv1.ShowPackRequest{Profile: "default", Source: file, RequestId: id})
		if err != nil {
			t.Fatalf("ShowPack with request ID %q: %v", id, err)
		}
		return shown
	}
	first := show("show-a")
	if again := show("show-a"); !proto.Equal(again, first) {
		t.Errorf("ShowPack sent again with the same request ID = %v, want the first answer %v", again, first)
	}
	for _, id := range []string{"show-b", ""} {
		if other := show(id); other.GetToken() == first.GetToken() {
			t.Errorf("ShowPack with request ID %q answered the first review %s, want a review of its own", id, first.GetToken())
		}
	}
	install := func(id string) (*extensionsv1.InstallPackResponse, error) {
		return client.InstallPack(ctx, &extensionsv1.InstallPackRequest{Profile: "default", Token: first.GetToken(), RequestId: id})
	}
	installed, err := install("pack-a")
	if err != nil || len(host.Packs(cfg)) != 1 {
		t.Fatalf("InstallPack = %v, %v with %d packs recorded, want one", installed, err, len(host.Packs(cfg)))
	}
	if again, err := install("pack-a"); err != nil || !proto.Equal(again, installed) {
		t.Errorf("InstallPack sent again with the same request ID = %v, %v, want the first answer %v", again, err, installed)
	}
	// The first InstallPack took the review, so a request that installs again finds no review to install.
	for _, id := range []string{"pack-b", ""} {
		if _, err := install(id); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Errorf("InstallPack of the taken review with request ID %q = %v, want FailedPrecondition from a second install", id, err)
		}
	}
	remove := func(id string) (*extensionsv1.RemovePackResponse, error) {
		return client.RemovePack(ctx, &extensionsv1.RemovePackRequest{Profile: "default", Name: "pack-a", RequestId: id})
	}
	removed, err := remove("unpack-a")
	if err != nil || len(host.Packs(cfg)) != 0 {
		t.Fatalf("RemovePack = %v, %v with %d packs recorded, want none", removed, err, len(host.Packs(cfg)))
	}
	if again, err := remove("unpack-a"); err != nil || !proto.Equal(again, removed) {
		t.Errorf("RemovePack sent again with the same request ID = %v, %v, want the first answer %v", again, err, removed)
	}
	for _, id := range []string{"unpack-b", ""} {
		if _, err := remove(id); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Errorf("RemovePack of the removed pack with request ID %q = %v, want FailedPrecondition from a second removal", id, err)
		}
	}
}

// TestCompleteSignInAnswersARepeatOnce verifies that CompleteSignIn sent again with the same request ID gets the first answer after the
// sign-in it completed ended, and that a request with another request ID or none delivers the callback again and finds no sign-in.
func TestCompleteSignInAnswersARepeatOnce(t *testing.T) {
	tokens := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"access-a","refresh_token":"refresh-a","expires_in":3600,"scope":"read"}`)
	}))
	t.Cleanup(tokens.Close)
	certPath := filepath.Join(t.TempDir(), "oauth-ca.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tokens.Certificate().Raw})
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", certPath)
	t.Setenv("OAUTH_DEMO_CLIENT_ID", "demo-client-id")
	cfg, _, _, _, client := newExtensionHarness(t)
	place(t, cfg, "oauth-demo", fmt.Sprintf("name: oauth-demo\ntitle: OAuth Demo\nneeds: [OAUTH_DEMO_CLIENT_ID]\noauth:\n  - id: service\n"+
		"    authorize_url: %s/authorize\n    token_url: %s/token\n    scopes: [read]\n    client_id_env: OAUTH_DEMO_CLIENT_ID\n"+
		"    hosts: [api.example.com]\n", tokens.URL, tokens.URL))
	ctx := t.Context()
	stream, err := client.SignIn(ctx, &extensionsv1.SignInRequest{Profile: "default", Extension: "oauth-demo", Id: "service", Remote: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	step, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	open := step.GetOpen()
	address, err := url.Parse(open.GetUrl())
	if err != nil {
		t.Fatal(err)
	}
	pasted := open.GetRedirectUri() + "?code=code-a&state=" + url.QueryEscape(address.Query().Get("state"))
	complete := func(id string) error {
		_, err := client.CompleteSignIn(ctx, &extensionsv1.CompleteSignInRequest{Profile: "default", FlowId: open.GetFlowId(),
			Pasted: pasted, RequestId: id})
		return err
	}
	if err := complete("complete-a"); err != nil {
		t.Fatalf("CompleteSignIn: %v", err)
	}
	if done, err := stream.Receive(); err != nil || done.GetDone().GetState() != extensions.SignedIn {
		t.Fatalf("SignIn after the callback = %v, %v, want signed in", done, err)
	}
	if err := complete("complete-a"); err != nil {
		t.Errorf("CompleteSignIn sent again with the same request ID = %v, want the first answer", err)
	}
	for _, id := range []string{"complete-b", ""} {
		if err := complete(id); connect.CodeOf(err) != connect.CodeNotFound {
			t.Errorf("CompleteSignIn of the ended sign-in with request ID %q = %v, want NotFound from a second delivery", id, err)
		}
	}
}
