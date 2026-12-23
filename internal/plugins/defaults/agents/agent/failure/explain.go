package failure

import (
	"cmp"
	"strings"

	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// noReply prefixes explanations appended when a turn ends without an answer.
const noReply = "No reply: "

// explained returns the explainer for an exact turn exit reason, naming model, and reports whether the exit has an explainer.
func explained(exit, model string) (string, bool) {
	switch exit {
	case ExitEmpty:
		return model + " did not produce a reply this time, even after retries. Send “continue” to try again, or pick another model " +
			"with /model.", true
	case ExitRetries:
		return "the provider did not answer after every retry. Send /retry, or pick another model with /model.", true
	case ExitPartial:
		return "the stream stopped early and only part of the reply was recovered. Send “continue” to resume from where it stopped.", true
	case ExitPrior:
		return "no new content was written in this reply, so what was recovered from before is shown. Send “continue” to try again.", true
	case ExitRedirects:
		return "every try was cancelled by a new correction, so the reply stopped instead of retrying forever. Your last correction is " +
			"queued as the next message.", true
	case ExitRebuilt:
		return "every provider in the fallback chain kept failing over, so the reply stopped instead of retrying forever. Send “continue”, " +
			"or pick another provider with /model.", true
	case ExitBudget:
		return "the step budget of this reply ran out before a final answer. Send “continue” to keep going.", true
	case ExitSmallWindow:
		return "the context window the model's server gave it was too small to finish. Raise the context size on the server, or pick a " +
			"larger model with /model.", true
	case ExitPending:
		return "the reply stopped while a tool result was pending and the model wrote nothing after it. Send “continue” to let it " +
			"sum up.", true
	}
	return "", false
}

// Prefix-matched exit explainers for exits with trailing details.
var prefixed = []struct {
	prefix string
	words  string
}{
	{ExitInterrupted, "the request was interrupted before a reply came. Send “continue” to try again."},
	{ExitSteps, "the step limit was reached before a final answer. Send “continue” to keep going, or raise " + agentconfig.MaxTurns +
		" in /settings."},
	{ExitErrorNearSteps, "an error came up near the step limit before a final answer. Check the tool output above, then send “continue”."},
	{ExitRepeated, "the reply kept failing with repeated errors and was stopped instead of retrying forever. Check the errors above, then " +
		"send “continue” to try again."},
}

// unsaved returns the persistence failure explanation for a storage fault cause, or "" for a cause without its own.
func unsaved(cause fault.Cause) string {
	switch cause {
	case fault.CauseCompression:
		return "the reply stopped because another icebath process was summarizing this session. Your message should " +
			"already be saved, so send it again once the summary is done."
	case fault.CauseCompressionClosed:
		return "the reply stopped because a summary moved this session to a new session, and its continuation could not " +
			"be taken over. Storage is healthy: open the session again so it picks up the new session, then send your message again."
	case fault.CauseTurnLease:
		return "the reply stopped because another icebath process took over this session. Your reply was not saved: wait for " +
			"that process to finish, then send your message again."
	case fault.CauseRowMissing:
		return "this session was deleted from storage while it was open, and icebath could not recreate it, so this " +
			"message was not saved. Send your message again, and if it keeps failing, run /doctor."
	case fault.CauseLocked:
		return "the reply stopped because the session database was busy with another icebath process. Your message should " +
			"already be saved, so send it again in a moment."
	case fault.CauseReplaced:
		return "the session database file was replaced while icebath was running, so this message was not saved. Unsaved " +
			"messages were written to the recovery file reported when saving stopped. Restart icebath to open the current file, run /doctor, " +
			"and send your message again."
	case fault.CauseDeletedWAL:
		return "another icebath process still references an old copy of the session database's write-ahead log, so icebath stopped " +
			"writing to protect the file and this message was not saved. Unsaved messages were written to the recovery file reported when saving " +
			"stopped. Quit all icebath processes for this profile, run /doctor, then restart icebath and send your message again. Do not delete " +
			"any database files while processes are running."
	case fault.CauseCorrupt:
		return "the reply stopped because the session database reported damage, and the session would be lost at the next " +
			"start. Freeing disk space will not help. Repair the database with /storage repair, or restore a backup with /backups restore, " +
			"then send your message again."
	case fault.CauseIndex:
		return "the reply stopped because the session search index is damaged and could not be quarantined, so this message was " +
			"not saved. The messages themselves are intact, so do not restore a backup. Rebuild the index with /storage repair, or " +
			"restart icebath, which rebuilds it when it opens the store, then send your message again."
	case fault.CauseDisk:
		return "icebath couldn't save this session to disk, so it stopped rather than lose your messages. The disk is probably full: " +
			"free some space, or fix permissions on the icebath data folder, then send your message again."
	}
	return ""
}

// Default persistence failure explanation when no specific fault cause is known.
const unsavedDefault = "icebath couldn't save this session, so it stopped rather than lose your messages. The drive may be out of space, " +
	"or another icebath process may lock the database. Stop the other icebath processes that use this profile and run /doctor to check " +
	"storage, then send your message again."

// Explain returns an explanatory note for an incomplete or failed turn, or "" for normal text responses or self-explanatory exits.
func Explain(exit string, cause fault.Cause, model string) string {
	exit = strings.TrimSpace(exit)
	if exit == "" || strings.HasPrefix(exit, "text_response") {
		return ""
	}
	model = cmp.Or(strings.TrimSpace(model), "The model")
	if words, ok := explained(exit, model); ok {
		return noReply + words
	}
	for _, row := range prefixed {
		if strings.HasPrefix(exit, row.prefix) {
			return noReply + row.words
		}
	}
	if exit == ExitPersistence {
		return noReply + cmp.Or(unsaved(cause), unsavedDefault)
	}
	return ""
}

// Told returns the fallback error message for a turn that failed by exit reason without a recorded error.
func Told(exit, code, label, model string) string {
	if words := strings.TrimSpace(Explain(exit, fault.CauseUnknown, model)); words != "" {
		return words
	}
	fields := Fields{Model: model, Label: label}
	if words := Site(Code(code), fields); words != "" {
		return words
	}
	return Site(Host, fields)
}
