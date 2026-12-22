package icebath

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/gen2brain/avif"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	slashv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/slash/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/slash/v1/slashv1connect"
)

// chatSteps verify, through this package, what a program that shows sessions needs of the chat protocol, one subtest for each, which
// TestAProgramWalksThroughTheHelpers runs on its server after a program's journey: the waits that a program leaves open come from its
// environment, a program reads a setting for use and tells a written variable from a value, a blank value stays until a reset, the
// server finds and runs the commands that clients send, a pasted image is staged with its size, the transcript edits in place the
// message that an extension posted and keeps the subagents that a reply started after that reply ended, and a sign-in that a newer
// sign-in replaced while its answer was on the way ends with the last step from the server. The steps share the walk's server and its
// mock provider.
var chatSteps = []struct {
	name string
	step func(*testing.T, *journey)
}{
	{"WaitsComeFromTheEnvironment", waitsFromTheEnvironment},
	{"ASettingIsReadForUse", valuesReadForUse},
	{"ABlankValueStaysUntilAReset", blankKeptOverItsDefault},
	{"TheServerFindsAndRunsCommands", commandsFoundAsTheServerFindsThem},
	{"APastedImageIsStagedWithItsSize", pastedAVIFStaged},
	{"AnExtensionsMessageIsEditedInPlace", extensionMessagesEditedInPlace},
	{"SubagentsOutliveTheirReply", fanOutOutlivesItsReply},
	{"AnAnswerToAReplacedSignInEndsWithTheServersWord", answerToAReplacedSignIn},
}

// waitsFromTheEnvironment verifies that the client process's environment sets the request wait and the connect wait in milliseconds
// when the program leaves them open, the connect wait only within its bounds, and that the package's own waits apply when the
// environment's value is not a wait. A wait that the program gives wins over the environment, and a client that the program made
// without a wait waits for the time that the environment says.
func waitsFromTheEnvironment(t *testing.T, j *journey) {
	for value, want := range map[string]time.Duration{"": RequestWait, "90000": 90 * time.Second, "0": 0, "none": 0, "Unlimited": 0,
		"-5": RequestWait, "soon": RequestWait} {
		t.Setenv(RequestWaitVariable, value)
		if got := requestWaited(); got != want {
			t.Errorf("with %s=%q the request wait is %s, want %s", RequestWaitVariable, value, got, want)
		}
	}
	for value, want := range map[string]time.Duration{"": ConnectWait, "20000": 20 * time.Second, "1000": 5 * time.Second,
		"600000": 5 * time.Minute, "0": ConnectWait, "soon": ConnectWait} {
		t.Setenv(ConnectWaitVariable, value)
		if got := connectWaited(0); got != want {
			t.Errorf("with %s=%q the connect wait is %s, want %s", ConnectWaitVariable, value, got, want)
		}
		if got := connectWaited(3 * time.Second); got != 3*time.Second {
			t.Errorf("with %s=%q connectWaited(3s) = %s, want 3s", ConnectWaitVariable, value, got)
		}
	}
	t.Setenv(RequestWaitVariable, "90000")
	plain, err := j.srv.Client(j.ctx, ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	if got := plain.wait(); got != 90*time.Second {
		t.Errorf("a client made without a wait waits %s, want 90s from the environment", got)
	}
	given, err := j.srv.Client(j.ctx, ClientOptions{Wait: func() time.Duration { return 7 * time.Second }})
	if err != nil {
		t.Fatal(err)
	}
	defer given.Close()
	if got := given.wait(); got != 7*time.Second {
		t.Errorf("a client made with a wait of 7s waits %s, want 7s", got)
	}
}

// valuesReadForUse verifies that Value reads a setting the way a session uses it, with the variable in it expanded from the profile's
// keys file, in the profile that a program names, and that it reads a variable missing from the keys file as null and not found. The
// server shows the setting as written, with its variable, which Referencing tells from a plain value, and Referencing also marks a value
// that hides a secret, which a program reads with Value before it uses it.
func valuesReadForUse(t *testing.T, j *journey) {
	ctx := j.ctx
	if _, err := j.c.SaveSettings(ctx, SettingsSave{Values: []SettingValue{{Key: "TOUR_PROMPT", Value: "fromkeys"}}}); err != nil {
		t.Fatalf("saving TOUR_PROMPT in the profile's keys file failed: %v", err)
	}
	referenced := SettingsSave{Values: []SettingValue{{Key: speechconfig.Prompt, Value: "${TOUR_PROMPT}"}}}
	if _, err := j.c.SaveSettings(ctx, referenced); err != nil {
		t.Fatalf("saving %s as ${TOUR_PROMPT} failed: %v", speechconfig.Prompt, err)
	}
	if value, found, err := j.c.Value(ctx, speechconfig.Prompt, ""); err != nil || !found || value != `"fromkeys"` {
		t.Errorf("Value(%s) = (%s, %t, %v), want \"fromkeys\" from the keys file", speechconfig.Prompt, value, found, err)
	}
	written, err := configv1connect.NewConfigServiceClient(j.c.Conn()).Value(ctx, &configv1.ValueRequest{Key: speechconfig.Prompt})
	if err != nil || !strings.Contains(written.GetYaml(), "${TOUR_PROMPT}") || !Referencing(written.GetYaml()) {
		t.Errorf("the server shows %s as %q (%v), want it as written, naming ${TOUR_PROMPT}", speechconfig.Prompt, written.GetYaml(), err)
	}
	if _, err := profilev1connect.NewProfileServiceClient(j.c.Conn()).Create(ctx, &profilev1.CreateRequest{Name: "work"}); err != nil {
		t.Fatalf("ProfileService.Create(work) failed: %v", err)
	}
	if _, err := j.c.SaveSettings(ctx, SettingsSave{Profile: "work", Values: []SettingValue{{Key: speechconfig.Prompt,
		Value: "work words"}}}); err != nil {
		t.Fatalf("saving %s in the profile work failed: %v", speechconfig.Prompt, err)
	}
	if value, found, err := j.c.Value(ctx, speechconfig.Prompt, "work"); err != nil || !found || value != `"work words"` {
		t.Errorf("Value(%s, work) = (%s, %t, %v), want the value of the profile work", speechconfig.Prompt, value, found, err)
	}
	if value, found, err := j.c.Value(ctx, "TOUR_NEVER_SET", ""); err != nil || found || value != "null" {
		t.Errorf("Value(TOUR_NEVER_SET) = (%s, %t, %v), want null and not found", value, found, err)
	}
	for value, referencing := range map[string]bool{`"${SHELL}"`: true, `"run ${env:TOOL} now"`: true, `"` + config.Hidden + `"`: true,
		`"/bin/zsh"`: false, "5": false, `"$HOME"`: false} {
		if got := Referencing(value); got != referencing {
			t.Errorf("Referencing(%s) = %t, want %t", value, got, referencing)
		}
	}
}

// blankKeptOverItsDefault verifies that a text setting with a default and room for blank text keeps the blank text that a save gives it
// instead of its default, and that a reset brings the default back.
func blankKeptOverItsDefault(t *testing.T, j *journey) {
	ctx := j.ctx
	before, found, err := j.c.SettingText(ctx, gatewayconfig.Cursor, "")
	if err != nil || !found || before == "" {
		t.Fatalf("SettingText(%s) = (%q, %t, %v), want its default", gatewayconfig.Cursor, before, found, err)
	}
	if _, err := j.c.SaveSettings(ctx, SettingsSave{Values: []SettingValue{{Key: gatewayconfig.Cursor, Value: ""}}}); err != nil {
		t.Fatalf("saving %s blank failed: %v", gatewayconfig.Cursor, err)
	}
	if text, found, err := j.c.SettingText(ctx, gatewayconfig.Cursor, ""); err != nil || !found || text != "" {
		t.Errorf("after a blank save SettingText(%s) = (%q, %t, %v), want the blank text kept", gatewayconfig.Cursor, text, found, err)
	}
	if _, err := j.c.SaveSettings(ctx, SettingsSave{Values: []SettingValue{{Key: gatewayconfig.Cursor, Value: nil}}}); err != nil {
		t.Fatalf("resetting %s failed: %v", gatewayconfig.Cursor, err)
	}
	if text, _, err := j.c.SettingText(ctx, gatewayconfig.Cursor, ""); err != nil || text != before {
		t.Errorf("after a reset SettingText(%s) = (%q, %v), want its default %q", gatewayconfig.Cursor, text, err, before)
	}
}

// commandsFoundAsTheServerFindsThem verifies how the server finds the command that a client sends and whether it runs it without a
// session. SlashService lists which commands need a session. AgentService.Command runs a sessionless command without a session, by its
// name or its alias in any letter case, and refuses a command that needs a session when it comes without one, naming the command it
// found for a name in other letters or with "_" for "-". A Send without a session starts the session that such a command needs and runs
// the command there.
func commandsFoundAsTheServerFindsThem(t *testing.T, j *journey) {
	ctx := j.ctx
	listed, err := slashv1connect.NewSlashServiceClient(j.c.Conn()).List(ctx, &slashv1.ListRequest{})
	if err != nil {
		t.Fatalf("SlashService.List failed: %v", err)
	}
	for _, want := range []struct {
		name, alias string
		session     bool
	}{{"version", "v", false}, {"title", "rename", true}, {"replay-diff", "", true}} {
		at := slices.IndexFunc(listed.GetCommands(), func(command *slashv1.Command) bool { return command.GetName() == want.name })
		if at < 0 {
			t.Fatalf("SlashService.List does not list /%s", want.name)
		}
		command := listed.GetCommands()[at]
		if command.GetNeedsSession() != want.session || want.alias != "" && !slices.Contains(command.GetAliases(), want.alias) {
			t.Errorf("/%s is listed with needs_session %t and the aliases %v, want %t and %q among them", want.name,
				command.GetNeedsSession(), command.GetAliases(), want.session, want.alias)
		}
	}
	agent := agentv1connect.NewAgentServiceClient(j.c.Conn())
	for _, line := range []string{"/version", "/v", "/VERSION", "/V"} {
		ran, err := agent.Command(ctx, &agentv1.CommandRequest{Line: line})
		if err != nil || ran.GetOutcome() != "ran" || ran.GetCommand() != "version" || ran.GetOutput() == "" {
			t.Errorf("Command(%s) with no session = %v (%v), want /version run without a session", line, ran, err)
		}
	}
	for line, name := range map[string]string{"/Rename": "title", "/Replay_Diff": "replay-diff"} {
		_, err := agent.Command(ctx, &agentv1.CommandRequest{Line: line})
		if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "/"+name+" requires a session") {
			t.Errorf("Command(%s) with no session = %v, want InvalidArgument saying /%s requires a session", line, err, name)
		}
	}
	sent, err := agent.Send(ctx, &agentv1.SendRequest{Text: "/Rename Tour title", Start: &agentv1.NewSession{Directory: t.TempDir()}})
	if err != nil || sent.GetSessionId() == "" {
		t.Fatalf("Send(/Rename Tour title) with no session = %v (%v), want the session it started", sent, err)
	}
	shown, err := agent.Command(ctx, &agentv1.CommandRequest{SessionId: sent.GetSessionId(), Line: "/TITLE"})
	if err != nil || shown.GetOutcome() != "ran" || shown.GetCommand() != "title" || !strings.Contains(shown.GetOutput(), "Tour title") {
		t.Errorf("Command(/TITLE) in the new session = %v (%v), want /title saying the title Tour title", shown, err)
	}
}

// pastedAVIFStaged verifies that an AVIF image that a client pastes and sends unchanged in a data URL is staged for the next message in
// the session, with the image's type and size.
func pastedAVIFStaged(t *testing.T, j *journey) {
	var encoded bytes.Buffer
	if err := avif.Encode(&encoded, image.NewNRGBA(image.Rect(0, 0, 6, 4))); err != nil {
		t.Fatal(err)
	}
	session, _ := opened(t, j.ctx, j.c, "")
	attached, err := agentv1connect.NewAgentServiceClient(j.c.Conn()).Attach(j.ctx, &agentv1.AttachRequest{SessionId: session,
		DataUrl: "data:image/avif;base64," + base64.StdEncoding.EncodeToString(encoded.Bytes()), Name: "shot.avif"})
	if err != nil {
		t.Fatalf("AgentService.Attach(AVIF data URL) failed: %v", err)
	}
	staged := attached.GetStaged()
	if len(staged) != 1 || attached.GetCount() != 1 {
		t.Fatalf("Attach staged %v (%d for the session), want the one image", staged, attached.GetCount())
	}
	if got := staged[0]; got.GetKind() != "image" || got.GetMimeType() != "image/avif" || got.GetWidth() != 6 || got.GetHeight() != 4 ||
		got.GetName() != "shot.avif" || !got.GetUploaded() {
		t.Errorf("the pasted AVIF is staged as %v, want an uploaded image/avif image shot.avif of 6x4", got)
	}
}

// extensionMessagesEditedInPlace verifies that a transcript shows the message that an extension posts to a session at the point where
// the post came, and that an edit, or a second post under the same ID, replaces the message in its place, also after a rewind and in a
// copy of the transcript. The same ID from another extension is another message, a message without an ID shows and no edit reaches it,
// another extension event or a post with no text changes nothing, a snapshot that starts the session over keeps the messages the
// transcript held (no snapshot sends them), and an edit of a message the transcript never saw shows at the end.
func extensionMessagesEditedInPlace(t *testing.T, _ *journey) {
	post := func(extension, id, text string, edited bool) *agentv1.WatchResponse {
		t.Helper()
		payload, err := structpb.NewStruct(map[string]any{"id": id, "text": text, "edited": edited})
		if err != nil {
			t.Fatal(err)
		}
		return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_ExtensionEvent{ExtensionEvent: &agentv1.ExtensionEvent{
			Extension: extension, Name: extension + ".message", Event: "message", Payload: payload}}}
	}
	shows := func(tr *Transcript, at int, want Posted) {
		t.Helper()
		entries := tr.Entries()
		if at >= len(entries) {
			t.Errorf("the transcript has %d entries, want the extension's message %+v at entry %d", len(entries), want, at)
			return
		}
		if got := entries[at]; got.Posted == nil || *got.Posted != want || got.Message != nil {
			t.Errorf("entry %d is %+v, want the extension's message %+v", at, got, want)
		}
	}
	var tr Transcript
	for _, event := range []*agentv1.WatchResponse{opening("e1", 0, false), closing(false),
		spoke(1, sessionsv1.Role_ROLE_USER, "first"), spoke(2, sessionsv1.Role_ROLE_ASSISTANT, "reply one")} {
		tr.Apply(event)
	}
	if did := tr.Apply(post("demo", "message-a", "Build started.", false)); did.Added != 1 || len(did.Changed) != 0 {
		t.Errorf("a post changed %+v, want one entry added", did)
	}
	shows(&tr, 2, Posted{Extension: "demo", ID: "message-a", Text: "Build started."})
	for _, event := range []*agentv1.WatchResponse{spoke(3, sessionsv1.Role_ROLE_USER, "second"),
		{Event: &agentv1.WatchResponse_Notice{Notice: "A notice between the replies."}},
		spoke(4, sessionsv1.Role_ROLE_ASSISTANT, "reply two")} {
		tr.Apply(event)
	}
	if did := tr.Apply(post("demo", "message-a", "Build passed.", true)); did.Added != 0 || !slices.Equal(did.Changed, []int{2}) {
		t.Errorf("an edit changed %+v, want entry 2 replaced and nothing added", did)
	}
	shows(&tr, 2, Posted{Extension: "demo", ID: "message-a", Text: "Build passed.", Edited: true})
	if entries := tr.Entries(); len(entries) != 6 || entries[2].Reply != 1 || entries[5].Message.GetText() != "reply two" {
		t.Errorf("after the edit the entries are %+v, want 6 in order with the extension's message in reply 1", entries)
	}
	if did := tr.Apply(post("other", "message-a", "Deploy queued.", false)); did.Added != 1 {
		t.Errorf("another extension's post under the same ID changed %+v, want it added", did)
	}
	shows(&tr, 6, Posted{Extension: "other", ID: "message-a", Text: "Deploy queued."})
	if did := tr.Apply(post("demo", "message-a", "Build posted again.", false)); did.Added != 0 || !slices.Equal(did.Changed, []int{2}) {
		t.Errorf("a post again under a held ID changed %+v, want entry 2 replaced", did)
	}
	saved, err := structpb.NewStruct(map[string]any{"id": "message-b"})
	if err != nil {
		t.Fatal(err)
	}
	// A message without an ID shows, as the client before showed it, and no edit can reach it.
	if did := tr.Apply(post("demo", "", "No ID.", false)); did.Added != 1 || len(tr.Entries()) != 8 {
		t.Errorf("a message without an ID changed %+v, want it shown", did)
	}
	shows(&tr, 7, Posted{Extension: "demo", Text: "No ID."})
	for _, event := range []*agentv1.WatchResponse{post("demo", "message-c", "", false), {Event: &agentv1.WatchResponse_ExtensionEvent{
		ExtensionEvent: &agentv1.ExtensionEvent{Extension: "demo", Name: "demo.saved", Event: "saved", Payload: saved}}}} {
		if did := tr.Apply(event); did.Added != 0 || len(did.Changed) != 0 || len(tr.Entries()) != 8 {
			t.Errorf("%v changed %+v, want nothing shown", event.GetExtensionEvent().GetName(), did)
		}
	}
	// A rewind keeps the messages that extensions show, and a later edit still lands on its message.
	if did := tr.Apply(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Rewind{Rewind: &agentv1.Rewind{Messages: 2}}}); did.Cut != 2 ||
		len(tr.Entries()) != 6 {
		t.Fatalf("a rewind to 2 messages cut %d and kept %d entries, want 2 cut and 6 kept", did.Cut, len(tr.Entries()))
	}
	if did := tr.Apply(post("demo", "message-a", "Build passed again.", true)); !slices.Equal(did.Changed, []int{2}) {
		t.Errorf("an edit after the rewind changed %+v, want entry 2", did)
	}
	if did := tr.Apply(post("other", "message-a", "Deploy done.", true)); !slices.Equal(did.Changed, []int{4}) {
		t.Errorf("the other extension's edit after the rewind changed %+v, want entry 4", did)
	}
	shows(&tr, 2, Posted{Extension: "demo", ID: "message-a", Text: "Build passed again.", Edited: true})
	// A copy keeps the messages from before the copy, and applies its own edits in place.
	kept := tr.clone()
	tr.Apply(post("demo", "message-a", "After the copy.", true))
	shows(kept, 2, Posted{Extension: "demo", ID: "message-a", Text: "Build passed again.", Edited: true})
	if did := kept.Apply(post("other", "message-a", "Edited in the copy.", true)); !slices.Equal(did.Changed, []int{4}) {
		t.Errorf("an edit applied to the copy changed %+v, want entry 4", did)
	}
	// Extension events stay out of an opening snapshot, so a snapshot that starts the session over keeps the messages the transcript held.
	// This one sends no message, so each goes to the end once it ended, in order, and an edit still lands on its message.
	tr.Apply(opening("e2", 0, false))
	if did := tr.Apply(closing(false)); did.Added != 3 || len(tr.Entries()) != 3 {
		t.Errorf("the end of a snapshot with no message changed %+v, want the 3 extension messages added back", did)
	}
	if did := tr.Apply(post("demo", "message-a", "After a new snapshot.", true)); did.Added != 0 || !slices.Equal(did.Changed, []int{0}) {
		t.Errorf("an edit after the session started over changed %+v, want entry 0 replaced", did)
	}
	shows(&tr, 0, Posted{Extension: "demo", ID: "message-a", Text: "After a new snapshot.", Edited: true})
	shows(&tr, 1, Posted{Extension: "other", ID: "message-a", Text: "Deploy done.", Edited: true})
	shows(&tr, 2, Posted{Extension: "demo", Text: "No ID."})
	// An edit of a message the transcript never saw shows at the end.
	if did := tr.Apply(post("demo", "message-z", "Edited unseen.", true)); did.Added != 1 || len(tr.Entries()) != 4 {
		t.Errorf("an edit of a message never seen changed %+v, want it added at the end", did)
	}
	shows(&tr, 3, Posted{Extension: "demo", ID: "message-z", Text: "Edited unseen.", Edited: true})
}

// fanOutOutlivesItsReply verifies that the subagents that a reply started in the background stay in the transcript and keep running
// after the reply's turn ended, that they take the progress and tool steps that they send later, and that each one is marked completed
// when it completes.
func fanOutOutlivesItsReply(t *testing.T, _ *journey) {
	var tr Transcript
	subagent := func(event *agentv1.Subagent) *agentv1.WatchResponse {
		return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Subagent{Subagent: event}}
	}
	busy := func(on bool) *agentv1.WatchResponse {
		return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Busy{Busy: on}}
	}
	statuses := func() map[string]string {
		out := map[string]string{}
		for _, agent := range tr.Subagents() {
			out[agent.GetId()] = agent.GetStatus()
		}
		return out
	}
	for _, event := range []*agentv1.WatchResponse{opening("e1", 0, false), closing(false),
		spoke(1, sessionsv1.Role_ROLE_USER, "Review it in parallel."), busy(true),
		subagent(&agentv1.Subagent{Kind: "start", Id: "a1", Goal: "Review auth", Model: "model-a"}),
		subagent(&agentv1.Subagent{Kind: "start", Id: "a2", Goal: "Review UI", Model: "model-a", TaskIndex: 1}),
		{Event: &agentv1.WatchResponse_Turn{Turn: &agentv1.TurnBoundary{TurnId: "t1", UserRow: 1, Exit: "completed"}}}, busy(false)} {
		tr.Apply(event)
	}
	if got := statuses(); len(got) != 2 || got["a1"] != "running" || got["a2"] != "running" || tr.Busy() {
		t.Fatalf("after the reply ended the fan-out is %v (busy %t), want both subagents still running", got, tr.Busy())
	}
	tr.Apply(subagent(&agentv1.Subagent{Kind: "progress", Id: "a1", Text: "[1/2] Read (5)", ToolCount: 5}))
	tr.Apply(subagent(&agentv1.Subagent{Kind: "tool", Id: "a1", Tool: "search", Preview: "auth.go", ToolCount: 6}))
	if first := tr.Subagents()[0]; first.GetId() != "a1" || first.GetStatus() != "running" || first.GetToolCount() != 6 ||
		first.GetTool() != "search" || first.GetGoal() != "Review auth" {
		t.Errorf("after its later steps a1 is %v, want it running with 6 tool calls, its last tool search and its goal", first)
	}
	tr.Apply(subagent(&agentv1.Subagent{Kind: "complete", Id: "a1", Status: "completed", ToolCount: 6}))
	if got := statuses(); got["a1"] != "completed" || got["a2"] != "running" {
		t.Errorf("after a1 completed the fan-out is %v, want a1 completed and a2 still running", got)
	}
	tr.Apply(subagent(&agentv1.Subagent{Kind: "complete", Id: "a2", Status: "completed", ToolCount: 4}))
	if got := statuses(); len(got) != 2 || got["a1"] != "completed" || got["a2"] != "completed" {
		t.Errorf("after both completed the fan-out is %v, want both listed as completed", got)
	}
}

// answerToAReplacedSignIn verifies that a sign-in ends with the last step from the server when a newer sign-in replaced it while its
// answer was on the way: the answer finds the sign-in gone, and the client takes the reason from the last step, not from the refusal
// that the answer got.
func answerToAReplacedSignIn(t *testing.T, j *journey) {
	stub := &replacingSignIn{flow: "flow-replaced", words: "A newer sign-in to this provider replaced this one.",
		answers: make(chan *providerv1.AnswerSignInRequest, 1), taken: make(chan struct{})}
	far := remoteServing(t, "secret-password-c02b-signin", listing{names: []string{"default"}}, stub)
	c, err := Remote(j.ctx, far.link(t), ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	questions := make(chan SignInQuestion, 4)
	_, err = c.SignIn(j.ctx, SignInOptions{Spec: "acme", Browser: BrowserOnServer,
		Ask: func(_ context.Context, question SignInQuestion) (string, error) {
			questions <- question
			return "eu", nil
		}})
	failed, ok := errors.AsType[*SignInError](err)
	if !ok || failed.Failure != providerv1.SignInFailure_SIGN_IN_FAILURE_REPLACED || failed.Error() != stub.words ||
		strings.Contains(err.Error(), "no longer active") {
		t.Errorf("SignIn() = %v, want the server's last step that says a newer sign-in replaced it", err)
	}
	select {
	case question := <-questions:
		if question != (SignInQuestion{Text: "Region"}) {
			t.Errorf("the sign-in asked %+v, want the Region question", question)
		}
	default:
		t.Error("the sign-in never asked its question")
	}
	select {
	case answer := <-stub.answers:
		if answer.GetId() != stub.flow || answer.GetQuestion() != 1 || answer.GetText() != "eu" {
			t.Errorf("the sign-in sent the answer %v, want eu to question 1 under the ID %s", answer, stub.flow)
		}
	default:
		t.Error("the sign-in never sent its answer")
	}
}

// replacingSignIn is a ProviderService with a sign-in that asks one question, and that a newer sign-in replaces while the answer is on
// the way, like a sign-in on a real server: the answer finds the sign-in gone (NotFound), and then the sign-in's stream ends with the
// step that says a newer sign-in replaced it.
type replacingSignIn struct {
	providerv1connect.UnimplementedProviderServiceHandler
	// flow is the sign-in's ID, and words are what its last step says
	flow, words string
	// answers receives the answer that reaches the sign-in, and taken closes when that answer arrives
	answers chan *providerv1.AnswerSignInRequest
	taken   chan struct{}
	once    sync.Once
}

func (r *replacingSignIn) Mount(services *connect.Server) {
	providerv1connect.RegisterProviderServiceHandler(services, r)
}

// StartSignIn sends the sign-in's ID and its question, waits for the answer, and ends with the step that says a newer sign-in replaced it.
func (r *replacingSignIn) StartSignIn(ctx context.Context, _ *providerv1.StartSignInRequest,
	stream providerv1connect.ProviderServiceStartSignInServerStream) error {
	for _, step := range []*providerv1.SignInStep{{Id: r.flow}, {Id: r.flow, Ask: "Region", Question: 1}} {
		if err := stream.Send(step); err != nil {
			return err
		}
	}
	select {
	case <-r.taken:
	case <-ctx.Done():
		return ctx.Err()
	}
	return stream.Send(&providerv1.SignInStep{Id: r.flow, Done: true, Failure: providerv1.SignInFailure_SIGN_IN_FAILURE_REPLACED,
		Error: r.words, Advice: []string{r.words}})
}

// AnswerSignIn keeps the first answer and finds the sign-in gone, like a server after a newer sign-in replaced the sign-in.
func (r *replacingSignIn) AnswerSignIn(_ context.Context, request *providerv1.AnswerSignInRequest) (*providerv1.AnswerSignInResponse,
	error) {
	r.once.Do(func() {
		r.answers <- request
		close(r.taken)
	})
	return nil, connect.NewError(connect.CodeNotFound, "Sign-in flow is no longer active.")
}
