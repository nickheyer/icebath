package icebath

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	customconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/custom/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	updateconfig "github.com/nickheyer/icebath/v2/internal/update/config"
	logsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/logs/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/logs/v1/logsv1connect"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	kanbanv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/kanban/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/kanban/v1/kanbanv1connect"
	roomsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/rooms/v1/roomsv1connect"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	serverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	updatev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/update/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/update/v1/updatev1connect"
	"github.com/nickheyer/icebath/v2/pkg/logx"
)

// The prompt a session the walk starts with the client's environment takes from that environment, and the one the server's own process
// holds by then, which the session must not take.
const (
	walkClientPrompt = "Answer the walk in its own words."
	walkServerPrompt = "Answer the walk in the server's words."
)

// walker is what a program that walks through the package's helpers holds while it walks: its server, its two windows, the session it
// follows, and the followers that run for the whole walk.
type walker struct {
	// ctx bounds the step of the walk that runs, each step its own
	ctx  context.Context
	dir  string
	tour *tour
	srv  *Server
	// provider is the name of the provider a program's journey added for the mock
	provider string
	// c is the program's window that answers approvals and questions. It declares a name the server takes in another spelling
	c *Client
	// dc is a second window of the program, whose network the walk drops with drops
	dc    *Client
	drops *dropping
	// story is the session whose reply the walk follows across a break, which it later saves to disk and loads back
	story string
	// listed holds what the follower of the session list handed over, and listing is that follower, which runs on dc for the whole walk
	listed  *inbox[*sessionsv1.WatchResponse]
	listing *Follower
	// settings holds what the follower of approvals.mode handed over, settled is closed once it ended and unsettled is what it ended
	// with, the follower running on c for the whole walk
	settings  *inbox[[]Change]
	settled   chan struct{}
	unsettled error
	// followers are the followers of every step, which have all ended once the program closed its windows
	followers []*Follower
}

// TestAProgramWalksThroughTheHelpers verifies the package's helpers together, against one real embedded server, in the order a program
// uses them: it starts a server that publishes its settings folder and follows the session list and a setting, finds first-run setup
// offered to the desktop app on this computer alone (firstRunOffered) and a client made with Local that reaches the server through the
// folder's control channel (localReached), signs a provider in with the sign-in driver against the mock provider, follows a session
// across a break in the middle of a reply and reads the transcript, answers the approval a risky tool asks for through the transcript
// after a settings change turned approvals to manual, follows a log, an update notice, a room and board events across breaks and resumes
// the board events from a cursor, saves a session export to disk and loads it back through an upload, starts a session with the client
// environment the server's rules keep, and ends with every follower gone, the server stopped and the settings folder served by nothing.
func TestAProgramWalksThroughTheHelpers(t *testing.T) {
	w := walking(t)
	// walkStep is one step of the walk. apart is set on a step no later step stands on, which the walk goes on after when it failed.
	type walkStep struct {
		name  string
		step  func(*walker, *testing.T)
		apart bool
	}
	steps := []walkStep{
		// First run is due only while nothing set the folder up, so it is looked at before any provider is added.
		{"FirstRunOffersSetup", func(w *walker, t *testing.T) { firstRunOffered(t, w.dir, w.srv) }, true},
		{"ALocalClientReachesTheFolderServer", func(w *walker, t *testing.T) { localReached(t, w.dir, w.srv) }, true},
		// A program's journey (journeySteps) runs its replies while approvals are as they are by default, before the walk turns them to
		// manual.
		{"AProviderIsAddedAndAModelChosen", (*walker).added, false},
		{"AGreetingIsAnswered", journeyStep(greeted), true},
		{"FormattingArrivesWhole", journeyStep(formatted), true},
		{"ReasoningIsStreamedApart", journeyStep(reasoned), true},
		{"ALongReplyStreamsInParts", journeyStep(storied), true},
		{"AToolCallRuns", journeyStep(ranListing), true},
		{"AProviderIsSignedIn", (*walker).signedIn, false},
		{"ASessionIsFollowedAcrossABreakInItsReply", (*walker).storyFollowed, false},
		{"ASettingChangeIsFollowed", (*walker).settingFollowed, false},
		{"ARiskyToolCallIsApprovedFromTheTranscript", (*walker).approved, true},
		{"ARiskyToolCallWaitsForApproval", journeyStep(approvedOnce), true},
		{"SetupFinishes", journeyStep(setupFinished), true},
	}
	for _, chat := range chatSteps {
		steps = append(steps, walkStep{chat.name, journeyStep(chat.step), true})
	}
	steps = append(steps, []walkStep{
		{"ALogIsFollowedAcrossABreak", (*walker).logFollowed, true},
		{"AnUpdateNoticeArrivesOnce", (*walker).updateFollowed, true},
		{"ARoomIsFollowedAcrossABreak", (*walker).roomFollowed, true},
		{"BoardEventsResumeFromTheirCursor", (*walker).boardFollowed, true},
		{"ASessionExportIsSavedAndLoadedBack", (*walker).exported, true},
		{"ASessionStartsWithTheClientsEnvironment", (*walker).environed, true},
		{"NothingIsLeftRunning", (*walker).ended, false},
	}...)
	for _, each := range steps {
		// Each step is bounded on its own, and a step that later steps stand on stops the walk when it failed.
		if !t.Run(each.name, func(t *testing.T) {
			w.ctx = timed(t)
			each.step(w, t)
		}) && !each.apart {
			return
		}
	}
}

// added adds the mock as a provider at its address, the way someone adds a model server they run, and checks it as a program's journey
// does (providerAdded). Its model is the one new sessions start on until the walk signs a provider in.
func (w *walker) added(t *testing.T) {
	w.provider = w.tour.connect(t, w.ctx, w.c)
	providerAdded(t, w.journeyed())
}

// journeyed returns the walk's server, window and mock provider as a program's journey holds them, bounded as the walk's step is.
func (w *walker) journeyed() *journey {
	return &journey{ctx: w.ctx, tour: w.tour, srv: w.srv, c: w.c, provider: w.provider}
}

// journeyStep runs step, a step of a program's journey (journeySteps, chatSteps), on the walk's server and its window that answers
// approvals.
func journeyStep(step func(*testing.T, *journey)) func(*walker, *testing.T) {
	return func(w *walker, t *testing.T) { step(t, w.journeyed()) }
}

// walking starts the walk of the test t: an embedded server that publishes the settings folder, the program's two windows, and the
// followers of the session list and of approvals.mode, each of which hands what stands as it starts. What it starts lives until t ends,
// and the two followers until the walk's last step closes their windows.
func walking(t *testing.T) *walker {
	t.Helper()
	w := &walker{dir: isolated(t), ctx: timed(t), tour: newTour(t)}
	w.srv = serving(t, ServerOptions{Dir: w.dir})
	if seen := Observe(w.ctx, w.dir); seen.State != StateHosted || seen.Server.PID != os.Getpid() {
		t.Fatalf("the settings folder is %s by %d, want hosted by this program", seen.State, seen.Server.PID)
	}
	c, err := w.srv.Client(w.ctx, ClientOptions{Label: Label{Name: "Walk App", Version: "9.9"}, Answers: true,
		Handles: []string{RequestApproval, RequestClarify}, Features: []string{FeatureOpen}})
	if err != nil {
		t.Fatalf("Server.Client failed: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	w.c = c
	hello, err := c.Hello(w.ctx, Cursors{})
	if err != nil {
		t.Fatalf("Hello failed: %v", err)
	}
	if want := []string{RequestApproval, RequestClarify}; !slices.Equal(hello.Requests, want) ||
		!slices.Equal(hello.Answer.GetDeclared().GetNegotiatedRequests(), want) {
		t.Errorf("the window negotiated %v (%v), want %v", hello.Requests, hello.Answer.GetDeclared().GetNegotiatedRequests(), want)
	}
	w.dc, w.drops = droppingClient(t, w.srv, ClientOptions{Label: Label{Name: "walk-follower"}})

	w.listed = newInbox[*sessionsv1.WatchResponse]()
	w.listing = w.dc.FollowSessions(t.Context(), w.listed.put, promptly(newFollowed()))
	w.listed.fedBy(w.listing)
	opening := w.listed.await(t, "the message that opens the session list", (*sessionsv1.WatchResponse).GetOpened)
	if len(opening.GetIds()) > 0 {
		t.Errorf("the message that opens the session list names %v, want no ID", opening.GetIds())
	}

	w.settings, w.settled = newInbox[[]Change](), make(chan struct{})
	go func() {
		defer close(w.settled)
		w.unsettled = c.FollowSettings(t.Context(), "", []string{approvalsconfig.Mode}, w.settings.put)
	}()
	// The program's window closing ends the follower, which the walk's last step does, or else the test's end.
	t.Cleanup(func() {
		c.Close()
		select {
		case <-w.settled:
		case <-time.After(bound):
			t.Errorf("the settings follower outlived its window by %s", bound)
		}
	})
	held := w.settings.await(t, "the value of approvals.mode as the follow starts", func([]Change) bool { return true })
	if len(held) != 1 || held[0].Key != approvalsconfig.Mode || held[0].JSON == `"`+approvalsconfig.Manual+`"` {
		t.Errorf("the settings follow started with %+v, want the value of %s before anyone changed it", held, approvalsconfig.Mode)
	}
	return w
}

// signedIn signs the mock provider in with the sign-in driver, which asks the program for the provider's key, and keeps tour-large as
// the model new sessions start on.
func (w *walker) signedIn(t *testing.T) {
	devOff(t, w.ctx, w.c)
	var asked []SignInQuestion
	signed, err := w.c.SignIn(w.ctx, SignInOptions{Spec: customconfig.Name, Method: credentials.APIKey,
		Settings: map[string]string{providerconfig.BaseURL: w.tour.base()},
		Ask: func(_ context.Context, question SignInQuestion) (string, error) {
			asked = append(asked, question)
			return "sk-walk-key", nil
		}})
	if err != nil {
		t.Fatalf("SignIn() = %v, want the key's account saved", err)
	}
	if signed.Account == nil || signed.Provider.GetSpec() != customconfig.Name || signed.Provider.GetName() == "" {
		t.Fatalf("SignIn() = %+v, want an account of a %s provider", signed, customconfig.Name)
	}
	if !slices.Equal(asked, []SignInQuestion{{Text: "API key", Secret: true}}) {
		t.Errorf("the sign-in asked %+v, want the secret key question alone", asked)
	}
	w.tour.choose(t, w.ctx, w.c, signed.Provider.GetName())
}

// storyFollowed follows a session on the window whose network drops, while the model writes a long reply that the connection drops in
// the middle of. The follower resumes from its cursor, and its transcript ends with the whole reply once, as the session keeps it. The
// session list told the program of the new session, and opened again after the break.
func (w *walker) storyFollowed(t *testing.T) {
	w.story, _ = opened(t, w.ctx, w.c, "walk-story")
	w.listed.await(t, "the new session in the list", func(changed *sessionsv1.WatchResponse) bool {
		return slices.Contains(changed.GetIds(), w.story)
	})
	hold := w.tour.hold(t, sayStory, "## Part 6")
	events, told := newInbox[SessionEvent](), newFollowed()
	f := w.dc.FollowSession(w.ctx, w.story, SessionOptions{Events: events.put, Follow: promptly(told)})
	w.followers = append(w.followers, f.Follower)
	events.fedBy(f.Follower)
	events.await(t, "the end of the session's snapshot", func(e SessionEvent) bool { return e.Applied.Settled })
	// The window that showed the session first holds it, and only that window sends to it: the follower's.
	say(t, w.ctx, w.dc, w.story, sayStory)
	hold.await(t)
	events.await(t, "a piece of the reply", func(e SessionEvent) bool { return e.Event.GetDelta().GetText() != "" })
	w.drops.cut()
	told.await(t, FollowBroke, 1)
	if cursor := events.await(t, "the cursor of the stream opened again", func(e SessionEvent) bool {
		return e.Event.GetCursor() != nil
	}); !cursor.Event.GetCursor().GetResumed() {
		t.Error("the stream opened again after the break did not resume from the follower's cursor")
	}
	hold.letGo()
	events.await(t, "the end of the reply", func(e SessionEvent) bool { return isBusy(e.Event) && !e.Event.GetBusy() })
	transcript := f.Transcript()
	if transcript.Busy() {
		t.Error("the transcript holds the session as working after its reply ended")
	}
	if text, reasoning := transcript.Draft(); text != "" || reasoning != "" {
		t.Errorf("the transcript kept the draft %q after the reply", text)
	}
	var said []string
	for _, entry := range transcript.Entries() {
		if role := entry.Message.GetRole(); role == sessionsv1.Role_ROLE_USER || role == sessionsv1.Role_ROLE_ASSISTANT {
			said = append(said, role.String()+" "+entry.Message.GetText())
		}
	}
	if want := talkOf(t, w.ctx, w.c, w.story); !slices.Equal(said, want) || len(want) != 2 ||
		want[1] != sessionsv1.Role_ROLE_ASSISTANT.String()+" "+exchanged(t, sayStory).reply {
		t.Errorf("the transcript across the break holds %d messages, want the question and the whole story once, as the session "+
			"keeps them (%d)", len(said), len(want))
	}
	if epoch, sequence, ok := f.Cursor(); !ok || epoch == "" || sequence == 0 {
		t.Error("the follower holds no cursor of the session for the hello after a reconnect")
	}
	f.Stop()
	w.listed.await(t, "the session list opening again after the break", (*sessionsv1.WatchResponse).GetOpened)
}

// settingFollowed turns approvals to manual with one save, which the follower of the setting hands over, as the server keeps it.
func (w *walker) settingFollowed(t *testing.T) {
	saved, err := w.c.SaveSettings(w.ctx, SettingsSave{Values: []SettingValue{{Key: approvalsconfig.Mode, Value: approvalsconfig.Manual}}})
	if err != nil {
		t.Fatalf("SaveSettings(%s) failed: %v", approvalsconfig.Mode, err)
	}
	if saved.Of(approvalsconfig.Mode) == nil {
		t.Errorf("the save read back %v, want %s", saved.Settings, approvalsconfig.Mode)
	}
	w.settings.await(t, "approvals.mode turned to manual", func(changes []Change) bool {
		return slices.ContainsFunc(changes, func(change Change) bool {
			return change.Key == approvalsconfig.Mode && change.Found && change.JSON == `"`+approvalsconfig.Manual+`"`
		})
	})
}

// approved has the model run a risky command in a session the program's window follows. The window is listed among the session's
// viewers under the name the server took for it, the approval reaches its transcript, the window approves it once, and the command ran
// and the model's reply followed.
func (w *walker) approved(t *testing.T) {
	risky := exchanged(t, sayDelete)
	session, folder := opened(t, w.ctx, w.c, "walk-risky")
	build := filepath.Join(folder, "build")
	if err := os.Mkdir(build, 0o700); err != nil {
		t.Fatal(err)
	}
	events := newInbox[SessionEvent]()
	f := w.c.FollowSession(w.ctx, session, SessionOptions{Events: events.put})
	w.followers = append(w.followers, f.Follower)
	events.fedBy(f.Follower)
	events.await(t, "the end of the session's snapshot", func(e SessionEvent) bool { return e.Applied.Settled })
	viewers, err := serverv1connect.NewServerServiceClient(w.c.Conn()).Viewers(w.ctx, &serverv1.ViewersRequest{SessionId: session})
	if err != nil {
		t.Fatalf("ServerService.Viewers failed: %v", err)
	}
	if !slices.ContainsFunc(viewers.GetViewers(), func(viewer *serverv1.Viewer) bool { return viewer.GetName() == "walk-app" }) {
		t.Errorf("the session's viewers are %v, want the window declared as Walk App under the name walk-app", viewers.GetViewers())
	}
	say(t, w.ctx, w.c, session, sayDelete)
	events.await(t, "the approval of the risky command", func(e SessionEvent) bool { return len(e.Event.GetApprovals().GetPending()) > 0 })
	pending := f.Transcript().Approvals()
	if len(pending) != 1 || !strings.Contains(pending[0].GetCommand(), risky.command) {
		t.Fatalf("the transcript holds the approvals %v, want the one for %q", pending, risky.command)
	}
	answer, err := agentv1connect.NewAgentServiceClient(w.c.Conn()).Approve(w.ctx, &agentv1.ApproveRequest{SessionId: session,
		Id: pending[0].GetId(), Scope: agentv1.ApprovalScope_APPROVAL_SCOPE_ONCE})
	if err != nil || answer.GetCount() != 1 {
		t.Fatalf("AgentService.Approve resolved %d prompts (%v), want 1", answer.GetCount(), err)
	}
	events.await(t, "the end of the approved turn", func(e SessionEvent) bool { return isBusy(e.Event) && !e.Event.GetBusy() })
	transcript := f.Transcript()
	if left := transcript.Approvals(); len(left) > 0 {
		t.Errorf("the transcript still holds the approvals %v after the window approved", left)
	}
	reply := ""
	for _, entry := range transcript.Entries() {
		if entry.Message.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && len(entry.Message.GetToolCalls()) == 0 {
			reply = entry.Message.GetText()
		}
	}
	if reply != risky.after {
		t.Errorf("the transcript's last reply is %q, want %q after the approved command", reply, risky.after)
	}
	if _, err := os.Stat(build); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the approved command left the folder it removes: %v", err)
	}
	f.Stop()
}

// logFollowed follows a log of the server's logs folder from a read of what it holds, through records written while the connection
// under it dropped, and hands every record once and in order.
func (w *walker) logFollowed(t *testing.T) {
	files, err := logsv1connect.NewLogsServiceClient(w.c.Conn()).Files(w.ctx, &logsv1.FilesRequest{})
	if err != nil {
		t.Fatalf("LogsService.Files failed: %v", err)
	}
	at := slices.IndexFunc(files.GetFiles(), func(file *logsv1.File) bool { return file.GetName() == "icebath" })
	if at < 0 || len(files.GetFiles()[at].GetPaths()) == 0 {
		t.Fatalf("LogsService.Files lists %v, want the icebath log with its files", files.GetFiles())
	}
	out := logx.NewFile(filepath.Join(filepath.Dir(files.GetFiles()[at].GetPaths()[0]), "walk.log"), 1<<20, 1)
	t.Cleanup(func() { out.Close() })
	write := func(from, to int) {
		t.Helper()
		for n := from; n < to; n++ {
			if _, err := out.Write([]byte(logLine(n))); err != nil {
				t.Fatal(err)
			}
		}
	}
	reaches := func(n int) func(LogChange) bool {
		return func(change LogChange) bool { return slices.Contains(logNumbers(t, change.Records), n) }
	}
	write(0, 5)
	changes, told := newInbox[LogChange](), newFollowed()
	f := w.dc.FollowLog(w.ctx, &logsv1.ReadRequest{File: "walk"}, changes.put, LogOptions{FollowOptions: promptly(told)})
	w.followers = append(w.followers, f.Follower)
	changes.fedBy(f.Follower)
	if first := changes.await(t, "the read of the log", func(change LogChange) bool { return change.Over }); !slices.Equal(
		logNumbers(t, first.Records), logRun(0, 4)) {
		t.Fatalf("the read handed records %v, want records 0 to 4", logNumbers(t, first.Records))
	}
	write(5, 10)
	changes.await(t, "record 9", reaches(9))
	w.drops.cut()
	write(10, 15)
	told.await(t, FollowBroke, 1)
	changes.await(t, "record 14", reaches(14))
	var handed []int
	for _, change := range changes.all() {
		if change.Over {
			handed = nil
		}
		handed = append(handed, logNumbers(t, change.Records)...)
	}
	if !slices.Equal(handed, logRun(0, 14)) {
		t.Errorf("the follower handed records %v, want every record from 0 to 14 once and in order", handed)
	}
	f.Stop()
}

// updateFollowed has the server check a release repository on this computer, which offers a newer icebath. The offer reaches the
// follower once: the stream that opens again after a break sends the standing offer again, which the follower drops, and a second,
// newer release arrives after it.
func (w *walker) updateFollowed(t *testing.T) {
	repository := &releaseRepo{tag: "v99.0.0"}
	web := httptest.NewServer(repository)
	t.Cleanup(web.Close)
	settingWritten(t, w.c, updateconfig.Repository, web.URL+"/acme/icebath")
	notices, told := newInbox[UpdateNotice](), newFollowed()
	u := w.dc.FollowUpdates(w.ctx, nil, notices.put, nil, promptly(told))
	w.followers = append(w.followers, u.Follower)
	notices.fedBy(u.Follower)
	updates := updatev1connect.NewUpdateServiceClient(w.c.Conn())
	check := func(version string) {
		t.Helper()
		answer, err := updates.Check(w.ctx, &updatev1.CheckRequest{})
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
	w.drops.cut()
	told.await(t, FollowBroke, 1)
	told.await(t, FollowResumed, 1)
	repository.offer("v99.1.0")
	check("99.1.0")
	u.Stop()
	var handed []string
	for _, notice := range notices.all() {
		handed = append(handed, string(notice.Kind)+" "+notice.Version)
	}
	if want := []string{"offered 99.0.0", "offered 99.1.0"}; !slices.Equal(handed, want) {
		t.Errorf("the follower handed %v, want each offered version once: %v", handed, want)
	}
	if offer, ok := u.Offered(); !ok || offer.Version != "99.1.0" {
		t.Errorf("Offered() = %+v, %t, want the offer of 99.1.0", offer, ok)
	}
}

// roomFollowed makes a room of the program's two profiles and follows it on the window whose network drops: the snapshot of the room, a
// rename, and a rename made while the stream was down, which the stream that opens again brings from the follower's cursor, each event
// once.
func (w *walker) roomFollowed(t *testing.T) {
	if _, err := profilev1connect.NewProfileServiceClient(w.c.Conn()).Create(w.ctx, &profilev1.CreateRequest{Name: "walk-helper",
		NoSkills: true}); err != nil {
		t.Fatalf("ProfileService.Create(walk-helper) failed: %v", err)
	}
	rooms := roomsv1connect.NewRoomsServiceClient(w.c.Conn())
	if _, err := rooms.Create(w.ctx, &roomsv1.CreateRequest{Id: "walk", Name: "Walk", Members: []*roomsv1.Member{
		{Profile: profile.Default}, {Profile: "walk-helper"}}}); err != nil {
		t.Fatalf("RoomsService.Create(walk) failed: %v", err)
	}
	rename := func(name string) {
		t.Helper()
		if _, err := rooms.Rename(w.ctx, &roomsv1.RenameRequest{Room: "walk", Name: name}); err != nil {
			t.Fatalf("RoomsService.Rename(walk, %s) failed: %v", name, err)
		}
	}
	changes, told := newInbox[RoomChange](), newFollowed()
	opts, release := pausing(told)
	f := w.dc.FollowRoom(w.ctx, &roomsv1.FollowRequest{Room: "walk"}, changes.put, opts)
	w.followers = append(w.followers, f.Follower)
	changes.fedBy(f.Follower)
	if first := changes.await(t, "the snapshot of the room", func(change RoomChange) bool { return change.Over }); f.Room() != "walk" ||
		first.State.GetRoom().GetName() != "Walk" {
		t.Fatalf("the snapshot holds room %q named %q, want walk named Walk", f.Room(), first.State.GetRoom().GetName())
	}
	rename("Walked")
	changes.await(t, "the rename to Walked", func(RoomChange) bool { return f.State().GetRoom().GetName() == "Walked" })
	cursor := f.Cursor()
	w.drops.cut()
	told.await(t, FollowBroke, 1)
	rename("Walked again")
	release()
	told.await(t, FollowResumed, 1)
	missed := changes.await(t, "the rename made while the stream was down", func(change RoomChange) bool { return change.Cursor > cursor })
	if missed.Over || len(missed.Events) == 0 || missed.Events[0].GetSeq() != cursor+1 ||
		missed.State.GetRoom().GetName() != "Walked again" {
		t.Errorf("the stream that opened again handed %+v, want the state named Walked again and the events from %d on", missed, cursor+1)
	}
	handedOnce(t, changes.all())
	f.Stop()
}

// boardFollowed follows the events of a kanban task across a break, then stops and follows them again from the cursor and the history
// the first follower kept, as a program that started again does: the comment written while nothing followed arrives, and no comment
// arrives twice or goes missing.
func (w *walker) boardFollowed(t *testing.T) {
	kanban := kanbanv1connect.NewKanbanServiceClient(w.c.Conn())
	saved, err := kanban.Save(w.ctx, &kanbanv1.SaveRequest{Title: proto.String("Walk the helpers")})
	if err != nil {
		t.Fatalf("KanbanService.Save failed: %v", err)
	}
	task := saved.GetTask().GetId()
	comment := func(text string) {
		t.Helper()
		if _, err := kanban.Comment(w.ctx, &kanbanv1.CommentRequest{Id: task, Text: text}); err != nil {
			t.Fatalf("KanbanService.Comment failed: %v", err)
		}
	}
	commented := func(event *kanbanv1.Event) bool { return event.GetKind() == kanbanconfig.EventCommented }
	counted := func(events []*kanbanv1.Event) int {
		n := 0
		for i, event := range events {
			if i > 0 && event.GetId() <= events[i-1].GetId() {
				t.Errorf("the event %d came after the event %d", event.GetId(), events[i-1].GetId())
			}
			if commented(event) {
				n++
			}
		}
		return n
	}
	events, gaps, told := newInbox[*kanbanv1.Event](), newInbox[bool](), newFollowed()
	f := w.dc.FollowBoardEvents(w.ctx, &kanbanv1.WatchEventsRequest{Task: task}, events.put, func() { gaps.put(true) }, promptly(told))
	w.followers = append(w.followers, f.Follower)
	events.fedBy(f.Follower)
	told.await(t, FollowOpened, 1)
	comment("First comment.")
	events.await(t, "the first comment", commented)
	w.drops.cut()
	comment("Written while the stream opens again.")
	told.await(t, FollowBroke, 1)
	events.await(t, "the comment written across the break", commented)
	f.Stop()
	cursor, history := f.Cursor(), f.History()
	if history == "" {
		t.Fatal("the follower holds no board history to resume from")
	}
	comment("Written while nothing follows.")
	later, missed := newInbox[*kanbanv1.Event](), newInbox[bool]()
	g := w.dc.FollowBoardEvents(w.ctx, &kanbanv1.WatchEventsRequest{Task: task, After: cursor, History: history, Resume: true},
		later.put, func() { missed.put(true) }, promptly(newFollowed()))
	w.followers = append(w.followers, g.Follower)
	later.fedBy(g.Follower)
	if first := later.await(t, "the comment written while nothing followed", commented); first.GetId() <= cursor {
		t.Errorf("the resumed follower handed the event %d, at or before its cursor %d", first.GetId(), cursor)
	}
	g.Stop()
	if n := counted(events.all()); n != 2 {
		t.Errorf("the first follower handed %d comments, want the 2 written while it followed, each once", n)
	}
	if n := counted(later.all()); n != 1 {
		t.Errorf("the resumed follower handed %d comments, want the one written after its cursor", n)
	}
	if n := len(gaps.all()) + len(missed.all()); n != 0 {
		t.Errorf("the followers reported %d gaps across a break and a resume, want none", n)
	}
}

// exported saves the session the walk followed to this computer's disk, deletes it on the server, sends the saved export back as an
// upload and restores the session from it, with the messages it had. The upload is used up, and the session list told the program of
// the deletion and of the restore.
func (w *walker) exported(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "exports")
	files, err := w.c.SaveSessions(w.ctx, &sessionsv1.SaveRequest{Format: "jsonl", Session: w.story}, SaveOptions{Path: folder})
	if err != nil || len(files) != 1 || digestOf(t, files[0].Path) != files[0].SHA256 {
		t.Fatalf("SaveSessions() = (%+v, %v), want the session's export saved with its digest", files, err)
	}
	if names := entries(t, folder); !slices.Equal(names, []string{filepath.Base(files[0].Path)}) {
		t.Errorf("the export folder holds %q, want the export alone", names)
	}
	before := talkOf(t, w.ctx, w.c, w.story)
	service := sessionsv1connect.NewSessionServiceClient(w.c.Conn())
	if _, err := service.Delete(w.ctx, &sessionsv1.DeleteRequest{Id: w.story}); err != nil {
		t.Fatalf("SessionService.Delete failed: %v", err)
	}
	if _, err := service.Get(w.ctx, &sessionsv1.GetRequest{Id: w.story}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("SessionService.Get of the deleted session = %v, want NotFound", err)
	}
	w.listed.await(t, "the deletion in the session list", func(changed *sessionsv1.WatchResponse) bool {
		return slices.Contains(changed.GetIds(), w.story)
	})
	export, err := os.Open(files[0].Path)
	if err != nil {
		t.Fatal(err)
	}
	defer export.Close()
	var sent []Transfer
	uploaded, err := w.c.UploadSessions(w.ctx, export, func(transfer Transfer) { sent = append(sent, transfer) })
	if err != nil {
		t.Fatalf("UploadSessions() failed: %v", err)
	}
	if uploaded.ID == "" || uploaded.Size != files[0].Size || uploaded.SHA256 != files[0].SHA256 {
		t.Errorf("UploadSessions() = %+v, want the export stored with its size and digest", uploaded)
	}
	if len(sent) == 0 || !sent[len(sent)-1].Done || sent[len(sent)-1].Bytes != files[0].Size {
		t.Errorf("the upload's progress = %+v, want the bytes and then the end", sent)
	}
	var said []string
	last, err := w.c.RestoreSessions(w.ctx, &sessionsv1.RestoreRequest{Upload: uploaded.ID}, func(step *sessionsv1.RestoreResponse) {
		if step.GetLine() != "" {
			said = append(said, step.GetLine())
		}
	})
	if err != nil || !last.GetDone() || last.GetFailed() || !slices.Contains(said, "Restored 1 session into "+profile.Default+".") {
		t.Fatalf("RestoreSessions() of the upload ended with %v (%v), saying %q, want the session restored", last, err, said)
	}
	if after := talkOf(t, w.ctx, w.c, w.story); !slices.Equal(after, before) {
		t.Errorf("the restored session holds %q, want %q", after, before)
	}
	w.listed.await(t, "the restore in the session list", func(changed *sessionsv1.WatchResponse) bool {
		return slices.Contains(changed.GetIds(), w.story)
	})
	_, err = w.c.RestoreSessions(w.ctx, &sessionsv1.RestoreRequest{Upload: uploaded.ID}, nil)
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("a second restore of the used upload = %v, want NotFound", err)
	}
	if names := entries(t, filepath.Join(w.dir, sessions.UploadsFolder)); len(names) > 0 {
		t.Errorf("the server keeps %q of uploads a restore used", names)
	}
}

// environed starts a session with the environment the server's rules keep of this process, then changes the variable in the server's
// own process, which is this one. The session's turn takes the prompt from the client's environment it was made with, never from the
// server's.
func (w *walker) environed(t *testing.T) {
	const variable = "ICEBATH_EPHEMERAL_SYSTEM_PROMPT"
	t.Setenv(variable, walkClientPrompt)
	env, err := w.c.Environment(w.ctx, "")
	if err != nil {
		t.Fatalf("Environment() failed: %v", err)
	}
	if env.Env[variable] != walkClientPrompt || !env.Local || env.Over {
		t.Fatalf("Environment() = %+v, want the prompt kept for a client on the server's computer", env)
	}
	request := &sessionsv1.CreateRequest{Directory: t.TempDir()}
	env.Create(request)
	made, err := sessionsv1connect.NewSessionServiceClient(w.c.Conn()).Create(w.ctx, request)
	if err != nil {
		t.Fatalf("SessionService.Create with the client's environment failed: %v", err)
	}
	session := made.GetSession().GetId()
	t.Setenv(variable, walkServerPrompt)
	watching := watch(t, w.ctx, w.c, session)
	say(t, w.ctx, w.c, session, sayHello)
	if got, want := replied(t, watching.turn(t, "the greeting of a session with the client's environment", nil)).GetText(),
		exchanged(t, sayHello).reply; got != want {
		t.Errorf("the greeting was answered with %q, want %q", got, want)
	}
	watching.close()
	if from, to := w.tour.sent(walkClientPrompt), w.tour.sent(walkServerPrompt); from == 0 || to > 0 {
		t.Errorf("the model was sent the client's prompt %d times and the server's %d times, want the client's alone", from, to)
	}
}

// ended closes the program's windows and stops its server: the followers still running end with the windows that ran them, every
// follower of the walk is gone, the server stopped without an error, and nothing serves the settings folder any more.
func (w *walker) ended(t *testing.T) {
	// The step has a bound of its own, which the steps before it did not use up.
	ctx := timed(t)
	w.followers = append(w.followers, w.listing)
	if err := w.dc.Close(); err != nil {
		t.Errorf("closing the window whose network dropped failed: %v", err)
	}
	select {
	case <-w.listing.Done():
		if err := w.listing.Err(); !errors.Is(err, ErrClosed) {
			t.Errorf("the session list follower ended with %v, want ErrClosed with its window", err)
		}
	case <-ctx.Done():
		t.Fatal("the session list follower outlived its window")
	}
	if err := w.c.Close(); err != nil {
		t.Errorf("closing the program's window failed: %v", err)
	}
	select {
	case <-w.settled:
		if !errors.Is(w.unsettled, ErrClosed) {
			t.Errorf("the settings follower ended with %v, want ErrClosed with its window", w.unsettled)
		}
	case <-ctx.Done():
		t.Fatal("the settings follower outlived its window")
	}
	if err := w.srv.Stop(); err != nil {
		t.Errorf("the server stopped with %v", err)
	}
	// A step that failed may have left its follower running, which ends with its window.
	for i, f := range w.followers {
		select {
		case <-f.Done():
		case <-ctx.Done():
			t.Errorf("follower %d of the walk still runs after its windows closed", i)
		}
	}
	if seen := Observe(ctx, w.dir); seen.State != StateAbsent {
		t.Errorf("after the server stopped the settings folder is %s, want served by nothing", seen.State)
	}
}

// talkOf returns the user's and the model's messages of session as SessionService.Get gives them through c, each as its role and text,
// oldest first.
func talkOf(t *testing.T, ctx context.Context, c *Client, session string) []string {
	t.Helper()
	got, err := sessionsv1connect.NewSessionServiceClient(c.Conn()).Get(ctx, &sessionsv1.GetRequest{Id: session})
	if err != nil {
		t.Fatalf("SessionService.Get(%s) failed: %v", session, err)
	}
	var said []string
	for _, message := range got.GetMessages() {
		if role := message.GetRole(); role == sessionsv1.Role_ROLE_USER || role == sessionsv1.Role_ROLE_ASSISTANT {
			said = append(said, role.String()+" "+message.GetText())
		}
	}
	return said
}
