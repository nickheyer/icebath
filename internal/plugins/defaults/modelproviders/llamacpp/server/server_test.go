package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	llamacppconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	llamacpppackages "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/packages"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	llamacppv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/llamacpp/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/llamacpp/v1/llamacppv1connect"
)

// paused is the detail of a download job that paused.
const paused = "Partial download saved. Resume the job to continue it."

// served mounts LocalModelsService over an engine in a settings folder of its own and returns its client, its engine and the settings
// of its profile default.
func served(t *testing.T) (llamacppv1connect.LocalModelsServiceClient, *engine.Engine, *config.Config) {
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
	return llamacppv1connect.NewLocalModelsServiceClient(connect.NewClient(connectinprocess.New(services))), e, cfg
}

// through sends every Hugging Face request of the test through proxy and nothing else.
func through(t *testing.T, proxy string) {
	t.Helper()
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(name, proxy)
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
}

// silent listens on loopback and holds every connection open without answering, so a download sent through it as a proxy waits on
// it until the download's context ends. That keeps a download job running until the test pauses it.
func silent(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var held []net.Conn
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, conn)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		listener.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range held {
			conn.Close()
		}
	})
	return "http://" + listener.Addr().String()
}

// downloading starts a download of a chosen build that waits on the silent proxy, and returns its job.
func downloading(t *testing.T, ctx context.Context, client llamacppv1connect.LocalModelsServiceClient) *llamacppv1.Job {
	t.Helper()
	started, err := client.Download(ctx, &llamacppv1.DownloadRequest{Profile: "default", Repo: "vendor/model-a-GGUF",
		Paths: []string{"model-a-Q4_K_M.gguf"}})
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if started.GetJob().GetState() != engine.Running || started.GetJob().GetKind() != engine.Download {
		t.Fatalf("Download answered %v, want a running download job", started.GetJob())
	}
	return started.GetJob()
}

// followed follows the job id to its end and returns every message, failing the test when two messages in a row are equal.
func followed(t *testing.T, ctx context.Context, client llamacppv1connect.LocalModelsServiceClient, id string) []*llamacppv1.Job {
	t.Helper()
	stream, err := client.Follow(ctx, &llamacppv1.JobRequest{Profile: "default", Id: id})
	if err != nil {
		t.Fatalf("Follow: %v", err)
	}
	defer stream.Close()
	var seen []*llamacppv1.Job
	for {
		j, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return seen
		}
		if err != nil {
			t.Fatalf("Follow ended with %v after %v", err, seen)
		}
		if len(seen) > 0 && proto.Equal(j, seen[len(seen)-1]) {
			t.Fatalf("Follow sent %v twice in a row", j)
		}
		seen = append(seen, j)
	}
}

// bounded returns a context that ends with the test or after half a minute, so a stream that never sends fails the test.
func bounded(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// TestFollowStreamsAJobUntilItPauses verifies that Follow sends a running job at once, sends it again as it changes, ends once it
// pauses with the paused job last, answers a job that no longer runs with how it ended and ends, and answers NotFound for a job the
// server does not hold.
func TestFollowStreamsAJobUntilItPauses(t *testing.T) {
	through(t, silent(t))
	client, _, _ := served(t)
	ctx := bounded(t)
	job := downloading(t, ctx, client)
	stream, err := client.Follow(ctx, &llamacppv1.JobRequest{Profile: "default", Id: job.GetId()})
	if err != nil {
		t.Fatalf("Follow: %v", err)
	}
	defer stream.Close()
	first, err := stream.Receive()
	if err != nil {
		t.Fatalf("first message of Follow: %v", err)
	}
	if first.GetId() != job.GetId() || first.GetState() != engine.Running || !first.GetPausable() || first.GetResumable() {
		t.Fatalf("first message of Follow = %v, want the running download, pausable and not resumable", first)
	}
	if _, err := client.Pause(ctx, &llamacppv1.PauseRequest{Profile: "default", Id: job.GetId()}); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	seen := []*llamacppv1.Job{first}
	for {
		j, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Follow ended with %v after %v", err, seen)
		}
		if proto.Equal(j, seen[len(seen)-1]) {
			t.Fatalf("Follow sent %v twice in a row", j)
		}
		seen = append(seen, j)
	}
	last := seen[len(seen)-1]
	if len(seen) < 2 || last.GetState() != engine.Paused || last.GetDetail() != paused || !last.GetResumable() || last.GetPausable() {
		t.Fatalf("Follow sent %v, want it to end with the paused, resumable download", seen)
	}
	if again := followed(t, ctx, client, job.GetId()); len(again) != 1 || !proto.Equal(again[0], last) {
		t.Fatalf("Follow of the paused job sent %v, want only how it ended", again)
	}
	gone, err := client.Follow(ctx, &llamacppv1.JobRequest{Profile: "default", Id: "job-gone"})
	if err == nil {
		_, err = gone.Receive()
		gone.Close()
	}
	if connect.CodeOf(err) != connect.CodeNotFound || !strings.Contains(err.Error(), engine.ErrGone.Error()) {
		t.Fatalf("Follow of a job the server does not hold = %v, want NotFound saying the server restarted", err)
	}
}

// TestWatchJobsSendsTheJobsThenEachChange verifies that WatchJobs sends the jobs at once, then a new job as it starts and again as it
// pauses, never the same message twice in a row.
func TestWatchJobsSendsTheJobsThenEachChange(t *testing.T) {
	through(t, silent(t))
	client, _, _ := served(t)
	ctx := bounded(t)
	stream, err := client.WatchJobs(ctx, &llamacppv1.JobsRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("WatchJobs: %v", err)
	}
	defer stream.Close()
	last, err := stream.Receive()
	if err != nil {
		t.Fatalf("first message of WatchJobs: %v", err)
	}
	if len(last.GetJobs()) != 0 {
		t.Fatalf("first message of WatchJobs = %v, want no jobs yet", last)
	}
	// until receives messages until one holds the job id in state, and returns that job.
	until := func(id, state string) *llamacppv1.Job {
		t.Helper()
		for {
			message, err := stream.Receive()
			if err != nil {
				t.Fatalf("WatchJobs ended with %v while waiting for job %s to be %s", err, id, state)
			}
			if proto.Equal(message, last) {
				t.Fatalf("WatchJobs sent %v twice in a row", message)
			}
			last = message
			for _, j := range message.GetJobs() {
				if j.GetId() == id && j.GetState() == state {
					return j
				}
			}
		}
	}
	job := downloading(t, ctx, client)
	until(job.GetId(), engine.Running)
	if _, err := client.Pause(ctx, &llamacppv1.PauseRequest{Profile: "default", Id: job.GetId()}); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if j := until(job.GetId(), engine.Paused); j.GetDetail() != paused || !j.GetResumable() {
		t.Fatalf("paused job in WatchJobs = %v, want it resumable with the paused detail", j)
	}
}

// TestResumeStartsAPausedJobAgainUnderItsID verifies that Resume runs a paused download again under the same ID as the one job of the
// server, refuses it while it runs, lets it pause again, and answers NotFound for a job the server does not hold.
func TestResumeStartsAPausedJobAgainUnderItsID(t *testing.T) {
	through(t, silent(t))
	client, _, _ := served(t)
	ctx := bounded(t)
	job := downloading(t, ctx, client)
	pause := func() {
		t.Helper()
		if _, err := client.Pause(ctx, &llamacppv1.PauseRequest{Profile: "default", Id: job.GetId()}); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		seen := followed(t, ctx, client, job.GetId())
		if last := seen[len(seen)-1]; last.GetState() != engine.Paused || !last.GetResumable() {
			t.Fatalf("download after Pause = %v, want it paused and resumable", last)
		}
	}
	pause()
	resumed, err := client.Resume(ctx, &llamacppv1.ResumeRequest{Profile: "default", Id: job.GetId()})
	if err != nil {
		t.Fatalf("Resume of the paused download: %v", err)
	}
	if got := resumed.GetJob(); got.GetId() != job.GetId() || got.GetState() != engine.Running || got.GetKind() != engine.Download ||
		got.GetResumable() || !got.GetPausable() {
		t.Fatalf("Resume answered %v, want the same download running again", got)
	}
	listed, err := client.Jobs(ctx, &llamacppv1.JobsRequest{Profile: "default"})
	if err != nil || len(listed.GetJobs()) != 1 || listed.GetJobs()[0].GetId() != job.GetId() {
		t.Fatalf("Jobs after Resume = %v, %v, want the one resumed job", listed.GetJobs(), err)
	}
	if _, err := client.Resume(ctx, &llamacppv1.ResumeRequest{Profile: "default", Id: job.GetId()}); connect.CodeOf(err) !=
		connect.CodeFailedPrecondition {
		t.Fatalf("Resume of a running job = %v, want FailedPrecondition", err)
	}
	pause()
	if _, err := client.Resume(ctx, &llamacppv1.ResumeRequest{Profile: "default", Id: "job-gone"}); connect.CodeOf(err) !=
		connect.CodeNotFound {
		t.Fatalf("Resume of a job the server does not hold = %v, want NotFound", err)
	}
	if _, err := client.Resume(ctx, &llamacppv1.ResumeRequest{Profile: "default"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("Resume without a job ID = %v, want InvalidArgument", err)
	}
}

// TestRungsNameThePackageOfEachEngine verifies that every rung of the engine ladder names the package that installs its engine, by the
// name PackagesService takes, that an engine name no package installs names none, and that Overview carries the packages.
func TestRungsNameThePackageOfEachEngine(t *testing.T) {
	client, e, _ := served(t)
	var ladder []llamacpppackages.Step
	for _, b := range llamacpppackages.Backends() {
		ladder = append(ladder, llamacpppackages.Step{Backend: b, Why: "Listed by the test."})
	}
	for i, r := range Overview(engine.Overview{Ladder: ladder}, e).GetLadder() {
		if want := ladder[i].Backend.Package; want == "" || r.GetPackage() != want || r.GetBackend() != ladder[i].Backend.Name {
			t.Fatalf("rung %d = %v, want backend %s with package %s", i, r, ladder[i].Backend.Name, want)
		}
	}
	unknown := Rungs([]llamacpppackages.Step{{Backend: llamacpppackages.Backend{Name: "engine-x", Title: "engine-x"}, Out: true}}, nil, nil)
	if len(unknown) != 1 || unknown[0].GetPackage() != "" {
		t.Fatalf("rung of an unknown engine = %v, want no package", unknown)
	}
	overview, err := client.Overview(bounded(t), &llamacppv1.OverviewRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("Overview: %v", err)
	}
	for _, r := range overview.GetLadder() {
		if b, ok := llamacpppackages.Named(r.GetBackend()); !ok || r.GetPackage() != b.Package {
			t.Fatalf("rung %v of Overview, want the package of engine %s", r, r.GetBackend())
		}
	}
}

// TestWatchOverviewSendsTheOverviewThenEachChange verifies that WatchOverview sends the overview at once and again when a job starts
// and ends, never the same message twice in a row, with the engine packages on its ladder.
func TestWatchOverviewSendsTheOverviewThenEachChange(t *testing.T) {
	through(t, "http://127.0.0.1:1")
	client, _, _ := served(t)
	ctx := bounded(t)
	stream, err := client.WatchOverview(ctx, &llamacppv1.OverviewRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("WatchOverview: %v", err)
	}
	defer stream.Close()
	last, err := stream.Receive()
	if err != nil {
		t.Fatalf("first message of WatchOverview: %v", err)
	}
	if len(last.GetJobs()) != 0 || last.GetServer().GetRunning() {
		t.Fatalf("first message of WatchOverview = %v, want no jobs and no server", last)
	}
	for _, r := range last.GetLadder() {
		if b, ok := llamacpppackages.Named(r.GetBackend()); !ok || r.GetPackage() != b.Package {
			t.Fatalf("rung %v of WatchOverview, want the package of engine %s", r, r.GetBackend())
		}
	}
	started, err := client.Check(ctx, &llamacppv1.ModelRequest{Profile: "default", Model: "model-a"})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	id := started.GetJob().GetId()
	for {
		message, err := stream.Receive()
		if err != nil {
			t.Fatalf("WatchOverview ended with %v while waiting for job %s to fail", err, id)
		}
		if proto.Equal(message, last) {
			t.Fatalf("WatchOverview sent %v twice in a row", message)
		}
		last = message
		jobs := message.GetJobs()
		if len(jobs) == 1 && jobs[0].GetId() == id && jobs[0].GetState() == engine.Failed {
			if !strings.Contains(jobs[0].GetError(), "was not downloaded by icebath") || !jobs[0].GetResumable() {
				t.Fatalf("failed check in WatchOverview = %v, want it resumable with why it failed", jobs[0])
			}
			return
		}
	}
}

// offer writes a catalog of the repositories repos into the catalog cache of cfg's profile default, kept just now, so Catalog reads it
// without reaching Hugging Face.
func offer(t *testing.T, cfg *config.Config, repos ...string) {
	t.Helper()
	var offers []string
	for i, repo := range repos {
		offers = append(offers, fmt.Sprintf(`{"repo":{"ID":%q,"Downloads":%d,"Likes":1},"rank":%d,"builds":[{"Repo":%q,"Revision":"main",`+
			`"Paths":["model-Q4_K_M.gguf"],"Digests":[""],"Size":1048576,"Head":{"quant":"Q4_K_M"}}]}`, repo, 100-i, i+1, repo))
	}
	text := fmt.Sprintf(`{"at":%q,"offers":[%s]}`, time.Now().Format(time.RFC3339Nano), strings.Join(offers, ","))
	path := filepath.Join(cfg.ProfileDir("default"), "cache", "local_models_offers.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestWatchCatalogSendsTheCatalogThenEachChange verifies that WatchCatalog sends the catalog at once, and again when something the
// catalog depends on changes: here a job ends, after which the kept catalog holds another model.
func TestWatchCatalogSendsTheCatalogThenEachChange(t *testing.T) {
	through(t, "http://127.0.0.1:1")
	client, _, cfg := served(t)
	offer(t, cfg, "vendor/model-a-GGUF")
	ctx := bounded(t)
	stream, err := client.WatchCatalog(ctx, &llamacppv1.CatalogRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("WatchCatalog: %v", err)
	}
	defer stream.Close()
	first, err := stream.Receive()
	if err != nil {
		t.Fatalf("first message of WatchCatalog: %v", err)
	}
	if fits := first.GetFits(); len(fits) != 1 || fits[0].GetRepo() != "vendor/model-a-GGUF" {
		t.Fatalf("first message of WatchCatalog = %v, want the one kept model", first)
	}
	offer(t, cfg, "vendor/model-a-GGUF", "vendor/model-b-GGUF")
	if _, err := client.Check(ctx, &llamacppv1.ModelRequest{Profile: "default", Model: "model-a"}); err != nil {
		t.Fatalf("Check: %v", err)
	}
	next, err := stream.Receive()
	if err != nil {
		t.Fatalf("WatchCatalog after a change: %v", err)
	}
	if fits := next.GetFits(); len(fits) != 2 || fits[1].GetRepo() != "vendor/model-b-GGUF" {
		t.Fatalf("WatchCatalog after a change = %v, want both kept models", next)
	}
}
