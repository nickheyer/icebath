package failure

import (
	"cmp"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// noReply prefixes explanations appended when a turn ends without an answer.
const noReply = "⚠ No reply: "

// Exact-match exit explainers keyed by turn exit reason.
var explained = map[string]func(model string) string{
	ExitEmpty: func(model string) string {
		return model + " did not produce a reply this time, even after retries. Send “continue” to try again, or pick another model with /model."
	},
	ExitRetries: func(string) string {
		return "the provider did not answer after every retry. Send /retry, or pick another model with /model."
	},
	ExitPartial: func(string) string {
		return "the stream stopped early and only part of the reply was recovered. Send “continue” to resume from where it stopped."
	},
	ExitPrior: func(string) string {
		return "no new content was written in this reply, so what was recovered from before is shown. Send “continue” to try again."
	},
	ExitRedirects: func(string) string {
		return "every try was cancelled by a new correction, so the reply stopped instead of retrying forever. Your last correction is " +
			"queued as the next message."
	},
	ExitRebuilt: func(string) string {
		return "every provider in the fallback chain kept failing over, so the reply stopped instead of retrying forever. Send “continue”, " +
			"or pick another provider with /model."
	},
	ExitBudget: func(string) string {
		return "the step budget of this reply ran out before a final answer. Send “continue” to keep going."
	},
	ExitSmallWindow: func(string) string {
		return "the context window the model's server gave it was too small to finish. Raise the context size on the server, or pick a " +
			"larger model with /model."
	},
	ExitPending: func(string) string {
		return "the reply stopped while a tool result was pending and the model wrote nothing after it. Send “continue” to let it sum up."
	},
}

// Prefix-matched exit explainers for exits with trailing details.
var prefixed = []struct {
	prefix string
	words  string
}{
	{ExitInterrupted, "the request was interrupted before a reply came. Send “continue” to try again."},
	{ExitSteps, "the step limit was reached before a final answer. Send “continue” to keep going, or raise Max steps under Agent in /settings."},
	{ExitErrorNearSteps, "an error came up near the step limit before a final answer. Check the tool output above, then send “continue”."},
	{ExitRepeated, "the reply kept failing with repeated errors and was stopped instead of retrying forever. Check the errors above, then " +
		"send “continue” to try again."},
}

// Persistence failure explanations keyed by storage fault cause.
var unsaved = map[fault.Cause]string{
	fault.CauseCompression: "the reply stopped because another icebath process was summarizing this session. Your message should " +
		"already be saved, so send it again once the summary is done.",
	fault.CauseCompressionClosed: "the reply stopped because a summary moved this session to a new session, and its continuation could not " +
		"be taken over. Storage is healthy: open the session again so it picks up the new session, then send your message again.",
	fault.CauseTurnLease: "the reply stopped because another icebath process took over this session. Your reply was not saved: wait for " +
		"that process to finish, then send your message again.",
	fault.CauseRowMissing: "this session was deleted from storage while it was open, and icebath could not recreate it, so this " +
		"message was not saved. Send your message again, and if it keeps failing, run /doctor.",
	fault.CauseLocked: "the reply stopped because the session database was busy with another icebath process. Your message should " +
		"already be saved, so send it again in a moment.",
	fault.CauseReplaced: "the session database file was replaced while icebath was running, so this message was not saved. Unsaved " +
		"messages were written to the recovery file reported when saving stopped. Restart icebath to open the current file, run /doctor, " +
		"and send your message again.",
	fault.CauseDeletedWAL: "another icebath process still references an old copy of the session database's write-ahead log, so icebath stopped " +
		"writing to protect the file and this message was not saved. Unsaved messages were written to the recovery file reported when saving " +
		"stopped. Quit all icebath processes for this profile, run /doctor, then restart icebath and send your message again. Do not delete " +
		"any database files while processes are running.",
	fault.CauseCorrupt: "the reply stopped because the session database reported damage, and the session would be lost at the next " +
		"start. Freeing disk space will not help. Repair the database in /storage, or restore a backup in /backups, then send your " +
		"message again.",
	fault.CauseIndex: "the reply stopped because the session search index is damaged and could not be quarantined, so this message was " +
		"not saved. The messages themselves are intact, so do not restore a backup. Rebuild the index with Repair in /storage, or " +
		"restart icebath, which rebuilds it when it opens the store, then send your message again.",
	fault.CauseDisk: "icebath couldn't save this session to disk, so it stopped rather than lose your messages. The disk is probably full: " +
		"free some space, or fix permissions on the icebath data folder, then send your message again.",
}

// Default persistence failure explanation when no specific fault cause is known.
const unsavedDefault = "icebath couldn't save this session, so it stopped rather than lose your messages. The drive may be out of space, " +
	"or another icebath process may lock the database. Close other icebath windows and run /doctor to check storage, then send your " +
	"message again."

// Explain returns an explanatory note for an incomplete or failed turn, or "" for normal text responses or self-explanatory exits.
func Explain(exit string, cause fault.Cause, model string) string {
	exit = strings.TrimSpace(exit)
	if exit == "" || strings.HasPrefix(exit, "text_response") {
		return ""
	}
	model = cmp.Or(strings.TrimSpace(model), "The model")
	if words, ok := explained[exit]; ok {
		return noReply + words(model)
	}
	for _, row := range prefixed {
		if strings.HasPrefix(exit, row.prefix) {
			return noReply + row.words
		}
	}
	if exit == ExitPersistence {
		return noReply + cmp.Or(unsaved[cause], unsavedDefault)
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
