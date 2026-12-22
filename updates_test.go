package icebath

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/peers"
	batchconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/config"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	teamsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/config"
	langfuseconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
	nemorelayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	guidanceconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/config"
	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	llamacppconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	telegramconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/trajectories"
	updateconfig "github.com/nickheyer/icebath/v2/internal/update/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	botdesktopv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/botdesktop/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/botdesktop/v1/botdesktopv1connect"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	gatewayv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/gateway/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/gateway/v1/gatewayv1connect"
	migratev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/migrate/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/migrate/v1/migratev1connect"
	pausev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/pause/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/pause/v1/pausev1connect"
	peersv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/peers/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/peers/v1/peersv1connect"
	batchv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/batch/v1"
	cronv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/cron/v1/cronv1connect"
	diskcleanupv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/diskcleanup/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/diskcleanup/v1/diskcleanupv1connect"
	hooksv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/hooks/v1"
	kanbanv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/kanban/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/kanban/v1/kanbanv1connect"
	langfusev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/langfuse/v1"
	llamacppv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/llamacpp/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/llamacpp/v1/llamacppv1connect"
	loopsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/loops/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/loops/v1/loopsv1connect"
	nemorelayv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/nemorelay/v1"
	securityguidancev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/securityguidance/v1"
	teamspipelinev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/teamspipeline/v1"
	webhooksv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/webhooks/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/webhooks/v1/webhooksv1connect"
	remotev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/remote/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/remote/v1/remotev1connect"
	runnerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/runner/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/runner/v1/runnerv1connect"
	setupv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/setup/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/setup/v1/setupv1connect"
	trajectoriesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/trajectories/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/trajectories/v1/trajectoriesv1connect"
	updatev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/update/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/update/v1/updatev1connect"
)

// The followers of updates.go are checked as subtests of TestEveryFollowerOnOneServer (follow_test.go), on its one embedded server with
// the mock model provider. Each follows on a client whose connection the test drops, makes a change through the service's own RPCs,
// drops the stream and makes a change while it opens again, moves the client to a new connection and makes a change there, and checks
// that every change reached the program once and nothing reached it twice. Each leaves the server as it found it, and the emergency stop
// goes last since it holds the work of every other feature.

// stride is one change a test makes through the server's own RPCs, and what recognizes the item a follower hands over that shows it.
type stride[I any] struct {
	// what names the change in a failure
	what string
	// make makes the change through c
	make func(t *testing.T, c *Client)
	// shows reports whether an item the follower handed over shows the change
	shows func(I) bool
}

// strideOn makes each stride and awaits the item that shows it: the first at once, the second right after the connection under the
// stream dropped, while the stream opens again, the third after c moved to a new connection and the stream opened there, and the rest
// after that. told and got hold what the follower tells and hands over.
func strideOn[I any](t *testing.T, j *journey, c *Client, drops *dropping, told *followed, got *inbox[I], strides []stride[I]) {
	t.Helper()
	for i, s := range strides {
		switch i {
		case 1:
			drops.cut()
			s.make(t, c)
			told.await(t, FollowBroke, 1)
			told.await(t, FollowResumed, 1)
		case 2:
			moveOn(t, c, j.srv)
			told.await(t, FollowMoved, 1)
			told.await(t, FollowResumed, 2)
			s.make(t, c)
		default:
			s.make(t, c)
		}
		got.await(t, s.what, s.shows)
	}
}

// undoLater runs undo once the test ended, under a context of its own bounded as a test's steps are, since the test's own context ends
// before its cleanups run. undo puts back what the test changed on the server for the tests after it, and may find it already put back.
func undoLater(t *testing.T, undo func(ctx context.Context)) {
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), bound)
		defer cancel()
		undo(ctx)
	})
}

// answersOutlive follows a stream of whole answers with follow on a client whose connection the test drops, hands first the first
// answer, makes strides, and checks that no answer was handed twice in a row and that Last holds the last answer handed.
func answersOutlive[T any](t *testing.T, j *journey, follow func(c *Client, each func(*T), opts FollowOptions) *Answers[T],
	first func(t *testing.T, c *Client, answer *T), strides []stride[*T]) {
	t.Helper()
	c, drops := droppingClient(t, j.srv, ClientOptions{})
	got, told := newInbox[*T](), newFollowed()
	f := follow(c, got.put, promptly(told))
	defer f.Stop()
	got.fedBy(f.Follower)
	head := got.await(t, "the answer as the follow starts", func(*T) bool { return true })
	if first != nil {
		first(t, c, head)
	}
	strideOn(t, j, c, drops, told, got, strides)
	f.Stop()
	handed := got.all()
	for i := 1; i < len(handed); i++ {
		if proto.Equal(any(handed[i-1]).(proto.Message), any(handed[i]).(proto.Message)) {
			t.Errorf("the follower handed the same answer twice in a row: %v", handed[i])
		}
	}
	if last := f.Last(); last != handed[len(handed)-1] {
		t.Errorf("Last holds %v, want the last answer handed over, %v", last, handed[len(handed)-1])
	}
}

// listOutlives follows a listed stream with follow on a client whose connection the test drops, makes strides, and checks the changes it
// handed over: a program that applies them holds exactly what the follower keeps, no change repeated what the program held, and the
// IDs held are the ones served lists through a call of its own once the follow stopped.
func listOutlives[T any](t *testing.T, j *journey, id func(*T) string,
	follow func(c *Client, each func(ListChange[T]), opts FollowOptions) *Listing[T], strides []stride[ListChange[T]],
	served func(t *testing.T, c *Client) []*T) {
	t.Helper()
	c, drops := droppingClient(t, j.srv, ClientOptions{})
	got, told := newInbox[ListChange[T]](), newFollowed()
	f := follow(c, got.put, promptly(told))
	defer f.Stop()
	got.fedBy(f.Follower)
	got.await(t, "the whole list as the follow starts", func(change ListChange[T]) bool { return change.Kind == ListReplaced })
	strideOn(t, j, c, drops, told, got, strides)
	f.Stop()
	if !f.Listed() {
		t.Error("the follower says the list never arrived whole")
	}
	held := listReplayed(t, id, got.all())
	if kept := itemsByID(id, f.Items()); !sameByID(kept, held) {
		t.Errorf("the follower keeps %v, want what its changes add up to, %v", kept, held)
	}
	listed := itemsByID(id, served(t, c))
	if !slices.Equal(idsOf(listed), idsOf(held)) {
		t.Errorf("the server lists %v, the changes add up to %v", idsOf(listed), idsOf(held))
	}
}

// listReplayed applies changes to a list, as a program does, and returns the list by ID. It fails the test at a change that told nothing
// new: a list that replaced an equal one, an item equal to the one held, or the removal of an item not held.
func listReplayed[T any](t *testing.T, id func(*T) string, changes []ListChange[T]) map[string]*T {
	t.Helper()
	var held map[string]*T
	for i, change := range changes {
		switch change.Kind {
		case ListReplaced:
			next := itemsByID(id, change.Items)
			if held != nil && sameByID(held, next) {
				t.Errorf("change %d replaced the list with an equal one", i)
			}
			held = next
		case ListChanged:
			if held == nil {
				t.Fatalf("change %d came before the whole list", i)
			}
			if before, ok := held[change.ID]; ok && proto.Equal(any(before).(proto.Message), any(change.Item).(proto.Message)) {
				t.Errorf("change %d handed %q again unchanged", i, change.ID)
			}
			if id(change.Item) != change.ID {
				t.Errorf("change %d names %q for the item %q", i, change.ID, id(change.Item))
			}
			held[change.ID] = change.Item
		case ListRemoved:
			if _, ok := held[change.ID]; !ok {
				t.Errorf("change %d removed %q, which the list did not hold", i, change.ID)
			}
			delete(held, change.ID)
		default:
			t.Errorf("change %d is of the kind %q", i, change.Kind)
		}
	}
	return held
}

// itemsByID returns items by the ID id gives.
func itemsByID[T any](id func(*T) string, items []*T) map[string]*T {
	out := map[string]*T{}
	for _, item := range items {
		out[id(item)] = item
	}
	return out
}

// sameByID reports whether a and b hold equal items under the same IDs.
func sameByID[T any](a, b map[string]*T) bool {
	if len(a) != len(b) {
		return false
	}
	for key, item := range a {
		other, ok := b[key]
		if !ok || !proto.Equal(any(item).(proto.Message), any(other).(proto.Message)) {
			return false
		}
	}
	return true
}

// idsOf returns the IDs of items, in order.
func idsOf[T any](items map[string]*T) []string {
	ids := make([]string, 0, len(items))
	for id := range items {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// listShows reports whether change shows an item match accepts: changed to it, or in a list that replaced the one before.
func listShows[T any](change ListChange[T], match func(*T) bool) bool {
	switch change.Kind {
	case ListChanged:
		return match(change.Item)
	case ListReplaced:
		return slices.ContainsFunc(change.Items, match)
	}
	return false
}

// listLacks reports whether change shows that no item match accepts is left: one removed, or a list that replaced the one before without
// it.
func listLacks[T any](change ListChange[T], match func(*T) bool) bool {
	switch change.Kind {
	case ListRemoved:
		return match(change.Item)
	case ListReplaced:
		return !slices.ContainsFunc(change.Items, match)
	}
	return false
}

// settingWritten writes value to the setting key of the window's profile through c, and fails the test when the server refuses it.
func settingWritten(t *testing.T, c *Client, key, value string) {
	t.Helper()
	if _, err := configv1connect.NewConfigServiceClient(c.Conn()).Set(timed(t), &configv1.SetRequest{Key: key, Value: value}); err != nil {
		t.Fatalf("ConfigService.Set(%s, %s) failed: %v", key, value, err)
	}
}

// settingCleared takes the value of the setting key of the window's profile away through c, so the setting holds its default again.
func settingCleared(t *testing.T, c *Client, key string) {
	t.Helper()
	if _, err := configv1connect.NewConfigServiceClient(c.Conn()).Unset(timed(t), &configv1.UnsetRequest{Key: key}); err != nil {
		t.Fatalf("ConfigService.Unset(%s) failed: %v", key, err)
	}
}

// settingRestored takes the value of the setting key of the window's profile away through c once the test ended.
func settingRestored(t *testing.T, c *Client, key string) {
	undoLater(t, func(ctx context.Context) {
		configv1connect.NewConfigServiceClient(c.Conn()).Unset(ctx, &configv1.UnsetRequest{Key: key})
	})
}

// settingStrides returns the strides that write value to the setting key and take it away again, twice, which on and off recognize in
// an answer.
func settingStrides[T any](key, value string, on, off func(*T) bool) []stride[*T] {
	write := func(t *testing.T, c *Client) { settingWritten(t, c, key, value) }
	restore := func(t *testing.T, c *Client) { settingCleared(t, c, key) }
	return []stride[*T]{
		{what: key + " set to " + value, make: write, shows: on},
		{what: key + " back to its default", make: restore, shows: off},
		{what: key + " set to " + value + " again", make: write, shows: on},
		{what: key + " back to its default again", make: restore, shows: off},
	}
}

// releaseRepo is the GitHub API of a repository on this computer that publishes one stable release of icebath as its latest, which a
// test changes.
type releaseRepo struct {
	mu  sync.Mutex
	tag string
}

// offer makes tag the latest release.
func (r *releaseRepo) offer(tag string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tag = tag
}

func (r *releaseRepo) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	r.mu.Lock()
	tag := r.tag
	r.mu.Unlock()
	switch request.URL.Path {
	case "/api/v3/repos/acme/icebath/releases/latest":
		json.NewEncoder(w).Encode(map[string]any{"tag_name": tag, "target_commitish": "main", "published_at": time.Now().UTC(),
			"html_url": "http://" + request.Host + "/acme/icebath/releases/tag/" + tag})
	case "/api/v3/repos/acme/icebath/commits/" + tag:
		json.NewEncoder(w).Encode(map[string]string{"sha": strings.Repeat("a", 40)})
	default:
		http.NotFound(w, request)
	}
}

// updateNoticesFollowed checks FollowUpdates against the server's own update check: a release repository on this computer offers a newer
// icebath, the offer arrives, the stream that opens again after a break and after a move sends the standing offer again, which the
// follower does not hand over again, and a second, newer release arrives once.
func updateNoticesFollowed(t *testing.T, j *journey) {
	ctx := timed(t)
	c, drops := droppingClient(t, j.srv, ClientOptions{})
	repository := &releaseRepo{tag: "v99.0.0"}
	web := httptest.NewServer(repository)
	t.Cleanup(web.Close)
	settingWritten(t, c, updateconfig.Repository, web.URL+"/acme/icebath")
	settingRestored(t, j.c, updateconfig.Repository)
	notices, progress, told := newInbox[UpdateNotice](), newInbox[UpdateNotice](), newFollowed()
	f := c.FollowUpdates(ctx, nil, notices.put, progress.put, promptly(told))
	defer f.Stop()
	notices.fedBy(f.Follower)
	updates := updatev1connect.NewUpdateServiceClient(c.Conn())
	check := func(version string) {
		t.Helper()
		answer, err := updates.Check(ctx, &updatev1.CheckRequest{})
		if err != nil {
			t.Fatalf("UpdateService.Check failed: %v", err)
		}
		if offer := answer.GetOffer(); !offer.GetNewer() || offer.GetVersion() != version {
			t.Fatalf("the check found %v, want icebath %s offered", offer, version)
		}
		notices.await(t, "the offer of icebath "+version, func(notice UpdateNotice) bool {
			return notice.Kind == UpdateOffered && notice.Version == version
		})
	}
	check("99.0.0")
	drops.cut()
	told.await(t, FollowBroke, 1)
	told.await(t, FollowResumed, 1)
	repository.offer("v99.1.0")
	check("99.1.0")
	moveOn(t, c, j.srv)
	told.await(t, FollowMoved, 1)
	told.await(t, FollowResumed, 2)
	f.Stop()
	var handed []string
	for _, notice := range notices.all() {
		handed = append(handed, string(notice.Kind)+" "+notice.Version)
		if notice.Text == "" || notice.At.IsZero() {
			t.Errorf("the notice %+v carries no sentence or no time", notice)
		}
	}
	if want := []string{"offered 99.0.0", "offered 99.1.0"}; !slices.Equal(handed, want) {
		t.Errorf("the follower handed %v, want each offered version once: %v", handed, want)
	}
	if len(progress.all()) > 0 {
		t.Errorf("the follower handed progress %v with no update running", progress.all())
	}
	if offer, ok := f.Offered(); !ok || offer.Version != "99.1.0" {
		t.Errorf("Offered() = %+v, %t, want the offer of 99.1.0", offer, ok)
	}
}

// unattendedRunsFollowed checks FollowUnattendedRuns against runs of a scheduled job: a run the mock provider holds shows as live, it ends
// and shows among the recent runs, and a second run does the same after a move.
func unattendedRunsFollowed(t *testing.T, j *journey) {
	const name = "follower-runs"
	jobs := cronv1connect.NewCronServiceClient(j.c.Conn())
	if _, err := jobs.Save(timed(t), &cronv1.SaveRequest{Changes: &cronv1.Changes{Name: proto.String(name), Prompt: proto.String(sayWait),
		Schedule: proto.String("0 9 1 1 *"), Deliver: proto.String("local")}}); err != nil {
		t.Fatalf("CronService.Save failed: %v", err)
	}
	undoLater(t, func(ctx context.Context) { jobs.Remove(ctx, &cronv1.RemoveRequest{Id: name}) })
	var waiting *held
	run := func(t *testing.T, c *Client) {
		waiting = j.tour.hold(t, sayWait, "")
		if _, err := cronv1connect.NewCronServiceClient(c.Conn()).Run(timed(t), &cronv1.RunRequest{Id: name}); err != nil {
			t.Fatalf("CronService.Run failed: %v", err)
		}
	}
	finish := func(*testing.T, *Client) { waiting.letGo() }
	ended := 0
	live := func(n int) func(*runnerv1.ListResponse) bool {
		return func(runs *runnerv1.ListResponse) bool { return len(runs.GetLive()) == n }
	}
	over := func(n int) func(*runnerv1.ListResponse) bool {
		return func(runs *runnerv1.ListResponse) bool {
			return len(runs.GetLive()) == 0 && len(runs.GetRecent()) == ended+n
		}
	}
	answersOutlive(t, j, func(c *Client, each func(*runnerv1.ListResponse), opts FollowOptions) *Answers[runnerv1.ListResponse] {
		return c.FollowUnattendedRuns(timed(t), nil, each, opts)
	}, func(_ *testing.T, _ *Client, first *runnerv1.ListResponse) { ended = len(first.GetRecent()) }, []stride[*runnerv1.ListResponse]{
		{what: "the job's run, live", make: run, shows: live(1)},
		{what: "the job's run, ended", make: finish, shows: over(1)},
		{what: "a second run of the job, live", make: run, shows: live(1)},
		{what: "the second run, ended", make: finish, shows: over(2)},
	})
}

// trajectoriesUp waits until the trajectories background service of the server runs, and fails the test when it does not.
func trajectoriesUp(t *testing.T, c *Client) {
	t.Helper()
	answer, err := runnerv1connect.NewRunnerServiceClient(c.Conn()).Wait(timed(t), &runnerv1.WaitRequest{Names: []string{"trajectories"},
		Until: "up"})
	if err != nil || !answer.GetMet() {
		t.Fatalf("the trajectories service does not run: %v, %v", answer, err)
	}
}

// backgroundServicesFollowed checks FollowBackgroundServices against the trajectories service, which the test stops and starts.
func backgroundServicesFollowed(t *testing.T, j *journey) {
	trajectoriesUp(t, j.c)
	undoLater(t, func(ctx context.Context) {
		runnerv1connect.NewRunnerServiceClient(j.c.Conn()).Control(ctx, &runnerv1.ControlRequest{Name: "trajectories", Verb: "up"})
	})
	control := func(verb string) func(t *testing.T, c *Client) {
		return func(t *testing.T, c *Client) {
			if _, err := runnerv1connect.NewRunnerServiceClient(c.Conn()).Control(timed(t), &runnerv1.ControlRequest{Name: "trajectories",
				Verb: verb}); err != nil {
				t.Fatalf("RunnerService.Control(trajectories, %s) failed: %v", verb, err)
			}
		}
	}
	runs := func(up bool) func(*runnerv1.ServicesResponse) bool {
		return func(services *runnerv1.ServicesResponse) bool {
			return slices.ContainsFunc(services.GetServices(), func(service *runnerv1.Service) bool {
				return service.GetName() == "trajectories" && !service.GetElsewhere() && service.GetUp() == up
			})
		}
	}
	answersOutlive(t, j, func(c *Client, each func(*runnerv1.ServicesResponse), opts FollowOptions) *Answers[runnerv1.ServicesResponse] {
		return c.FollowBackgroundServices(timed(t), nil, each, opts)
	}, nil, []stride[*runnerv1.ServicesResponse]{
		{what: "the trajectories service stopped", make: control("down"), shows: runs(false)},
		{what: "the trajectories service started", make: control("up"), shows: runs(true)},
		{what: "the trajectories service stopped again", make: control("down"), shows: runs(false)},
		{what: "the trajectories service started again", make: control("up"), shows: runs(true)},
	})
	trajectoriesUp(t, j.c)
}

// turnApp turns the chat app name on or off through c.
func turnApp(t *testing.T, c *Client, name string, on bool) {
	t.Helper()
	if _, err := gatewayv1connect.NewGatewayServiceClient(c.Conn()).Turn(timed(t), &gatewayv1.TurnRequest{App: name, On: on}); err != nil {
		t.Fatalf("GatewayService.Turn(%s, %t) failed: %v", name, on, err)
	}
}

// chatAppConnectionsFollowed checks FollowChatAppConnections against a chat app the profile has turned on, which the test turns off and
// back on through its setting. A chat app that is on by default lists as off until its required settings are filled in, so the test
// turns Telegram on itself: with no bot token it stays on without connecting, and the list offers to turn it off.
func chatAppConnectionsFollowed(t *testing.T, j *journey) {
	const name = telegramconfig.Name
	connects := func(on bool) func(*gatewayv1.ListResponse) bool {
		return func(apps *gatewayv1.ListResponse) bool {
			return slices.ContainsFunc(apps.GetApps(), func(app *gatewayv1.App) bool {
				return app.GetName() == name && slices.Contains(app.GetActions(), gatewayv1.AppAction_APP_ACTION_TURN_OFF) == on
			})
		}
	}
	off := func(t *testing.T, c *Client) { turnApp(t, c, name, false) }
	on := func(t *testing.T, c *Client) { settingWritten(t, c, gatewayconfig.Enabled(name), "true") }
	settingRestored(t, j.c, gatewayconfig.Enabled(name))
	on(t, j.c)
	answersOutlive(t, j, func(c *Client, each func(*gatewayv1.ListResponse), opts FollowOptions) *Answers[gatewayv1.ListResponse] {
		return c.FollowChatAppConnections(timed(t), nil, each, opts)
	}, func(t *testing.T, _ *Client, first *gatewayv1.ListResponse) {
		if !connects(true)(first) {
			t.Fatalf("%s is not listed as turned on after the test turned it on: %v", name, first.GetApps())
		}
	}, []stride[*gatewayv1.ListResponse]{
		{what: "the chat app turned off", make: off, shows: connects(false)},
		{what: "the chat app back on", make: on, shows: connects(true)},
		{what: "the chat app turned off again", make: off, shows: connects(false)},
		{what: "the chat app back on again", make: on, shows: connects(true)},
	})
}

// chatAppsFollowed checks FollowChatApps against a chat app the profile has turned on, which the test turns off and back on through its
// setting.
func chatAppsFollowed(t *testing.T, j *journey) {
	name := ""
	enabled := func(on bool) func(*setupv1.ChatAppsResponse) bool {
		return func(list *setupv1.ChatAppsResponse) bool {
			return slices.ContainsFunc(list.GetApps(), func(app *setupv1.ChatApp) bool { return app.GetName() == name && app.GetEnabled() == on })
		}
	}
	off := func(t *testing.T, c *Client) { turnApp(t, c, name, false) }
	on := func(t *testing.T, c *Client) { settingCleared(t, c, gatewayconfig.Enabled(name)) }
	answersOutlive(t, j, func(c *Client, each func(*setupv1.ChatAppsResponse), opts FollowOptions) *Answers[setupv1.ChatAppsResponse] {
		return c.FollowChatApps(timed(t), nil, each, opts)
	}, func(t *testing.T, _ *Client, first *setupv1.ChatAppsResponse) {
		at := slices.IndexFunc(first.GetApps(), (*setupv1.ChatApp).GetEnabled)
		if at < 0 {
			t.Fatalf("no chat app of the profile is turned on: %v", first.GetApps())
		}
		name = first.GetApps()[at].GetName()
		settingRestored(t, j.c, gatewayconfig.Enabled(name))
	}, []stride[*setupv1.ChatAppsResponse]{
		{what: "the chat app turned off", make: off, shows: enabled(false)},
		{what: "the chat app back on", make: on, shows: enabled(true)},
		{what: "the chat app turned off again", make: off, shows: enabled(false)},
		{what: "the chat app back on again", make: on, shows: enabled(true)},
	})
}

// setupFollowed checks FollowSetup against runs the window starts and skips: a run that starts shows as started, and the skip arrives as
// a state that says how the run ended.
func setupFollowed(t *testing.T, j *journey) {
	var begun time.Time
	start := func(t *testing.T, c *Client) {
		if _, err := setupv1connect.NewSetupServiceClient(c.Conn()).Start(timed(t), &setupv1.StartRequest{Rerun: true}); err != nil {
			t.Fatalf("SetupService.Start failed: %v", err)
		}
	}
	skip := func(t *testing.T, c *Client) {
		if _, err := setupv1connect.NewSetupServiceClient(c.Conn()).Skip(timed(t), &setupv1.SkipRequest{}); err != nil {
			t.Fatalf("SetupService.Skip failed: %v", err)
		}
	}
	started := func(state *setupv1.StateResponse) bool {
		if state.GetEnded() != "" || state.GetStarted() == nil || state.GetFinished() != nil || !state.GetStarted().AsTime().After(begun) {
			return false
		}
		begun = state.GetStarted().AsTime()
		return true
	}
	ended := func(state *setupv1.StateResponse) bool { return state.GetEnded() != "" }
	answersOutlive(t, j, func(c *Client, each func(*setupv1.StateResponse), opts FollowOptions) *Answers[setupv1.StateResponse] {
		return c.FollowSetup(timed(t), nil, each, opts)
	}, nil, []stride[*setupv1.StateResponse]{
		{what: "a run of setup started", make: start, shows: started},
		{what: "the run skipped", make: skip, shows: ended},
		{what: "another run of setup started", make: start, shows: started},
		{what: "that run skipped", make: skip, shows: ended},
	})
}

// savedServerFollowed checks FollowSavedServer against a server the test saves for the profile and clears.
func savedServerFollowed(t *testing.T, j *journey) {
	undoLater(t, func(ctx context.Context) {
		remotev1connect.NewRemoteServiceClient(j.c.Conn()).Set(ctx, &remotev1.SetRequest{Clear: true})
	})
	save := func(clear bool) func(t *testing.T, c *Client) {
		return func(t *testing.T, c *Client) {
			request := &remotev1.SetRequest{Address: "http://127.0.0.1:9", Password: "follower-password"}
			if clear {
				request = &remotev1.SetRequest{Clear: true}
			}
			if _, err := remotev1connect.NewRemoteServiceClient(c.Conn()).Set(timed(t), request); err != nil {
				t.Fatalf("RemoteService.Set(%v) failed: %v", request, err)
			}
		}
	}
	saved := func(answer *remotev1.GetResponse) bool { return strings.Contains(answer.GetShown(), "127.0.0.1:9") }
	cleared := func(answer *remotev1.GetResponse) bool { return answer.GetShown() == "" }
	answersOutlive(t, j, func(c *Client, each func(*remotev1.GetResponse), opts FollowOptions) *Answers[remotev1.GetResponse] {
		return c.FollowSavedServer(timed(t), nil, each, opts)
	}, nil, []stride[*remotev1.GetResponse]{
		{what: "a server saved", make: save(false), shows: saved},
		{what: "the server cleared", make: save(true), shows: cleared},
		{what: "a server saved again", make: save(false), shows: saved},
		{what: "the server cleared again", make: save(true), shows: cleared},
	})
}

// botDesktopFollowed checks FollowBotDesktop against the control lease, which a viewer takes and gives back to the agent.
func botDesktopFollowed(t *testing.T, j *journey) {
	const viewer = "follower-viewer"
	undoLater(t, func(ctx context.Context) {
		botdesktopv1connect.NewDesktopServiceClient(j.c.Conn()).Release(ctx, &botdesktopv1.ReleaseRequest{Force: true})
	})
	take := func(t *testing.T, c *Client) {
		desktop := botdesktopv1connect.NewDesktopServiceClient(c.Conn())
		if _, err := desktop.Take(timed(t), &botdesktopv1.TakeRequest{Viewer: viewer, Reason: "a follower test"}); err != nil {
			t.Fatalf("DesktopService.Take failed: %v", err)
		}
	}
	release := func(t *testing.T, c *Client) {
		desktop := botdesktopv1connect.NewDesktopServiceClient(c.Conn())
		if _, err := desktop.Release(timed(t), &botdesktopv1.ReleaseRequest{Viewer: viewer}); err != nil {
			t.Fatalf("DesktopService.Release failed: %v", err)
		}
	}
	holder := func(by string) func(*botdesktopv1.Screen) bool {
		return func(screen *botdesktopv1.Screen) bool { return screen.GetLease().GetHolder() == by }
	}
	answersOutlive(t, j, func(c *Client, each func(*botdesktopv1.Screen), opts FollowOptions) *Answers[botdesktopv1.Screen] {
		return c.FollowBotDesktop(timed(t), &botdesktopv1.WatchRequest{Viewer: viewer}, each, opts)
	}, nil, []stride[*botdesktopv1.Screen]{
		{what: "control taken by the viewer", make: take, shows: holder("human")},
		{what: "control given back to the agent", make: release, shows: holder("agent")},
		{what: "control taken again", make: take, shows: holder("human")},
		{what: "control given back again", make: release, shows: holder("agent")},
	})
}

// hooksFollowed checks FollowHooks against the setting that loads hook folders, which the test turns off and back to its default.
func hooksFollowed(t *testing.T, j *journey) {
	settingRestored(t, j.c, shellconfig.Folders)
	answersOutlive(t, j, func(c *Client, each func(*hooksv1.ListResponse), opts FollowOptions) *Answers[hooksv1.ListResponse] {
		return c.FollowHooks(timed(t), nil, each, opts)
	}, nil, settingStrides(shellconfig.Folders, "false", func(list *hooksv1.ListResponse) bool { return !list.GetFoldersOn() },
		(*hooksv1.ListResponse).GetFoldersOn))
}

// batchesFollowed checks FollowBatches against the default number of batch workers, which the test raises and takes back to its default.
func batchesFollowed(t *testing.T, j *journey) {
	settingRestored(t, j.c, batchconfig.Workers)
	workers := int32(0)
	raise := func(t *testing.T, c *Client) { settingWritten(t, c, batchconfig.Workers, strconv.Itoa(int(workers)+1)) }
	restore := func(t *testing.T, c *Client) { settingCleared(t, c, batchconfig.Workers) }
	counted := func(more int32) func(*batchv1.ListResponse) bool {
		return func(list *batchv1.ListResponse) bool { return list.GetDefaults().GetWorkers() == workers+more }
	}
	answersOutlive(t, j, func(c *Client, each func(*batchv1.ListResponse), opts FollowOptions) *Answers[batchv1.ListResponse] {
		return c.FollowBatches(timed(t), nil, each, opts)
	}, func(_ *testing.T, _ *Client, first *batchv1.ListResponse) { workers = first.GetDefaults().GetWorkers() }, []stride[*batchv1.ListResponse]{
		{what: "one more default worker", make: raise, shows: counted(1)},
		{what: "the default workers back", make: restore, shows: counted(0)},
		{what: "one more default worker again", make: raise, shows: counted(1)},
		{what: "the default workers back again", make: restore, shows: counted(0)},
	})
}

// nemoRelayFollowed checks FollowNemoRelay against the plugins file setting, which the test points at a file of its own and takes back.
func nemoRelayFollowed(t *testing.T, j *journey) {
	settingRestored(t, j.c, nemorelayconfig.PluginsFile)
	named := filepath.Join("follower", "plugins.toml")
	answersOutlive(t, j, func(c *Client, each func(*nemorelayv1.StatusResponse), opts FollowOptions) *Answers[nemorelayv1.StatusResponse] {
		return c.FollowNemoRelay(timed(t), nil, each, opts)
	}, nil, settingStrides(nemorelayconfig.PluginsFile, "follower/plugins.toml", func(status *nemorelayv1.StatusResponse) bool {
		return strings.HasSuffix(status.GetStanding().GetPluginsFile(), named)
	}, func(status *nemorelayv1.StatusResponse) bool {
		return !strings.HasSuffix(status.GetStanding().GetPluginsFile(), named)
	}))
}

// langfuseFollowed checks FollowLangfuse against the environment label of traces, which the test sets and takes back.
func langfuseFollowed(t *testing.T, j *journey) {
	settingRestored(t, j.c, langfuseconfig.Environment)
	answersOutlive(t, j, func(c *Client, each func(*langfusev1.StatusResponse), opts FollowOptions) *Answers[langfusev1.StatusResponse] {
		return c.FollowLangfuse(timed(t), nil, each, opts)
	}, nil, settingStrides(langfuseconfig.Environment, "follower", func(status *langfusev1.StatusResponse) bool {
		return status.GetStanding().GetEnvironment() == "follower"
	}, func(status *langfusev1.StatusResponse) bool {
		return status.GetStanding().GetEnvironment() != "follower"
	}))
}

// securityGuidanceFollowed checks FollowSecurityGuidance against the setting that warns on every match, which the test turns on and
// takes back.
func securityGuidanceFollowed(t *testing.T, j *journey) {
	settingRestored(t, j.c, guidanceconfig.Repeat)
	answersOutlive(t, j, func(c *Client, each func(*securityguidancev1.StatusResponse),
		opts FollowOptions) *Answers[securityguidancev1.StatusResponse] {
		return c.FollowSecurityGuidance(timed(t), nil, each, opts)
	}, nil, settingStrides(guidanceconfig.Repeat, "true", (*securityguidancev1.StatusResponse).GetRepeat,
		func(status *securityguidancev1.StatusResponse) bool { return !status.GetRepeat() }))
}

// teamsPipelineFollowed checks FollowTeamsPipeline against where meeting summaries go, which the test sets and takes back.
func teamsPipelineFollowed(t *testing.T, j *journey) {
	settingRestored(t, j.c, teamsconfig.Deliver)
	answersOutlive(t, j, func(c *Client, each func(*teamspipelinev1.WatchResponse), opts FollowOptions) *Answers[teamspipelinev1.WatchResponse] {
		return c.FollowTeamsPipeline(timed(t), nil, each, opts)
	}, nil, settingStrides(teamsconfig.Deliver, "local", func(answer *teamspipelinev1.WatchResponse) bool {
		return answer.GetStanding().GetDeliver() == "local"
	}, func(answer *teamspipelinev1.WatchResponse) bool { return answer.GetStanding().GetDeliver() != "local" }))
}

// startHeld holds the lock the local model server starts under, as another process that starts it does, so a job that starts the server
// waits for it, running, until the test pauses it. It returns what lets the lock go, which the test's end also does.
func startHeld(t *testing.T, dir string) func() {
	t.Helper()
	folder := filepath.Join(dir, "localmodels")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	release, err := fsx.Lock(timed(t), filepath.Join(folder, "start.lock"), 0)
	if err != nil {
		t.Fatalf("the lock the local model server starts under could not be held: %v", err)
	}
	var once sync.Once
	letGo := func() { once.Do(release) }
	t.Cleanup(letGo)
	return letGo
}

// localModelsFollowed checks FollowLocalModels, FollowModelJobs and FollowModelJob against a job that starts the local model server,
// which waits for the lock the test holds: the job shows as running in the overview and the jobs, its own follow takes it as it changes
// and ends once the job stopped, all three resume after a break, and the overview and the jobs open again after a move and see the job
// resumed and stopped again. A follow of a job the server does not hold ends with NotFound.
func localModelsFollowed(t *testing.T, j *journey) {
	ctx := timed(t)
	letGo := startHeld(t, j.srv.Dir())
	c, drops := droppingClient(t, j.srv, ClientOptions{})
	models := llamacppv1connect.NewLocalModelsServiceClient(c.Conn())
	overviews, jobs, steps := newInbox[*llamacppv1.OverviewResponse](), newInbox[*llamacppv1.JobsResponse](), newInbox[*llamacppv1.Job]()
	toldOverview, toldJobs, toldJob := newFollowed(), newFollowed(), newFollowed()
	overview := c.FollowLocalModels(ctx, nil, overviews.put, promptly(toldOverview))
	defer overview.Stop()
	overviews.fedBy(overview.Follower)
	listed := c.FollowModelJobs(ctx, nil, jobs.put, promptly(toldJobs))
	defer listed.Stop()
	jobs.fedBy(listed.Follower)
	overviews.await(t, "the overview as the follow starts", func(*llamacppv1.OverviewResponse) bool { return true })
	jobs.await(t, "the jobs as the follow starts", func(*llamacppv1.JobsResponse) bool { return true })
	started, err := models.Start(ctx, &llamacppv1.StartRequest{})
	if err != nil {
		t.Fatalf("LocalModelsService.Start failed: %v", err)
	}
	id := started.GetJob().GetId()
	state := func(running bool) func([]*llamacppv1.Job) bool {
		return func(list []*llamacppv1.Job) bool {
			return slices.ContainsFunc(list, func(job *llamacppv1.Job) bool {
				return job.GetId() == id && (job.GetState() == modelJobRunning) == running
			})
		}
	}
	both := func(what string, running bool) {
		t.Helper()
		overviews.await(t, what+" in the overview", func(answer *llamacppv1.OverviewResponse) bool { return state(running)(answer.GetJobs()) })
		jobs.await(t, what+" in the jobs", func(answer *llamacppv1.JobsResponse) bool { return state(running)(answer.GetJobs()) })
	}
	both("the job that starts the server, waiting", true)
	follow := c.FollowModelJob(ctx, &llamacppv1.JobRequest{Id: id}, steps.put, promptly(toldJob))
	defer follow.Stop()
	steps.fedBy(follow.Follower)
	steps.await(t, "the job as its follow starts", func(job *llamacppv1.Job) bool { return job.GetState() == modelJobRunning })
	drops.cut()
	for _, told := range []*followed{toldOverview, toldJobs, toldJob} {
		told.await(t, FollowBroke, 1)
		told.await(t, FollowResumed, 1)
	}
	pause := func() {
		t.Helper()
		if _, err := models.Pause(ctx, &llamacppv1.PauseRequest{Id: id}); err != nil {
			t.Fatalf("LocalModelsService.Pause failed: %v", err)
		}
	}
	pause()
	steps.await(t, "the job stopped", func(job *llamacppv1.Job) bool { return job.GetState() != modelJobRunning })
	if err := follow.Wait(); err != nil {
		t.Errorf("the follow of a job that stopped ended with %v, want no error", err)
	}
	both("the job stopped", false)
	moveOn(t, c, j.srv)
	for _, told := range []*followed{toldOverview, toldJobs} {
		told.await(t, FollowMoved, 1)
		told.await(t, FollowResumed, 2)
	}
	if _, err := models.Resume(ctx, &llamacppv1.ResumeRequest{Id: id}); err != nil {
		t.Fatalf("LocalModelsService.Resume failed: %v", err)
	}
	both("the job resumed, waiting again", true)
	pause()
	both("the job stopped again", false)
	letGo()
	overview.Stop()
	listed.Stop()
	for what, handed := range map[string][]proto.Message{"overview": protoMessages(overviews.all()), "jobs": protoMessages(jobs.all()),
		"job": protoMessages(steps.all())} {
		for i := 1; i < len(handed); i++ {
			if proto.Equal(handed[i-1], handed[i]) {
				t.Errorf("the follower of the %s handed the same answer twice in a row: %v", what, handed[i])
			}
		}
	}
	gone := c.FollowModelJob(ctx, &llamacppv1.JobRequest{Id: "no-such-job"}, nil, promptly(newFollowed()))
	if err := gone.Wait(); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("the follow of a job the server does not hold ended with %v, want NotFound", err)
	}
}

// protoMessages returns items as proto messages.
func protoMessages[T proto.Message](items []T) []proto.Message {
	out := make([]proto.Message, 0, len(items))
	for _, item := range items {
		out = append(out, item)
	}
	return out
}

// modelCatalogFollowed checks FollowModelCatalog against the catalog the server keeps from Hugging Face, which this computer, kept
// offline, never fetches: the test keeps a catalog of one model in the profile's cache, as a fetch does, and writes a setting of local
// models, which has the stream read the catalog again. It takes the catalog away the same way.
func modelCatalogFollowed(t *testing.T, j *journey) {
	const repo = "vendor/model-b-GGUF"
	kept := filepath.Join(j.srv.Dir(), "profiles", profile.Default, "cache", "local_models_offers.json")
	settingRestored(t, j.c, llamacppconfig.Port)
	t.Cleanup(func() { os.Remove(kept) })
	keep := func(t *testing.T, c *Client) {
		data, err := json.Marshal(map[string]any{"at": time.Now().UTC(), "offers": []any{map[string]any{"repo": map[string]any{"ID": repo},
			"rank": 1, "builds": []any{map[string]any{"Repo": repo, "Revision": "main", "Paths": []string{"model-b-Q4_K_M.gguf"},
				"Size": 1 << 20}}}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(kept), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(kept, data, 0o600); err != nil {
			t.Fatal(err)
		}
		settingWritten(t, c, llamacppconfig.Port, "18181")
	}
	drop := func(t *testing.T, c *Client) {
		if err := os.Remove(kept); err != nil {
			t.Fatal(err)
		}
		settingCleared(t, c, llamacppconfig.Port)
	}
	offers := func(catalog *llamacppv1.CatalogResponse) bool {
		return slices.ContainsFunc(catalog.GetFits(), func(fit *llamacppv1.Fit) bool { return fit.GetRepo() == repo })
	}
	empty := func(catalog *llamacppv1.CatalogResponse) bool { return !offers(catalog) }
	answersOutlive(t, j, func(c *Client, each func(*llamacppv1.CatalogResponse), opts FollowOptions) *Answers[llamacppv1.CatalogResponse] {
		return c.FollowModelCatalog(timed(t), nil, each, opts)
	}, nil, []stride[*llamacppv1.CatalogResponse]{
		{what: "the catalog of one model", make: keep, shows: offers},
		{what: "the catalog taken away", make: drop, shows: empty},
		{what: "the catalog of one model again", make: keep, shows: offers},
		{what: "the catalog taken away again", make: drop, shows: empty},
	})
}

// scheduledJobsFollowed checks FollowCron against a paused scheduled job the test saves and removes.
func scheduledJobsFollowed(t *testing.T, j *journey) {
	const name = "follower-cron"
	undoLater(t, func(ctx context.Context) {
		cronv1connect.NewCronServiceClient(j.c.Conn()).Remove(ctx, &cronv1.RemoveRequest{Id: name})
	})
	save := func(t *testing.T, c *Client) {
		if _, err := cronv1connect.NewCronServiceClient(c.Conn()).Save(timed(t), &cronv1.SaveRequest{Changes: &cronv1.Changes{
			Name: proto.String(name), Prompt: proto.String("Say hello."), Schedule: proto.String("0 9 1 1 *"), Deliver: proto.String("local"),
			Paused: proto.Bool(true)}}); err != nil {
			t.Fatalf("CronService.Save failed: %v", err)
		}
	}
	remove := func(t *testing.T, c *Client) {
		if _, err := cronv1connect.NewCronServiceClient(c.Conn()).Remove(timed(t), &cronv1.RemoveRequest{Id: name}); err != nil {
			t.Fatalf("CronService.Remove failed: %v", err)
		}
	}
	listed := func(there bool) func(*cronv1.ListResponse) bool {
		return func(list *cronv1.ListResponse) bool {
			return slices.ContainsFunc(list.GetJobs(), func(job *cronv1.Job) bool { return job.GetName() == name }) == there
		}
	}
	answersOutlive(t, j, func(c *Client, each func(*cronv1.ListResponse), opts FollowOptions) *Answers[cronv1.ListResponse] {
		return c.FollowCron(timed(t), nil, each, opts)
	}, nil, []stride[*cronv1.ListResponse]{
		{what: "the job saved", make: save, shows: listed(true)},
		{what: "the job removed", make: remove, shows: listed(false)},
		{what: "the job saved again", make: save, shows: listed(true)},
		{what: "the job removed again", make: remove, shows: listed(false)},
	})
}

// diskCleanupFollowed checks FollowDiskCleanup against a file of the test's that cleanup tracks and forgets. Cleanup tracks a file of
// the temporary folder only inside a folder of icebath's there, whose name starts with icebath-, so the file goes in one.
func diskCleanupFollowed(t *testing.T, j *journey) {
	const name = "follower-cleanup.txt"
	folder, err := os.MkdirTemp("", "icebath-follower-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(folder) })
	path := filepath.Join(folder, name)
	if err := os.WriteFile(path, []byte("tracked"), 0o600); err != nil {
		t.Fatal(err)
	}
	undoLater(t, func(ctx context.Context) {
		diskcleanupv1connect.NewDiskCleanupServiceClient(j.c.Conn()).Forget(ctx, &diskcleanupv1.ForgetRequest{Path: path})
	})
	track := func(t *testing.T, c *Client) {
		cleanup := diskcleanupv1connect.NewDiskCleanupServiceClient(c.Conn())
		answer, err := cleanup.Track(timed(t), &diskcleanupv1.TrackRequest{Path: path, Category: "temp"})
		if err != nil {
			t.Fatalf("DiskCleanupService.Track failed: %v", err)
		}
		if !answer.GetTracked() {
			t.Fatalf("DiskCleanupService.Track did not track the file: %s", answer.GetSaid())
		}
	}
	forget := func(t *testing.T, c *Client) {
		cleanup := diskcleanupv1connect.NewDiskCleanupServiceClient(c.Conn())
		answer, err := cleanup.Forget(timed(t), &diskcleanupv1.ForgetRequest{Path: path})
		if err != nil {
			t.Fatalf("DiskCleanupService.Forget failed: %v", err)
		}
		if answer.GetRemoved() == 0 {
			t.Fatalf("DiskCleanupService.Forget did not forget the file: %s", answer.GetSaid())
		}
	}
	tracked := func(there bool) func(*diskcleanupv1.StatusResponse) bool {
		return func(status *diskcleanupv1.StatusResponse) bool {
			return slices.ContainsFunc(status.GetItems(), func(item *diskcleanupv1.Item) bool {
				return strings.HasSuffix(item.GetPath(), name)
			}) == there
		}
	}
	answersOutlive(t, j, func(c *Client, each func(*diskcleanupv1.StatusResponse), opts FollowOptions) *Answers[diskcleanupv1.StatusResponse] {
		return c.FollowDiskCleanup(timed(t), nil, each, opts)
	}, nil, []stride[*diskcleanupv1.StatusResponse]{
		{what: "the file tracked", make: track, shows: tracked(true)},
		{what: "the file forgotten", make: forget, shows: tracked(false)},
		{what: "the file tracked again", make: track, shows: tracked(true)},
		{what: "the file forgotten again", make: forget, shows: tracked(false)},
	})
}

// kanbanBoardsFollowed checks FollowBoards against a board the test makes and deletes.
func kanbanBoardsFollowed(t *testing.T, j *journey) {
	const slug = "follower"
	undoLater(t, func(ctx context.Context) {
		kanbanv1connect.NewKanbanServiceClient(j.c.Conn()).RemoveBoard(ctx, &kanbanv1.RemoveBoardRequest{Slug: slug, Delete: true})
	})
	create := func(t *testing.T, c *Client) {
		if _, err := kanbanv1connect.NewKanbanServiceClient(c.Conn()).SaveBoard(timed(t), &kanbanv1.SaveBoardRequest{Slug: slug,
			Create: true, Name: proto.String("Follower")}); err != nil {
			t.Fatalf("KanbanService.SaveBoard failed: %v", err)
		}
	}
	remove := func(t *testing.T, c *Client) {
		if _, err := kanbanv1connect.NewKanbanServiceClient(c.Conn()).RemoveBoard(timed(t), &kanbanv1.RemoveBoardRequest{Slug: slug,
			Delete: true}); err != nil {
			t.Fatalf("KanbanService.RemoveBoard failed: %v", err)
		}
	}
	listed := func(there bool) func(*kanbanv1.BoardsResponse) bool {
		return func(boards *kanbanv1.BoardsResponse) bool {
			return slices.ContainsFunc(boards.GetBoards(), func(board *kanbanv1.Board) bool { return board.GetSlug() == slug }) == there
		}
	}
	answersOutlive(t, j, func(c *Client, each func(*kanbanv1.BoardsResponse), opts FollowOptions) *Answers[kanbanv1.BoardsResponse] {
		return c.FollowBoards(timed(t), nil, each, opts)
	}, nil, []stride[*kanbanv1.BoardsResponse]{
		{what: "the board made", make: create, shows: listed(true)},
		{what: "the board deleted", make: remove, shows: listed(false)},
		{what: "the board made again", make: create, shows: listed(true)},
		{what: "the board deleted again", make: remove, shows: listed(false)},
	})
}

// kanbanEventsFollowed checks FollowBoardEvents against comments on a task of the active board: the stream's first message carries the
// cursor it starts from and the board's history, a comment arrives, a comment written while the stream opens again after a break arrives
// once with no gap reported (the stream resumes with the history it was given), the stream that opens after a move starts over at the
// newest event, and a comment written after it arrives. Every event arrives once, in ID order. Then a follow that resumes from a cursor
// of another history, and one that resumes from a cursor past the newest event, are each told missed once, hold the board's newest
// cursor and history, and go on to hand the next comment.
func kanbanEventsFollowed(t *testing.T, j *journey) {
	ctx := timed(t)
	kanban := kanbanv1connect.NewKanbanServiceClient(j.c.Conn())
	saved, err := kanban.Save(ctx, &kanbanv1.SaveRequest{Title: proto.String("Followed task")})
	if err != nil {
		t.Fatalf("KanbanService.Save failed: %v", err)
	}
	task := saved.GetTask().GetId()
	undoLater(t, func(ctx context.Context) { kanban.Remove(ctx, &kanbanv1.RemoveRequest{Id: task, Delete: true}) })
	c, drops := droppingClient(t, j.srv, ClientOptions{})
	events, gaps, told := newInbox[*kanbanv1.Event](), newInbox[bool](), newFollowed()
	f := c.FollowBoardEvents(ctx, &kanbanv1.WatchEventsRequest{Task: task}, events.put, func() { gaps.put(true) }, promptly(told))
	defer f.Stop()
	events.fedBy(f.Follower)
	told.await(t, FollowOpened, 1)
	comment := func(text string) {
		t.Helper()
		if _, err := kanbanv1connect.NewKanbanServiceClient(c.Conn()).Comment(ctx, &kanbanv1.CommentRequest{Id: task, Text: text}); err != nil {
			t.Fatalf("KanbanService.Comment failed: %v", err)
		}
		events.await(t, "the comment "+text, func(event *kanbanv1.Event) bool { return event.GetKind() == kanbanconfig.EventCommented })
	}
	comment("First comment.")
	drops.cut()
	comment("Written while the stream opens again.")
	told.await(t, FollowBroke, 1)
	told.await(t, FollowResumed, 1)
	moveOn(t, c, j.srv)
	told.await(t, FollowMoved, 1)
	told.await(t, FollowResumed, 2)
	comment("Written after the move.")
	f.Stop()
	handed := events.all()
	commented := 0
	for i, event := range handed {
		if i > 0 && event.GetId() <= handed[i-1].GetId() {
			t.Errorf("the event %d came after the event %d", event.GetId(), handed[i-1].GetId())
		}
		if event.GetTask() != task {
			t.Errorf("the follower handed an event of the task %s, want only %s", event.GetTask(), task)
		}
		if event.GetKind() == kanbanconfig.EventCommented {
			commented++
		}
	}
	if commented != 3 {
		t.Errorf("the follower handed %d comments, want the 3 written, each once", commented)
	}
	if last := handed[len(handed)-1].GetId(); f.Cursor() < last {
		t.Errorf("the cursor %d stands before the last event handed, %d", f.Cursor(), last)
	}
	if n := len(gaps.all()); n != 0 {
		t.Errorf("the follower reported %d gaps across a break and a move, want none", n)
	}
	history := f.History()
	if history == "" {
		t.Fatal("the follower holds no board history after the stream sent its messages")
	}
	newest := f.Cursor()
	for _, resume := range []struct {
		what    string
		after   int64
		history string
	}{
		{what: "a cursor of another history", after: newest, history: "another history"},
		{what: "a cursor past the newest event", after: newest + 1000, history: history},
	} {
		events, gaps, told := newInbox[*kanbanv1.Event](), newInbox[bool](), newFollowed()
		g := j.c.FollowBoardEvents(ctx, &kanbanv1.WatchEventsRequest{Task: task, After: resume.after, History: resume.history, Resume: true},
			events.put, func() { gaps.put(true) }, promptly(told))
		events.fedBy(g.Follower)
		gaps.fedBy(g.Follower)
		gaps.await(t, "the gap of "+resume.what, func(bool) bool { return true })
		// Other events of the board may land meanwhile, so the board's newest cursor is at least the one the task's stream gave last.
		at := g.Cursor()
		if at < newest || at >= newest+1000 || g.History() != history {
			t.Errorf("after the gap of %s the follower holds the cursor %d of history %q, want the board's newest, from %d on, of %q",
				resume.what, at, g.History(), newest, history)
		}
		if _, err := kanban.Comment(ctx, &kanbanv1.CommentRequest{Id: task, Text: "Written after " + resume.what + "."}); err != nil {
			t.Fatalf("KanbanService.Comment failed: %v", err)
		}
		event := events.await(t, "the comment after "+resume.what, func(event *kanbanv1.Event) bool {
			return event.GetKind() == kanbanconfig.EventCommented
		})
		if event.GetId() <= at {
			t.Errorf("after the gap of %s the follower handed the event %d, at or before the cursor %d it went on from", resume.what,
				event.GetId(), at)
		}
		if n := len(slices.DeleteFunc(events.all(), func(event *kanbanv1.Event) bool {
			return event.GetKind() != kanbanconfig.EventCommented
		})); n != 1 {
			t.Errorf("after the gap of %s the follower handed %d comments, want only the one written after it", resume.what, n)
		}
		g.Stop()
		if n := len(gaps.all()); n != 1 {
			t.Errorf("the follower reported %d gaps for %s, want 1", n, resume.what)
		}
		newest = g.Cursor()
	}
}

// webhooksFollowed checks FollowWebhooks against a webhook the test saves and removes.
func webhooksFollowed(t *testing.T, j *journey) {
	const name = "follower-hook"
	undoLater(t, func(ctx context.Context) {
		webhooksv1connect.NewWebhooksServiceClient(j.c.Conn()).Remove(ctx, &webhooksv1.NameRequest{Name: name})
	})
	save := func(t *testing.T, c *Client) { webhookSaved(t, c, name) }
	remove := func(t *testing.T, c *Client) {
		if _, err := webhooksv1connect.NewWebhooksServiceClient(c.Conn()).Remove(timed(t), &webhooksv1.NameRequest{Name: name}); err != nil {
			t.Fatalf("WebhooksService.Remove failed: %v", err)
		}
	}
	listed := func(there bool) func(*webhooksv1.ListResponse) bool {
		return func(list *webhooksv1.ListResponse) bool {
			return slices.ContainsFunc(list.GetHooks(), func(hook *webhooksv1.Hook) bool { return hook.GetName() == name }) == there
		}
	}
	answersOutlive(t, j, func(c *Client, each func(*webhooksv1.ListResponse), opts FollowOptions) *Answers[webhooksv1.ListResponse] {
		return c.FollowWebhooks(timed(t), nil, each, opts)
	}, nil, []stride[*webhooksv1.ListResponse]{
		{what: "the webhook saved", make: save, shows: listed(true)},
		{what: "the webhook removed", make: remove, shows: listed(false)},
		{what: "the webhook saved again", make: save, shows: listed(true)},
		{what: "the webhook removed again", make: remove, shows: listed(false)},
	})
}

// webhookSaved saves the webhook name through c: it delivers what it is sent as a notice to the clients of the profile, without the
// agent. A webhook that delivers without the agent needs a destination, which the run history alone is not.
func webhookSaved(t *testing.T, c *Client, name string) {
	t.Helper()
	if _, err := webhooksv1connect.NewWebhooksServiceClient(c.Conn()).Save(timed(t), &webhooksv1.SaveRequest{Hook: &webhooksv1.Hook{
		Name: name, Description: "A webhook of a follower test.", Prompt: "An event arrived.", Deliver: "notice",
		DeliverOnly: true}}); err != nil {
		t.Fatalf("WebhooksService.Save failed: %v", err)
	}
}

// webhookDeliveriesFollowed checks FollowWebhookDeliveries against the test events the test sends a webhook of its own.
func webhookDeliveriesFollowed(t *testing.T, j *journey) {
	const name = "follower-deliveries"
	webhookSaved(t, j.c, name)
	undoLater(t, func(ctx context.Context) {
		webhooksv1connect.NewWebhooksServiceClient(j.c.Conn()).Remove(ctx, &webhooksv1.NameRequest{Name: name})
	})
	send := func(t *testing.T, c *Client) {
		if _, err := webhooksv1connect.NewWebhooksServiceClient(c.Conn()).Test(timed(t), &webhooksv1.TestRequest{Name: name}); err != nil {
			t.Fatalf("WebhooksService.Test failed: %v", err)
		}
	}
	delivered := func(n int) func(*webhooksv1.DeliveriesResponse) bool {
		return func(list *webhooksv1.DeliveriesResponse) bool {
			count := 0
			for _, delivery := range list.GetDeliveries() {
				if delivery.GetHook() == name {
					count++
				}
			}
			return count >= n
		}
	}
	answersOutlive(t, j, func(c *Client, each func(*webhooksv1.DeliveriesResponse), opts FollowOptions) *Answers[webhooksv1.DeliveriesResponse] {
		return c.FollowWebhookDeliveries(timed(t), &webhooksv1.DeliveriesRequest{Name: name}, each, opts)
	}, nil, []stride[*webhooksv1.DeliveriesResponse]{
		{what: "the first test event", make: send, shows: delivered(1)},
		{what: "a second test event", make: send, shows: delivered(2)},
		{what: "a third test event", make: send, shows: delivered(3)},
	})
}

// loopsFollowed checks FollowLoops against an idle heartbeat the test sets on a session of its own and stops.
func loopsFollowed(t *testing.T, j *journey) {
	session, _ := opened(t, timed(t), j.c, "follower-loops")
	request := &loopsv1.LoopRequest{Session: session, Kind: "heartbeat"}
	undoLater(t, func(ctx context.Context) { loopsv1connect.NewLoopsServiceClient(j.c.Conn()).Stop(ctx, request) })
	set := func(t *testing.T, c *Client) {
		if _, err := loopsv1connect.NewLoopsServiceClient(c.Conn()).SetHeartbeat(timed(t), &loopsv1.SetHeartbeatRequest{Session: session,
			Every: "1h", Prompt: "Look in on the work."}); err != nil {
			t.Fatalf("LoopsService.SetHeartbeat failed: %v", err)
		}
	}
	stop := func(t *testing.T, c *Client) {
		if _, err := loopsv1connect.NewLoopsServiceClient(c.Conn()).Stop(timed(t), request); err != nil {
			t.Fatalf("LoopsService.Stop failed: %v", err)
		}
	}
	active := func(there bool) func(*loopsv1.ListResponse) bool {
		return func(list *loopsv1.ListResponse) bool {
			return slices.ContainsFunc(list.GetLoops(), func(loop *loopsv1.Loop) bool {
				return loop.GetSession() == session && loop.GetKind() == "heartbeat" && loop.GetState() == "active"
			}) == there
		}
	}
	answersOutlive(t, j, func(c *Client, each func(*loopsv1.ListResponse), opts FollowOptions) *Answers[loopsv1.ListResponse] {
		return c.FollowLoops(timed(t), nil, each, opts)
	}, nil, []stride[*loopsv1.ListResponse]{
		{what: "the heartbeat set", make: set, shows: active(true)},
		{what: "the heartbeat stopped", make: stop, shows: active(false)},
		{what: "the heartbeat set again", make: set, shows: active(true)},
		{what: "the heartbeat stopped again", make: stop, shows: active(false)},
	})
}

// migrationsFollowed checks FollowMigrations against source folders of another agent app that a cleanup renames: each renamed folder
// arrives, one renamed while the stream opens again after a break arrives once, one renamed after a move arrives, the imports, of which
// there are none, arrive whole once, and what the follower keeps is what the server's record holds.
func migrationsFollowed(t *testing.T, j *journey) {
	ctx := timed(t)
	c, drops := droppingClient(t, j.srv, ClientOptions{})
	imports, cleaned, told := newInbox[ListChange[migratev1.Imported]](), newInbox[ListChange[migratev1.Aside]](), newFollowed()
	f := c.FollowMigrations(ctx, nil, imports.put, cleaned.put, promptly(told))
	defer f.Stop()
	imports.fedBy(f.Follower)
	cleaned.fedBy(f.Follower)
	imports.await(t, "the imports as the follow starts", func(change ListChange[migratev1.Imported]) bool { return change.Kind == ListReplaced })
	cleaned.await(t, "the renamed folders as the follow starts", func(change ListChange[migratev1.Aside]) bool {
		return change.Kind == ListReplaced
	})
	clean := func() {
		t.Helper()
		folder := filepath.Join(t.TempDir(), ".openclaw")
		if err := os.MkdirAll(folder, 0o700); err != nil {
			t.Fatal(err)
		}
		answer, err := migratev1connect.NewMigrateServiceClient(c.Conn()).Clean(ctx, &migratev1.CleanRequest{Source: "openclaw", Place: folder,
			Anyway: true})
		if err != nil {
			t.Fatalf("MigrateService.Clean failed: %v", err)
		}
		cleaned.await(t, "the folder renamed to "+answer.GetTo(), func(change ListChange[migratev1.Aside]) bool {
			return listShows(change, func(aside *migratev1.Aside) bool { return aside.GetTo() == answer.GetTo() })
		})
	}
	clean()
	drops.cut()
	clean()
	told.await(t, FollowBroke, 1)
	told.await(t, FollowResumed, 1)
	moveOn(t, c, j.srv)
	told.await(t, FollowMoved, 1)
	told.await(t, FollowResumed, 2)
	clean()
	f.Stop()
	if !f.Listed() {
		t.Error("the follower says the record never arrived whole")
	}
	if changes := imports.all(); len(changes) != 1 || len(changes[0].Items) != 0 {
		t.Errorf("the follower handed the imports %v, want the empty list once", changes)
	}
	held := listReplayed(t, asideID, cleaned.all())
	if kept := itemsByID(asideID, f.Cleaned()); !sameByID(kept, held) || len(held) != 3 {
		t.Errorf("the follower keeps %v, and its changes add up to %v, want the 3 folders renamed", kept, held)
	}
	record, err := migratev1connect.NewMigrateServiceClient(c.Conn()).Imports(ctx, &migratev1.ImportsRequest{})
	if err != nil {
		t.Fatalf("MigrateService.Imports failed: %v", err)
	}
	var served, renamed []string
	for _, aside := range record.GetCleaned() {
		served = append(served, aside.GetTo())
	}
	for _, aside := range f.Cleaned() {
		renamed = append(renamed, aside.GetTo())
	}
	slices.Sort(served)
	slices.Sort(renamed)
	if !slices.Equal(served, renamed) {
		t.Errorf("the record holds the folders %v, the follower keeps %v", served, renamed)
	}
}

// remotePeer is the runs API of an icebath server on another computer: POST /v1/runs starts the next run, GET /v1/runs/<id> answers its
// status, and GET /v1/runs/<id>/events sends an event each time its status moves, ending once the run ended.
type remotePeer struct {
	mu       sync.Mutex
	statuses map[string]string
	started  int
	// changed is closed and replaced at every move of a status
	changed chan struct{}
}

// set moves run to status, and wakes every event stream.
func (p *remotePeer) set(run, status string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.statuses[run] = status
	close(p.changed)
	p.changed = make(chan struct{})
}

func (p *remotePeer) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	rest := strings.TrimPrefix(request.URL.Path, "/v1/runs")
	switch {
	case request.Method == http.MethodPost && rest == "":
		p.mu.Lock()
		p.started++
		run := fmt.Sprintf("run_%d", p.started)
		p.statuses[run] = "queued"
		p.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"run_id": run, "status": "queued"})
	case strings.HasSuffix(rest, "/events"):
		run := strings.TrimSuffix(strings.TrimPrefix(rest, "/"), "/events")
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, ": open\n\n")
		flusher.Flush()
		for seq := 1; ; seq++ {
			p.mu.Lock()
			status, changed := p.statuses[run], p.changed
			p.mu.Unlock()
			if peers.Finished(status) {
				return
			}
			select {
			case <-request.Context().Done():
				return
			case <-changed:
			}
			fmt.Fprintf(w, "id: %d\ndata: {}\n\n", seq)
			flusher.Flush()
		}
	case strings.HasPrefix(rest, "/"):
		run := strings.TrimPrefix(rest, "/")
		p.mu.Lock()
		status, ok := p.statuses[run]
		p.mu.Unlock()
		if !ok {
			http.NotFound(w, request)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"run_id": run, "status": status, "session_id": "session-" + run, "output": ""})
	default:
		http.NotFound(w, request)
	}
}

// peerRunsFollowed checks FollowPeerRuns against runs the server starts on a peer on this computer: a run that starts arrives, its end on
// the peer arrives while the stream opens again after a break, forgetting it after a move removes it, and a second run arrives and goes.
func peerRunsFollowed(t *testing.T, j *journey) {
	far := &remotePeer{statuses: map[string]string{}, changed: make(chan struct{})}
	web := httptest.NewServer(far)
	t.Cleanup(web.Close)
	if _, err := peersv1connect.NewPeersServiceClient(j.c.Conn()).Save(timed(t), &peersv1.SaveRequest{Peer: &peersv1.Peer{Name: "spark",
		Url: web.URL}, Key: "the-key"}); err != nil {
		t.Fatalf("PeersService.Save failed: %v", err)
	}
	undoLater(t, func(ctx context.Context) {
		peersv1connect.NewPeersServiceClient(j.c.Conn()).Remove(ctx, &peersv1.RemoveRequest{Name: "spark"})
	})
	start := func(t *testing.T, c *Client) {
		if _, err := peersv1connect.NewPeersServiceClient(c.Conn()).Run(timed(t), &peersv1.RunRequest{Target: "spark",
			Text: "Say hello."}); err != nil {
			t.Fatalf("PeersService.Run failed: %v", err)
		}
	}
	forget := func(run string) func(t *testing.T, c *Client) {
		return func(t *testing.T, c *Client) {
			if _, err := peersv1connect.NewPeersServiceClient(c.Conn()).Forget(timed(t), &peersv1.ForgetRequest{Target: "spark",
				Run: run}); err != nil {
				t.Fatalf("PeersService.Forget(%s) failed: %v", run, err)
			}
		}
	}
	named := func(run string) func(*peersv1.StartedRun) bool {
		return func(started *peersv1.StartedRun) bool { return started.GetRun() == run }
	}
	shown := func(run string) func(ListChange[peersv1.StartedRun]) bool {
		return func(change ListChange[peersv1.StartedRun]) bool { return listShows(change, named(run)) }
	}
	gone := func(run string) func(ListChange[peersv1.StartedRun]) bool {
		return func(change ListChange[peersv1.StartedRun]) bool { return listLacks(change, named(run)) }
	}
	listOutlives(t, j, peerRunID, func(c *Client, each func(ListChange[peersv1.StartedRun]), opts FollowOptions) *Listing[peersv1.StartedRun] {
		return c.FollowPeerRuns(timed(t), nil, each, opts)
	}, []stride[ListChange[peersv1.StartedRun]]{
		{what: "the run started", make: start, shows: shown("run_1")},
		{what: "the run ended on the peer", make: func(*testing.T, *Client) { far.set("run_1", "completed") },
			shows: func(change ListChange[peersv1.StartedRun]) bool {
				return listShows(change, func(run *peersv1.StartedRun) bool { return run.GetRun() == "run_1" && run.GetFinished() })
			}},
		{what: "the run forgotten", make: forget("run_1"), shows: gone("run_1")},
		{what: "a second run started", make: start, shows: shown("run_2")},
		{what: "the second run forgotten", make: forget("run_2"), shows: gone("run_2")},
	}, func(t *testing.T, c *Client) []*peersv1.StartedRun {
		runs, err := peersv1connect.NewPeersServiceClient(c.Conn()).Runs(timed(t), &peersv1.RunsRequest{})
		if err != nil {
			t.Fatalf("PeersService.Runs failed: %v", err)
		}
		return runs.GetRuns()
	})
}

// trajectoryJobsFollowed checks FollowTrajectoryJobs against dry compressions of a trajectory file of the test's, with a word tokenizer
// of its own, which need no model: a job runs to its end and arrives, its removal while the stream opens again after a break arrives,
// and a second job after a move arrives and goes.
func trajectoryJobsFollowed(t *testing.T, j *journey) {
	trajectoriesUp(t, j.c)
	root := t.TempDir()
	tokenizer := filepath.Join(root, "tokenizer")
	if err := os.MkdirAll(tokenizer, 0o700); err != nil {
		t.Fatal(err)
	}
	const words = `{"added_tokens":[{"id":0,"content":"<unk>","special":true}],"pre_tokenizer":{"type":"Whitespace"},` +
		`"model":{"type":"WordLevel","vocab":{"<unk>":0,"hello":1},"unk_token":"<unk>"}}`
	if err := os.WriteFile(filepath.Join(tokenizer, "tokenizer.json"), []byte(words), 0o600); err != nil {
		t.Fatal(err)
	}
	input := filepath.Join(root, "in.jsonl")
	if err := os.WriteFile(input, []byte(`{"conversations":[{"from":"human","value":"hello"}]}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var jobs []string
	undoLater(t, func(ctx context.Context) {
		for _, id := range jobs {
			trajectoriesv1connect.NewTrajectoriesServiceClient(j.c.Conn()).Remove(ctx, &trajectoriesv1.RemoveRequest{Id: id})
		}
	})
	compress := func(t *testing.T, c *Client) {
		answer, err := trajectoriesv1connect.NewTrajectoriesServiceClient(c.Conn()).Compress(timed(t), &trajectoriesv1.CompressRequest{
			Options: &trajectoriesv1.CompressOptions{Input: input, Tokenizer: tokenizer, Dry: true}})
		if err != nil {
			t.Fatalf("TrajectoriesService.Compress failed: %v", err)
		}
		jobs = append(jobs, answer.GetJob().GetId())
	}
	remove := func(t *testing.T, c *Client) {
		id := jobs[len(jobs)-1]
		if _, err := trajectoriesv1connect.NewTrajectoriesServiceClient(c.Conn()).Remove(timed(t), &trajectoriesv1.RemoveRequest{Id: id}); err != nil {
			t.Fatalf("TrajectoriesService.Remove(%s) failed: %v", id, err)
		}
	}
	done := func(change ListChange[trajectoriesv1.Job]) bool {
		return listShows(change, func(job *trajectoriesv1.Job) bool {
			return job.GetId() == jobs[len(jobs)-1] && job.GetState() == trajectories.Done
		})
	}
	removed := func(change ListChange[trajectoriesv1.Job]) bool {
		return listLacks(change, func(job *trajectoriesv1.Job) bool { return job.GetId() == jobs[len(jobs)-1] })
	}
	listOutlives(t, j, (*trajectoriesv1.Job).GetId, func(c *Client, each func(ListChange[trajectoriesv1.Job]),
		opts FollowOptions) *Listing[trajectoriesv1.Job] {
		return c.FollowTrajectoryJobs(timed(t), nil, each, opts)
	}, []stride[ListChange[trajectoriesv1.Job]]{
		{what: "the job done", make: compress, shows: done},
		{what: "the job removed", make: remove, shows: removed},
		{what: "a second job done", make: compress, shows: done},
		{what: "the second job removed", make: remove, shows: removed},
	}, func(t *testing.T, c *Client) []*trajectoriesv1.Job {
		listed, err := trajectoriesv1connect.NewTrajectoriesServiceClient(c.Conn()).Jobs(timed(t), &trajectoriesv1.JobsRequest{})
		if err != nil {
			t.Fatalf("TrajectoriesService.Jobs failed: %v", err)
		}
		return listed.GetJobs()
	})
}

// emergencyStopFollowed checks FollowPause against an emergency stop of the profile, which the test sets and lifts.
func emergencyStopFollowed(t *testing.T, j *journey) {
	undoLater(t, func(ctx context.Context) {
		pausev1connect.NewPauseServiceClient(j.c.Conn()).Unpause(ctx, &pausev1.UnpauseRequest{})
	})
	stop := func(t *testing.T, c *Client) {
		if _, err := pausev1connect.NewPauseServiceClient(c.Conn()).Pause(timed(t), &pausev1.PauseRequest{Reason: "a follower test"}); err != nil {
			t.Fatalf("PauseService.Pause failed: %v", err)
		}
	}
	lift := func(t *testing.T, c *Client) {
		if _, err := pausev1connect.NewPauseServiceClient(c.Conn()).Unpause(timed(t), &pausev1.UnpauseRequest{}); err != nil {
			t.Fatalf("PauseService.Unpause failed: %v", err)
		}
	}
	stopped := func(state *pausev1.GetResponse) bool { return state.GetHolding().GetReason() == "a follower test" }
	free := func(state *pausev1.GetResponse) bool { return state.GetHolding() == nil }
	answersOutlive(t, j, func(c *Client, each func(*pausev1.GetResponse), opts FollowOptions) *Answers[pausev1.GetResponse] {
		return c.FollowPause(timed(t), nil, each, opts)
	}, nil, []stride[*pausev1.GetResponse]{
		{what: "the stop", make: stop, shows: stopped},
		{what: "the stop lifted", make: lift, shows: free},
		{what: "the stop again", make: stop, shows: stopped},
		{what: "the stop lifted again", make: lift, shows: free},
	})
}

// scriptedUpdates is an UpdateService whose every watch stream sends script and then stays open until the client leaves.
type scriptedUpdates struct {
	updatev1connect.UnimplementedUpdateServiceHandler
	script []*updatev1.WatchResponse
}

func (s scriptedUpdates) Mount(services *connect.Server) {
	updatev1connect.RegisterUpdateServiceHandler(services, s)
}

func (s scriptedUpdates) Watch(ctx context.Context, _ *updatev1.WatchRequest, stream updatev1connect.UpdateServiceWatchServerStream) error {
	for _, event := range s.script {
		if err := stream.Send(event); err != nil {
			return err
		}
	}
	<-ctx.Done()
	return nil
}

// TestUpdateNoticesKeepProgressApart verifies, against a server on another computer whose update stream sends a script, that progress
// of a running update reaches only the progress callback, that an offered version and a notice of another process repeated are handed
// once, that a notice of another process with no words is dropped, that a kind the package does not name reaches the program as sent,
// and that a follower with no progress callback hands the same notices and drops the progress.
func TestUpdateNoticesKeepProgressApart(t *testing.T) {
	isolated(t)
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	at := timestamppb.Now()
	far := remoteServing(t, "secret-password-31", listing{names: []string{profile.Default}}, scriptedUpdates{script: []*updatev1.WatchResponse{
		{Kind: "offered", Text: "icebath 9.1.0 is available.", Version: "9.1.0", At: at},
		{Kind: "started", Text: "Updating icebath to 9.1.0.", Version: "9.1.0", Update: "u1", At: at},
		{Kind: "step", Text: "Downloaded the release.", Update: "u1", At: at},
		{Kind: "status", Text: "Checking the download.", Update: "u1", At: at},
		{Kind: "heard", Text: "Another update stops this server soon.", Until: timestamppb.New(until)},
		{Kind: "heard"},
		{Kind: "heard", Text: "Another update stops this server soon.", Until: timestamppb.New(until)},
		{Kind: "offered", Text: "icebath 9.1.0 is available.", Version: "9.1.0", At: at},
		{Kind: "rebuilt", Text: "A kind of a later server.", At: at},
		{Kind: "done", Text: "Updated icebath to 9.1.0.", Version: "9.1.0", Update: "u1", At: at},
	}})
	ctx := timed(t)
	c, err := Remote(ctx, far.link(t), ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	notices, progress, told := newInbox[UpdateNotice](), newInbox[UpdateNotice](), newFollowed()
	f := c.FollowUpdates(ctx, nil, notices.put, progress.put, promptly(told))
	defer f.Stop()
	notices.fedBy(f.Follower)
	notices.await(t, "the end of the update", func(notice UpdateNotice) bool { return notice.Kind == UpdateDone })
	f.Stop()
	var kinds, steps []UpdateKind
	for _, notice := range notices.all() {
		kinds = append(kinds, notice.Kind)
		if notice.Progress() {
			t.Errorf("the notices hold progress: %+v", notice)
		}
	}
	for _, notice := range progress.all() {
		steps = append(steps, notice.Kind)
	}
	if want := []UpdateKind{UpdateOffered, UpdateStarted, UpdateHeard, "rebuilt", UpdateDone}; !slices.Equal(kinds, want) {
		t.Errorf("the notices are %v, want %v", kinds, want)
	}
	if want := []UpdateKind{UpdateStep, UpdateStatus}; !slices.Equal(steps, want) {
		t.Errorf("the progress is %v, want %v", steps, want)
	}
	if heard := slices.IndexFunc(notices.all(), func(notice UpdateNotice) bool { return notice.Kind == UpdateHeard }); heard >= 0 {
		if notice := notices.all()[heard]; !notice.Until.Equal(until) || !notice.At.IsZero() {
			t.Errorf("the notice of another process is %+v, want its deadline %s and no time", notice, until)
		}
	}
	if offer, ok := f.Offered(); !ok || offer.Version != "9.1.0" || offer.Text == "" || !offer.At.Equal(at.AsTime()) {
		t.Errorf("Offered() = %+v, %t, want the offer of 9.1.0 with its sentence and time", offer, ok)
	}
	again := newInbox[UpdateNotice]()
	g := c.FollowUpdates(ctx, nil, again.put, nil, promptly(newFollowed()))
	defer g.Stop()
	again.fedBy(g.Follower)
	again.await(t, "the end of the update on a second follower", func(notice UpdateNotice) bool { return notice.Kind == UpdateDone })
	g.Stop()
	if got := len(again.all()); got != 5 {
		t.Errorf("a follower with no progress callback handed %d notices, want the 5 the first one handed", got)
	}
}

// steppedUpdates is an UpdateService whose watch stream sends each event the test puts on steps, until the client leaves.
type steppedUpdates struct {
	updatev1connect.UnimplementedUpdateServiceHandler
	steps chan *updatev1.WatchResponse
}

func (s steppedUpdates) Mount(services *connect.Server) {
	updatev1connect.RegisterUpdateServiceHandler(services, s)
}

func (s steppedUpdates) Watch(ctx context.Context, _ *updatev1.WatchRequest, stream updatev1connect.UpdateServiceWatchServerStream) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case event := <-s.steps:
			if err := stream.Send(event); err != nil {
				return err
			}
		}
	}
}

// TestNoneIsStateNotANotice verifies, against a server on another computer whose update stream sends what the test puts on it, that a
// "none" message is kept as state and never handed to notices: the "none" a stream opens with leaves no offer, an offer that stands is
// handed once and reported by Offered, a "none" after it withdraws it (Offered reports none and Standing tells it), the same version
// offered again after the withdrawal stands again and is handed again, and a "none" also ends the notice of another process, so the same
// notice sent again later is handed again.
func TestNoneIsStateNotANotice(t *testing.T) {
	isolated(t)
	at := timestamppb.Now()
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	steps := make(chan *updatev1.WatchResponse)
	far := remoteServing(t, "secret-password-33", listing{names: []string{profile.Default}}, steppedUpdates{steps: steps})
	ctx := timed(t)
	c, err := Remote(ctx, far.link(t), ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	notices := newInbox[UpdateNotice]()
	f := c.FollowUpdates(ctx, nil, notices.put, nil, promptly(newFollowed()))
	defer f.Stop()
	notices.fedBy(f.Follower)
	send := func(event *updatev1.WatchResponse) {
		t.Helper()
		select {
		case steps <- event:
		case <-ctx.Done():
			t.Fatalf("the stream never took the %s event", event.GetKind())
		}
	}
	changes := func(standing <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-standing:
		case <-ctx.Done():
			t.Fatalf("Standing never told %s", what)
		}
	}
	offered := &updatev1.WatchResponse{Kind: "offered", Text: "icebath 9.1.0 is available.", Version: "9.1.0", At: at}
	isOffer := func(notice UpdateNotice) bool { return notice.Kind == UpdateOffered && notice.Version == "9.1.0" }
	heard := &updatev1.WatchResponse{Kind: "heard", Text: "Another update stops this server soon.", Until: timestamppb.New(until)}
	isHeard := func(notice UpdateNotice) bool { return notice.Kind == UpdateHeard }

	standing := f.Standing()
	send(&updatev1.WatchResponse{Kind: "none", Text: "Update check has not run yet.", At: at})
	if offer, ok := f.Offered(); ok {
		t.Errorf("Offered() = %+v after the opening none, want no offer", offer)
	}
	send(offered)
	changes(standing, "the offer")
	notices.await(t, "the offer of icebath 9.1.0", isOffer)
	if offer, ok := f.Offered(); !ok || offer.Version != "9.1.0" {
		t.Errorf("Offered() = %+v, %t, want the offer of 9.1.0", offer, ok)
	}

	standing = f.Standing()
	send(offered)
	send(&updatev1.WatchResponse{Kind: "none", Text: "Already on the latest version of stable.", At: at})
	changes(standing, "the offer withdrawn")
	if offer, ok := f.Offered(); ok {
		t.Errorf("Offered() = %+v after the offer was withdrawn, want no offer", offer)
	}
	if got := len(notices.all()); got != 1 {
		t.Errorf("the follower handed %d notices by the withdrawal, want only the first offer", got)
	}

	standing = f.Standing()
	send(offered)
	changes(standing, "the offer standing again")
	notices.await(t, "the offer of icebath 9.1.0 again", isOffer)
	if _, ok := f.Offered(); !ok {
		t.Error("Offered() reports no offer after the version was offered again")
	}

	send(heard)
	notices.await(t, "the notice of another process", isHeard)
	standing = f.Standing()
	send(&updatev1.WatchResponse{Kind: "none"})
	changes(standing, "the offer withdrawn with the notice of another process")
	send(heard)
	notices.await(t, "the notice of another process again", isHeard)
	send(&updatev1.WatchResponse{Kind: "done", Text: "Updated icebath to 9.1.0.", Version: "9.1.0", Update: "u1", At: at})
	notices.await(t, "the end of the update", func(notice UpdateNotice) bool { return notice.Kind == UpdateDone })
	f.Stop()

	var kinds []UpdateKind
	for _, notice := range notices.all() {
		kinds = append(kinds, notice.Kind)
	}
	if want := []UpdateKind{UpdateOffered, UpdateOffered, UpdateHeard, UpdateHeard, UpdateDone}; !slices.Equal(kinds, want) {
		t.Errorf("the notices are %v, want %v, and never a none", kinds, want)
	}
	if offer, ok := f.Offered(); ok {
		t.Errorf("Offered() = %+v at the end, want none since the last none withdrew it", offer)
	}
}
