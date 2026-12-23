package server

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Test prompt text sent in user-turn tests.
const userTurnText = "Say done."

// userTurnWire records request.UserTurn per attempt, failing the first call with a 503 RetryAfter so retries can be verified.
type userTurnWire struct {
	mu    sync.Mutex
	turns []bool
}

func (w *userTurnWire) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{provider.ModeChatCompletions: func(route provider.Route) (provider.Client, error) {
		return userTurnClient{wire: w, route: route}, nil
	}}
}

type userTurnClient struct {
	wire  *userTurnWire
	route provider.Route
}

func (c userTurnClient) Route() provider.Route { return c.route }

func (c userTurnClient) Stream(_ context.Context, request *provider.Request, _ provider.StreamFunc) (*provider.Response, error) {
	answer := func(text string) *provider.Response {
		return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text}, FinishReason: "stop"}
	}
	last := ""
	for _, message := range request.Messages {
		if message.GetRole() == sessionsv1.Role_ROLE_USER {
			last = message.GetText()
		}
	}
	if request.SessionID == "" || !strings.Contains(last, userTurnText) {
		return answer(`{"title": "Done"}`), nil
	}
	w := c.wire
	w.mu.Lock()
	w.turns = append(w.turns, request.UserTurn)
	first := len(w.turns) == 1
	w.mu.Unlock()
	if first {
		return nil, &provider.APIError{Provider: c.route.Provider, Model: request.Model, StatusCode: 503, Kind: provider.ErrServer,
			Message: "The server is busy.", RetryAfter: time.Millisecond}
	}
	return answer("Done."), nil
}

// Only the initial attempt of a user turn sets UserTurn=true (subsequent retries after transient server errors set UserTurn=false).
func TestOnlyTheFirstAttemptOfTheUsersRequestIsTheirTurn(t *testing.T) {
	rig := ledgered(t, false)
	wire := &userTurnWire{}
	rig.a.transports.Register(wire)
	if err := rig.a.wrote(context.Background(), rig.id, writing{text: userTurnText, surface: "tui"}); err != nil {
		t.Fatal(err)
	}
	rig.until(t, "user turn completed", settled(userTurnText, authority.OutcomeCompleted))
	wire.mu.Lock()
	turns := slices.Clone(wire.turns)
	wire.mu.Unlock()
	if !slices.Equal(turns, []bool{true, false}) {
		t.Errorf("got UserTurn sequence %v, want [true false]", turns)
	}
}

// Verify that an attachment reads a base64 data URL, a known image type gets its file ending, a file name loses its control
// characters, and an @file reference is quoted when it ends in a line range.
func TestAttachmentsReadDataURLsNamesAndReferences(t *testing.T) {
	for url, want := range map[string]string{"data:text/plain;charset=utf-8;base64,aGVs\nbG8=": "hello", "aGVsbG8=": "hello",
		"DATA:image/png;base64,aGk": "hi"} {
		if data, sent, err := sentBytes(&agentv1.AttachRequest{DataUrl: url}); err != nil || !sent || string(data) != want {
			t.Errorf("sentBytes(%q) = %q, %v, %v, want %q", url, data, sent, err, want)
		}
	}
	for mime, want := range map[string]string{"image/jpeg": ".jpg", "image/x-icon": ".ico", "image/heif": ".heif", "image/svg+xml": "",
		"text/plain": ""} {
		if got := imageEnding(mime); got != want {
			t.Errorf("imageEnding(%q) = %q, want %q", mime, got, want)
		}
	}
	for name, want := range map[string]string{"a\x01b\x1f.txt": "a_b_.txt", "C:\\docs\\re\x07\x08port.pdf": "re_port.pdf", "\x00\x01": "_"} {
		if got := cleanName(name); got != want {
			t.Errorf("cleanName(%q) = %q, want %q", name, got, want)
		}
	}
	for path, want := range map[string]string{"notes/a.txt": "@file:notes/a.txt", "notes/a.txt:12": "@file:`notes/a.txt:12`",
		"notes/a.txt:12-20": "@file:`notes/a.txt:12-20`", "notes/a.txt:x": "@file:notes/a.txt:x"} {
		if got := fileReference(path); got != want {
			t.Errorf("fileReference(%q) = %q, want %q", path, got, want)
		}
	}
}

// Verify that a turn recognizes a bare bracketed marker, a slash command word, an echoed compaction handoff, the skills that were
// preloaded or viewed, and the head that starts a folded process notice.
func TestTurnMarkersCommandsHandoffsAndSkills(t *testing.T) {
	for text, want := range map[string]bool{"[memory]": true, "[tool.call-1]": true, "[memory] saved": false, "[1x]": false} {
		if got := bareMarker().MatchString(text); got != want {
			t.Errorf("bareMarker matches %q = %v, want %v", text, got, want)
		}
	}
	for word, want := range map[string]bool{"/model": true, "/a-b_c9": true, "/9lives": false, "model": false, "/": false} {
		if got := named().MatchString(word); got != want {
			t.Errorf("named matches %q = %v, want %v", word, got, want)
		}
	}
	var handoff string
	for _, frame := range contexts.Frames() {
		if strings.HasPrefix(contexts.Handoff, frame) {
			handoff = frame
		}
	}
	if reply := handoff + " Earlier turns were compacted.\n" + contexts.TaskHeading + "\nFix the build."; !echoed(reply) {
		t.Errorf("a reply that repeats the handoff and its task heading is not an echo:\n%s", reply)
	}
	if reply := handoff + " Earlier turns were compacted.\nFix the build."; echoed(reply) {
		t.Errorf("a reply that names the handoff without its task heading is an echo:\n%s", reply)
	}
	history := []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Sent: `[IMPORTANT: The user started this session with the "beta" skill preloaded.]`},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Name: "skill_view", Arguments: `{"name": "gamma"}`},
			{Name: "skill_view", Arguments: `{"name": "delta", "file_path": "notes.md"}`}, {Name: "terminal", Arguments: `{"name": "epsilon"}`}}},
	}
	if got, want := loadedSkills([]string{"alpha", "beta"}, history), []string{"alpha", "beta", "gamma"}; !slices.Equal(got, want) {
		t.Errorf("loadedSkills = %q, want %q", got, want)
	}
	waiting := queued{key: noticeCompletion + ":p1", text: fmt.Sprintf(foldHead, 1) + "\n\nThe first process finished."}
	got := queued{key: noticeCompletion + ":p2", text: "The second process finished."}.folded(waiting)
	if want := fmt.Sprintf(foldHead, 2) + "\n\nThe first process finished.\n\nThe second process finished."; got.text != want {
		t.Errorf("folded text = %q, want %q", got.text, want)
	}
	if want := noticeCompletion + ":p1,p2"; got.key != want {
		t.Errorf("folded key = %q, want %q", got.key, want)
	}
}
