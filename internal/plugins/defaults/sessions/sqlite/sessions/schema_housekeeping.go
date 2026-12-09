package sessions

import "strings"

// listFields lists the session columns that a session list shows. A change to any of them moves the session list revision
var listFields = []string{"id", "profile", "source", "surface", "session_key", "display_name", "model", "parent_session_id", "relation",
	"started_at", "ended_at", "end_reason", "message_count", "tool_call_count", "cwd", "git_branch", "git_repo_root", "title", "title_source",
	"archived", "pinned", "hidden", "last_read_at", "handoff_state", "project_id", "owner"}

// listInsert, listDelete and listUpdate are the triggers that move the session list revision when a session is added, when a session is
// deleted and when a write changes a listed column
const (
	listInsert = "sessions_list_revision_insert"
	listDelete = "sessions_list_revision_delete"
	listUpdate = "sessions_list_revision_update"
)

// listTriggers lists the three triggers that move the session list revision. The revision is current only while all three exist
var listTriggers = []string{listInsert, listDelete, listUpdate}

// housekeepingSchema is the schema fragment for the triggers that move the session list revision, a state_meta counter that moves whenever
// the session list changes. An update that writes a listed column with its stored value leaves the revision unchanged
var housekeepingSchema = listRevisionSchema()

// listRevisionSchema returns the statements that make the three list revision triggers over the listed columns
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
