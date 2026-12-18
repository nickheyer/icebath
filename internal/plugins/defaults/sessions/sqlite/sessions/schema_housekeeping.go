package sessions

import (
	"strings"
	"sync"
)

// listFields lists session columns shown in session listings; changes to these columns advance sessions_list_revision.
var listFields = []string{"id", "profile", "source", "surface", "session_key", "display_name", "model", "parent_session_id", "relation",
	"started_at", "ended_at", "end_reason", "message_count", "tool_call_count", "cwd", "git_branch", "git_repo_root", "title", "title_source",
	"archived", "pinned", "hidden", "last_read_at", "handoff_state", "project_id", "owner"}

// Trigger names that maintain sessions_list_revision on session insert, delete, and listed-column updates.
const (
	listInsert = "sessions_list_revision_insert"
	listDelete = "sessions_list_revision_delete"
	listUpdate = "sessions_list_revision_update"
)

// listTriggers lists all triggers required for sessions_list_revision to stay accurate.
var listTriggers = []string{listInsert, listDelete, listUpdate}

// housekeepingSchema returns the triggers that increment sessions_list_revision in state_meta when session list entries change.
var housekeepingSchema = sync.OnceValue(listRevisionSchema)

// listRevisionSchema returns DDL for the three sessions_list_revision triggers over listFields.
func listRevisionSchema() string {
	changed := make([]string, len(listFields))
	for i, field := range listFields {
		changed[i] = "old." + field + " IS NOT new." + field
	}
	bump := `
BEGIN
	INSERT INTO state_meta (key, value) VALUES ('` + listRevisionKey + `', 1)
		ON CONFLICT(key) DO UPDATE SET value = CAST(value AS INTEGER) + 1;
END;
`
	return `
CREATE TRIGGER IF NOT EXISTS ` + listInsert + ` AFTER INSERT ON sessions` + bump + `
CREATE TRIGGER IF NOT EXISTS ` + listDelete + ` AFTER DELETE ON sessions` + bump + `
CREATE TRIGGER IF NOT EXISTS ` + listUpdate + ` AFTER UPDATE OF ` + strings.Join(listFields, ", ") + ` ON sessions
WHEN ` + strings.Join(changed, "\n\tOR ") + bump
}
