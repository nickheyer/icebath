package contexts_test

import (
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Test message constructors.
func user(text string) *sessionsv1.Message {
	return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: text}
}

func reply(text string) *sessionsv1.Message {
	return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text}
}

// calls returns an assistant message invoking the named tools with synthetic call IDs.
func calls(names ...string) *sessionsv1.Message {
	m := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT}
	for _, name := range names {
		m.ToolCalls = append(m.ToolCalls, &sessionsv1.ToolCall{Id: "c" + name, Uid: "u" + name, Name: name, Arguments: "{}"})
	}
	return m
}

func result(name, text string) *sessionsv1.Message {
	return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "c" + name, ToolCallUid: "u" + name, ToolName: name, Text: text}
}

// effect classifies read/search tools as ReadOnly and all others as MayChange.
func effect(tool string) tools.Effect {
	if strings.HasPrefix(tool, "read") || strings.HasPrefix(tool, "search") {
		return tools.ReadOnly
	}
	return tools.MayChange
}

// paired verifies that every assistant tool call has a matching tool result and vice versa.
func paired(history []*sessionsv1.Message) string {
	open := map[string]bool{}
	for _, m := range history {
		switch m.GetRole() {
		case sessionsv1.Role_ROLE_ASSISTANT:
			for id := range open {
				return "call " + id + " has no result"
			}
			for _, call := range m.GetToolCalls() {
				open[call.GetId()] = true
			}
		case sessionsv1.Role_ROLE_TOOL:
			if !open[m.GetToolCallId()] {
				return "result " + m.GetToolCallId() + " has no call"
			}
			delete(open, m.GetToolCallId())
		default:
			for id := range open {
				return "call " + id + " has no result"
			}
		}
	}
	for id := range open {
		return "call " + id + " has no result"
	}
	return ""
}

// texts formats history rows as role:text pairs for debugging test failures.
func texts(history []*sessionsv1.Message) []string {
	var out []string
	for _, m := range history {
		out = append(out, fmt.Sprintf("%s:%s", m.GetRole(), contexts.Text(m)))
	}
	return out
}

// Canonical strips interrupted read-only blocks, recovers interrupted/dangling side-effecting calls, drops stray stopped results, preserves marker quotes, and returns clean histories unchanged.
func TestTheReplayedHistoryHoldsNoInterruptedRun(t *testing.T) {
	t.Parallel()
	now := time.Unix(10_000, 0)
	grep := `{"output": "docs.txt:12: [execution interrupted - user stop]\nloop.py:4: [Command interrupted]", "exit_code": 0}`
	doc := "how interrupts render:\n[Command interrupted]\n(the marker above is documentation)"
	history := []*sessionsv1.Message{
		user("first"),
		calls("read_file"), result("read_file", `{"output": "[execution interrupted - user stop]", "exit_code": -1}`),
		user("second"),
		calls("terminal", "search_files"), result("terminal", "partial\n[Command interrupted]"), result("search_files", "found 3"),
		user("third"),
		calls("search_files", "read_file"), result("search_files", grep), result("read_file", doc),
		user("fourth"),
		result("stray", "[Command interrupted]"),
		calls("read_file", "write_file"),
	}
	frozen := make([]*sessionsv1.Message, len(history))
	for i, m := range history {
		frozen[i] = proto.Clone(m).(*sessionsv1.Message)
	}
	got := contexts.Canonical(history, effect, now)
	if broken := paired(got); broken != "" {
		t.Errorf("replay has unpaired tool call: %s\n%v", broken, texts(got))
	}
	for i := range history {
		if !proto.Equal(history[i], frozen[i]) {
			t.Fatalf("input history mutated at index %d", i)
		}
	}
	roles := func(ms []*sessionsv1.Message) []sessionsv1.Role {
		var out []sessionsv1.Role
		for _, m := range ms {
			out = append(out, m.GetRole())
		}
		return out
	}
	want := []sessionsv1.Role{sessionsv1.Role_ROLE_USER, sessionsv1.Role_ROLE_USER, sessionsv1.Role_ROLE_ASSISTANT, sessionsv1.Role_ROLE_TOOL,
		sessionsv1.Role_ROLE_TOOL, sessionsv1.Role_ROLE_USER, sessionsv1.Role_ROLE_ASSISTANT, sessionsv1.Role_ROLE_TOOL,
		sessionsv1.Role_ROLE_TOOL, sessionsv1.Role_ROLE_USER, sessionsv1.Role_ROLE_ASSISTANT, sessionsv1.Role_ROLE_TOOL,
		sessionsv1.Role_ROLE_TOOL}
	if !slices.Equal(roles(got), want) {
		t.Fatalf("replay roles mismatch: %v", texts(got))
	}
	stopped, kept := got[3], got[4]
	if stopped.GetEffectDisposition() != "unknown" || !stopped.GetFailed() || !strings.Contains(stopped.GetText(), "UNKNOWN") ||
		stopped.GetToolCallId() != "cterminal" {
		t.Errorf("interrupted mutating call = %+v", stopped)
	}
	if kept != history[6] {
		t.Error("completed result in interrupted block was unexpectedly rewritten")
	}
	if got[7] != history[9] || got[8] != history[10] {
		t.Error("results quoting interrupt marker were unexpectedly rewritten")
	}
	read, write := got[11], got[12]
	if read.GetToolCallId() != "cread_file" || read.GetToolCallUid() != "uread_file" || read.GetEffectDisposition() != "none" ||
		!strings.Contains(read.GetText(), "no effect") || strings.Contains(strings.ToLower(read.GetText()), "unknown") {
		t.Errorf("dangling read = %+v", read)
	}
	if write.GetToolCallId() != "cwrite_file" || write.GetEffectDisposition() != "unknown" || !strings.Contains(write.GetText(), "UNKNOWN") {
		t.Errorf("dangling write = %+v", write)
	}
	reads := []*sessionsv1.Message{user("a"), reply("b"), user("c"), calls("read_file", "search_files")}
	if got := contexts.Canonical(reads, effect, now); len(got) != 3 || paired(got) != "" {
		t.Errorf("dangling read-only tail replayed as %v", texts(got))
	}
	if got := contexts.Canonical(reads, nil, now); len(got) != 6 || got[4].GetEffectDisposition() != "unknown" {
		t.Errorf("dangling tail with nil effect classifier replayed as %v", texts(got))
	}
	clean := []*sessionsv1.Message{user("hi"), calls("read_file"), result("read_file", "text"), reply("hello")}
	if got := contexts.Canonical(clean, effect, now); &got[0] != &clean[0] || len(got) != len(clean) {
		t.Error("clean history was unexpectedly copied")
	}
	if !contexts.Interrupted(`{"output": "[Command interrupted]", "exit_code": 130}`) || contexts.Interrupted(`{"output": "[Command interrupted]"}`) ||
		contexts.Interrupted("[Command interrupted]\nmore output") || contexts.Interrupted("[Command interruptedly]") {
		t.Error("Interrupted misclassified marker input")
	}
}

// High-risk confirmations expire after ConfirmationExpiry (or when timestamps are invalid or future-dated); unstamped messages remain untouched.
func TestAHighRiskConfirmationExpiresOnReplay(t *testing.T) {
	t.Parallel()
	now := time.Unix(10_000, 0)
	confirm := func(at *timestamppb.Timestamp) *sessionsv1.Message {
		return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "Yes, CONFIRM REBOOT now", Sent: "confirm reboot", Shown: "confirm reboot",
			Carriers: map[string][]byte{"raw": []byte("confirm reboot")}, Attachments: []*sessionsv1.Attachment{{}}, Time: at}
	}
	cases := []struct {
		name    string
		at      *timestamppb.Timestamp
		expires bool
	}{
		{"59 seconds ago", timestamppb.New(now.Add(-59 * time.Second)), false},
		{"61 seconds ago", timestamppb.New(now.Add(-61 * time.Second)), true},
		{"future timestamp", timestamppb.New(now.Add(time.Hour)), true},
		{"invalid timestamp", &timestamppb.Timestamp{Seconds: -1, Nanos: -5}, true},
		{"no timestamp", nil, false},
	}
	for _, c := range cases {
		history := []*sessionsv1.Message{confirm(c.at), reply("ok"), user("are you there?")}
		got := contexts.Canonical(history, effect, now)
		m := got[0]
		if expired := strings.Contains(m.GetText(), "EXPIRED"); expired != c.expires {
			t.Errorf("%s: expired=%v, want %v", c.name, expired, c.expires)
			continue
		}
		if c.expires && (m.GetSent() != "" || m.GetShown() != "" || len(m.GetCarriers()) > 0 || len(m.GetAttachments()) > 0 ||
			m.GetRole() != sessionsv1.Role_ROLE_USER || len(got) != 3 || history[0].GetSent() != "confirm reboot") {
			t.Errorf("%s: expired confirmation still retained original fields: %+v", c.name, m)
		}
	}
	plain := []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "please reboot when ready", Time: timestamppb.New(now.Add(-time.Hour))}}
	if got := contexts.Canonical(plain, effect, now); got[0] != plain[0] {
		t.Error("non-confirmation message was unexpectedly rewritten")
	}
}

// Heal populates empty non-trailing user/assistant messages with NoOutput, and Close appends an assistant reply to trailing tool results.
func TestAHealedHistoryIsOneAProviderTakes(t *testing.T) {
	t.Parallel()
	empty := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "  "}
	carrier := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Carriers: map[string][]byte{"sig": []byte("x")}}
	reasoning := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Reasoning: "thought"}
	picture := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Media: []*sessionsv1.Media{{MimeType: "image/png", Data: []byte{1}}}}
	blankTool := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "c1"}
	last := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER}
	messages := []*sessionsv1.Message{user(""), empty, carrier, reasoning, picture, calls("read_file"), blankTool, last}
	got, healed := contexts.Heal(messages)
	if healed != 2 || contexts.Text(got[0]) != contexts.NoOutput || contexts.Text(got[1]) != contexts.NoOutput {
		t.Errorf("healed %d: %v", healed, texts(got))
	}
	for i := 2; i < len(messages); i++ {
		if got[i] != messages[i] {
			t.Errorf("message %d was unexpectedly modified", i)
		}
	}
	if messages[0].GetText() != "" || messages[1].GetText() != "  " {
		t.Error("input slice was mutated")
	}
	if again, n := contexts.Heal(got); n != 0 || &again[0] != &got[0] {
		t.Error("already-healed history was modified on second Heal")
	}
	tail := []*sessionsv1.Message{user("go"), calls("terminal"), result("terminal", "done")}
	for _, c := range []struct {
		text    string
		stopped bool
		hidden  bool
	}{{"", false, true}, {contexts.NoOutput, true, true}, {"  Stopped here.  ", true, false}} {
		closing := contexts.Close(tail, c.text, c.stopped)
		if closing == nil || closing.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || !contexts.Payload(closing) {
			t.Fatalf("Close returned invalid message %+v", closing)
		}
		if hidden := closing.GetDisplay() == "hidden"; hidden != c.hidden || !c.hidden && closing.GetText() != "Stopped here." {
			t.Errorf("Close(%q) = %+v", c.text, closing)
		}
		if interrupted := closing.GetFinishReason() == "interrupted"; interrupted != c.stopped {
			t.Errorf("Close(%q, stopped=%v) FinishReason = %q", c.text, c.stopped, closing.GetFinishReason())
		}
	}
	if contexts.Close([]*sessionsv1.Message{user("a"), reply("b")}, "x", true) != nil || contexts.Close(nil, "x", true) != nil {
		t.Error("Close unexpectedly generated reply when tail is not a tool result")
	}
}

// WithoutImages strips images while keeping tool calls paired and leaving clean slices uncopied; Unmarked replaces tool-call markup.
func TestPicturesTakenOutLeaveEveryCallPaired(t *testing.T) {
	t.Parallel()
	png := []*sessionsv1.Media{{MimeType: "image/png", Data: []byte{1, 2}}}
	shot := calls("screenshot")
	shot.Media = png
	pictured := result("screenshot", "")
	pictured.Media = png
	captioned := user("look")
	captioned.Media = png
	alone := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Media: png}
	messages := []*sessionsv1.Message{captioned, alone, shot, pictured, reply("seen")}
	got := contexts.WithoutImages(messages)
	if len(got) != 4 || paired(got) != "" || got[4-1] != messages[4] {
		t.Fatalf("WithoutImages = %v", texts(got))
	}
	for _, m := range got {
		if len(m.GetMedia()) > 0 {
			t.Errorf("image remained on %v", texts([]*sessionsv1.Message{m}))
		}
	}
	if contexts.Text(got[0]) != "look" || contexts.Text(got[1]) == "" || contexts.Text(got[2]) == "" {
		t.Errorf("unexpected stripped text: %v", texts(got))
	}
	if len(messages[0].GetMedia()) == 0 {
		t.Error("input slice was mutated")
	}
	plain := []*sessionsv1.Message{user("a"), reply("b")}
	if got := contexts.WithoutImages(plain); &got[0] != &plain[0] {
		t.Error("imageless messages were unexpectedly copied")
	}
	if got := contexts.Unmarked("Working <toolcall>{\"name\": \"x\"}</ToolCall> done"); got != "Working [processing...] done" {
		t.Errorf("closed markup = %q", got)
	}
	if got := contexts.Unmarked("Answer.\n  <toolcall>{\"name\": \"x\""); got != "Answer.\n  [processing...]" {
		t.Errorf("unclosed markup = %q", got)
	}
	for _, text := range []string{"no markup here", "write <toolcall> mid-line and never close it"} {
		if got := contexts.Unmarked(text); got != text {
			t.Errorf("Unmarked(%q) = %q", text, got)
		}
	}
}

// pngOf constructs a synthetic PNG header with the specified dimensions.
func pngOf(width, height int) []byte {
	raw := append([]byte("\x89PNG\r\n\x1a\n"), 0, 0, 0, 13)
	raw = append(raw, "IHDR"...)
	raw = binary.BigEndian.AppendUint32(raw, uint32(width))
	return binary.BigEndian.AppendUint32(raw, uint32(height))
}

// ImageSize extracts dimensions from PNG and JPEG headers (stopping before SOS) and SmallImage checks ManyImageSide.
func TestAPicturesSizeIsReadFromItsHeader(t *testing.T) {
	t.Parallel()
	jpeg := func(segments ...[]byte) []byte {
		raw := []byte{0xFF, 0xD8}
		for _, segment := range segments {
			raw = append(raw, segment...)
		}
		return append(raw, make([]byte, 16)...)
	}
	app0 := []byte{0xFF, 0xE0, 0x00, 0x04, 0x00, 0x00}
	frame := []byte{0xFF, 0xC0, 0x00, 0x11, 0x08, 0x02, 0x58, 0x03, 0x20, 0x03, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	scan := []byte{0xFF, 0xDA, 0x00, 0x08, 0, 0, 0, 0, 0, 0}
	cases := []struct {
		name          string
		raw           []byte
		width, height int
		ok            bool
	}{
		{"valid PNG", pngOf(3000, 1200), 3000, 1200, true},
		{"JPEG with SOF after APP0", jpeg(app0, frame), 800, 600, true},
		{"JPEG with SOS before SOF", jpeg(app0, scan, frame), 0, 0, false},
		{"JPEG with truncated segment", []byte{0xFF, 0xD8, 0xFF, 0xE0, 0xFF, 0xFF, 0, 0, 0, 0, 0, 0}, 0, 0, false},
		{"truncated PNG", pngOf(10, 10)[:20], 0, 0, false},
		{"unsupported image format", []byte("GIF89a and more bytes"), 0, 0, false},
	}
	for _, c := range cases {
		if w, h, ok := contexts.ImageSize(c.raw); w != c.width || h != c.height || ok != c.ok {
			t.Errorf("%s: ImageSize = %dx%d %v, want %dx%d %v", c.name, w, h, ok, c.width, c.height, c.ok)
		}
	}
	if !contexts.SmallImage(pngOf(2000, 1999)) || contexts.SmallImage(pngOf(2001, 10)) || contexts.SmallImage([]byte("no header")) {
		t.Error("SmallImage misclassified dimensions")
	}
}

// RetireCount retires oldest tool images in batches when block or byte limits are exceeded, and Retired.Latch keeps retired items latched per session.
func TestOldToolPicturesAreRetiredInWholeBatches(t *testing.T) {
	t.Parallel()
	ones := func(n int) []int {
		out := make([]int, n)
		for i := range out {
			out[i] = 1
		}
		return out
	}
	sized := func(n, each int) []int {
		out := make([]int, n)
		for i := range out {
			out[i] = each
		}
		return out
	}
	cases := []struct {
		name          string
		blocks        []int
		reserved      int
		sizes         []int
		reservedBytes int
		small         bool
		want          int
	}{
		{"under limit", ones(20), 0, nil, 0, false, 0},
		{"just over many-image limit", ones(21), 0, nil, 0, false, contexts.RetireBatch},
		{"well over many-image limit", ones(30), 0, nil, 0, false, 2 * contexts.RetireBatch},
		{"small images under hard limit", ones(30), 0, nil, 0, true, 0},
		{"small images over hard limit", ones(101), 0, nil, 0, true, contexts.RetireBatch},
		{"over byte budget", ones(6), 0, sized(6, 5_000_000), 0, true, 2},
		{"user attachments exceed limit", ones(12), 25, nil, 0, false, contexts.RetireBatch},
		{"user attachments with no retireable batch", ones(5), 25, nil, 0, false, 0},
	}
	for _, c := range cases {
		if got := contexts.RetireCount(c.blocks, c.reserved, c.sizes, c.reservedBytes, c.small); got != c.want {
			t.Errorf("%s: RetireCount = %d, want %d", c.name, got, c.want)
		}
	}
	var retired contexts.Retired
	ids := []string{"n0", "n1", "n2", "n3", "n4"}
	if got := retired.Latch("s1", 2, ids); got != 2 {
		t.Fatalf("latched %d, want 2", got)
	}
	if got := retired.Latch("s1", 0, append([]string{"new"}, ids...)); got != 2 {
		t.Errorf("previously retired result was un-latched: got %d, want 2", got)
	}
	if got := retired.Latch("s2", 0, ids); got != 0 {
		t.Errorf("new session s2 started with %d retired, want 0", got)
	}
	var none *contexts.Retired
	if got := none.Latch("s1", 3, ids); got != 3 {
		t.Errorf("nil Retired modified retire count to %d, want 3", got)
	}
}

// EvictToolImages replaces oldest tool-result images with notes while preserving user attachments, call pairing, input slices, and session latches.
func TestEvictedToolPicturesLeaveTheHistoryWhole(t *testing.T) {
	t.Parallel()
	big := []*sessionsv1.Media{{MimeType: "image/png", Data: pngOf(3000, 3000)}}
	attached := user("see this")
	attached.Media = big
	messages := []*sessionsv1.Message{attached}
	for i := range 21 {
		name := fmt.Sprintf("shot%02d", i)
		shot := result(name, "screen "+name)
		shot.Media = big
		messages = append(messages, calls(name), shot)
	}
	var retired contexts.Retired
	got := contexts.EvictToolImages(messages, &retired, "s1")
	if broken := paired(got); broken != "" || len(got) != len(messages) {
		t.Fatalf("evicted history invalid: %s", broken)
	}
	gone := 0
	for i, m := range got {
		if m.GetRole() != sessionsv1.Role_ROLE_TOOL {
			if m != messages[i] {
				t.Errorf("non-tool message %d was unexpectedly modified", i)
			}
			continue
		}
		if len(m.GetMedia()) == 0 {
			gone++
			if read := contexts.Text(m); !strings.HasPrefix(read, "screen shot") || !strings.Contains(read, "[screenshot removed to save context]") {
				t.Errorf("evicted tool result = %q", read)
			}
		}
	}
	if gone != contexts.RetireBatch || len(got[2].GetMedia()) != 0 || len(got[len(got)-1].GetMedia()) == 0 {
		t.Errorf("retired %d results (oldest cleared=%v)", gone, len(got[2].GetMedia()) == 0)
	}
	if len(messages[2].GetMedia()) == 0 {
		t.Error("input slice was mutated")
	}
	// Once retired, results remain evicted even after attached images are removed on later turns.
	shorter := slices.Clone(messages[1 : len(messages)-4])
	if fresh := contexts.EvictToolImages(shorter, nil, "s1"); len(fresh[1].GetMedia()) == 0 {
		t.Fatal("EvictToolImages evicted images when request already fit")
	}
	again := contexts.EvictToolImages(shorter, &retired, "s1")
	if len(again[1].GetMedia()) != 0 || len(again[len(again)-1].GetMedia()) == 0 {
		t.Error("previously retired result reappeared after request shrank")
	}
}

// Pruning.Running restores active-turn messages from original and aborts if TurnStart is invalid or slice lengths mismatch.
func TestARunningTurnIsNeverPruned(t *testing.T) {
	t.Parallel()
	original := []*sessionsv1.Message{user("old"), calls("read_file"), result("read_file", "long output"), user("now"), calls("terminal"),
		result("terminal", "running output")}
	pruned := slices.Clone(original)
	for i := range pruned {
		pruned[i] = contexts.Rewritten(pruned[i], "[pruned]")
	}
	kept, restored, ok := contexts.Pruning{TurnStart: 3}.Running(original, pruned)
	if !ok || restored != 3 || kept[2] != pruned[2] {
		t.Fatalf("Running restored %d, ok=%v", restored, ok)
	}
	for i := 3; i < len(original); i++ {
		if kept[i] != original[i] {
			t.Errorf("active-turn message %d was pruned", i)
		}
	}
	if all, n, ok := (contexts.Pruning{TurnStart: -1}).Running(original, pruned); !ok || n != 0 || all[5] != pruned[5] {
		t.Error("Running with TurnStart=-1 unexpectedly restored messages")
	}
	for _, start := range []int{2, 6, 99} {
		if _, _, ok := (contexts.Pruning{TurnStart: start}).Running(original, pruned); ok {
			t.Errorf("Running with invalid TurnStart=%d did not abort", start)
		}
	}
	if _, _, ok := (contexts.Pruning{TurnStart: 3}).Running(original, pruned[:5]); ok {
		t.Error("Running with mismatched slice length did not abort")
	}
}
