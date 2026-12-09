package export

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Check validates the transcripts of one import before anything is written, as one import payload: at most sessions.ImportMaxSessions
// of them, and each one as the entry its JSONL backup line holds, against the limits, types and trust window of sessions.ImportCheck and
// the values the store keeps. A transcript without an id is checked under a new id, as the store gives it one. Check returns nil when
// every transcript passes. Otherwise it returns an invalid argument error that says the problem of a lone refused transcript, or counts
// the refused transcripts, and carries every problem, in transcript order, as a sessionsv1.ImportErrors detail
func Check(transcripts []*sessionsv1.Transcript) error {
	if n := len(transcripts); n > sessions.ImportMaxSessions {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("Send at most %s sessions in one import. This import has %s.",
			strs.Number(sessions.ImportMaxSessions), strs.Number(float64(n))))
	}
	var check sessions.ImportCheck
	var problems []*sessionsv1.ImportProblem
	for i, t := range transcripts {
		entry := payload(t)
		named := t.GetSession().GetId() != ""
		if !named {
			entry.Set("id", sessions.NewID(time.Now(), sessions.ImportHex))
		}
		var text, id string
		item, problem := check.Check(entry)
		switch {
		case problem != nil:
			text, id = problem.Error, problem.SessionID
		default:
			text = unstorable(item)
			id, _ = item.Session.Value("id").(string)
		}
		if text == "" {
			continue
		}
		refused := &sessionsv1.ImportProblem{Index: int32(i), Error: text}
		// The new id of a transcript without one is the check's own, so the problem names no session
		if named {
			refused.SessionId = id
		}
		problems = append(problems, refused)
	}
	if len(problems) == 0 {
		return nil
	}
	var text string
	switch only := problems[0]; {
	case len(problems) > 1:
		text = fmt.Sprintf("Nothing was imported, because %s in the import can't be imported as they are. The details name each one and why.",
			strs.Count(len(problems), "session"))
	case only.GetSessionId() != "":
		text = "Nothing was imported, because the session " + only.GetSessionId() + " can't be imported as it is. " + only.GetError()
	default:
		text = "Nothing was imported, because a session in the import can't be imported as it is. " + only.GetError()
	}
	refused := connect.NewError(connect.CodeInvalidArgument, text)
	detail, err := connectproto.NewErrorDetail(&sessionsv1.ImportErrors{Problems: problems})
	if err != nil {
		return refused
	}
	return refused.WithDetail(detail)
}

// unstorable returns the problem of an import entry that passed every payload check but holds a value the store has no place for, and
// empty text when the store keeps all of it: a message role other than user, assistant, tool and system, which a message has no field
// to keep
func unstorable(item sessions.ImportItem) string {
	for i, message := range item.Messages {
		if role, _ := message.Value("role").(string); roleOf[role] == sessionsv1.Role_ROLE_UNSPECIFIED {
			return "session.messages[" + strconv.Itoa(i) + "].role must be user, assistant, tool or system."
		}
	}
	return ""
}

// payload returns the import payload entry of a transcript: the object its JSONL backup line holds without the timings, which the size
// limits leave out, and with the session costs as given, the billed cost null while no call carried one, with every value one that
// jsonx.DecodeLoose gives. Keys are in the order the line
// writes them, and bytes are base64 text as in the line
func payload(t *sessionsv1.Transcript) *jsonx.Object {
	held := record(t)
	delete(held, "timings")
	entry := looseObject(held)
	// The costs go in as given, so a cost that is no finite number is refused here, where a backup line writes it as null
	usage := t.GetSession().GetUsage()
	entry.Set("estimated_cost_usd", usage.GetEstimatedCost())
	entry.Set("actual_cost_usd", nil)
	if usage.GetBilled() || usage.GetActualCost() != 0 {
		entry.Set("actual_cost_usd", usage.GetActualCost())
	}
	return entry
}

// looseObject returns the map as an object with its keys sorted, the order encoding/json writes a map in, and each value loose
func looseObject(values map[string]any) *jsonx.Object {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	out := jsonx.NewObject()
	for _, key := range keys {
		out.Set(key, loose(values[key]))
	}
	return out
}

// loose returns a value of a backup record as jsonx.DecodeLoose gives the JSON encoding/json writes for it: a nil slice or map is null,
// bytes are base64 text, every integer is an int64, a map is an object and a slice is a list. A float that is no finite number stays as it
// is, so the payload checks name it
func loose(value any) any {
	switch v := value.(type) {
	case nil, bool, string, float64, int64:
		return v
	case int:
		return int64(v)
	case int32:
		return int64(v)
	case []byte:
		if v == nil {
			return nil
		}
		return base64.StdEncoding.EncodeToString(v)
	case []string:
		if v == nil {
			return nil
		}
		out := make([]any, len(v))
		for i, text := range v {
			out[i] = text
		}
		return out
	case []map[string]any:
		if v == nil {
			return nil
		}
		out := make([]any, len(v))
		for i, values := range v {
			out[i] = loose(values)
		}
		return out
	case map[string]any:
		if v == nil {
			return nil
		}
		return looseObject(v)
	case map[string][]byte:
		if v == nil {
			return nil
		}
		values := make(map[string]any, len(v))
		for key, data := range v {
			values[key] = data
		}
		return looseObject(values)
	}
	// Any other value is read back from its JSON, as a restore of its line reads it
	data, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	decoded, err := jsonx.DecodeLoose(data)
	if err != nil {
		return nil
	}
	return decoded
}
