package icebath

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog"

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	extensionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1/extensionsv1connect"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	serverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	setupv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/setup/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/setup/v1/setupv1connect"
	slashv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/slash/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/slash/v1/slashv1connect"
)

// firstRunOffered verifies that first-run setup is due in the fresh settings folder dir that srv publishes, and that the server counts
// only a client that declares the desktop app over a connection made through the folder's control channel as the desktop app on this
// computer. A client inside this process never gets that standing, and a local client that does not declare it does not get it either.
func firstRunOffered(t *testing.T, dir string, srv *Server) {
	ctx := timed(t)
	inside, err := srv.Client(ctx, ClientOptions{DesktopLocal: true, Label: Label{Name: "tour-inside", Kind: KindDesktop}})
	if err != nil {
		t.Fatal(err)
	}
	defer inside.Close()
	joined := step(t, "Local for the desktop client")
	desktop, err := Local(ctx, dir, ClientOptions{DesktopLocal: true, Label: Label{Name: "tour-desktop", Kind: KindDesktop}})
	joined()
	if err != nil {
		t.Fatal(err)
	}
	defer desktop.Close()
	joined = step(t, "Local for the client that declares nothing")
	undeclared, err := Local(ctx, dir, ClientOptions{Label: Label{Name: "tour-plain", Kind: KindTUI}})
	joined()
	if err != nil {
		t.Fatal(err)
	}
	defer undeclared.Close()
	stateOf := func(c *Client) *setupv1.StateResponse {
		t.Helper()
		state, err := setupv1connect.NewSetupServiceClient(c.Conn()).State(ctx, &setupv1.StateRequest{})
		if err != nil {
			t.Fatalf("SetupService.State failed: %v", err)
		}
		return state
	}
	if state := stateOf(desktop); !state.GetDue() || !state.GetDesktopLocal() || !state.GetHere() || state.GetReady() {
		t.Errorf("the desktop app on this computer sees first run as %v, want it due, offered to the desktop app on this computer and "+
			"not ready", state)
	}
	for name, c := range map[string]*Client{"a client inside this process": inside, "a local client without the declaration": undeclared} {
		if state := stateOf(c); !state.GetDue() || state.GetDesktopLocal() || !state.GetHere() {
			t.Errorf("%s sees first run as %v, want it due on this computer without the desktop app's standing", name, state)
		}
	}
}

// providerAdded verifies, on the journey j, that a model server someone runs is added as a provider at its address, that the server
// asks it for its models, and that the provider's default model and the model new sessions start on both read back as tour-large.
func providerAdded(t *testing.T, j *journey) {
	if j.tour.listed.Load() == 0 {
		t.Error("the server never asked the model server for its models")
	}
	listed, err := providerv1connect.NewProviderServiceClient(j.c.Conn()).List(j.ctx, &providerv1.ListRequest{})
	if err != nil {
		t.Fatalf("ProviderService.List failed: %v", err)
	}
	at := slices.IndexFunc(listed.GetProviders(), func(row *providerv1.Provider) bool { return row.GetName() == j.provider })
	if at < 0 {
		t.Fatalf("ProviderService.List does not list the provider %s", j.provider)
	}
	row := listed.GetProviders()[at]
	if strings.TrimSuffix(row.GetBaseUrl(), "/") != j.tour.base() || row.GetDefaultModel() != tourModels[0] || !row.GetReady() {
		t.Errorf("the provider is listed at %s with the default model %s (ready %t), want %s with %s, ready", row.GetBaseUrl(),
			row.GetDefaultModel(), row.GetReady(), j.tour.base(), tourModels[0])
	}
	settings := configv1connect.NewConfigServiceClient(j.c.Conn())
	for key, want := range map[string]string{row.GetSection() + "." + providerconfig.DefaultModel: tourModels[0],
		agentconfig.Model: tourModels[0], agentconfig.Provider: j.provider} {
		value, err := settings.Value(j.ctx, &configv1.ValueRequest{Key: key})
		got := ""
		if err == nil && value.GetFound() {
			err = json.Unmarshal([]byte(value.GetJson()), &got)
		}
		if err != nil || !value.GetFound() || got != want {
			t.Errorf("ConfigService.Value(%s) = %q (found %t, %v), want %q", key, got, value.GetFound(), err, want)
		}
	}
}

// greeted verifies, on the journey j, that a session opened with a request id is opened once for that id, that a greeting sent to it is
// answered by the model, and that the reply reaches the session's watch stream before its run ends.
func greeted(t *testing.T, j *journey) {
	session, folder := opened(t, j.ctx, j.c, "tour-greeting")
	again, err := sessionsv1connect.NewSessionServiceClient(j.c.Conn()).Create(j.ctx, &sessionsv1.CreateRequest{Directory: folder,
		RequestId: "tour-greeting"})
	if err != nil || again.GetSession().GetId() != session {
		t.Errorf("a second open with the same request id opened %q (%v), want the session %s", again.GetSession().GetId(), err, session)
	}
	w := watch(t, j.ctx, j.c, session)
	say(t, j.ctx, j.c, session, sayHello)
	if got, want := replied(t, w.turn(t, "the greeting", nil)).GetText(), exchanged(t, sayHello).reply; got != want {
		t.Errorf("the greeting was answered with %q, want %q", got, want)
	}
}

// formatted verifies, on the journey j, that a reply full of formatting reaches the program byte for byte, both as its streamed text
// and as the finished reply.
func formatted(t *testing.T, j *journey) {
	session, _ := opened(t, j.ctx, j.c, "tour-formatting")
	w := watch(t, j.ctx, j.c, session)
	say(t, j.ctx, j.c, session, sayFormat)
	events := w.turn(t, "the formatting sample", nil)
	if got := replied(t, events).GetText(); got != formatting {
		t.Errorf("the reply is\n%s\nwant\n%s", got, formatting)
	}
	if streamed, _ := streamedOf(events); streamed != formatting {
		t.Errorf("the reply streamed as\n%s\nwant\n%s", streamed, formatting)
	}
}

// reasoned verifies, on the journey j, that the model's reasoning reaches the program as reasoning, apart from the reply text, which
// holds the answer alone.
func reasoned(t *testing.T, j *journey) {
	session, _ := opened(t, j.ctx, j.c, "tour-reasoning")
	w := watch(t, j.ctx, j.c, session)
	say(t, j.ctx, j.c, session, sayThink)
	events := w.turn(t, "the reasoned reply", nil)
	think := exchanged(t, sayThink)
	text, reasoning := streamedOf(events)
	if reasoning != think.thought {
		t.Errorf("the reasoning streamed as %q, want %q", reasoning, think.thought)
	}
	if text != think.reply {
		t.Errorf("the reply text streamed as %q, want %q without the reasoning", text, think.reply)
	}
	if got := replied(t, events).GetText(); got != think.reply {
		t.Errorf("the reply is %q, want %q", got, think.reply)
	}
}

// storied verifies, on the journey j, that a long reply reaches the program in parts while the model writes it: the watch sees its
// second part while the model still holds the rest back, and the finished reply is the whole story.
func storied(t *testing.T, j *journey) {
	hold := j.tour.hold(t, sayStory, "## Part 3")
	session, _ := opened(t, j.ctx, j.c, "tour-story")
	w := watch(t, j.ctx, j.c, session)
	say(t, j.ctx, j.c, session, sayStory)
	var streamed strings.Builder
	shown := ""
	events := w.turn(t, "the story", func(event *agentv1.WatchResponse) {
		delta := event.GetDelta()
		if delta == nil || shown != "" {
			return
		}
		if delta.GetRestart() {
			streamed.Reset()
		}
		streamed.WriteString(delta.GetText())
		if strings.Contains(streamed.String(), "Part 2") {
			// The model holds the rest of the story until the watch showed its second part.
			shown = streamed.String()
			hold.letGo()
		}
	})
	if strings.Contains(shown, "Part 3") {
		t.Errorf("the watch saw the third part before the model wrote it: %q", shown)
	}
	story := exchanged(t, sayStory).reply
	if got := replied(t, events).GetText(); got != story {
		t.Errorf("the story is\n%s\nwant\n%s", got, story)
	}
}

// ranListing verifies, on the journey j, that a reply that calls the terminal tool runs the command without asking for approval, since
// it changes nothing, that the command's output comes back to the model as the call's result, and that the model's reply that follows
// it arrives.
func ranListing(t *testing.T, j *journey) {
	session, _ := opened(t, j.ctx, j.c, "tour-listing")
	w := watch(t, j.ctx, j.c, session)
	say(t, j.ctx, j.c, session, sayList)
	events := w.turn(t, "the listing", func(event *agentv1.WatchResponse) {
		if pending := event.GetApprovals().GetPending(); len(pending) > 0 {
			t.Fatalf("listing the files asked to approve %q, a command that changes nothing", pending[0].GetCommand())
		}
	})
	list := exchanged(t, sayList)
	called := calledWith(t, events, list.command)
	if !slices.ContainsFunc(messagesOf(events), func(message *sessionsv1.Message) bool {
		return message.GetRole() == sessionsv1.Role_ROLE_TOOL && message.GetToolCallId() == called.GetId()
	}) {
		t.Errorf("the result of the call %s never reached the session", called.GetId())
	}
	if got := replied(t, events).GetText(); got != list.after {
		t.Errorf("the reply after the listing is %q, want %q", got, list.after)
	}
}

// calledWith returns the terminal tool call among the events with command in its arguments, and fails the test when there is none.
func calledWith(t *testing.T, events []*agentv1.WatchResponse, command string) *sessionsv1.ToolCall {
	t.Helper()
	for _, message := range messagesOf(events) {
		for _, call := range message.GetToolCalls() {
			if call.GetName() == "terminal" && strings.Contains(call.GetArguments(), command) {
				return call
			}
		}
	}
	t.Fatalf("the turn did not call the terminal tool to run %q", command)
	return nil
}

// approvedOnce verifies, on the journey j, whose client answers approvals, that a risky command waits until a window that answers
// approvals approves it: the window receives the approval on the session's watch stream, approves it once and gets the model's reply. A
// session watched only by a window that does not answer approvals never asks that window to approve anything and never runs the
// command. It turns approvals to manual in the journey's profile.
func approvedOnce(t *testing.T, j *journey) {
	// Manual approval asks the user about every risky command, where the default lets a model decide first.
	if _, err := configv1connect.NewConfigServiceClient(j.c.Conn()).Set(j.ctx, &configv1.SetRequest{Key: approvalsconfig.Mode,
		Value: approvalsconfig.Manual}); err != nil {
		t.Fatalf("ConfigService.Set(%s) failed: %v", approvalsconfig.Mode, err)
	}
	risky := exchanged(t, sayDelete)
	agent := agentv1connect.NewAgentServiceClient(j.c.Conn())
	session, folder := opened(t, j.ctx, j.c, "tour-risky")
	if err := os.Mkdir(filepath.Join(folder, "build"), 0o700); err != nil {
		t.Fatal(err)
	}
	w := watch(t, j.ctx, j.c, session)
	say(t, j.ctx, j.c, session, sayDelete)
	var approved []string
	events := w.turn(t, "the approved deletion", func(event *agentv1.WatchResponse) {
		for _, pending := range event.GetApprovals().GetPending() {
			if slices.Contains(approved, pending.GetId()) {
				continue
			}
			if !strings.Contains(pending.GetCommand(), risky.command) {
				t.Fatalf("the window was asked to approve %q, want %q", pending.GetCommand(), risky.command)
			}
			answer, err := agent.Approve(j.ctx, &agentv1.ApproveRequest{SessionId: session, Id: pending.GetId(),
				Scope: agentv1.ApprovalScope_APPROVAL_SCOPE_ONCE})
			if err != nil || answer.GetCount() != 1 {
				t.Fatalf("AgentService.Approve resolved %d prompts (%v), want 1", answer.GetCount(), err)
			}
			approved = append(approved, pending.GetId())
		}
	})
	if len(approved) != 1 {
		t.Errorf("the window approved %d prompts, want 1", len(approved))
	}
	called := calledWith(t, events, risky.command)
	if !slices.ContainsFunc(messagesOf(events), func(message *sessionsv1.Message) bool {
		return message.GetRole() == sessionsv1.Role_ROLE_TOOL && message.GetToolCallId() == called.GetId()
	}) {
		t.Errorf("the result of the approved call %s never reached the session", called.GetId())
	}
	if got := replied(t, events).GetText(); got != risky.after {
		t.Errorf("the reply after the approved deletion is %q, want %q", got, risky.after)
	}

	other, err := j.srv.Client(j.ctx, ClientOptions{Answers: true, Handles: []string{RequestClarify}})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	unattended, apart := opened(t, j.ctx, other, "tour-unattended")
	build := filepath.Join(apart, "build")
	if err := os.Mkdir(build, 0o700); err != nil {
		t.Fatal(err)
	}
	seen := watch(t, j.ctx, other, unattended)
	say(t, j.ctx, other, unattended, sayDelete)
	seen.turn(t, "the deletion nobody can approve", func(event *agentv1.WatchResponse) {
		for _, pending := range event.GetApprovals().GetPending() {
			t.Errorf("a window that does not answer approvals was asked to approve %q", pending.GetCommand())
			// The prompt is denied, so the run ends and the test says what went wrong instead of waiting for the prompt to expire.
			agentv1connect.NewAgentServiceClient(other.Conn()).Deny(j.ctx, &agentv1.DenyRequest{SessionId: unattended, Id: pending.GetId()})
		}
	})
	if _, err := os.Stat(build); err != nil {
		t.Errorf("the risky command ran in a session nobody could approve it in: %v", err)
	}
}

// setupFinished verifies, on the journey j, that /setup finish, sent through AgentService.Command in a session, ends first-run setup:
// the profile's setup state says it finished and is no longer due, with a model ready for new sessions.
func setupFinished(t *testing.T, j *journey) {
	setup := setupv1connect.NewSetupServiceClient(j.c.Conn())
	before, err := setup.State(j.ctx, &setupv1.StateRequest{})
	if err != nil {
		t.Fatalf("SetupService.State failed: %v", err)
	}
	if before.GetFinished() != nil || !before.GetReady() {
		t.Errorf("before /setup finish the setup state is %v, want it ready and not finished", before)
	}
	session, _ := opened(t, j.ctx, j.c, "tour-setup")
	answer, err := agentv1connect.NewAgentServiceClient(j.c.Conn()).Command(j.ctx, &agentv1.CommandRequest{SessionId: session,
		Line: "/setup finish"})
	if err != nil || answer.GetOutcome() != "ran" || answer.GetCommand() != "setup" || answer.GetOutput() == "" {
		t.Fatalf("/setup finish answered %v (%v), want it to run and say that setup is complete", answer, err)
	}
	after, err := setup.State(j.ctx, &setupv1.StateRequest{})
	if err != nil {
		t.Fatalf("SetupService.State failed: %v", err)
	}
	if after.GetFinished() == nil || after.GetDue() || !after.GetReady() {
		t.Errorf("after /setup finish the setup state is %v, want it finished, ready and no longer due", after)
	}
}

// lone are the commands whose bare form touches the server that runs it, from their registrations, in the order the test runs them
// after every other command: /update (internal/update/slash) refuses to update the icebath copy a program carries, /uninstall
// (internal/uninstall/slash) shows its plan and removes nothing, and /restart (internal/gateway/slash) restarts the server, which stops
// it, so it runs last.
var lone = []string{"update", "uninstall", "restart"}

// paired are the commands whose bare form changes what every later command meets, in the order the test runs them after the walk and
// before the lone commands: /pause engages the emergency stop of the whole server, which refuses every turn that starts after it, and
// /unpause lifts it. Run among the others, /pause would refuse the turns of whichever commands happened to come after it, and stay
// engaged for the lone commands whenever /unpause happened to come first.
var paired = []string{"pause", "unpause"}

// argued gives the commands whose bare form records or downloads for a while the arguments the walk runs them with, which answer the
// same way at once: a bare /cpuprofile records the process's CPU use for 30 seconds, so the walk records a tenth of a second, and a bare
// /hallmark-install installs Node from the network, so the walk asks for its dry run, which says what it would do.
var argued = map[string]string{"cpuprofile": "100ms", "hallmark-install": "--dry-run"}

// walkers is how many commands TestEveryCommandAnswers runs at once on its one server, each in a session of its own when it needs one,
// so the walk takes about as long as its slowest commands rather than as all of them together.
const walkers = 16

// TestEveryCommandAnswers verifies that every command offered to a client on this computer that declares every client feature answers
// when it runs with no arguments (or with the arguments argued gives it), in a session when the command needs a session. It answers
// with an outcome it documents and never with an internal or unknown error, a failure says why, and every view, settings section,
// setting and client action it points at exists. Every command runs on one embedded server: /pause and /unpause after the others, then
// /update refuses to update the icebath copy that a program carries, /uninstall removes nothing and the server answers after both, and
// /restart, run last, stops the server for a restart.
func TestEveryCommandAnswers(t *testing.T) {
	j := begin(t, ClientOptions{})
	catalog, err := slashv1connect.NewSlashServiceClient(j.c.Conn()).List(j.ctx, &slashv1.ListRequest{})
	if err != nil {
		t.Fatalf("SlashService.List of the whole catalog failed: %v", err)
	}
	var features []string
	for _, command := range catalog.GetCommands() {
		for _, need := range command.GetNeeds() {
			if !slices.Contains(features, need) {
				features = append(features, need)
			}
		}
	}
	// The client declares every feature, which a window does only while it answers server requests, and handles only the asks for its
	// own checks and report sections, which it answers by itself at once. Commands are offered by the features a client declares, so
	// the walk still meets every command, and a command that would ask a window for a password, a secret, a sign-in code or an approval
	// finds no window that answers one, instead of waiting out the server's wait for an answer this test never gives.
	c, err := j.srv.Client(j.ctx, ClientOptions{Label: Label{Name: "tour-every", Kind: KindDesktop}, Answers: true,
		Handles: []string{RequestDoctor, RequestStatus}, Features: features})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	offered, err := slashv1connect.NewSlashServiceClient(c.Conn()).List(j.ctx, &slashv1.ListRequest{Surface: KindDesktop})
	if err != nil {
		t.Fatalf("SlashService.List failed: %v", err)
	}
	listed, err := configv1connect.NewConfigServiceClient(c.Conn()).List(j.ctx, &configv1.ListRequest{Bare: true})
	if err != nil {
		t.Fatalf("ConfigService.List failed: %v", err)
	}
	w := &walk{c: c, features: features, names: map[string]bool{}, sections: map[string]bool{}, settings: map[string]bool{}}
	for _, command := range offered.GetCommands() {
		w.names[command.GetName()] = true
	}
	for _, section := range listed.GetSections() {
		w.sections[section.GetKey()] = true
	}
	for _, name := range lone {
		if !w.names[name] {
			t.Errorf("/%s is not offered to a client on this computer that declares every client feature", name)
		}
	}
	for _, command := range offered.GetCommands() {
		w.target(t, j.ctx, "/"+command.GetName()+" as listed", command.GetUiAction())
	}
	commands := make(chan *slashv1.Command)
	var running sync.WaitGroup
	for range walkers {
		running.Go(func() {
			for command := range commands {
				w.run(t, command)
			}
		})
	}
	for _, command := range offered.GetCommands() {
		if !slices.Contains(lone, command.GetName()) && !slices.Contains(paired, command.GetName()) {
			commands <- command
		}
	}
	close(commands)
	running.Wait()
	for _, name := range paired {
		at := slices.IndexFunc(offered.GetCommands(), func(command *slashv1.Command) bool { return command.GetName() == name })
		if at < 0 {
			t.Errorf("/%s is not offered to a client on this computer that declares every client feature", name)
			continue
		}
		w.run(t, offered.GetCommands()[at])
	}

	// The commands that touch the server get a bound of their own, which the walk before them did not use up.
	ctx := timed(t)
	agent := agentv1connect.NewAgentServiceClient(c.Conn())
	bare := func(name string) (*agentv1.CommandResponse, error) {
		t.Helper()
		defer step(t, "/"+name)()
		session, _ := opened(t, ctx, c, "")
		return agent.Command(ctx, &agentv1.CommandRequest{SessionId: session, Line: "/" + name, Surface: KindDesktop})
	}
	updated, err := bare("update")
	if err != nil || updated.GetOutcome() != "failed" || !strings.Contains(updated.GetOutput(), "runs inside another program") {
		t.Errorf("/update on an embedded server answered %v (%v), want the refusal that says the program carries icebath", updated, err)
	}
	uninstalled, err := bare("uninstall")
	if err != nil || uninstalled.GetOutcome() != "ran" || !strings.Contains(uninstalled.GetOutput(), "Nothing was removed") {
		t.Errorf("/uninstall answered %v (%v), want an uninstall plan that says nothing was removed", uninstalled, err)
	}
	if _, err := os.Stat(j.srv.Dir()); err != nil {
		t.Errorf("after /uninstall the settings folder is gone: %v", err)
	}
	select {
	case <-j.srv.Done():
		t.Fatalf("the server stopped after /update and /uninstall: %v", j.srv.Err())
	default:
	}
	if err := pinged(t, c); err != nil {
		t.Errorf("a ping after /update and /uninstall failed: %v", err)
	}

	restarted, err := bare("restart")
	if err != nil {
		if code := connect.CodeOf(err); code != connect.CodeUnavailable && code != connect.CodeCanceled {
			t.Errorf("/restart failed with %v", err)
		}
	} else if restarted.GetOutcome() != "ran" {
		t.Errorf("/restart answered %v, want it ran", restarted)
	}
	select {
	case event := <-j.stopped:
		if !event.Restart || !errors.Is(event.Err, ErrRestart) {
			t.Errorf("after /restart the server stopped with %+v, want a stop for a restart", event)
		}
	case <-ctx.Done():
		t.Fatal("the server never stopped for /restart")
	}
	// The server tells EventStopped a moment before Done closes, and Err answers from then on.
	<-j.srv.Done()
	if err := j.srv.Err(); !errors.Is(err, ErrRestart) {
		t.Errorf("after /restart the server's Err() = %v, want ErrRestart", err)
	}
}

// walk is what TestEveryCommandAnswers knows while it runs every command: the client it runs them through, the client features it
// declared, the commands offered to it, the settings sections and the settings it found, and the widgets the server lists. Several
// commands run at once, and mu guards what they learn while they run.
type walk struct {
	c        *Client
	features []string
	names    map[string]bool
	sections map[string]bool
	mu       sync.Mutex
	// settings says for each setting key looked up whether it exists
	settings map[string]bool
	// widgets holds the extension and key of every widget WidgetService.List gives, nil until a command first opens a widget
	widgets map[string]bool
}

// target fails the test when action points at a view, a settings section, a setting, a client action or a widget that does not exist.
// where says which command asks for the action.
func (w *walk) target(t *testing.T, ctx context.Context, where string, action *slashv1.UiAction) {
	t.Helper()
	if action == nil {
		return
	}
	target := action.GetTarget()
	switch action.GetKind() {
	case slashv1.UiActionKind_UI_ACTION_KIND_OPEN_VIEW:
		if !w.names[target] {
			t.Errorf("%s opens the view of /%s, which is not offered", where, target)
		}
	case slashv1.UiActionKind_UI_ACTION_KIND_OPEN_AREA:
		if !w.sections[target] {
			t.Errorf("%s opens the settings section %s, which does not exist", where, target)
		}
	case slashv1.UiActionKind_UI_ACTION_KIND_OPEN_SETTING:
		if !w.setting(ctx, target) {
			t.Errorf("%s opens the setting %s, which does not exist", where, target)
		}
	case slashv1.UiActionKind_UI_ACTION_KIND_CLIENT_ACTION:
		if !slices.Contains(w.features, slash.ActionFeature(target)) {
			t.Errorf("%s asks for the client action %s, which the client did not declare", where, target)
		}
	case slashv1.UiActionKind_UI_ACTION_KIND_OPEN_WIDGET:
		if !w.widget(t, ctx, action.GetExtension(), target) {
			t.Errorf("%s opens the widget %s of %q, which the server does not list", where, target, action.GetExtension())
		}
	default:
		t.Errorf("%s asks the client for %v", where, action.GetKind())
	}
}

// widget reports whether the server lists the widget key of extension, asking WidgetService.List once per walk.
func (w *walk) widget(t *testing.T, ctx context.Context, extension, key string) bool {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.widgets == nil {
		listed, err := extensionsv1connect.NewWidgetServiceClient(w.c.Conn()).List(ctx, &extensionsv1.WidgetsRequest{})
		if err != nil {
			t.Errorf("WidgetService.List failed: %v", err)
			return false
		}
		w.widgets = map[string]bool{}
		for _, each := range listed.GetWidgets() {
			w.widgets[each.GetExtension()+"\x00"+each.GetKey()] = true
		}
	}
	return w.widgets[extension+"\x00"+key]
}

// setting reports whether the setting key exists, asking the server once per key.
func (w *walk) setting(ctx context.Context, key string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if known, ok := w.settings[key]; ok {
		return known
	}
	_, err := configv1connect.NewConfigServiceClient(w.c.Conn()).Get(ctx, &configv1.GetRequest{Key: key})
	w.settings[key] = err == nil
	return err == nil
}

// run runs the bare form of command, in its own session when it needs a session, and fails the test when it does not answer within the
// test's bound, fails with an internal or unknown error, answers with an outcome it does not document, fails without saying why, runs
// as another command, or points at a target that does not exist.
func (w *walk) run(t *testing.T, command *slashv1.Command) {
	t.Helper()
	name := command.GetName()
	defer step(t, "/"+name)()
	ctx, cancel := context.WithTimeout(t.Context(), bound)
	defer cancel()
	request := &agentv1.CommandRequest{Line: strings.TrimSpace("/" + name + " " + argued[name]), Surface: KindDesktop}
	if command.GetNeedsSession() {
		created := step(t, "SessionService.Create for /"+name)
		made, err := sessionsv1connect.NewSessionServiceClient(w.c.Conn()).Create(ctx, &sessionsv1.CreateRequest{Directory: t.TempDir()})
		created()
		if err != nil {
			t.Errorf("SessionService.Create for /%s failed: %v", name, err)
			return
		}
		request.SessionId = made.GetSession().GetId()
	}
	answered := step(t, "AgentService.Command for /"+name)
	answer, err := agentv1connect.NewAgentServiceClient(w.c.Conn()).Command(ctx, request)
	answered()
	if err != nil {
		failure, said := errors.AsType[*connect.Error](err)
		switch code := connect.CodeOf(err); {
		case ctx.Err() != nil:
			t.Errorf("/%s did not answer within %s", name, bound)
		case code == connect.CodeInternal, code == connect.CodeUnknown:
			t.Errorf("/%s failed with %v", name, err)
		case !said || strings.TrimSpace(failure.Message()) == "":
			t.Errorf("/%s was refused without a reason: %v", name, err)
		}
		return
	}
	switch answer.GetOutcome() {
	case "ran", "blocked":
	case "failed":
		if strings.TrimSpace(answer.GetOutput()) == "" {
			t.Errorf("/%s failed without saying why", name)
		}
	default:
		t.Errorf("/%s, which the server offers, answered %q: %s", name, answer.GetOutcome(), answer.GetOutput())
	}
	if answer.GetCommand() != name {
		t.Errorf("/%s ran as /%s", name, answer.GetCommand())
	}
	w.target(t, ctx, "/"+name, answer.GetUiAction())
}

// localReached verifies that a client made with Local finds the server srv, which this program runs, through the control channel of the
// settings folder dir it publishes, calls it with the tickets it redeems there, and that the server lists it beside the program's own
// client among a session's viewers while both watch the session, each under the name and kind it declared.
func localReached(t *testing.T, dir string, srv *Server) {
	ctx := timed(t)
	address := srv.Address()
	if !srv.Publishing() || address == "" {
		t.Fatalf("the server publishes %t at %q, want the folder published at an address", srv.Publishing(), address)
	}
	own, err := srv.Client(ctx, ClientOptions{Label: Label{Name: "tour-host", Kind: KindDesktop}})
	if err != nil {
		t.Fatal(err)
	}
	defer own.Close()
	joined := step(t, "Local beside the folder's own server")
	local, err := Local(ctx, dir, ClientOptions{Label: Label{Name: "tour-local", Kind: KindTUI}})
	joined()
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	if reach := local.Reach(); !reach.Local || !strings.HasSuffix(reach.Server, address[strings.LastIndex(address, ":"):]) {
		t.Errorf("the local client reaches %+v, want the published server at %s through the control channel", reach, address)
	}
	session, _ := opened(t, ctx, own, "tour-viewers")
	watch(t, ctx, own, session)
	watch(t, ctx, local, session)
	viewers, err := serverv1connect.NewServerServiceClient(local.Conn()).Viewers(ctx, &serverv1.ViewersRequest{SessionId: session})
	if err != nil {
		t.Fatalf("ServerService.Viewers failed: %v", err)
	}
	got := map[string]string{}
	for _, viewer := range viewers.GetViewers() {
		got[viewer.GetName()] = viewer.GetKind()
	}
	if want := map[string]string{"tour-host": KindDesktop, "tour-local": KindTUI}; !reflect.DeepEqual(got, want) {
		t.Errorf("the session's viewers are %v, want %v", got, want)
	}
}

// dedicated starts an embedded server that keeps the settings folder dir like a standalone server, on a loopback port, with password as
// its server password, which it takes from ICEBATH_SERVER_TOKEN in this process's environment, set for the test, as the owner of a
// server in a container gives it one.
func dedicated(t *testing.T, dir, password string) *Server {
	t.Helper()
	t.Setenv(serverconfig.TokenVariable, password)
	return serving(t, ServerOptions{Dir: dir, Dedicated: true, Listen: "127.0.0.1:0"})
}

// TestADedicatedServerAndItsPassword verifies, on one embedded server that keeps a settings folder like a standalone server and takes
// clients over its password, what a client on another computer meets there: Remote with the password and with a wrong one
// (passwordUsed), then a stream that stays quiet on a server that does not answer pings (quietNoticed).
func TestADedicatedServerAndItsPassword(t *testing.T) {
	password := "secret-password-12"
	srv := dedicated(t, isolated(t), password)
	if !t.Run("ARemoteClientUsesThePassword", func(t *testing.T) { passwordUsed(t, srv, password) }) {
		return
	}
	t.Run("AQuietServerIsNoticed", func(t *testing.T) { quietNoticed(t, srv, password) })
}

// passwordUsed verifies that a client made with Remote reaches srv with its password and never shows the password, and that a wrong
// password fails the connect as a refusal, with the code Unauthenticated, without showing that password.
func passwordUsed(t *testing.T, srv *Server, password string) {
	ctx := timed(t)
	link, err := Normalize("http://"+srv.Address(), password)
	if err != nil {
		t.Fatal(err)
	}
	events := newHeard()
	joined := step(t, "Remote to the dedicated server")
	c, err := Remote(ctx, link, ClientOptions{Label: Label{Name: "tour-remote", Kind: KindDesktop}, Answers: true, Events: events.hear})
	joined()
	if err != nil {
		t.Fatalf("Remote() with the password failed: %v", err)
	}
	defer c.Close()
	if reach := c.Reach(); reach.Server != Redacted(link) || reach.Local || strings.Contains(reach.Server, password) {
		t.Errorf("the client reaches %+v, want %s without the password", reach, Redacted(link))
	}
	if joined := events.await(t, EventJoined, 1); strings.Contains(joined.Text, password) {
		t.Errorf("EventJoined says the password: %q", joined.Text)
	}
	if err := pinged(t, c); err != nil {
		t.Errorf("a ping with the password failed: %v", err)
	}
	wrong, err := Normalize("http://"+srv.Address(), "not-the-password")
	if err != nil {
		t.Fatal(err)
	}
	joined = step(t, "Remote with a wrong key")
	_, err = Remote(ctx, wrong, ClientOptions{})
	joined()
	unreached, ok := errors.AsType[*UnreachedError](err)
	if !ok || !unreached.Rejected || connect.CodeOf(err) != connect.CodeUnauthenticated ||
		strings.Contains(err.Error(), "not-the-password") {
		t.Errorf("Remote() with a wrong password = %v, want a refusal with the code Unauthenticated that hides the password", err)
	}
}

// updating holds this installation's update lock, like an update in progress, until the release it returns runs or the test ends.
// While the lock is held, clients wait before they look for a settings folder's server, and a session open waits before it goes to the
// server that took a folder over.
func updating(t *testing.T) func() {
	t.Helper()
	unlock, ok, err := fsx.TryLock(filepath.Join(install.Cache(), "installs", install.ID(), "update.lock"))
	if err != nil || !ok {
		t.Fatalf("the update lock could not be taken (free %t): %v", ok, err)
	}
	release := sync.OnceFunc(unlock)
	t.Cleanup(release)
	if !Updating() {
		t.Fatal("holding the update lock does not count as an update in progress")
	}
	return release
}

// TestASessionOpenSurvivesARestart verifies that a session open with a request id, sent while the settings folder's server restarts,
// tells the program once that it waits, goes to the server that takes the folder over once that server is ready, and opens one session
// there, which the same request id opens again. An update in progress holds the open back until the next server is up, so the open is
// sent while no server serves the folder.
func TestASessionOpenSurvivesARestart(t *testing.T) {
	dir := isolated(t)
	ctx := timed(t)
	first := startHelper(t, "embedded", dir)
	first.await(t, "helper ready ")
	var told atomic.Int32
	waiting := make(chan struct{}, 1)
	events := newHeard()
	// The open looks at the restarting folder every tenth of a second, so it finds the next server moments after the update ended.
	c, err := Local(ctx, dir, ClientOptions{Events: events.hear, RestartLook: 100 * time.Millisecond, Restarting: func() {
		told.Add(1)
		select {
		case waiting <- struct{}{}:
		default:
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := pinged(t, c); err != nil {
		t.Fatalf("a ping to the first server failed: %v", err)
	}
	release := updating(t)
	first.stop(t)
	folder := t.TempDir()
	open := &sessionsv1.CreateRequest{Directory: folder, Source: KindDesktop, RequestId: "tour-restart"}
	type made struct {
		id  string
		err error
	}
	created := make(chan made, 1)
	var opening sync.WaitGroup
	t.Cleanup(opening.Wait)
	opening.Go(func() {
		answer, err := sessionsv1connect.NewSessionServiceClient(c.Conn()).Create(ctx, open)
		created <- made{id: answer.GetSession().GetId(), err: err}
	})
	select {
	case <-waiting:
	case got := <-created:
		t.Fatalf("the session open ended with %q (%v) before it waited for the next server", got.id, got.err)
	case <-ctx.Done():
		t.Fatal("the session open never waited for the next server")
	}
	second := startHelper(t, "embedded", dir)
	second.await(t, "helper ready ")
	release()
	var got made
	select {
	case got = <-created:
	case <-ctx.Done():
		t.Fatal("the session open never reached the next server")
	}
	if got.err != nil || got.id == "" {
		t.Fatalf("the session open across the restart failed: %v", got.err)
	}
	events.await(t, EventRestarting, 1)
	if n, said := told.Load(), events.count(EventRestarting); n != 1 || said != 1 {
		t.Errorf("Restarting ran %d times and the program heard EventRestarting %d times, want once each", n, said)
	}
	joined := step(t, "Local to the server that took the folder over")
	next, err := Local(ctx, dir, ClientOptions{})
	joined()
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	sessions := sessionsv1connect.NewSessionServiceClient(next.Conn())
	listed, err := sessions.List(ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{IncludeArchived: true, IncludeHidden: true,
		IncludeChildren: true, IncludeEmpty: true}})
	if err != nil || len(listed.GetSessions()) != 1 || listed.GetSessions()[0].GetId() != got.id {
		t.Errorf("the next server has the sessions %v (%v), want only %s", listed.GetSessions(), err, got.id)
	}
	again, err := sessions.Create(ctx, open)
	if err != nil || again.GetSession().GetId() != got.id {
		t.Errorf("the same open again opened %q (%v), want %s", again.GetSession().GetId(), err, got.id)
	}
	next.Close()
	c.Close()
	second.stop(t)
}

// TestTheClientFollowsTheNextHost verifies that a client made with Connect, attached to a program that hosts the settings folder, tells
// EventHostLeft when that program stops, and joins the program that waited as claimant and published the folder after it, through the
// same connection. An update in progress holds the client's look for the next server back until the claimant published the folder, so
// the client joins it rather than racing it for the folder.
func TestTheClientFollowsTheNextHost(t *testing.T) {
	dir := isolated(t)
	first := startHelper(t, "embedded", dir)
	first.await(t, "helper ready ")
	second := startHelper(t, "claimant", dir)
	second.await(t, "helper following ")
	events := newHeard()
	c := connected(t, ConnectOptions{Dir: dir, Client: ClientOptions{Events: events.hear}})
	if reach := c.Reach(); !reach.Local {
		t.Fatalf("the client reaches %+v, want the first program attached through the control channel", reach)
	}
	if seen := Observe(timed(t), dir); seen.Server.PID != first.pid() {
		t.Fatalf("the folder is held by %d, want the first program %d", seen.Server.PID, first.pid())
	}
	conn := c.Conn()
	release := updating(t)
	// The first program starts to stop hosting. The update holds the client's move back until the claimant published the folder, so the
	// client lets the first program go at once instead of holding it until the move.
	first.leave()
	if left := events.await(t, EventHostLeft, 1); !left.Embedded || left.Replaced {
		t.Errorf("EventHostLeft = %+v, want a program that hosted the folder and stopped", left)
	}
	address := strings.TrimPrefix(second.await(t, "helper publishes "), "helper publishes ")
	release()
	joined := events.await(t, EventJoined, 2)
	first.stop(t)
	if !joined.Reach.Local || address == "" || !strings.HasSuffix(joined.Reach.Server, address[strings.LastIndex(address, ":"):]) {
		t.Errorf("after the first program left the client reaches %+v, want the claimant at %s", joined.Reach, address)
	}
	if c.Conn() != conn {
		t.Error("the connection changed with the move")
	}
	if err := pinged(t, c); err != nil {
		t.Errorf("a ping to the next host failed: %v", err)
	}
	if seen := Observe(timed(t), dir); seen.Server.PID != second.pid() {
		t.Errorf("the folder is held by %d, want the claimant %d", seen.Server.PID, second.pid())
	}
	c.Close()
	second.stop(t)
}

// quietNoticed verifies that a stream that stays quiet for the client's quiet wait, on a server that does not answer pings within the
// client's ping wait, ends with the code Unavailable and the cause *Silent, which says that the server did not answer, and does not end
// before the quiet wait. The server is srv, a real one with password that keeps running behind a proxy, which passes every call through
// except the pings it holds once the client is connected. Both waits are 200 milliseconds, so the test takes moments.
func quietNoticed(t *testing.T, srv *Server, password string) {
	target, err := url.Parse("http://" + srv.Address())
	if err != nil {
		t.Fatal(err)
	}
	forward := httputil.NewSingleHostReverseProxy(target)
	transport := &http.Transport{}
	forward.Transport, forward.FlushInterval = transport, -1
	var quiet atomic.Bool
	released := make(chan struct{})
	proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if quiet.Load() && r.URL.Path == serverv1connect.ServerServicePingProcedure {
			select {
			case <-released:
			case <-r.Context().Done():
			}
			return
		}
		forward.ServeHTTP(w, r)
	}))
	proxy.Config.Protocols = new(http.Protocols)
	proxy.Config.Protocols.SetHTTP1(true)
	proxy.Config.Protocols.SetUnencryptedHTTP2(true)
	proxy.Start()
	t.Cleanup(proxy.Close)
	t.Cleanup(transport.CloseIdleConnections)
	t.Cleanup(func() { close(released) })
	link, err := Normalize(proxy.URL, password)
	if err != nil {
		t.Fatal(err)
	}
	wait := 200 * time.Millisecond
	ctx := timed(t)
	joined := step(t, "Remote through the proxy")
	c, err := Remote(ctx, link, ClientOptions{QuietWait: func() time.Duration { return wait },
		PingWait: func() time.Duration { return wait }})
	joined()
	if err != nil {
		t.Fatalf("Remote() through the proxy failed: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	quiet.Store(true)
	// A settings watch sends the values once, as it starts, and nothing more while nobody changes the settings.
	stream, err := configv1connect.NewConfigServiceClient(c.Conn()).Watch(ctx, &configv1.WatchRequest{Keys: []string{serverconfig.Address}})
	if err != nil {
		t.Fatalf("ConfigService.Watch failed: %v", err)
	}
	defer stream.Close()
	if first, err := stream.Receive(); err != nil || len(first.GetChanges()) != 1 {
		t.Fatalf("the watch's first message is %v (%v), want the value of %s", first, err, serverconfig.Address)
	}
	opened := time.Now()
	_, err = stream.Receive()
	took := time.Since(opened)
	want := &Silent{Procedure: configv1connect.ConfigServiceWatchProcedure, Wait: wait}
	silent, ok := errors.AsType[*Silent](err)
	failure, said := errors.AsType[*connect.Error](err)
	switch {
	case !ok:
		t.Fatalf("the quiet stream ended with %v, want the cause *Silent", err)
	case connect.CodeOf(err) != connect.CodeUnavailable:
		t.Errorf("the quiet stream ended with the code %v, want Unavailable", connect.CodeOf(err))
	case *silent != *want:
		t.Errorf("the quiet stream's cause is %+v, want %+v", silent, want)
	case !said || failure.Message() != want.Error():
		t.Errorf("the quiet stream says %q, want %q", err, want.Error())
	case took < wait:
		t.Errorf("the quiet stream ended after %s, sooner than its wait of %s", took, wait)
	}
	select {
	case <-srv.Done():
		t.Errorf("the server behind the proxy stopped: %v", srv.Err())
	default:
	}
}

// freshVariable is set in the environment that TestTheHostProgramIsLeftAsItWas gives the test binary it runs again, so that run
// measures a process in which no icebath server ran before.
const freshVariable = "ICEBATH_ROOT_TEST_FRESH"

// journeySteps are the steps of a program's journey through the package, from adding a provider to finishing setup, named as the
// subtests that run them. TestAProgramWalksThroughTheHelpers runs them in this order among its own steps on its server, and
// TestTheHostProgramIsLeftAsItWas runs them on a server of their own in a fresh process. The approval comes after every reply, since it
// turns approvals to manual, and setup finishes last.
var journeySteps = []struct {
	name string
	step func(*testing.T, *journey)
}{
	{"AProviderIsAddedAndAModelChosen", providerAdded},
	{"AGreetingIsAnswered", greeted},
	{"FormattingArrivesWhole", formatted},
	{"ReasoningIsStreamedApart", reasoned},
	{"ALongReplyStreamsInParts", storied},
	{"AToolCallRuns", ranListing},
	{"ARiskyToolCallWaitsForApproval", approvedOnce},
	{"SetupFinishes", setupFinished},
}

// TestTheHostProgramIsLeftAsItWas verifies that a program's whole journey through the package, an embedded server started, a provider
// added, every kind of reply streamed, a tool run, a risky command approved, setup finished and the server stopped, leaves the process
// unchanged: the environment, the working folder, the default HTTP transport and client, the name resolver, the default slog logger, the
// process logger's level, the signals ignored, the standard streams, the processors and memory limit the runtime uses, the open files
// limit, the file mode mask and the process title, and that nothing reached the standard output or standard error. It runs in a new
// test binary process, so a change that a first server makes once per process is seen as well.
func TestTheHostProgramIsLeftAsItWas(t *testing.T) {
	if os.Getenv(freshVariable) == "" {
		// This process only starts the fresh one and reads what it printed: it changes no state of this process and reads only what
		// TestMain set, which no parallel test changes, so it runs beside the others. The fresh process isolates its own folders.
		t.Parallel()
		fresh(t)
		return
	}
	before := keptNow(t)
	stdout := swapped(t, &os.Stdout)
	stderr := swapped(t, &os.Stderr)
	// The journey's server stops when the subtest that holds it ends, before the process is looked at again.
	t.Run("journey", func(t *testing.T) {
		j := begin(t, ClientOptions{Answers: true, Handles: []string{RequestApproval}})
		for _, step := range journeySteps {
			t.Run(step.name, func(t *testing.T) { step.step(t, j) })
		}
	})
	if written := stdout(); len(written) > 0 {
		t.Errorf("the servers wrote to standard output: %q", written)
	}
	if written := stderr(); len(written) > 0 {
		t.Errorf("the servers wrote to standard error: %q", written)
	}
	if after := keptNow(t); after != before {
		t.Errorf("the journey changed the process:\nbefore %+v\nafter  %+v", before, after)
	}
}

// fresh runs the test again in a new test binary process, in which no icebath server ran before, and fails the test when that run
// fails, quoting everything it printed.
func fresh(t *testing.T) {
	t.Helper()
	temporary := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), bound)
	defer cancel()
	run := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1")
	// That run keeps its temporary folders in a folder this test removes when it ends.
	run.Env = append(os.Environ(), freshVariable+"=1", "TMPDIR="+temporary, "TMP="+temporary, "TEMP="+temporary)
	run.WaitDelay = bound
	var printed lockedBuffer
	run.Stdout, run.Stderr = &printed, &printed
	ran := step(t, "the run in a fresh process")
	err := run.Run()
	ran()
	if err != nil {
		t.Fatalf("the run in a fresh process failed: %v\n%s", err, printed.String())
	}
}

// swapped points *stream at a pipe until the function it returns runs, which points it back and returns what was written to it in the
// meantime. The stream is pointed back when the test ends at the latest.
func swapped(t *testing.T, stream **os.File) func() []byte {
	t.Helper()
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	was := *stream
	*stream = write
	written := make(chan []byte, 1)
	go func() {
		all, _ := io.ReadAll(read)
		written <- all
	}()
	restore := sync.OnceValue(func() []byte {
		*stream = was
		write.Close()
		defer read.Close()
		timeout := time.NewTimer(bound)
		defer timeout.Stop()
		select {
		case all := <-written:
			return all
		case <-timeout.C:
			t.Errorf("a process the servers started kept a standard stream open %s after they stopped", bound)
			return nil
		}
	})
	t.Cleanup(func() { restore() })
	return restore
}

// kept is the process-wide state of a program, which an embedded server must leave unchanged.
type kept struct {
	environ, folder                    string
	transport, dial, proxy, http2, tls string
	client                             string
	resolver, resolverDial             string
	preferGo                           bool
	logger, level                      string
	ignored, streams                   string
	processors, memory, collection     string
	system                             string
}

// keptNow reads the process-wide state of this process.
func keptNow(t *testing.T) kept {
	t.Helper()
	environ := os.Environ()
	slices.Sort(environ)
	folder, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	k := kept{environ: strings.Join(environ, "\n"), folder: folder, transport: fmt.Sprintf("%p", http.DefaultTransport),
		client: fmt.Sprintf("%p %t %s %s", http.DefaultClient, http.DefaultClient.Transport == nil,
			funcAt(http.DefaultClient.CheckRedirect), http.DefaultClient.Timeout),
		resolver: fmt.Sprintf("%p", net.DefaultResolver), resolverDial: funcAt(net.DefaultResolver.Dial),
		preferGo: net.DefaultResolver.PreferGo, logger: fmt.Sprintf("%p", slog.Default()), level: zerolog.GlobalLevel().String(),
		streams:    fmt.Sprintf("%p %p %p", os.Stdin, os.Stdout, os.Stderr),
		processors: strconv.Itoa(runtime.GOMAXPROCS(0)), memory: strconv.FormatInt(debug.SetMemoryLimit(-1), 10), system: systemKept(t)}
	// The collector's target is read by setting it, so it is set back at once.
	percent := debug.SetGCPercent(100)
	debug.SetGCPercent(percent)
	k.collection = strconv.Itoa(percent)
	if transport, ok := http.DefaultTransport.(*http.Transport); ok {
		// The transport fills its HTTP/2 and TLS settings itself on its first use by anyone, which Clone brings about, so what is
		// compared is what someone set, never that first use.
		transport.Clone()
		k.dial, k.proxy = funcAt(transport.DialContext), funcAt(transport.Proxy)
		k.http2, k.tls = fmt.Sprintf("%p", transport.HTTP2), fmt.Sprintf("%p", transport.TLSClientConfig)
	}
	for _, signaled := range []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP} {
		k.ignored += fmt.Sprintf("%v=%t ", signaled, signal.Ignored(signaled))
	}
	return k
}

// funcAt returns the code address a function value runs at, or nil.
func funcAt(f any) string {
	v := reflect.ValueOf(f)
	if !v.IsValid() || v.IsNil() {
		return "nil"
	}
	return strconv.FormatUint(uint64(v.Pointer()), 16)
}

// keeping answers SessionService.List with the sessions of its IDs that a filter names, as a server that keeps those sessions does.
type keeping struct {
	sessionsv1connect.UnimplementedSessionServiceHandler
	ids []string
}

func (k keeping) Mount(services *connect.Server) {
	sessionsv1connect.RegisterSessionServiceHandler(services, k)
}

func (k keeping) List(_ context.Context, request *sessionsv1.ListRequest) (*sessionsv1.ListResponse, error) {
	answer := &sessionsv1.ListResponse{}
	for _, id := range request.GetFilter().GetIds() {
		if slices.Contains(k.ids, id) {
			answer.Sessions = append(answer.Sessions, &sessionsv1.Session{Id: id, Profile: request.GetFilter().GetProfile()})
		}
	}
	return answer, nil
}

// TestASwitchWaitsForTheWorkItWouldCutOff verifies that a client made with Connect, which runs on the embedded server it started because
// its profile's saved server does not answer, says so with a reason that names that server, and never leaves work running on the
// embedded server, which stops once the client leaves it. While a session's turn works there, SwitchBlock counts the working session,
// Switch to a profile with a saved server that answers fails with *BlockedError counting it, and the client stays on that server and
// profile. A saved server that answers, saved for the client's profile meanwhile, is not joined: the client stays where it is, says that
// the work holds the move as the reason it does not use that server, which it knows answers, and Move fails with *BlockedError. Once the
// run ended, Move refuses while the saved server lacks a session the program shows and moves the client there once it has every one, and
// Switch then moves the client to the saved server of the other profile.
func TestASwitchWaitsForTheWorkItWouldCutOff(t *testing.T) {
	dir := folderWith(t, isolated(t), "work")
	mock := newTour(t)
	hold := mock.hold(t, sayWait, "")
	far := remoteServer(t, "secret-password-17", "work")
	if err := Save(dir, "work", far.link(t)); err != nil {
		t.Fatal(err)
	}
	gone := remoteServer(t, "secret-password-18", profile.Default)
	gone.answer(false)
	if err := Save(dir, profile.Default, gone.link(t)); err != nil {
		t.Fatal(err)
	}
	events := newHeard()
	embedded, stopped := stops()
	c := connected(t, ConnectOptions{Dir: dir, Server: embedded, Client: ClientOptions{Answers: true, ConnectWait: 5 * time.Second,
		Events: events.hear}})
	ctx := timed(t)
	events.await(t, EventJoined, 1)
	unreached := "icebath cannot reach the server at " + Redacted(gone.link(t)) + "."
	if fell := events.await(t, EventFell, 1); fell.Reach.Fell != Redacted(gone.link(t)) || fell.Reach.Answers ||
		fell.Text != fell.Reach.Why || !strings.HasPrefix(fell.Reach.Why, unreached) || strings.Contains(fell.Reach.Why, gone.password) {
		t.Errorf("EventFell reaches %+v saying %q, want the saved server that does not answer named as the reason, without its "+
			"password", fell.Reach, fell.Text)
	}
	before, was := c.Reach(), c.Profile()
	if before.Server != "" || before.Local || before.Profile != profile.Default {
		t.Fatalf("a folder nothing serves is reached at %+v, want an embedded server on profile default", before)
	}
	mock.connect(t, ctx, c)
	session, _ := opened(t, ctx, c, "tour-switch")
	w := watch(t, ctx, c, session)
	say(t, ctx, c, session, sayWait)
	hold.await(t)
	block, err := c.SwitchBlock(ctx, "work", "")
	if err != nil || block == nil || block.WorkingSessions != 1 {
		t.Fatalf("SwitchBlock(work) while a turn works = %+v (%v), want one working session", block, err)
	}
	err = c.Switch(ctx, "work")
	if blocked, ok := errors.AsType[*BlockedError](err); !ok || blocked.Block == nil || blocked.Block.WorkingSessions != 1 ||
		err.Error() != blocked.Block.Summary("switch") {
		t.Errorf("Switch(work) while a turn works = %v, want *BlockedError counting the working session", err)
	}
	if c.Reach() != before || c.Profile() != was {
		t.Errorf("after the refused switch the client reaches %+v on %q, want %+v on %q", c.Reach(), c.Profile(), before, was)
	}
	if err := pinged(t, c); err != nil {
		t.Errorf("a ping after the refused switch failed: %v", err)
	}
	if n := events.count(EventJoined); n != 1 {
		t.Errorf("the refused switch told %d EventJoined in all, want 1", n)
	}

	// Another client saves a server that answers for the profile this client works in, which this client follows, and the working turn
	// holds that move.
	near := remoteServing(t, "secret-password-19", listing{names: []string{profile.Default}}, keeping{ids: []string{session}})
	if err := Save(dir, profile.Default, near.link(t)); err != nil {
		t.Fatal(err)
	}
	held := events.await(t, EventFell, 2)
	if held.Reach.Fell != Redacted(near.link(t)) || held.Reach.Why != block.Summary("move") || !held.Reach.Answers ||
		held.Reach.Server != "" || held.Reach.Profile != profile.Default || held.Text != held.Reach.Why {
		t.Errorf("EventFell while the turn works reaches %+v saying %q, want the embedded server, the saved server that answers, and "+
			"the work as the reason: %q", held.Reach, held.Text, block.Summary("move"))
	}
	if c.Reach() != held.Reach || !c.NeedsReconnect(profile.Default) {
		t.Errorf("after the held move the client reaches %+v (needs a reconnect %t), want %+v and a reconnect", c.Reach(),
			c.NeedsReconnect(profile.Default), held.Reach)
	}
	err = c.Move(ctx, nil)
	if blocked, ok := errors.AsType[*BlockedError](err); !ok || blocked.Block == nil || blocked.Block.WorkingSessions != 1 ||
		err.Error() != blocked.Block.Summary("move") {
		t.Errorf("Move() while a turn works = %v, want *BlockedError counting the working session", err)
	}
	if c.Reach() != held.Reach {
		t.Errorf("after the refused move the client reaches %+v, want %+v", c.Reach(), held.Reach)
	}

	hold.letGo()
	// The server stops counting a run as working before it publishes the run's end, so a move made after that event finds it idle.
	if got, want := replied(t, w.turn(t, "the held reply", nil)).GetText(), exchanged(t, sayWait).reply; got != want {
		t.Errorf("the held reply is %q, want %q", got, want)
	}
	w.close()
	err = c.Move(ctx, []Open{{Profile: profile.Default, ID: session}, {Profile: profile.Default, ID: "tour-unknown-session"}})
	if err == nil || !strings.Contains(err.Error(), "does not have every session this client shows") {
		t.Errorf("Move() with a session the saved server lacks = %v, want the refusal that says so", err)
	}
	if c.Reach() != held.Reach {
		t.Errorf("after the refused move the client reaches %+v, want %+v", c.Reach(), held.Reach)
	}
	if err := c.Move(ctx, []Open{{Profile: profile.Default, ID: session}}); err != nil {
		t.Fatalf("Move() to the saved server that has the session failed: %v", err)
	}
	if joined := events.await(t, EventJoined, 3); joined.Reach.Server != Redacted(near.link(t)) || joined.Reach.Fell != "" {
		t.Errorf("EventJoined after the move reaches %+v, want the saved server of default", joined.Reach)
	}
	awaitStop(t, stopped)

	if err := c.Switch(ctx, "work"); err != nil {
		t.Fatalf("Switch(work) after the run ended failed: %v", err)
	}
	if reach := c.Reach(); reach.Server != Redacted(far.link(t)) || reach.Profile != "work" {
		t.Errorf("after the switch the client reaches %+v, want the saved server of work", reach)
	}
	if joined := events.await(t, EventJoined, 4); joined.Reach.Server != Redacted(far.link(t)) {
		t.Errorf("EventJoined after the switch reaches %+v, want the saved server of work", joined.Reach)
	}
	if err := pinged(t, c); err != nil {
		t.Errorf("a ping after the switch failed: %v", err)
	}
}
