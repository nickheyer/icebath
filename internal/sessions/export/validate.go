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

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Check validates an import batch against ImportCheck limits and storable field constraints
// before any writes occur. Returns an InvalidArgument error with ImportErrors details on failure.
func Check(transcripts []*sessionsv1.Transcript) error {
	if n := len(transcripts); n > sessions.ImportMaxSessions {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("At most %s sessions can be imported at once, and %s were sent.",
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
		// Leave SessionId unset when the caller omitted it so errors do not reference a synthetic ID.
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
		text = fmt.Sprintf("Import aborted: %s cannot be imported as provided. See details for each session.",
			strs.Count(len(problems), "session"))
	case only.GetSessionId() != "":
		text = "Import aborted: session " + only.GetSessionId() + " cannot be imported as provided. " + only.GetError()
	default:
		text = "Import aborted: a session cannot be imported as provided. " + only.GetError()
	}
	refused := connect.NewError(connect.CodeInvalidArgument, text)
	detail, err := connectproto.NewErrorDetail(&sessionsv1.ImportErrors{Problems: problems})
	if err != nil {
		return refused
	}
	return refused.WithDetail(detail)
}

// unstorable checks for valid import values that the store schema cannot represent, such as unknown message roles.
func unstorable(item sessions.ImportItem) string {
	roles := roleOf()
	for i, message := range item.Messages {
		if role, _ := message.Value("role").(string); roles[role] == sessionsv1.Role_ROLE_UNSPECIFIED {
			return "session.messages[" + strconv.Itoa(i) + "].role must be user, assistant, tool, or system."
		}
	}
	return ""
}

// payload builds the JSONL import-check object for t without timings and with raw session cost values
// so non-finite numbers are caught during validation.
func payload(t *sessionsv1.Transcript) *jsonx.Object {
	held := record(t)
	delete(held, "timings")
	entry := looseObject(held)
	// Pass raw cost values through so NaN/Inf are caught rather than coerced to null.
	usage := t.GetSession().GetUsage()
	entry.Set("estimated_cost_usd", usage.GetEstimatedCost())
	entry.Set("actual_cost_usd", nil)
	if usage.GetBilled() || usage.GetActualCost() != 0 {
		entry.Set("actual_cost_usd", usage.GetActualCost())
	}
	return entry
}

// looseObject converts a map into a *jsonx.Object with sorted keys and loose-decoded values.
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

// loose normalizes Go values into jsonx.DecodeLoose types while preserving non-finite floats for validation.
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
	// Fallback: round-trip through JSON for any remaining concrete types.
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
