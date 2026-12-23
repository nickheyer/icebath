package client

import (
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/backup/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/botdesktop/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/debug/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/diagnostics/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/install/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/memory/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/migrate/v1"
	optionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/options/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/packages/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/peers/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/bitwarden/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/bots/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/checkpoints/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/codexappserver/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/design/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/diskcleanup/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/generate/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/googlemeet/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/hooks/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/llamacpp/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/nemorelay/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/onepassword/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/pet/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/teamspipeline/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/worktrees/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/runner/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/security/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/setup/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/status/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/trajectories/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/update/v1"
	_ "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/vault/v1"
)

// specOf returns the spec a generated Connect client gives a call of method, the full name of a method linked into this test.
func specOf(t *testing.T, method string) connect.Spec {
	t.Helper()
	found, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(method))
	if err != nil {
		t.Fatalf("method %s is not linked into the test: %v", method, err)
	}
	md, ok := found.(protoreflect.MethodDescriptor)
	if !ok {
		t.Fatalf("%s names a %T, not a method", method, found)
	}
	return described(md)
}

// described returns the spec of md as the generated Connect clients build it: its stream type, its idempotency level, its schema and
// its procedure path.
func described(md protoreflect.MethodDescriptor) connect.Spec {
	spec := connect.Spec{Schema: md, Procedure: "/" + string(md.Parent().FullName()) + "/" + string(md.Name())}
	switch {
	case md.IsStreamingClient() && md.IsStreamingServer():
		spec.StreamType = connect.StreamTypeBidi
	case md.IsStreamingClient():
		spec.StreamType = connect.StreamTypeClient
	case md.IsStreamingServer():
		spec.StreamType = connect.StreamTypeServer
	}
	if options, ok := md.Options().(*descriptorpb.MethodOptions); ok {
		switch options.GetIdempotencyLevel() {
		case descriptorpb.MethodOptions_NO_SIDE_EFFECTS:
			spec.IdempotencyLevel = connect.IdempotencyNoSideEffects
		case descriptorpb.MethodOptions_IDEMPOTENT:
			spec.IdempotencyLevel = connect.IdempotencyIdempotent
		}
	}
	return spec
}

// icebathMethods calls visit with every method of every icebath service linked into the test.
func icebathMethods(visit func(md protoreflect.MethodDescriptor)) {
	protoregistry.GlobalFiles.RangeFiles(func(file protoreflect.FileDescriptor) bool {
		if !strings.HasPrefix(string(file.Package()), "icebath.") {
			return true
		}
		for i := range file.Services().Len() {
			methods := file.Services().Get(i).Methods()
			for j := range methods.Len() {
				visit(methods.Get(j))
			}
		}
		return true
	})
}

// TestEachClassWaitsAsItShould verifies timeout and idle-probe windows for Prompt, Long, and Stream calls.
func TestEachClassWaitsAsItShould(t *testing.T) {
	install := specOf(t, "icebath.extensions.v1.ExtensionService.Install")
	streamedInstall := install
	streamedInstall.StreamType = connect.StreamTypeServer
	for _, c := range []struct {
		name string
		spec connect.Spec
		want Class
	}{
		{"install", install, Long},
		{"list", specOf(t, "icebath.extensions.v1.ExtensionService.List"), Prompt},
		{"watch", specOf(t, "icebath.plugins.agent.v1.AgentService.Watch"), Stream},
		// Streaming overrides any method option.
		{"streamed install", streamedInstall, Stream},
		{"no schema", connect.Spec{StreamType: connect.StreamTypeUnary, Procedure: "/elsewhere.Service/Anything"}, Prompt},
		{"another schema", connect.Spec{StreamType: connect.StreamTypeUnary, Procedure: "/elsewhere.Service/Anything",
			Schema: "openapi"}, Prompt},
	} {
		if got := Of(c.spec); got != c.want {
			t.Errorf("Of(%s %s) = %d, want %d", c.name, c.spec.Procedure, got, c.want)
		}
	}
	for _, c := range []struct {
		class           Class
		wait            time.Duration
		deadline, quiet time.Duration
	}{
		{Prompt, 2 * time.Minute, 2 * time.Minute, 0},
		{Prompt, 0, 0, 0},
		{Prompt, time.Second, Least, 0},
		{Prompt, -time.Second, 0, 0},
		{Long, 2 * time.Minute, 0, 0},
		{Long, 0, 0, 0},
		{Stream, 2 * time.Minute, 0, 2 * time.Minute},
		{Stream, time.Second, 0, Least},
		{Stream, 0, 0, 0},
	} {
		if got := Deadline(c.class, c.wait); got != c.deadline {
			t.Errorf("Deadline(%d, %s) = %s, want %s", c.class, c.wait, got, c.deadline)
		}
		if got := Quiet(c.class, c.wait); got != c.quiet {
			t.Errorf("Quiet(%d, %s) = %s, want %s", c.class, c.wait, got, c.quiet)
		}
	}
}

// TestAWindowSetsItsOwnLiveness verifies that the quiet wait and the ping wait a window sets replace the request wait and PingAnswer for
// its streams, that a window that sets none keeps them, that only streams are probed, and that the longest pause between two looks at a
// restarting server is the window's own or RestartLook.
func TestAWindowSetsItsOwnLiveness(t *testing.T) {
	fixed := func(wait time.Duration) func() time.Duration { return func() time.Duration { return wait } }
	for _, c := range []struct {
		name          string
		quiet, answer func() time.Duration
		class         Class
		wait          time.Duration
		wantQuiet     time.Duration
		wantAnswer    time.Duration
	}{
		{"none set", nil, nil, Stream, 2 * time.Minute, 2 * time.Minute, PingAnswer},
		{"none set, a short wait", nil, nil, Stream, time.Second, Least, PingAnswer},
		{"none set, no limit", nil, nil, Stream, 0, 0, PingAnswer},
		{"both set", fixed(200 * time.Millisecond), fixed(300 * time.Millisecond), Stream, 2 * time.Minute, 200 * time.Millisecond,
			300 * time.Millisecond},
		{"quiet set, no limit", fixed(time.Second), nil, Stream, 0, time.Second, PingAnswer},
		{"quiet off", fixed(0), nil, Stream, 2 * time.Minute, 0, PingAnswer},
		{"answer not positive", nil, fixed(-time.Second), Stream, 2 * time.Minute, 2 * time.Minute, PingAnswer},
		{"a prompt call", fixed(time.Second), fixed(time.Second), Prompt, 2 * time.Minute, 0, 0},
		{"a long call", fixed(time.Second), fixed(time.Second), Long, 2 * time.Minute, 0, 0},
	} {
		id := NewIdentity("")
		id.Liveness(c.quiet, c.answer)
		if quiet, answer := id.lively(c.class, c.wait); quiet != c.wantQuiet || answer != c.wantAnswer {
			t.Errorf("%s: lively(%d, %s) = %s, %s, want %s, %s", c.name, c.class, c.wait, quiet, answer, c.wantQuiet, c.wantAnswer)
		}
	}
	if quiet, answer := (*Identity)(nil).lively(Stream, time.Minute); quiet != time.Minute || answer != PingAnswer {
		t.Errorf("a nil identity streams quiet for %s with a ping wait of %s, want a minute and %s", quiet, answer, PingAnswer)
	}
	id := NewIdentity("")
	if got := id.restartLooks(); got != RestartLook {
		t.Errorf("a window that sets no restart look pauses up to %s, want %s", got, RestartLook)
	}
	id.Looks(100 * time.Millisecond)
	if got := id.restartLooks(); got != 100*time.Millisecond {
		t.Errorf("a window that sets a restart look of 100ms pauses up to %s", got)
	}
	id.Looks(0)
	if got := id.restartLooks(); got != RestartLook {
		t.Errorf("a window that sets its restart look back to zero pauses up to %s, want %s", got, RestartLook)
	}
}

// TestTheLongCallsAreWellFormed verifies that the method option that marks a call long is set only on unary methods, where a client
// would otherwise give the call a deadline, and that the calls that run for minutes carry it.
func TestTheLongCallsAreWellFormed(t *testing.T) {
	marked := 0
	icebathMethods(func(md protoreflect.MethodDescriptor) {
		class, _ := proto.GetExtension(md.Options(), optionsv1.E_Call).(optionsv1.CallClass)
		if class != optionsv1.CallClass_CALL_CLASS_LONG {
			return
		}
		marked++
		if md.IsStreamingClient() || md.IsStreamingServer() {
			t.Errorf("%s streams, so it is never given a deadline, but it is marked as a long call", md.FullName())
		}
	})
	long := []string{
		"icebath.extensions.v1.ExtensionService.Install",
		"icebath.backup.v1.BackupService.Snapshot",
		"icebath.update.v1.UpdateService.Command",
		"icebath.plugins.llamacpp.v1.LocalModelsService.Refresh",
		"icebath.profile.v1.ProfileService.Import",
		"icebath.sessions.v1.SessionService.Export",
		"icebath.runner.v1.RunnerService.Wait",
		"icebath.plugins.agent.v1.AgentService.Command",
		"icebath.plugins.agent.v1.AgentService.Call",
		"icebath.extensions.v1.ExtensionService.UpdateAll",
		"icebath.extensions.v1.ExtensionService.ShowPack",
		"icebath.extensions.v1.ExtensionService.RemovePack",
		"icebath.extensions.v1.ExtensionService.RefreshSignIn",
		"icebath.setup.v1.SetupService.ApplyBlank",
		"icebath.setup.v1.SetupService.Reset",
		"icebath.status.v1.StatusService.Report",
		"icebath.speech.v1.SpeechService.Transcribe",
		"icebath.setup.v1.ChatAppsService.Install",
		"icebath.diagnostics.v1.DiagnosticsService.CpuProfile",
	}
	for _, method := range long {
		if Of(specOf(t, method)) != Long {
			t.Errorf("%s should be classified as Long", method)
		}
	}
	if marked < len(long) {
		t.Errorf("found %d methods marked long among the linked services, want at least the %d named here", marked, len(long))
	}
}

// TestOnlyReadsGoAgainUnsaid verifies Repeatable for read-only and idempotent calls, that a request with a request id is offered
// again without a warning, and TimedOut.Said for calls that change something.
func TestOnlyReadsGoAgainUnsaid(t *testing.T) {
	for _, c := range []struct {
		procedure string
		level     connect.IdempotencyLevel
		want      bool
	}{
		{"/icebath.sessions.v1.SessionService/List", connect.IdempotencyNoSideEffects, true},
		{"/icebath.sessions.v1.SessionService/Delete", connect.IdempotencyIdempotent, true},
		{"/icebath.plugins.agent.v1.AgentService/Send", connect.IdempotencyUnknown, false},
		{"nonsense", connect.IdempotencyUnknown, false},
	} {
		if got := Repeatable(connect.Spec{Procedure: c.procedure, IdempotencyLevel: c.level}); got != c.want {
			t.Errorf("Repeatable(%s at %s) = %v, want %v", c.procedure, c.level, got, c.want)
		}
	}
	create := specOf(t, "icebath.sessions.v1.SessionService.Create")
	create.IdempotencyLevel = connect.IdempotencyUnknown
	unkeyed := (&prompted{spec: create, deadline: time.Minute, request: &sessionsv1.CreateRequest{}}).unanswered()
	if !unkeyed.Changes {
		t.Error("a create without a request id timed out with Changes unset, want the warning to check the change")
	}
	keyedCreate := (&prompted{spec: create, deadline: time.Minute, request: &sessionsv1.CreateRequest{RequestId: "request-a"}}).unanswered()
	if keyedCreate.Changes {
		t.Error("a create with a request id timed out with Changes set, want it offered again without a warning")
	}
	// Create is idempotent through its request id alone, so its own level does not clear a request that carries none.
	marked := specOf(t, "icebath.sessions.v1.SessionService.Create")
	if bare := (&prompted{spec: marked, deadline: time.Minute, request: &sessionsv1.CreateRequest{}}).unanswered(); !bare.Changes {
		t.Error("a create marked idempotent timed out without a request id and with Changes unset, want the warning")
	}
	if kept := (&prompted{spec: marked, deadline: time.Minute, request: &sessionsv1.CreateRequest{RequestId: "request-a"}}).unanswered(); kept.Changes {
		t.Error("a create marked idempotent timed out with a request id and with Changes set, want it offered again without a warning")
	}
	if read := (&prompted{spec: specOf(t, "icebath.sessions.v1.SessionService.List"), deadline: time.Minute,
		request: &sessionsv1.ListRequest{}}).unanswered(); read.Changes {
		t.Error("a read timed out with Changes set, want it offered again without a warning")
	}
	changed := (&TimedOut{Procedure: "/icebath.sessions.v1.SessionService/Delete", Wait: time.Minute, Changes: true}).Said()
	if changed != "Session delete timed out after 1 minute. Check whether the change took effect before retrying." {
		t.Errorf("TimedOut.Said() = %q", changed)
	}
}

// TestCallsAreSaidInWords verifies Title formatting and TimedOut/Silent error strings.
func TestCallsAreSaidInWords(t *testing.T) {
	for procedure, want := range map[string]string{
		"/icebath.sessions.v1.SessionService/List":                 "Session list",
		"/icebath.plugins.llamacpp.v1.LocalModelsService/Download": "Local models download",
		"/icebath.extensions.v1.ExtensionService/CheckUpdates":     "Extension check updates",
		"/icebath.plugins.onepassword.v1.OnePasswordService/Setup": "One password setup",
		"/icebath.plugins.mcp.v1.McpService/CallTool":              "Mcp call tool",
		"nonsense": "nonsense",
	} {
		if got := Title(procedure); got != want {
			t.Errorf("Title(%s) = %q, want %q", procedure, got, want)
		}
	}
	timed := (&TimedOut{Procedure: "/icebath.sessions.v1.SessionService/List", Wait: 2 * time.Minute}).Error()
	if !strings.HasPrefix(timed, "Session list timed out after 2 minutes.") {
		t.Errorf("TimedOut.Error() = %q", timed)
	}
	silent := (&Silent{Procedure: "/icebath.plugins.agent.v1.AgentService/Watch", Wait: 90 * time.Second}).Error()
	if !strings.HasPrefix(silent, "Agent watch was idle for 90 seconds") {
		t.Errorf("Silent.Error() = %q", silent)
	}
}

// TestRestartableNamesSessionOpens verifies Restartable matches only the RPCs that open a session or read one from the shared store.
func TestRestartableNamesSessionOpens(t *testing.T) {
	opens := []string{
		"icebath.sessions.v1.SessionService.Branch",
		"icebath.sessions.v1.SessionService.Continue",
		"icebath.sessions.v1.SessionService.Create",
		"icebath.sessions.v1.SessionService.Expand",
		"icebath.sessions.v1.SessionService.Get",
		"icebath.sessions.v1.SessionService.Jump",
		"icebath.sessions.v1.SessionService.Lost",
		"icebath.sessions.v1.SessionService.Page",
		"icebath.sessions.v1.SessionService.Prompts",
		"icebath.sessions.v1.SessionService.Recap",
		"icebath.sessions.v1.SessionService.Resolve",
		"icebath.sessions.v1.SessionService.Stored",
		"icebath.sessions.v1.SessionService.Timeline",
	}
	for _, method := range opens {
		if !Restartable(specOf(t, method)) {
			t.Errorf("Restartable(%s) = false, want true", method)
		}
	}
	if Restartable(specOf(t, "icebath.sessions.v1.SessionService.Delete")) {
		t.Error("Restartable(SessionService.Delete) = true, want false")
	}
	if Restartable(connect.Spec{StreamType: connect.StreamTypeUnary, Procedure: "/icebath.sessions.v1.SessionService/Create"}) {
		t.Error("Restartable of a spec with no schema = true, want false")
	}
	var marked []string
	icebathMethods(func(md protoreflect.MethodDescriptor) {
		if Restartable(described(md)) {
			marked = append(marked, string(md.FullName()))
		}
	})
	slices.Sort(marked)
	if !slices.Equal(marked, opens) {
		t.Errorf("restartable methods = %v, want only the session opens %v", marked, opens)
	}
}
