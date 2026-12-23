package failure

import (
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// Fixed moment and location the words tests write times in: noon UTC, which reads as 14:00 two hours east.
var (
	testNow = time.Date(2026, time.March, 10, 12, 0, 0, 0, time.UTC)
	testLoc = time.FixedZone("UTC+2", 2*60*60)
)

// kindsOf returns the kind of each remedy, in order.
func kindsOf(remedies []*agentv1.Remedy) []agentv1.RemedyKind {
	kinds := make([]agentv1.RemedyKind, len(remedies))
	for i, remedy := range remedies {
		kinds[i] = remedy.Kind
	}
	return kinds
}

// wellFormed reports a remedy whose label is empty or ends a sentence, whose about is not a sentence, or whose line is not a slash
// command.
func wellFormed(t *testing.T, name string, remedies []*agentv1.Remedy) {
	t.Helper()
	for _, remedy := range remedies {
		if remedy.Label == "" || strings.HasSuffix(remedy.Label, ".") {
			t.Errorf("%s: remedy %s has the label %q, want a short label without a period", name, remedy.Kind, remedy.Label)
		}
		if !strings.HasSuffix(remedy.About, ".") {
			t.Errorf("%s: remedy %s says %q, want a whole sentence", name, remedy.Kind, remedy.About)
		}
		if remedy.Line != "" && (!strings.HasPrefix(remedy.Line, "/") || remedy.Line != strings.TrimSpace(remedy.Line)) {
			t.Errorf("%s: remedy %s has the line %q, want a slash command", name, remedy.Kind, remedy.Line)
		}
	}
}

// TestWordsSayWhatFailedAndWhy verifies the failure sentence takes the failure's own words first, then the reason's label, then the
// reason's clause, then the layer's words, and adds the reset clock in the given location, where the key is read from and whether
// sending it again can succeed.
func TestWordsSayWhatFailedAndWhy(t *testing.T) {
	t.Parallel()
	const again = " Sending it again fails the same way until this is fixed."
	for _, c := range []struct {
		name    string
		surface Surface
		want    string
	}{
		{"own words", Surface{Layer: LayerProvider, Code: codeInvalidProvider, Provider: "acme", Title: "Acme", Model: "model-a",
			Message: "the provider acme is not in this profile"},
			"The reply on model-a at Acme failed. The provider acme is not in this profile." + again},
		{"own words on one clean line", Surface{Layer: LayerGateway, Code: string(Persistence), Retryable: true,
			Message: "line one\nline two\x1b[31m"}, "The reply failed. Line one line two."},
		{"label", Surface{Layer: LayerProvider, Code: string(provider.ReasonGuardrail), Provider: "acme", Title: "Acme", Model: "model-a"},
			"The reply on model-a at Acme failed. The provider's prompt injection guard refused this request." + again},
		{"clause", Surface{Layer: LayerProvider, Code: string(provider.ReasonContextOverflow), Model: "model-a"},
			"The reply on model-a failed because the session's request grew too large for the model." + again},
		{"clause of a loop code", Surface{Layer: LayerProvider, Code: string(Truncated), Retryable: true, Provider: "acme", Title: "Acme",
			Model: "model-a"}, "The reply on model-a at Acme failed because the model's reply was cut off at its output limit before it finished."},
		{"provider ID without a title", Surface{Layer: LayerProvider, Code: string(provider.ReasonOverloaded), Retryable: true,
			Provider: "acme"}, "The reply at acme failed because the provider is overloaded right now."},
		{"future reset", Surface{Layer: LayerProvider, Code: string(provider.ReasonRateLimit), Retryable: true, Provider: "acme",
			Title: "Acme", Model: "model-a", Resets: testNow.Add(65 * time.Minute)},
			"The reply on model-a at Acme failed because the provider is limiting how many requests you can send. Acme takes requests " +
				"again at 15:05."},
		{"future reset without a provider", Surface{Layer: LayerProvider, Code: string(provider.ReasonOverloaded), Retryable: true,
			Resets: testNow.Add(2 * time.Minute)},
			"The reply failed because the provider is overloaded right now. The provider takes requests again at 14:02."},
		{"past reset of a limit", Surface{Layer: LayerBilling, Code: string(provider.ReasonBilling), Provider: "acme", Title: "Acme",
			Resets: testNow.Add(-30 * time.Minute)},
			"The reply at Acme failed because the account has reached its usage or credit limit. The limit at Acme reset at 13:30." + again},
		{"past reset of another failure", Surface{Layer: LayerProvider, Code: string(provider.ReasonOverloaded), Retryable: true,
			Provider: "acme", Title: "Acme", Resets: testNow.Add(-30 * time.Minute)},
			"The reply at Acme failed because the provider is overloaded right now."},
		{"reset on another day", Surface{Layer: LayerProvider, Code: string(provider.ReasonRateLimit), Retryable: true, Provider: "acme",
			Title: "Acme", Resets: testNow.Add(26 * time.Hour)},
			"The reply at Acme failed because the provider is limiting how many requests you can send. Acme takes requests again at " +
				"Wednesday 16:00."},
		{"key env", Surface{Layer: LayerAuth, Code: string(provider.ReasonAuth), Provider: "acme", Title: "Acme", Model: "model-a",
			Auth: authKey, KeyEnv: "ACME_API_KEY"},
			"The reply on model-a at Acme failed because the provider did not accept the account. The key is read from ACME_API_KEY." + again},
		{"key env of a sign-in", Surface{Layer: LayerAuth, Code: string(provider.ReasonAuth), Provider: "acme", Title: "Acme",
			Auth: authSignIn, KeyEnv: "ACME_API_KEY"}, "The reply at Acme failed because the provider did not accept the account." + again},
		{"disk layer", Surface{Layer: LayerDisk}, "The reply failed. The disk that holds the sessions is full. Free some disk space." + again},
		{"streaming layer", Surface{Layer: LayerStreaming, Retryable: true, Provider: "acme", Title: "Acme"},
			"The reply at Acme failed. The connection dropped while the reply was streaming."},
		{"endpoint layer", Surface{Layer: LayerEndpoint, Retryable: true, Provider: "acme", Title: "Acme"},
			"The reply at Acme failed. icebath could not reach the server address set for Acme."},
		{"endpoint layer without a provider", Surface{Layer: LayerEndpoint, Retryable: true},
			"The reply failed. icebath could not reach the server address set for the provider."},
		{"auth layer", Surface{Layer: LayerAuth, Provider: "acme", Title: "Acme"},
			"The reply at Acme failed. Acme did not accept the account." + again},
		{"billing layer", Surface{Layer: LayerBilling, Provider: "acme", Title: "Acme"},
			"The reply at Acme failed. The account at Acme has no credit or usage left." + again},
		{"billing layer without a provider", Surface{Layer: LayerBilling},
			"The reply failed. The account has no credit or usage left." + again},
		{"gateway layer", Surface{Layer: LayerGateway, Code: string(Host), Retryable: true},
			"The reply failed. icebath hit an internal error while running the reply."},
		{"provider layer", Surface{Layer: LayerProvider, Code: "odd_code", Retryable: true, Provider: "acme", Title: "Acme"},
			"The reply at Acme failed. Acme did not answer."},
		{"provider layer without a provider", Surface{Layer: LayerProvider, Code: "odd_code", Retryable: true},
			"The reply failed. The provider did not answer."},
	} {
		if got := c.surface.Words(testNow, testLoc); got != c.want {
			t.Errorf("%s: Words() = %q, want %q", c.name, got, c.want)
		}
	}
	at := testNow.Add(65 * time.Minute)
	limited := Surface{Layer: LayerProvider, Code: string(provider.ReasonRateLimit), Retryable: true, Resets: at}
	if got, want := limited.Words(testNow, nil), clock(at, testNow, time.Local); !strings.Contains(got, " takes requests again at "+want+".") {
		t.Errorf("Words() with no location = %q, want the reset at %s in the server's local time", got, want)
	}
}

// TestRemediesFollowTheFailure verifies each failure offers its recovery actions in order, each with the slash command that performs
// it and the provider it concerns.
func TestRemediesFollowTheFailure(t *testing.T) {
	t.Parallel()
	resets := testNow.Add(65 * time.Minute)
	limited := Surface{Layer: LayerProvider, Code: string(provider.ReasonRateLimit), Retryable: true, Provider: "acme", Title: "Acme",
		Model: "model-a", Resets: resets}
	remedies := limited.Remedies(testNow, testLoc)
	if got, want := kindsOf(remedies), []agentv1.RemedyKind{agentv1.RemedyKind_REMEDY_KIND_RETRY_AT, agentv1.RemedyKind_REMEDY_KIND_RETRY,
		agentv1.RemedyKind_REMEDY_KIND_PICK_MODEL}; !slices.Equal(got, want) {
		t.Fatalf("remedies of a rate limit with a known reset = %v, want %v", got, want)
	}
	if first := remedies[0]; first.Label != "Send it again at 15:05" || first.Provider != "acme" || first.Line != "" ||
		!first.At.AsTime().Equal(resets) {
		t.Errorf("the scheduled retry = %+v, want it labeled with 15:05, waiting for the reset at acme, with no line", first)
	}
	if remedies[1].Line != "/retry" || remedies[2].Line != "/model" {
		t.Errorf("the retry and model lines = %q, %q, want /retry and /model", remedies[1].Line, remedies[2].Line)
	}
	wellFormed(t, "rate limit", remedies)
	for _, c := range []struct {
		name    string
		surface Surface
		want    []agentv1.RemedyKind
		lines   []string
	}{
		{"rate limit with a past reset", Surface{Layer: LayerProvider, Code: string(provider.ReasonRateLimit), Retryable: true,
			Provider: "acme", Resets: testNow.Add(-time.Minute)},
			[]agentv1.RemedyKind{agentv1.RemedyKind_REMEDY_KIND_RETRY, agentv1.RemedyKind_REMEDY_KIND_PICK_MODEL}, []string{"/retry", "/model"}},
		{"rate limit with a reset and no provider", Surface{Layer: LayerProvider, Code: string(provider.ReasonRateLimit), Retryable: true,
			Resets: resets},
			[]agentv1.RemedyKind{agentv1.RemedyKind_REMEDY_KIND_RETRY, agentv1.RemedyKind_REMEDY_KIND_PICK_MODEL}, []string{"/retry", "/model"}},
		{"sign-in refused", Surface{Layer: LayerAuth, Code: string(provider.ReasonAuthPermanent), Provider: "acme", Title: "Acme",
			Auth: authSignIn}, []agentv1.RemedyKind{agentv1.RemedyKind_REMEDY_KIND_SIGN_IN, agentv1.RemedyKind_REMEDY_KIND_PICK_MODEL},
			[]string{"/providers acme", "/model"}},
		{"key refused", Surface{Layer: LayerAuth, Code: string(provider.ReasonAuth), Provider: "acme", Title: "Acme", Auth: authKey,
			KeyEnv: "ACME_API_KEY"}, []agentv1.RemedyKind{agentv1.RemedyKind_REMEDY_KIND_CHANGE_KEY, agentv1.RemedyKind_REMEDY_KIND_PICK_MODEL},
			[]string{"/providers acme", "/model"}},
		{"no provider", Surface{Layer: LayerAuth, Code: string(provider.ReasonAuthPermanent), Model: "model-a",
			Message: "No provider is connected."},
			[]agentv1.RemedyKind{agentv1.RemedyKind_REMEDY_KIND_CONNECT_PROVIDER, agentv1.RemedyKind_REMEDY_KIND_PICK_MODEL},
			[]string{"/providers", "/model"}},
		{"billing", Surface{Layer: LayerBilling, Code: string(provider.ReasonBilling), Provider: "acme", Title: "Acme"},
			[]agentv1.RemedyKind{agentv1.RemedyKind_REMEDY_KIND_ADD_CREDIT, agentv1.RemedyKind_REMEDY_KIND_PICK_MODEL},
			[]string{"/providers acme", "/model"}},
		{"endpoint", Surface{Layer: LayerEndpoint, Code: string(provider.ReasonTimeout), Retryable: true, Provider: "local",
			Title: "Local"}, []agentv1.RemedyKind{agentv1.RemedyKind_REMEDY_KIND_RETRY, agentv1.RemedyKind_REMEDY_KIND_CHECK_ENDPOINT,
			agentv1.RemedyKind_REMEDY_KIND_PICK_MODEL}, []string{"/retry", "/providers local", "/model"}},
		{"context overflow", Surface{Layer: LayerProvider, Code: string(provider.ReasonContextOverflow), Provider: "acme", Title: "Acme",
			Model: "model-a"}, []agentv1.RemedyKind{agentv1.RemedyKind_REMEDY_KIND_COMPRESS, agentv1.RemedyKind_REMEDY_KIND_NEW_SESSION,
			agentv1.RemedyKind_REMEDY_KIND_PICK_MODEL}, []string{"/compress", "/new", "/model"}},
		{"payload too large", Surface{Layer: LayerProvider, Code: string(provider.ReasonPayloadTooLarge), Provider: "acme"},
			[]agentv1.RemedyKind{agentv1.RemedyKind_REMEDY_KIND_COMPRESS, agentv1.RemedyKind_REMEDY_KIND_NEW_SESSION,
				agentv1.RemedyKind_REMEDY_KIND_PICK_MODEL}, []string{"/compress", "/new", "/model"}},
		{"reasoning effort refused", Surface{Layer: LayerProvider, Code: string(provider.ReasonReasoningConfig), Provider: "acme"},
			[]agentv1.RemedyKind{agentv1.RemedyKind_REMEDY_KIND_CHOOSE_EFFORT, agentv1.RemedyKind_REMEDY_KIND_PICK_MODEL},
			[]string{"/reasoning", "/model"}},
		{"provider gone", Surface{Layer: LayerProvider, Code: codeInvalidProvider, Provider: "gone",
			Message: "The provider gone is not in this profile."},
			[]agentv1.RemedyKind{agentv1.RemedyKind_REMEDY_KIND_OPEN_PROVIDERS, agentv1.RemedyKind_REMEDY_KIND_PICK_MODEL},
			[]string{"/providers", "/model"}},
		{"gateway", Surface{Layer: LayerGateway, Code: string(Loop), Retryable: true, Provider: "acme"},
			[]agentv1.RemedyKind{agentv1.RemedyKind_REMEDY_KIND_RETRY, agentv1.RemedyKind_REMEDY_KIND_RUN_DOCTOR}, []string{"/retry", "/doctor"}},
		{"disk", Surface{Layer: LayerDisk, Code: codeDiskFull}, []agentv1.RemedyKind{agentv1.RemedyKind_REMEDY_KIND_RUN_DOCTOR},
			[]string{"/doctor"}},
	} {
		remedies := c.surface.Remedies(testNow, testLoc)
		if got := kindsOf(remedies); !slices.Equal(got, c.want) {
			t.Errorf("%s: remedies = %v, want %v", c.name, got, c.want)
			continue
		}
		for i, remedy := range remedies {
			if remedy.Line != c.lines[i] {
				t.Errorf("%s: remedy %s has the line %q, want %q", c.name, remedy.Kind, remedy.Line, c.lines[i])
			}
		}
		wellFormed(t, c.name, remedies)
	}
	signIn := Surface{Layer: LayerAuth, Code: string(provider.ReasonAuth), Provider: "acme", Title: "Acme", Auth: authSignIn}
	if remedy := signIn.Remedies(testNow, testLoc)[0]; remedy.Provider != "acme" || remedy.Label != "Sign in to Acme again" {
		t.Errorf("the sign-in remedy = %+v, want it for acme, labeled with the provider's title", remedy)
	}
}

// TestProtoCarriesTheWordsAndRemedies verifies the wire failure always carries the failure's words and remedies.
func TestProtoCarriesTheWordsAndRemedies(t *testing.T) {
	t.Parallel()
	s := Surface{Layer: LayerProvider, Code: string(provider.ReasonRateLimit), Retryable: true, Provider: "acme", Title: "Acme",
		Model: "model-a", Resets: testNow.Add(65 * time.Minute)}
	failure := s.Proto(testNow, testLoc)
	if failure.Message != s.Words(testNow, testLoc) || failure.Message == "" {
		t.Errorf("Proto().Message = %q, want the failure's words", failure.Message)
	}
	if got, want := kindsOf(failure.Remedies), kindsOf(s.Remedies(testNow, testLoc)); !slices.Equal(got, want) {
		t.Errorf("Proto().Remedies = %v, want %v", got, want)
	}
	if !failure.Resets.AsTime().Equal(s.Resets) || failure.Code != s.Code || failure.ProviderTitle != "Acme" {
		t.Errorf("Proto() = %+v, want the reset, code and title of the failure", failure)
	}
	if empty := (Surface{}).Proto(testNow, testLoc); empty.Message == "" || empty.Resets != nil {
		t.Errorf("Proto() of an empty failure = %+v, want words and no reset", empty)
	}
}

// TestSignInWordsSayWhoNeedsASignIn verifies the sign-in sentence names the provider, why the sign-in failed and the fallback that
// failed too, and its one remedy signs in to the provider.
func TestSignInWordsSayWhoNeedsASignIn(t *testing.T) {
	t.Parallel()
	event := &agentv1.SignIn{Provider: "acme", ProviderTitle: "Acme", Why: "the refresh token expired", Fallback: "model-b on Other"}
	if got, want := SignInWords(event), "Acme needs you to sign in again. Sign-in failed: the refresh token expired. Fallback model-b "+
		"on Other also failed."; got != want {
		t.Errorf("SignInWords() = %q, want %q", got, want)
	}
	if got, want := SignInWords(&agentv1.SignIn{Provider: "acme"}), "acme needs you to sign in again."; got != want {
		t.Errorf("SignInWords() without a title = %q, want %q", got, want)
	}
	remedies := SignInRemedies(event)
	if len(remedies) != 1 || remedies[0].Kind != agentv1.RemedyKind_REMEDY_KIND_SIGN_IN || remedies[0].Provider != "acme" ||
		remedies[0].Line != "/providers acme" || remedies[0].Label != "Sign in to Acme" {
		t.Errorf("SignInRemedies() = %v, want one sign-in to acme", remedies)
	}
	wellFormed(t, "sign-in", remedies)
	if remedies := SignInRemedies(&agentv1.SignIn{}); remedies != nil {
		t.Errorf("SignInRemedies() without a provider = %v, want none", remedies)
	}
	if got := SignInWords(&agentv1.SignIn{}); got != "The provider needs you to sign in again." {
		t.Errorf("SignInWords() without a provider = %q", got)
	}
}

// TestExhaustedWordsOfferEveryWayOut verifies the account-limit sentence names the account without a doubled "account", gives the
// reason and the reset in the given location, and the remedies switch to each ready account, wait, retry, rotate and add an account.
func TestExhaustedWordsOfferEveryWayOut(t *testing.T) {
	t.Parallel()
	resets := testNow.Add(2 * time.Hour)
	event := &agentv1.AccountExhausted{Provider: "acme", ProviderTitle: "Acme", Account: &agentv1.Account{Id: "a1", Name: "Account work"},
		Reason: "the daily quota ran out", Resets: timestamppb.New(resets), Rotation: true,
		Ready: []*agentv1.Account{{Id: "a2", Name: "home"}, {Id: "a3"}}}
	if got, want := ExhaustedWords(event, testNow, testLoc), "Your account work at Acme reached its limit. The daily quota ran out. It "+
		"resets at 16:00."; got != want {
		t.Errorf("ExhaustedWords() = %q, want %q", got, want)
	}
	remedies := ExhaustedRemedies(event, testNow, testLoc)
	if got, want := kindsOf(remedies), []agentv1.RemedyKind{agentv1.RemedyKind_REMEDY_KIND_SWITCH_ACCOUNT,
		agentv1.RemedyKind_REMEDY_KIND_SWITCH_ACCOUNT, agentv1.RemedyKind_REMEDY_KIND_WAIT_RESET, agentv1.RemedyKind_REMEDY_KIND_RETRY_NOW,
		agentv1.RemedyKind_REMEDY_KIND_ROTATE_SESSION, agentv1.RemedyKind_REMEDY_KIND_ROTATE_ALWAYS,
		agentv1.RemedyKind_REMEDY_KIND_ADD_ACCOUNT}; !slices.Equal(got, want) {
		t.Fatalf("ExhaustedRemedies() = %v, want %v", got, want)
	}
	wellFormed(t, "account limit", remedies)
	for _, remedy := range remedies {
		if remedy.Provider != "acme" {
			t.Errorf("remedy %s concerns %q, want acme", remedy.Kind, remedy.Provider)
		}
	}
	if home, spare := remedies[0], remedies[1]; home.Account != "a2" || home.Label != "Switch to home" || spare.Account != "a3" ||
		spare.Label != "Switch to a3" {
		t.Errorf("the switches = %+v and %+v, want home by name and a3 by ID", home, spare)
	}
	if waiting := remedies[2]; waiting.Label != "Wait until 16:00" || !waiting.At.AsTime().Equal(resets) {
		t.Errorf("the wait = %+v, want it until 16:00", waiting)
	}
	if always := remedies[5].About; !strings.Contains(always, "providers.acme.on_exhausted to rotate") {
		t.Errorf("the rotation for every session says %q, want it to name providers.acme.on_exhausted and rotate", always)
	}
	if add := remedies[6]; add.Line != "/providers acme" {
		t.Errorf("adding an account runs %q, want /providers acme", add.Line)
	}
	settled := &agentv1.AccountExhausted{Provider: "acme", ProviderTitle: "Acme", Account: &agentv1.Account{Id: "a1", Name: "work"},
		Resets: timestamppb.New(testNow.Add(-time.Hour))}
	if got, want := ExhaustedWords(settled, testNow, testLoc), "Your account work at Acme reached its limit. The limit reset at "+
		"13:00."; got != want {
		t.Errorf("ExhaustedWords() after the reset = %q, want %q", got, want)
	}
	if got, want := kindsOf(ExhaustedRemedies(settled, testNow, testLoc)), []agentv1.RemedyKind{agentv1.RemedyKind_REMEDY_KIND_RETRY_NOW,
		agentv1.RemedyKind_REMEDY_KIND_ADD_ACCOUNT}; !slices.Equal(got, want) {
		t.Errorf("ExhaustedRemedies() after the reset with no rotation = %v, want %v", got, want)
	}
	if got := ExhaustedWords(&agentv1.AccountExhausted{}, testNow, testLoc); got != "Your account reached its limit." {
		t.Errorf("ExhaustedWords() of a bare event = %q", got)
	}
}

// TestSubagentWordsSayHowASubagentEnded verifies the subagent sentence for a failure with a reason, a failure with only a summary, a
// timeout, and no sentence for a completed subagent or an event that is not a completion.
func TestSubagentWordsSayHowASubagentEnded(t *testing.T) {
	t.Parallel()
	const next = " See /agents for details, or ask the agent to try again with a smaller task."
	for _, c := range []struct {
		name  string
		event *agentv1.Subagent
		want  string
	}{
		{"failed with a reason", &agentv1.Subagent{Kind: "complete", Status: "failed", Goal: "fix the parser", DurationSeconds: 125,
			FailureReason: string(provider.ReasonRateLimit), Summary: "429"},
			"The subagent working on “fix the parser” failed after 2 minutes because the provider is limiting how many requests you can " +
				"send." + next},
		{"failed with a reason naming the subagent", &agentv1.Subagent{Kind: "complete", Status: "error",
			FailureReason: string(provider.ReasonModelNotFound)},
			"A subagent failed because the provider does not have the model the subagent uses." + next},
		{"failed with only a summary", &agentv1.Subagent{Kind: "complete", Status: "error", Summary: "the tool crashed\n\x1b[1mbadly"},
			"A subagent failed: the tool crashed badly." + next},
		{"failed with only text", &agentv1.Subagent{Kind: "complete", Status: "failed", Text: "Timed out waiting for the shell."},
			"A subagent failed: Timed out waiting for the shell." + next},
		{"failed with nothing", &agentv1.Subagent{Kind: "complete", Status: "failed"}, "A subagent failed." + next},
		{"timeout", &agentv1.Subagent{Kind: "complete", Status: "timeout", Goal: "index the repo", DurationSeconds: 600},
			"The subagent working on “index the repo” stopped after 10 minutes before finishing, and the agent is continuing without it. " +
				"Ask the agent to retry, or raise delegation.child_timeout_seconds in /settings if such tasks take longer."},
		{"completed", &agentv1.Subagent{Kind: "complete", Status: "completed", Summary: "Done."}, ""},
		{"interrupted", &agentv1.Subagent{Kind: "complete", Status: "interrupted"}, ""},
		{"not a completion", &agentv1.Subagent{Kind: "progress", Status: "failed"}, ""},
	} {
		if got := SubagentWords(c.event); got != c.want {
			t.Errorf("%s: SubagentWords() = %q, want %q", c.name, got, c.want)
		}
	}
	long := SubagentWords(&agentv1.Subagent{Kind: "complete", Status: "failed", Goal: strings.Repeat("goal ", 30)})
	if !strings.Contains(long, "...”") || strings.Count(long, "goal") > goalShown/5 {
		t.Errorf("SubagentWords() of a long goal = %q, want the goal clipped to %d runes", long, goalShown)
	}
	clipped := SubagentWords(&agentv1.Subagent{Kind: "complete", Status: "failed", Summary: strings.Repeat("x", 300)})
	if !strings.Contains(clipped, strings.Repeat("x", summaryShown)+"...") || strings.Contains(clipped, strings.Repeat("x", summaryShown+1)) {
		t.Errorf("SubagentWords() of a long summary = %q, want it clipped to %d runes", clipped, summaryShown)
	}
}
