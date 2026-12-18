package cli

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// TestTheHeadlessClientReadsACutReplyAsUnfinished verifies that truncated or stream-dropped turns are reported as partial/unfinished with retryable verdicts.
func TestTheHeadlessClientReadsACutReplyAsUnfinished(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, exit, code string
		partial          bool
	}{
		{"output limit truncation", agentfailure.ExitTruncated, "truncated", true},
		{"output limit truncation with suffix", agentfailure.ExitTruncated + "(the reply hit its output limit)", "truncated", true},
		{"stream dropped mid tool call", agentfailure.ExitCallDropped, "timeout", true},
		{"completed reply", "text_response(finish_reason=stop)", "", false},
	} {
		r := &runner{exit: c.exit, reply: "The first half of the answer"}
		if r.partial() != c.partial || r.unfinished() != c.partial || r.completed() == c.partial || r.failed() {
			t.Errorf("%s: partial=%v unfinished=%v completed=%v failed=%v", c.name, r.partial(), r.unfinished(), r.completed(), r.failed())
		}
		code, retryable, named := r.verdict()
		if c.code == "" {
			if named {
				t.Errorf("%s: got verdict %s, want empty", c.name, code)
			}
			continue
		}
		if !named || code != c.code || !retryable {
			t.Errorf("%s: verdict() = (%s, %v, %v), want (%s, true, true)", c.name, code, retryable, named, c.code)
		}
	}
}

// TestFailureCopyGivesEveryReasonItsWords verifies each failure reason, error kind, code, exit, and storage fault keeps its own words
// and layer.
func TestFailureCopyGivesEveryReasonItsWords(t *testing.T) {
	t.Parallel()
	for reason, want := range map[provider.Reason]string{
		provider.ReasonReasoningConfig: "The provider refused the reasoning effort. Pick an effort it offers.",
		provider.ReasonContentPolicy:   "The provider's safety filter refused this request.",
		provider.ReasonUpstreamBlocked: "A firewall or proxy in front of the provider blocked this request.",
		provider.ReasonRegionBlocked: "The provider does not serve requests from your region for this model. The key was accepted: pick a " +
			"provider that serves your region with /model.",
		provider.ReasonGuardrail:     "The provider's prompt injection guard refused this request.",
		provider.ReasonCertificate:   "The provider's security certificate could not be verified.",
		provider.ReasonImageTooLarge: "The request was still over the provider's size limit after its images were shrunk.",
	} {
		if got, ok := agentfailure.Label(reason); !ok || got != want {
			t.Errorf("Label(%s) = %q, %v, want %q", reason, got, ok, want)
		}
	}
	if got, ok := agentfailure.Label(provider.ReasonRateLimit); ok {
		t.Errorf("Label(rate_limit) = %q, true, want false", got)
	}
	for kind, want := range map[provider.ErrorKind]provider.Reason{
		provider.ErrAuth: provider.ReasonAuth, provider.ErrRateLimit: provider.ReasonRateLimit, provider.ErrQuota: provider.ReasonBilling,
		provider.ErrContextOverflow: provider.ReasonContextOverflow, provider.ErrModelNotFound: provider.ReasonModelNotFound,
		provider.ErrServer: provider.ReasonServerError, provider.ErrNetwork: provider.ReasonTimeout,
		provider.ErrContentFilter: provider.ReasonContentPolicy, provider.ErrEmptyResponse: provider.ReasonEmpty,
		provider.ErrInvalidRequest: provider.ReasonFormat,
	} {
		if got := agentfailure.ReasonOf(&provider.APIError{Kind: kind}); got != want {
			t.Errorf("ReasonOf(kind %s) = %s, want %s", kind, got, want)
		}
	}
	if got := agentfailure.ReasonOf(&provider.APIError{Kind: "mystery"}); got != provider.ReasonUnknown {
		t.Errorf("ReasonOf(kind mystery) = %s, want unknown", got)
	}
	for _, reason := range []string{
		string(provider.ReasonAuth), string(provider.ReasonAuthPermanent), string(provider.ReasonBilling),
		string(provider.ReasonEntitlement), string(provider.ReasonContentPolicy), string(provider.ReasonPolicyBlocked),
		string(provider.ReasonDataPolicy), string(provider.ReasonModelNotFound), string(provider.ReasonFormat),
		string(provider.ReasonRoleAlternation), string(provider.ReasonCertificate), string(provider.ReasonContextOverflow),
		string(provider.ReasonPayloadTooLarge), string(provider.ReasonImageTooLarge), string(provider.ReasonImageCorrupt),
		string(provider.ReasonUpstreamBlocked), string(provider.ReasonRegionBlocked), string(provider.ReasonGuardrail),
		string(provider.ReasonReasoningConfig), string(agentfailure.LocalError), string(provider.ErrQuota),
		string(provider.ErrContentFilter),
	} {
		if !agentfailure.NonRetryable(reason) || !agentfailure.NonRetryable(" "+strings.ToUpper(reason)+" ") {
			t.Errorf("NonRetryable(%q) = false, want true", reason)
		}
	}
	for _, reason := range []provider.Reason{provider.ReasonRateLimit, provider.ReasonOverloaded, provider.ReasonServerError, ""} {
		if agentfailure.NonRetryable(string(reason)) {
			t.Errorf("NonRetryable(%q) = true, want false", reason)
		}
	}
	for reason, want := range map[provider.Reason]string{
		provider.ReasonAuth:               "the provider did not accept the account",
		provider.ReasonAuthPermanent:      "the provider refused the account permanently",
		provider.ReasonBilling:            "the account is out of credit or usage",
		provider.ReasonRateLimit:          "the provider is limiting requests",
		provider.ReasonUpstreamRateLimit:  "the model's upstream provider is limiting requests",
		provider.ReasonOverloaded:         "the provider is overloaded",
		provider.ReasonServerError:        "the provider had an internal error",
		provider.ReasonTimeout:            "the provider did not answer in time",
		provider.ReasonCertificate:        "the provider's security certificate could not be verified",
		provider.ReasonContextOverflow:    "the session is too long for the model",
		provider.ReasonPayloadTooLarge:    "the request is too large for the provider",
		provider.ReasonImageTooLarge:      "an image is too large for the provider",
		provider.ReasonImageCorrupt:       "the provider could not read an image in the request",
		provider.ReasonModelNotFound:      "the provider does not have the model",
		provider.ReasonEntitlement:        "the account's plan does not include the model",
		provider.ReasonPolicyBlocked:      "a policy on the account blocked the request",
		provider.ReasonDataPolicy:         "the session contains data this model may not receive",
		provider.ReasonContentPolicy:      "the provider's safety filter refused the request",
		provider.ReasonGuardrail:          "the provider's prompt injection guard refused the request",
		provider.ReasonUpstreamBlocked:    "a firewall in front of the provider blocked the request",
		provider.ReasonRegionBlocked:      "the provider does not serve this region",
		provider.ReasonFormat:             "the provider refused the request format",
		provider.ReasonRoleAlternation:    "the provider rejected consecutive messages with the same role",
		provider.ReasonEncrypted:          "the provider refused the saved reasoning state",
		provider.ReasonToolMedia:          "the provider does not accept images in tool results",
		provider.ReasonReasoningMandatory: "the model's reasoning cannot be turned off",
		provider.ReasonReasoningConfig:    "the provider refused the reasoning effort",
		provider.ReasonThinkingSignature:  "the provider refused the signed reasoning",
		provider.ReasonLongContextTier:    "the account's tier does not cover long requests",
		provider.ReasonLongContextBeta:    "the sign-in does not cover long requests",
		provider.ReasonGrammar:            "the provider refused a pattern in the tool schemas",
		provider.ReasonIncomplete:         "the model sent only reasoning without a reply",
		provider.ReasonEmpty:              "the model sent back an empty reply",
		provider.ReasonCancelled:          "the request was cancelled",
		provider.ReasonUnknown:            "the provider failed",
	} {
		if got := agentfailure.Switched(reason); got != want {
			t.Errorf("Switched(%s) = %q, want %q", reason, got, want)
		}
	}
	if got := agentfailure.Switched("odd_reason"); got != "odd reason" {
		t.Errorf("Switched(odd_reason) = %q, want the reason in words", got)
	}
	if got := agentfailure.Switched(""); got != "the provider failed" {
		t.Errorf("Switched(\"\") = %q, want the unknown clause", got)
	}
	for reason, want := range map[string]string{
		string(provider.ReasonTimeout):           "the provider did not answer in time",
		string(provider.ErrNetwork):              "the provider did not answer in time",
		string(provider.ReasonRateLimit):         "the provider is limiting how many requests you can send",
		string(provider.ReasonUpstreamRateLimit): "the provider is limiting how many requests you can send",
		string(provider.ReasonOverloaded):        "the provider is overloaded right now",
		string(provider.ReasonServerError):       "the provider had an internal error",
		string(provider.ErrServer):               "the provider had an internal error",
		string(provider.ReasonBilling):           "the account has reached its usage or credit limit",
		string(provider.ErrQuota):                "the account has reached its usage or credit limit",
		string(provider.ReasonAuth):              "the provider did not accept the account",
		string(provider.ReasonAuthPermanent):     "the provider did not accept the account",
		string(provider.ReasonUpstreamBlocked):   "a firewall in front of the provider blocked the request",
		string(provider.ReasonRegionBlocked):     "the provider does not serve requests from this region",
		string(provider.ReasonReasoningConfig):   "the provider does not allow the reasoning effort set for the model",
		string(provider.ReasonGuardrail):         "the provider's prompt injection guard refused the request",
		string(provider.ReasonModelNotFound):     "the provider does not have the model it uses",
		string(provider.ReasonEntitlement):       "the account may not use the model it uses",
		string(provider.ReasonContentPolicy):     "the provider's safety filter refused the request",
		string(provider.ErrContentFilter):        "the provider's safety filter refused the request",
		string(provider.ReasonPolicyBlocked):     "the provider refused the request because of a policy on the account",
		string(provider.ReasonDataPolicy):        "its content may only go to models within its data use limits, which this provider does not satisfy",
		string(provider.ReasonContextOverflow):   "its request grew too large for the model",
		string(provider.ReasonPayloadTooLarge):   "its request grew too large for the model",
	} {
		if got := agentfailure.Gloss(" "+strings.ToUpper(reason)+" ", "", ""); got != want {
			t.Errorf("Gloss(%s) = %q, want %q", reason, got, want)
		}
	}
	if got := agentfailure.Gloss(string(provider.ReasonModelNotFound), "the job", ""); got != "the provider does not have the model "+
		"the job uses" {
		t.Errorf("Gloss(model_not_found) with a subject = %q", got)
	}
	if got := agentfailure.Gloss("odd_reason", "", ""); got != "" {
		t.Errorf("Gloss(odd_reason) = %q, want \"\"", got)
	}
	for reason, says := range map[provider.Reason]string{
		provider.ReasonReasoningConfig: " refused the reasoning effort set for ",
		provider.ReasonModelNotFound:   " does not have the model ",
		provider.ReasonFormat:          " refused this request as malformed, so the model did not answer. Start a new session with /new, or pick another ",
		provider.ReasonRoleAlternation: "to take strict turns",
		provider.ReasonCertificate:     "icebath could not verify the security certificate of ",
		provider.ReasonPolicyBlocked:   " refused this request because of a policy on your account, such as its data or privacy settings or a block the ",
		provider.ReasonDataPolicy:      "This session contains content restricted by data-use limits, and ",
		provider.ReasonUpstreamBlocked: "A firewall or proxy in front of ",
		provider.ReasonRegionBlocked:   " does not serve requests from the region this one came from, so ",
		provider.ReasonGuardrail:       "'s prompt injection guard refused this request before it reached any model, so the key is fine. The guard reads ",
		provider.ReasonBilling:         " reports the account is out of credit or usage for ",
		provider.ReasonEntitlement:     " does not let this account use ",
		provider.ReasonImageTooLarge:   "The request was still over the size limit of ",
		provider.ReasonImageCorrupt:    " could not read an image in the request. Send the image again in another format, or pick another model with ",
	} {
		if got := agentfailure.Refused(&provider.APIError{Reason: reason}, "Acme", "model-a", "", ""); !strings.Contains(got, says) {
			t.Errorf("Refused(%s) = %q, want it to say %q", reason, got, says)
		}
	}
	detailed := []agentfailure.Code{agentfailure.Invalid, agentfailure.Loop, agentfailure.LocalError, agentfailure.Host}
	for code, says := range map[agentfailure.Code]string{
		agentfailure.Overflow:       "This session has grown too long for ",
		agentfailure.TooLarge:       "This session, including its attachments, is too large to send to ",
		agentfailure.CompressionOff: "This session is too long for ",
		agentfailure.ServerRejected: "The model server refused this request as too large, though the session only uses about ",
		agentfailure.Truncated:      "The model's reply was cut off at its output limit before it finished, so icebath did not run the unfinished action. ",
		agentfailure.Unreported:     "The model's action arrived cut off partway through, so icebath did not run it and nothing changed. The model did not ",
		agentfailure.DroppedCall:    " kept dropping while the model wrote a large action, so nothing ran. Check your network ",
		agentfailure.ClosedCall:     " kept closing the stream before the model finished writing its action, without reporting an error, so nothing ",
		agentfailure.Invalid:        " sent back an empty or broken reply ",
		agentfailure.Loop:           "icebath hit repeated errors and stopped this reply so it would not keep retrying. ",
		agentfailure.LocalError:     "icebath hit an internal error while handling the model's reply and stopped this reply. ",
		agentfailure.Shutdown:       "icebath was shutting down and stopped this reply. Your session is saved: reopen it and send your message again.",
		agentfailure.NoSummary:      "I ran out of steps for this reply after ",
		agentfailure.Busy:           "This session is busy with another reply, so this message did not start. Send it again once that reply ends.",
		agentfailure.Backend:        "The connection to icebath dropped while this reply ran. Your session is saved: reconnect and send your message again.",
		agentfailure.Host:           "icebath failed while running this reply. Send your message again, and if it keeps failing, run /doctor.",
		agentfailure.Persistence:    "icebath couldn't save this session, so it stopped rather than lose your messages. Send your message again, and if it keeps ",
	} {
		got := agentfailure.Site(code, agentfailure.Fields{Model: "model-a", Label: "Acme", Detail: "boom", Tries: 2, Limit: 9})
		if !strings.Contains(got, says) || strings.HasSuffix(got, "\n\nDetails: boom") != slices.Contains(detailed, code) {
			t.Errorf("Site(%s) = %q, want it to say %q with details only for %v", code, got, says, detailed)
		}
	}
	if got := agentfailure.Site("odd_code", agentfailure.Fields{}); got != "" {
		t.Errorf("Site(odd_code) = %q, want \"\"", got)
	}
	for exit, says := range map[string]string{
		agentfailure.ExitEmpty:       " did not produce a reply this time, even after retries. Send “continue” to try again, or pick another model with /model.",
		agentfailure.ExitRetries:     "the provider did not answer after every retry. Send /retry, or pick another model with /model.",
		agentfailure.ExitPartial:     "the stream stopped early and only part of the reply was recovered. Send “continue” to resume from where it stopped.",
		agentfailure.ExitPrior:       "no new content was written in this reply, so what was recovered from before is shown. Send “continue” to try again.",
		agentfailure.ExitRedirects:   "every try was cancelled by a new correction, so the reply stopped instead of retrying forever. Your last correction is ",
		agentfailure.ExitRebuilt:     "every provider in the fallback chain kept failing over, so the reply stopped instead of retrying forever. Send “continue”, ",
		agentfailure.ExitBudget:      "ran out before a final answer. Send “continue” to keep going.",
		agentfailure.ExitSmallWindow: "the context window the model's server gave it was too small to finish. Raise the context size on the server, or pick a ",
		agentfailure.ExitPending:     "the reply stopped while a tool result was pending and the model wrote nothing after it. Send “continue” to let it sum up.",
	} {
		if got := agentfailure.Explain(exit, fault.CauseUnknown, "model-a"); !strings.HasPrefix(got, "⚠ No reply: ") ||
			!strings.Contains(got, says) {
			t.Errorf("Explain(%s) = %q, want it to say %q", exit, got, says)
		}
	}
	for cause, says := range map[fault.Cause]string{
		fault.CauseCompression:       "the reply stopped because another icebath process was summarizing this session. Your message should ",
		fault.CauseCompressionClosed: "the reply stopped because a summary moved this session to a new session, and its continuation could not ",
		fault.CauseTurnLease:         "the reply stopped because another icebath process took over this session. Your reply was not saved: wait for ",
		fault.CauseRowMissing:        "this session was deleted from storage while it was open, and icebath could not recreate it, so this ",
		fault.CauseLocked:            "the reply stopped because the session database was busy with another icebath process. Your message should ",
		fault.CauseReplaced:          "the session database file was replaced while icebath was running, so this message was not saved. Unsaved ",
		fault.CauseDeletedWAL:        "another icebath process still references an old copy of the session database's write-ahead log, so icebath stopped ",
		fault.CauseCorrupt:           "the reply stopped because the session database reported damage, and the session would be lost at the next ",
		fault.CauseIndex:             "the reply stopped because the session search index is damaged and could not be quarantined, so this message was ",
		fault.CauseDisk:              "icebath couldn't save this session to disk, so it stopped rather than lose your messages. The disk is probably full: ",
	} {
		if got := agentfailure.Explain(agentfailure.ExitPersistence, cause, ""); !strings.Contains(got, says) {
			t.Errorf("Explain(persistence, %v) = %q, want it to say %q", cause, got, says)
		}
	}
	if got := agentfailure.Explain(agentfailure.ExitPersistence, fault.CauseUnknown, ""); !strings.Contains(got, "drive may be out of space") {
		t.Errorf("Explain(persistence) without a cause = %q, want the default explanation", got)
	}
	for code, want := range map[string]string{
		string(provider.ReasonAuth): agentfailure.LayerAuth, string(provider.ReasonAuthPermanent): agentfailure.LayerAuth,
		string(provider.ReasonBilling): agentfailure.LayerBilling, string(agentfailure.Loop): agentfailure.LayerGateway,
		string(agentfailure.Shutdown): agentfailure.LayerGateway, string(agentfailure.Busy): agentfailure.LayerGateway,
		string(agentfailure.Backend): agentfailure.LayerGateway, string(agentfailure.Host): agentfailure.LayerGateway,
		string(agentfailure.Persistence): agentfailure.LayerGateway, string(agentfailure.Crashed): agentfailure.LayerGateway,
		string(agentfailure.LocalError): agentfailure.LayerGateway, string(agentfailure.Truncated): agentfailure.LayerProvider,
		string(provider.ReasonEmpty): agentfailure.LayerProvider, string(agentfailure.Invalid): agentfailure.LayerProvider,
		string(provider.ReasonContextOverflow): agentfailure.LayerProvider,
		"odd_code":                             agentfailure.LayerProvider,
	} {
		if got := (agentfailure.Exit{Code: code}).Surface(provider.Route{}, provider.Instance{}).Layer; got != want {
			t.Errorf("%s layer = %s, want %s", code, got, want)
		}
	}
	none := credentials.Credential{}
	dropped, _ := agentfailure.Of(&provider.APIError{Message: "peer closed connection"}, provider.Route{}, provider.Instance{}, none)
	if dropped.Code != "stream_drop" || dropped.Layer != agentfailure.LayerStreaming || !dropped.Retryable {
		t.Errorf("a stream cut without a status = %+v, want a retryable stream drop", dropped)
	}
	timedOut := &provider.APIError{Reason: provider.ReasonTimeout, Message: "slow"}
	if own, _ := agentfailure.Of(timedOut, provider.Route{Local: true}, provider.Instance{}, none); own.Layer != agentfailure.LayerEndpoint {
		t.Errorf("a timeout on a local server = %+v, want the endpoint layer", own)
	}
	if hosted, _ := agentfailure.Of(timedOut, provider.Route{}, provider.Instance{}, none); hosted.Layer != agentfailure.LayerProvider {
		t.Errorf("a timeout on a hosted provider = %+v, want the provider layer", hosted)
	}
	exhausted := func(message string) string {
		return agentfailure.Exhausted(provider.ReasonServerError, "Acme", 3, time.Time{}, &provider.APIError{Message: message}, false, "")
	}
	if reset := exhausted("connection reset"); !strings.HasSuffix(reset, agentfailure.Dropping) {
		t.Errorf("Exhausted after a reset connection = %q, want the dropping advice", reset)
	}
	if steady := exhausted("bad gateway"); strings.Contains(steady, agentfailure.Dropping) {
		t.Errorf("Exhausted after a plain server error = %q, want it without the dropping advice", steady)
	}
}
