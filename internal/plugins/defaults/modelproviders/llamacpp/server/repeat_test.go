package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	llamacppconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	llamacppv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/llamacpp/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/llamacpp/v1/llamacppv1connect"
)

// localKind declares the llama.cpp provider kind, at the address of the server icebath runs, so a test can add llama.cpp providers.
type localKind struct{}

func (localKind) Specs() []provider.Spec {
	return []provider.Spec{{Name: llamacppconfig.Name, DisplayName: llamacppconfig.Title, Mode: provider.ModeChatCompletions,
		BaseURL: fmt.Sprintf("http://127.0.0.1:%d/v1", llamacppconfig.DefaultPort), Auth: provider.AuthNone, Local: true}}
}

// providing mounts LocalModelsService as served does, over a provider registry that knows the llama.cpp kind, and returns its client,
// its engine, the settings of its profile default and the provider registry.
func providing(t *testing.T) (llamacppv1connect.LocalModelsServiceClient, *engine.Engine, *config.Config, *provider.Provider) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", filepath.Join(dir, "home"))
	t.Setenv("USERPROFILE", filepath.Join(dir, "home"))
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	llamacppconfig.Register(cfg)
	pk := packages.New(cfg)
	providers := provider.New(cfg)
	providers.Register(localKind{})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	e := engine.New(cfg, pk, nil, &providers.Registry, nil)
	s := &service{config: cfg, engine: e, verbs: NewVerbs(e)}
	services := connect.NewServer()
	s.Mount(services)
	return llamacppv1connect.NewLocalModelsServiceClient(connect.NewClient(connectinprocess.New(services))), e, cfg, providers
}

// downloaded puts a model file in the local models folder of e and returns the ID the engine lists it by.
func downloaded(t *testing.T, e *engine.Engine) string {
	t.Helper()
	if err := os.MkdirAll(e.ModelsDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.ModelsDir(), "model-x-Q4_K_M.gguf"), []byte("not a model"), 0o600); err != nil {
		t.Fatal(err)
	}
	models := e.Models()
	if len(models) != 1 {
		t.Fatalf("models after one model file = %v, want one", models)
	}
	return models[0].ID
}

// ended pauses each job of ids that still runs, which an install waiting out the retries of a download it cannot make needs, and follows
// it to its end, so no job of the test still writes into its folder when the test ends. A job that ended already refuses the pause.
func ended(t *testing.T, ctx context.Context, client llamacppv1connect.LocalModelsServiceClient, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if _, err := client.Pause(ctx, &llamacppv1.PauseRequest{Profile: "default", Id: id}); err != nil &&
			connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("Pause of job %s: %v", id, err)
		}
		followed(t, ctx, client, id)
	}
}

// TestAJobSentAgainWithItsRequestIDStartsOnce verifies that Install, Use, Check, Load and Start sent again with the request ID of an
// earlier request answer with the job the first one started and start no second job, and that another request ID, or none, starts
// another job.
func TestAJobSentAgainWithItsRequestIDStartsOnce(t *testing.T) {
	through(t, "http://127.0.0.1:1")
	client, _, _ := served(t)
	ctx := bounded(t)
	model := func(id string) *llamacppv1.ModelRequest {
		return &llamacppv1.ModelRequest{Profile: "default", Model: "model-a", RequestId: id}
	}
	for _, call := range []struct {
		name  string
		start func(id string) (*llamacppv1.JobResponse, error)
	}{
		{"Install", func(id string) (*llamacppv1.JobResponse, error) {
			return client.Install(ctx, &llamacppv1.InstallRequest{Profile: "default", RequestId: id})
		}},
		{"Use", func(id string) (*llamacppv1.JobResponse, error) { return client.Use(ctx, model(id)) }},
		{"Check", func(id string) (*llamacppv1.JobResponse, error) { return client.Check(ctx, model(id)) }},
		{"Load", func(id string) (*llamacppv1.JobResponse, error) { return client.Load(ctx, model(id)) }},
		{"Start", func(id string) (*llamacppv1.JobResponse, error) {
			return client.Start(ctx, &llamacppv1.StartRequest{Profile: "default", RequestId: id})
		}},
	} {
		started := func(id string) *llamacppv1.JobResponse {
			t.Helper()
			answer, err := call.start(id)
			if err != nil || answer.GetJob().GetId() == "" {
				t.Fatalf("%s with request ID %q = %v, %v, want a job", call.name, id, answer, err)
			}
			return answer
		}
		first := started(call.name + "-a")
		if again := started(call.name + "-a"); !proto.Equal(again, first) {
			t.Fatalf("%s sent again with its request ID = %v, want the first answer %v", call.name, again, first)
		}
		other, bare := started(call.name+"-b"), started("")
		ids := []string{first.GetJob().GetId(), other.GetJob().GetId(), bare.GetJob().GetId()}
		if ids[1] == ids[0] || ids[2] == ids[0] || ids[2] == ids[1] {
			t.Fatalf("%s started jobs %v, want another job for another request ID and for none", call.name, ids)
		}
		ended(t, ctx, client, ids...)
		listed, err := client.Jobs(ctx, &llamacppv1.JobsRequest{Profile: "default"})
		if err != nil {
			t.Fatalf("Jobs: %v", err)
		}
		kind := 0
		for _, j := range listed.GetJobs() {
			if j.GetKind() == first.GetJob().GetKind() {
				kind++
			}
		}
		if kind != 3 {
			t.Fatalf("%s left %d jobs of its kind in %v, want three", call.name, kind, listed.GetJobs())
		}
	}
}

// TestADownloadPauseAndResumeSentAgainWithTheirRequestIDActOnce verifies that Download sent again with its request ID answers with the
// job it started, that Pause and Resume sent again with theirs answer as the first did instead of finding the job no longer running or
// running already, and that another request ID, or none, acts again: a second download, or a refusal of what the job's state no longer
// allows.
func TestADownloadPauseAndResumeSentAgainWithTheirRequestIDActOnce(t *testing.T) {
	through(t, silent(t))
	client, _, _ := served(t)
	ctx := bounded(t)
	download := func(id string) *llamacppv1.Job {
		t.Helper()
		started, err := client.Download(ctx, &llamacppv1.DownloadRequest{Profile: "default", Repo: "vendor/model-a-GGUF",
			Paths: []string{"model-a-Q4_K_M.gguf"}, RequestId: id})
		if err != nil || started.GetJob().GetState() != engine.Running {
			t.Fatalf("Download with request ID %q = %v, %v, want a running download", id, started, err)
		}
		return started.GetJob()
	}
	pause := func(job, id string) (*llamacppv1.ActionResponse, error) {
		return client.Pause(ctx, &llamacppv1.PauseRequest{Profile: "default", Id: job, RequestId: id})
	}
	resume := func(job, id string) (*llamacppv1.JobResponse, error) {
		return client.Resume(ctx, &llamacppv1.ResumeRequest{Profile: "default", Id: job, RequestId: id})
	}
	stopped := func(job string) {
		t.Helper()
		if _, err := pause(job, ""); err != nil {
			t.Fatalf("Pause of job %s: %v", job, err)
		}
		followed(t, ctx, client, job)
	}
	job := download("download-a")
	if again := download("download-a"); !proto.Equal(again, job) {
		t.Fatalf("Download sent again with its request ID = %v, want the first job %v", again, job)
	}
	for _, id := range []string{"download-b", ""} {
		if other := download(id); other.GetId() == job.GetId() {
			t.Fatalf("Download with request ID %q answered the first job %v, want another", id, other)
		} else {
			stopped(other.GetId())
		}
	}

	paused, err := pause(job.GetId(), "pause-a")
	if err != nil {
		t.Fatalf("Pause of the running download: %v", err)
	}
	followed(t, ctx, client, job.GetId())
	if again, err := pause(job.GetId(), "pause-a"); err != nil || !proto.Equal(again, paused) {
		t.Fatalf("Pause sent again with its request ID = %v, %v, want the first answer %v", again, err, paused)
	}
	for _, id := range []string{"pause-b", ""} {
		if _, err := pause(job.GetId(), id); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("Pause of the paused download with request ID %q = %v, want FailedPrecondition", id, err)
		}
	}

	resumed, err := resume(job.GetId(), "resume-a")
	if err != nil || resumed.GetJob().GetState() != engine.Running {
		t.Fatalf("Resume of the paused download = %v, %v, want it running again", resumed, err)
	}
	if again, err := resume(job.GetId(), "resume-a"); err != nil || !proto.Equal(again, resumed) {
		t.Fatalf("Resume sent again with its request ID = %v, %v, want the first answer %v", again, err, resumed)
	}
	for _, id := range []string{"resume-b", ""} {
		if _, err := resume(job.GetId(), id); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("Resume of the running download with request ID %q = %v, want FailedPrecondition", id, err)
		}
	}
	stopped(job.GetId())
}

// TestADeleteSentAgainWithItsRequestIDAnswersAsTheFirst verifies that Delete sent again with the request ID of the delete that removed a
// model answers as that one did instead of NotFound, and that another request ID, or none, deletes again and finds the model gone.
func TestADeleteSentAgainWithItsRequestIDAnswersAsTheFirst(t *testing.T) {
	client, e, _ := served(t)
	ctx := bounded(t)
	model := downloaded(t, e)
	remove := func(id string) (*llamacppv1.ActionResponse, error) {
		return client.Delete(ctx, &llamacppv1.ModelRequest{Profile: "default", Model: model, RequestId: id})
	}
	first, err := remove("delete-a")
	if err != nil || !strings.HasPrefix(first.GetSaid(), "Deleted "+model) || len(e.Models()) != 0 {
		t.Fatalf("Delete = %v, %v with models %v, want the model deleted", first, err, e.Models())
	}
	if again, err := remove("delete-a"); err != nil || !proto.Equal(again, first) {
		t.Fatalf("Delete sent again with its request ID = %v, %v, want the first answer %v", again, err, first)
	}
	for _, id := range []string{"delete-b", ""} {
		if _, err := remove(id); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("Delete of the deleted model with request ID %q = %v, want NotFound", id, err)
		}
	}
}

// TestAddServerAndChooseSentAgainWithTheirRequestIDAddOneProvider verifies that AddServer sent again with the request ID of the request
// that added a llama.cpp server found on this computer answers as that one did and adds no second provider, while another request ID,
// or none, finds the server already added, and that Choose sent again with its request ID answers as the first and keeps one provider
// for the server icebath runs.
func TestAddServerAndChooseSentAgainWithTheirRequestIDAddOneProvider(t *testing.T) {
	found := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/props":
			fmt.Fprint(w, `{"default_generation_settings":{"n_ctx":4096}}`)
		case "/models":
			fmt.Fprint(w, `{"data":[{"id":"model-y","status":{"value":"loaded"}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(found.Close)
	address, err := url.Parse(found.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(address.Port())
	if err != nil {
		t.Fatal(err)
	}
	client, e, cfg, providers := providing(t)
	if err := cfg.Set(llamacppconfig.DetectPorts, []string{strconv.Itoa(port)}); err != nil {
		t.Fatal(err)
	}
	ctx := bounded(t)
	add := func(id string) (*llamacppv1.ActionResponse, error) {
		return client.AddServer(ctx, &llamacppv1.AddServerRequest{Profile: "default", Port: int32(port), RequestId: id})
	}
	kinds := func() int {
		n := 0
		for _, instance := range providers.Instances(cfg) {
			if instance.Spec.Name == llamacppconfig.Name {
				n++
			}
		}
		return n
	}
	first, err := add("add-a")
	if err != nil || !strings.HasPrefix(first.GetSaid(), "Added ") || kinds() != 1 {
		t.Fatalf("AddServer = %v, %v with %d llama.cpp providers, want one added", first, err, kinds())
	}
	if again, err := add("add-a"); err != nil || !proto.Equal(again, first) || kinds() != 1 {
		t.Fatalf("AddServer sent again with its request ID = %v, %v with %d providers, want the first answer and one provider", again, err,
			kinds())
	}
	for _, id := range []string{"add-b", ""} {
		if _, err := add(id); connect.CodeOf(err) != connect.CodeFailedPrecondition || kinds() != 1 {
			t.Fatalf("AddServer with request ID %q = %v with %d providers, want FailedPrecondition and one provider", id, err, kinds())
		}
	}

	model := downloaded(t, e)
	choose := func(id string) *llamacppv1.ActionResponse {
		t.Helper()
		said, err := client.Choose(ctx, &llamacppv1.ModelRequest{Profile: "default", Model: model, RequestId: id})
		if err != nil {
			t.Fatalf("Choose with request ID %q: %v", id, err)
		}
		return said
	}
	chosen := choose("choose-a")
	if again := choose("choose-a"); !proto.Equal(again, chosen) || kinds() != 2 {
		t.Fatalf("Choose sent again with its request ID = %v with %d providers, want the first answer %v and the managed provider added "+
			"once", again, kinds(), chosen)
	}
	for _, id := range []string{"choose-b", ""} {
		if other := choose(id); other.GetSaid() != chosen.GetSaid() || kinds() != 2 {
			t.Fatalf("Choose with request ID %q = %v with %d providers, want the same choice and no third provider", id, other, kinds())
		}
	}
}

// TestAnUnloadSentAgainWithItsRequestIDUnloadsOnce verifies that Unload sent again with the request ID of an earlier unload answers as
// that one did and asks the server to unload nothing more, and that another request ID, or none, asks the server again. The server
// icebath runs is stood in for by one the test serves, recorded under the test's own process so the engine finds it running.
func TestAnUnloadSentAgainWithItsRequestIDUnloadsOnce(t *testing.T) {
	var unloads atomic.Int32
	running := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/models/unload":
			unloads.Add(1)
			fmt.Fprint(w, `{"success":true}`)
		case "/models":
			fmt.Fprint(w, `{"data":[{"id":"model-x","status":{"value":"unloaded"}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(running.Close)
	address, err := url.Parse(running.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(address.Port())
	if err != nil {
		t.Fatal(err)
	}
	client, e, _ := served(t)
	record, err := json.Marshal(engine.Record{PID: os.Getpid(), Port: port})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.Dir(), "server.json"), record, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.Running(); !ok {
		t.Fatal("the engine does not find the recorded server running")
	}
	ctx := bounded(t)
	unload := func(id string) *llamacppv1.ActionResponse {
		t.Helper()
		said, err := client.Unload(ctx, &llamacppv1.ModelRequest{Profile: "default", Model: "model-x", RequestId: id})
		if err != nil {
			t.Fatalf("Unload with request ID %q: %v", id, err)
		}
		return said
	}
	first := unload("unload-a")
	if unloads.Load() != 1 {
		t.Fatalf("the first Unload asked the server %d times, want once", unloads.Load())
	}
	if again := unload("unload-a"); !proto.Equal(again, first) || unloads.Load() != 1 {
		t.Fatalf("Unload sent again with its request ID = %v after %d asks, want the first answer after one", again, unloads.Load())
	}
	unload("unload-b")
	unload("")
	if unloads.Load() != 3 {
		t.Fatalf("Unload with another request ID and with none asked the server %d times in all, want three", unloads.Load())
	}
}
