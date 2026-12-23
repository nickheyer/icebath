package failure

import (
	"cmp"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	delegationconfig "github.com/lotekrelay/icebath/v2/internal/delegation/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Rune limits on the goal and the summary a subagent failure sentence quotes.
const (
	goalShown    = 60
	summaryShown = 200
)

// Words returns the sentences that say what failed and why, when the provider takes requests again, where the key is read from and
// whether sending the message again can succeed. Times are written in loc, or in the server's local time when loc is nil.
func (s Surface) Words(now time.Time, loc *time.Location) string {
	title, model := s.titled(), plain(s.Model)
	words := "The reply failed."
	switch {
	case model != "" && title != "":
		words = "The reply on " + model + " at " + title + " failed."
	case model != "":
		words = "The reply on " + model + " failed."
	case title != "":
		words = "The reply at " + title + " failed."
	}
	code := strings.TrimSpace(s.Code)
	label, labeled := Label(provider.Reason(code))
	gloss := Gloss(code, "the session", "the session's")
	switch said := plain(s.Message); {
	case said != "":
		words += " " + strs.Full(said)
	case labeled:
		words += " " + label
	case gloss != "":
		words = strings.TrimSuffix(words, ".") + " because " + gloss + "."
	default:
		words += " " + layerWords(s.Layer, title)
	}
	if !s.Resets.IsZero() {
		switch when := clock(s.Resets, now, loc); {
		case s.Resets.After(now):
			words += " " + cmp.Or(title, "The provider") + " takes requests again at " + when + "."
		case s.limited():
			words += " The limit at " + cmp.Or(title, "the provider") + " reset at " + when + "."
		}
	}
	if env := plain(s.KeyEnv); env != "" && s.Auth == authKey {
		words += " The key is read from " + env + "."
	}
	if !s.Retryable {
		words += " Sending it again fails the same way until this is fixed."
	}
	return words
}

// Remedies returns the actions that can remedy the failure, the most fitting first. The time an action waits for is written in its
// label in loc, or in the server's local time when loc is nil.
func (s Surface) Remedies(now time.Time, loc *time.Location) []*agentv1.Remedy {
	at := strings.TrimSpace(s.Provider)
	title := cmp.Or(s.titled(), at)
	code := strings.TrimSpace(s.Code)
	var remedies []*agentv1.Remedy
	add := func(kind agentv1.RemedyKind, label, about, line, concerns string) {
		remedies = append(remedies, &agentv1.Remedy{Kind: kind, Label: label, About: about, Line: line, Provider: concerns})
	}
	// A known reset comes first: sending the message again before it fails the same way.
	if s.Retryable && at != "" && s.limited() && s.Resets.After(now) {
		remedies = append(remedies, &agentv1.Remedy{Kind: agentv1.RemedyKind_REMEDY_KIND_RETRY_AT,
			Label: "Send it again at " + clock(s.Resets, now, loc), About: "Send your last message again once " + title +
				" takes requests again.", At: timestamppb.New(s.Resets), Provider: at})
	}
	if s.Retryable {
		add(agentv1.RemedyKind_REMEDY_KIND_RETRY, "Send it again", "Send your last message again for a new reply.", "/retry", "")
	}
	accounts := providersLine(at)
	switch s.Layer {
	case LayerAuth:
		switch {
		case at == "":
			add(agentv1.RemedyKind_REMEDY_KIND_CONNECT_PROVIDER, "Connect a provider", "Add a provider to this profile and connect your "+
				"account.", "/providers", "")
		case s.Auth == authSignIn:
			add(agentv1.RemedyKind_REMEDY_KIND_SIGN_IN, "Sign in to "+title+" again", "Sign in to "+title+" again so it accepts the "+
				"account.", accounts, at)
		default:
			add(agentv1.RemedyKind_REMEDY_KIND_CHANGE_KEY, "Change the key for "+title, "Replace the API key "+title+" did not accept.",
				accounts, at)
		}
	case LayerBilling:
		if at != "" {
			add(agentv1.RemedyKind_REMEDY_KIND_ADD_CREDIT, "Add credit or an account", "Add credit to the account at "+title+", or "+
				"connect another account.", accounts, at)
		}
	case LayerEndpoint:
		if at != "" {
			add(agentv1.RemedyKind_REMEDY_KIND_CHECK_ENDPOINT, "Check "+title, "Check the server address set for "+title+".", accounts, at)
		}
	case LayerDisk, LayerGateway:
		add(agentv1.RemedyKind_REMEDY_KIND_RUN_DOCTOR, "Check icebath", "Check storage and the server.", "/doctor", "")
	}
	switch provider.Reason(code) {
	case provider.ReasonContextOverflow, provider.ReasonPayloadTooLarge:
		add(agentv1.RemedyKind_REMEDY_KIND_COMPRESS, "Summarize the session", "Summarize older messages to make room in the session.",
			"/compress", "")
		add(agentv1.RemedyKind_REMEDY_KIND_NEW_SESSION, "Start a new session", "End this session and start a new one in its place. This "+
			"session stays saved.", "/new", "")
	case provider.ReasonReasoningConfig:
		add(agentv1.RemedyKind_REMEDY_KIND_CHOOSE_EFFORT, "Choose the reasoning effort", "Pick an effort the provider offers for this "+
			"model.", "/reasoning", "")
	}
	if code == codeInvalidProvider && at != "" {
		add(agentv1.RemedyKind_REMEDY_KIND_OPEN_PROVIDERS, "See the providers", "See the providers this profile has.", "/providers", "")
	}
	// Local disk and gateway failures cannot be fixed by switching models.
	if s.Layer != LayerDisk && s.Layer != LayerGateway {
		add(agentv1.RemedyKind_REMEDY_KIND_PICK_MODEL, "Pick another model", "Choose another model for this session.", "/model", "")
	}
	return remedies
}

// titled returns the provider's display title, its ID when it has no title, or "" when the failure names no provider.
func (s Surface) titled() string {
	return cmp.Or(plain(s.Title), plain(s.Provider))
}

// limited reports whether the failure is an account or rate limit that resets.
func (s Surface) limited() bool {
	switch provider.Reason(strings.TrimSpace(s.Code)) {
	case provider.ReasonRateLimit, provider.ReasonUpstreamRateLimit:
		return true
	}
	return s.Layer == LayerBilling
}

// layerWords returns the sentence that says what failed when the failure's code has no words of its own, by the failure's layer.
func layerWords(layer, title string) string {
	switch layer {
	case LayerDisk:
		return "The disk that holds the sessions is full. Free some disk space."
	case LayerStreaming:
		return "The connection dropped while the reply was streaming."
	case LayerEndpoint:
		if title == "" {
			return "icebath could not reach the server address set for the provider."
		}
		return "icebath could not reach the server address set for " + title + "."
	case LayerAuth:
		return cmp.Or(title, "The provider") + " did not accept the account."
	case LayerBilling:
		if title == "" {
			return "The account has no credit or usage left."
		}
		return "The account at " + title + " has no credit or usage left."
	case LayerGateway:
		return "icebath hit an internal error while running the reply."
	}
	return cmp.Or(title, "The provider") + " did not answer."
}

// SignInWords returns the sentences that say which provider needs a sign-in, why the sign-in failed and whether the fallback failed
// too.
func SignInWords(event *agentv1.SignIn) string {
	words := cmp.Or(plain(event.GetProviderTitle()), plain(event.GetProvider()), "The provider") + " needs you to sign in again."
	if why := plain(event.GetWhy()); why != "" {
		words += " Sign-in failed: " + strs.Sentence(why)
	}
	if fallback := plain(event.GetFallback()); fallback != "" {
		words += " Fallback " + fallback + " also failed."
	}
	return words
}

// SignInRemedies returns the action that remedies a refused sign-in: signing in to the provider again. It is empty when the event
// names no provider.
func SignInRemedies(event *agentv1.SignIn) []*agentv1.Remedy {
	at := strings.TrimSpace(event.GetProvider())
	if at == "" {
		return nil
	}
	title := cmp.Or(plain(event.GetProviderTitle()), plain(at), at)
	return []*agentv1.Remedy{{Kind: agentv1.RemedyKind_REMEDY_KIND_SIGN_IN, Label: "Sign in to " + title, About: "Sign in to " + title +
		" again so it accepts the account.", Line: providersLine(at), Provider: at}}
}

// ExhaustedWords returns the sentences that say which account reached its limit, why, and when it resets. Times are written in loc,
// or in the server's local time when loc is nil.
func ExhaustedWords(event *agentv1.AccountExhausted, now time.Time, loc *time.Location) string {
	words := "Your account"
	if name := accountName(cmp.Or(plain(event.GetAccount().GetName()), plain(event.GetAccount().GetId()))); name != "" {
		words += " " + name
	}
	if title := cmp.Or(plain(event.GetProviderTitle()), plain(event.GetProvider())); title != "" {
		words += " at " + title
	}
	words += " reached its limit."
	if reason := plain(event.GetReason()); reason != "" {
		words += " " + strs.Full(reason)
	}
	if reset, ok := known(event.GetResets()); ok {
		if reset.After(now) {
			words += " It resets at " + clock(reset, now, loc) + "."
		} else {
			words += " The limit reset at " + clock(reset, now, loc) + "."
		}
	}
	return words
}

// ExhaustedRemedies returns the actions that remedy an account that reached its limit, in this order: switch to each ready account,
// wait for the reset when it lies ahead, retry now, rotate for the session and always rotate when the provider rotates accounts, and
// add an account. The time the wait names is written in its label in loc, or in the server's local time when loc is nil.
func ExhaustedRemedies(event *agentv1.AccountExhausted, now time.Time, loc *time.Location) []*agentv1.Remedy {
	at := strings.TrimSpace(event.GetProvider())
	title := cmp.Or(plain(event.GetProviderTitle()), plain(at), "the provider")
	var remedies []*agentv1.Remedy
	for _, ready := range event.GetReady() {
		remedies = append(remedies, &agentv1.Remedy{Kind: agentv1.RemedyKind_REMEDY_KIND_SWITCH_ACCOUNT,
			Label: "Switch to " + cmp.Or(plain(ready.GetName()), plain(ready.GetId())), About: "Use this account for this session and " +
				"retry your last message.", Provider: at, Account: ready.GetId()})
	}
	if reset, ok := known(event.GetResets()); ok && reset.After(now) {
		remedies = append(remedies, &agentv1.Remedy{Kind: agentv1.RemedyKind_REMEDY_KIND_WAIT_RESET, Label: "Wait until " +
			clock(reset, now, loc), About: "Retry your last message once the account resets.", At: timestamppb.New(reset), Provider: at})
	}
	remedies = append(remedies, &agentv1.Remedy{Kind: agentv1.RemedyKind_REMEDY_KIND_RETRY_NOW, Label: "Retry now",
		About: "Retry your last message with this account.", Provider: at})
	if event.GetRotation() {
		key := providerconfig.Key + "." + at + "." + providerconfig.OnExhausted
		remedies = append(remedies,
			&agentv1.Remedy{Kind: agentv1.RemedyKind_REMEDY_KIND_ROTATE_SESSION, Label: "Rotate for this session",
				About: "Switch this session to the next account in rotation and retry your last message.", Provider: at},
			&agentv1.Remedy{Kind: agentv1.RemedyKind_REMEDY_KIND_ROTATE_ALWAYS, Label: "Always rotate accounts at " + title,
				About: "Set " + key + " to " + providerconfig.Rotate + " so that every session of this profile moves to the next account " +
					"when one reaches its limit, then retry your last message.", Provider: at})
	}
	return append(remedies, &agentv1.Remedy{Kind: agentv1.RemedyKind_REMEDY_KIND_ADD_ACCOUNT, Label: "Add an account",
		About: "Sign in to another account at " + title + ".", Line: providersLine(at), Provider: at})
}

// SubagentWords returns the sentence that says how a subagent that failed or ran out of time ended and what to do, for a "complete"
// event whose status is "failed", "error" or "timeout", and "" for any other event.
func SubagentWords(event *agentv1.Subagent) string {
	if event.GetKind() != "complete" {
		return ""
	}
	status := event.GetStatus()
	switch status {
	case "failed", "error", "timeout":
	default:
		return ""
	}
	who := "A subagent"
	if goal := strs.Fit(plain(event.GetGoal()), goalShown, "..."); goal != "" {
		who = "The subagent working on “" + goal + "”"
	}
	after := ""
	if seconds := event.GetDurationSeconds(); seconds > 0 {
		after = " after " + strs.About(time.Duration(seconds*float64(time.Second)))
	}
	if status == "timeout" {
		return who + " stopped" + after + " before finishing, and the agent is continuing without it. Ask the agent to retry, or raise " +
			delegationconfig.ChildTimeout + " in /settings if such tasks take longer."
	}
	words := who + " failed" + after
	if reason := Gloss(event.GetFailureReason(), "the subagent", "the subagent's"); reason != "" {
		words += " because " + reason + "."
	} else if said := strs.Clip(cmp.Or(plain(event.GetSummary()), plain(event.GetText())), summaryShown); said != "" {
		words += ": " + strs.Sentence(said)
	} else {
		words += "."
	}
	return words + " See /agents for details, or ask the agent to try again with a smaller task."
}

// providersLine returns the /providers line that shows the provider at, or every provider when at is "".
func providersLine(at string) string {
	return strings.TrimSpace("/providers " + at)
}

// accountName returns an account's title without a leading "account ", for sentences that already say "account".
func accountName(title string) string {
	if len(title) > 8 && strings.EqualFold(title[:8], "account ") {
		return title[8:]
	}
	return title
}

// known returns the time stamp holds, and false when it is unset or zero.
func known(stamp *timestamppb.Timestamp) (time.Time, bool) {
	if stamp == nil || stamp.GetSeconds() <= 0 || !stamp.IsValid() {
		return time.Time{}, false
	}
	return stamp.AsTime(), true
}

// plain returns text without escape sequences, control characters, bidirectional controls or hidden tags, on one line.
func plain(text string) string {
	return strs.Line(safetext.CleanText(text))
}
