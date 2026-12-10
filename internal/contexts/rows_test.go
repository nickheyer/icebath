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

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Rows of a history of the test's own
func user(text string) *sessionsv1.Message {
	return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: text}
}

func reply(text string) *sessionsv1.Message {
	return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text}
}

// calls returns a reply that calls each tool named, its call ids the names with a c before them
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

// Tools that only read, every other one may change something
func effect(tool string) tools.Effect {
	if strings.HasPrefix(tool, "read") || strings.HasPrefix(tool, "search") {
		return tools.ReadOnly
	}
	return tools.MayChange
}

// paired reports the first tool call with no result after it, or result with no call before it, empty when every one is paired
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

// texts returns each row as its role and its text, for a failure to show
func texts(history []*sessionsv1.Message) []string {
	var out []string
	for _, m := range history {
		out = append(out, fmt.Sprintf("%s:%s", m.GetRole(), contexts.Text(m)))
	}
	return out
}

// The history a model is replayed holds no interrupted run it would repeat: a stopped block of reads goes whole, a stopped block that may
// have changed something stays with its stopped results told as of unknown effect, a reply left calling tools is answered per call or
// dropped, a stray stopped result goes, and a successful result that only quotes the marker stays. Every call keeps its result and every
// result its call, the history given is never changed, and an unchanged history comes back itself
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
		t.Errorf("the replay is not a history a provider takes: %s\n%v", broken, texts(got))
	}
	for i := range history {
		if !proto.Equal(history[i], frozen[i]) {
			t.Fatalf("the history given was changed at %d", i)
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
		t.Fatalf("the replay is %v", texts(got))
	}
	stopped, kept := got[3], got[4]
	if stopped.GetEffectDisposition() != "unknown" || !stopped.GetFailed() || !strings.Contains(stopped.GetText(), "UNKNOWN") ||
		stopped.GetToolCallId() != "cterminal" {
		t.Errorf("a stopped call that may have changed something reads %+v", stopped)
	}
	if kept != history[6] {
		t.Error("a result of the stopped block that finished was rewritten")
	}
	if got[7] != history[9] || got[8] != history[10] {
		t.Error("results that only quote the marker were rewritten")
	}
	read, write := got[11], got[12]
	if read.GetToolCallId() != "cread_file" || read.GetToolCallUid() != "uread_file" || read.GetEffectDisposition() != "none" ||
		!strings.Contains(read.GetText(), "no effect") || strings.Contains(strings.ToLower(read.GetText()), "unknown") {
		t.Errorf("a dangling read reads %+v", read)
	}
	if write.GetToolCallId() != "cwrite_file" || write.GetEffectDisposition() != "unknown" || !strings.Contains(write.GetText(), "UNKNOWN") {
		t.Errorf("a dangling write reads %+v", write)
	}
	reads := []*sessionsv1.Message{user("a"), reply("b"), user("c"), calls("read_file", "search_files")}
	if got := contexts.Canonical(reads, effect, now); len(got) != 3 || paired(got) != "" {
		t.Errorf("a dangling tail of reads replays as %v", texts(got))
	}
	if got := contexts.Canonical(reads, nil, now); len(got) != 6 || got[4].GetEffectDisposition() != "unknown" {
		t.Errorf("with no tool known as a read, a dangling tail replays as %v", texts(got))
	}
	clean := []*sessionsv1.Message{user("hi"), calls("read_file"), result("read_file", "text"), reply("hello")}
	if got := contexts.Canonical(clean, effect, now); &got[0] != &clean[0] || len(got) != len(clean) {
		t.Error("an unchanged history was copied")
	}
	if !contexts.Interrupted(`{"output": "[Command interrupted]", "exit_code": 130}`) || contexts.Interrupted(`{"output": "[Command interrupted]"}`) ||
		contexts.Interrupted("[Command interrupted]\nmore output") || contexts.Interrupted("[Command interruptedly]") {
		t.Error("the shape of a stopped run is misread")
	}
}

// A high-risk confirmation the user typed expires a minute after it was given, as of the turn's clock: its text and every copy of it are
// replaced in place, so the roles still alternate, and a stamp that can't vouch for its age expires too, while a message with no stamp stays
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
		{"given 59 seconds ago", timestamppb.New(now.Add(-59 * time.Second)), false},
		{"given 61 seconds ago", timestamppb.New(now.Add(-61 * time.Second)), true},
		{"stamped after now", timestamppb.New(now.Add(time.Hour)), true},
		{"stamped with no valid time", &timestamppb.Timestamp{Seconds: -1, Nanos: -5}, true},
		{"with no stamp", nil, false},
	}
	for _, c := range cases {
		history := []*sessionsv1.Message{confirm(c.at), reply("ok"), user("are you there?")}
		got := contexts.Canonical(history, effect, now)
		m := got[0]
		if expired := strings.Contains(m.GetText(), "EXPIRED"); expired != c.expires {
			t.Errorf("a confirmation %s expired %v", c.name, expired)
			continue
		}
		if c.expires && (m.GetSent() != "" || m.GetShown() != "" || len(m.GetCarriers()) > 0 || len(m.GetAttachments()) > 0 ||
			m.GetRole() != sessionsv1.Role_ROLE_USER || len(got) != 3 || history[0].GetSent() != "confirm reboot") {
			t.Errorf("a confirmation %s still carries itself: %+v", c.name, m)
		}
	}
	plain := []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "please reboot when ready", Time: timestamppb.New(now.Add(-time.Hour))}}
	if got := contexts.Canonical(plain, effect, now); got[0] != plain[0] {
		t.Error("a message with no confirmation was rewritten")
	}
}

// Every user message and reply but the last that carries nothing a provider counts is sent as a label, never left empty, and a tool
// result is left as it is; a history whose interrupted end is a tool result is closed by a reply before the next user message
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
			t.Errorf("message %d that carries something, a tool result or the last was changed", i)
		}
	}
	if messages[0].GetText() != "" || messages[1].GetText() != "  " {
		t.Error("the messages given were changed")
	}
	if again, n := contexts.Heal(got); n != 0 || &again[0] != &got[0] {
		t.Error("a healed history healed again")
	}
	tail := []*sessionsv1.Message{user("go"), calls("terminal"), result("terminal", "done")}
	for _, c := range []struct {
		text    string
		stopped bool
		hidden  bool
	}{{"", false, true}, {contexts.NoOutput, true, true}, {"  Stopped here.  ", true, false}} {
		closing := contexts.Close(tail, c.text, c.stopped)
		if closing == nil || closing.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || !contexts.Payload(closing) {
			t.Fatalf("a tail of a tool result closed with %+v", closing)
		}
		if hidden := closing.GetDisplay() == "hidden"; hidden != c.hidden || !c.hidden && closing.GetText() != "Stopped here." {
			t.Errorf("closed %q as %+v", c.text, closing)
		}
		if interrupted := closing.GetFinishReason() == "interrupted"; interrupted != c.stopped {
			t.Errorf("closed %q stopped %v as %q", c.text, c.stopped, closing.GetFinishReason())
		}
	}
	if contexts.Close([]*sessionsv1.Message{user("a"), reply("b")}, "x", true) != nil || contexts.Close(nil, "x", true) != nil {
		t.Error("a history that ends on no tool result was closed")
	}
}

// Pictures taken out for a server that refuses them leave every call paired: a tool result or a reply that calls tools left with no
// text reads a note, any other message left with nothing is dropped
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
		t.Fatalf("taken out as %v", texts(got))
	}
	for _, m := range got {
		if len(m.GetMedia()) > 0 {
			t.Errorf("a picture stayed on %v", texts([]*sessionsv1.Message{m}))
		}
	}
	if contexts.Text(got[0]) != "look" || contexts.Text(got[1]) == "" || contexts.Text(got[2]) == "" {
		t.Errorf("the text left is %v", texts(got))
	}
	if len(messages[0].GetMedia()) == 0 {
		t.Error("the messages given were changed")
	}
	plain := []*sessionsv1.Message{user("a"), reply("b")}
	if got := contexts.WithoutImages(plain); &got[0] != &plain[0] {
		t.Error("messages with no picture were copied")
	}
	if got := contexts.Unmarked("Working <toolcall>{\"name\": \"x\"}</ToolCall> done"); got != "Working [processing...] done" {
		t.Errorf("a closed block of call markup reads %q", got)
	}
	if got := contexts.Unmarked("Answer.\n  <toolcall>{\"name\": \"x\""); got != "Answer.\n  [processing...]" {
		t.Errorf("a block left open reads %q", got)
	}
	for _, text := range []string{"no markup here", "write <toolcall> mid-line and never close it"} {
		if got := contexts.Unmarked(text); got != text {
			t.Errorf("%q became %q", text, got)
		}
	}
}

// png returns the header of a PNG of the size given
func pngOf(width, height int) []byte {
	raw := append([]byte("\x89PNG\r\n\x1a\n"), 0, 0, 0, 13)
	raw = append(raw, "IHDR"...)
	raw = binary.BigEndian.AppendUint32(raw, uint32(width))
	return binary.BigEndian.AppendUint32(raw, uint32(height))
}

// The size of a picture is read from its header alone: a PNG's, a JPEG's first frame walked to segment by segment, never past the start
// of its scan, and nothing for any other bytes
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
		{"a PNG", pngOf(3000, 1200), 3000, 1200, true},
		{"a JPEG with its frame after another segment", jpeg(app0, frame), 800, 600, true},
		{"a JPEG whose scan starts before any frame", jpeg(app0, scan, frame), 0, 0, false},
		{"a JPEG whose segment runs past its end", []byte{0xFF, 0xD8, 0xFF, 0xE0, 0xFF, 0xFF, 0, 0, 0, 0, 0, 0}, 0, 0, false},
		{"a PNG cut short", pngOf(10, 10)[:20], 0, 0, false},
		{"bytes of no picture", []byte("GIF89a and more bytes"), 0, 0, false},
	}
	for _, c := range cases {
		if w, h, ok := contexts.ImageSize(c.raw); w != c.width || h != c.height || ok != c.ok {
			t.Errorf("%s: read %dx%d %v", c.name, w, h, ok)
		}
	}
	if !contexts.SmallImage(pngOf(2000, 1999)) || contexts.SmallImage(pngOf(2001, 10)) || contexts.SmallImage([]byte("no header")) {
		t.Error("a small picture is misread")
	}
}

// Old tool pictures are retired in whole batches once a request would cross a limit of the provider: the many-picture limit, raised when
// every picture is small, the byte budget, and the pictures the user attached, which are never retired and leave the newest results at
// the floor. Once retired, a result stays retired for the session, so the cached prompt is never rewritten back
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
		{"under the limit", ones(20), 0, nil, 0, false, 0},
		{"just over the many-picture limit", ones(21), 0, nil, 0, false, contexts.RetireBatch},
		{"well over it", ones(30), 0, nil, 0, false, 2 * contexts.RetireBatch},
		{"small pictures under the hard limit", ones(30), 0, nil, 0, true, 0},
		{"small pictures over the hard limit", ones(101), 0, nil, 0, true, contexts.RetireBatch},
		{"over the byte budget", ones(6), 0, sized(6, 5_000_000), 0, true, 2},
		{"attached pictures alone over the limit", ones(12), 25, nil, 0, false, contexts.RetireBatch},
		{"attached pictures that leave no batch to retire", ones(5), 25, nil, 0, false, 0},
	}
	for _, c := range cases {
		if got := contexts.RetireCount(c.blocks, c.reserved, c.sizes, c.reservedBytes, c.small); got != c.want {
			t.Errorf("%s: retire %d, want %d", c.name, got, c.want)
		}
	}
	var retired contexts.Retired
	ids := []string{"n0", "n1", "n2", "n3", "n4"}
	if got := retired.Latch("s1", 2, ids); got != 2 {
		t.Fatalf("latched %d", got)
	}
	if got := retired.Latch("s1", 0, append([]string{"new"}, ids...)); got != 2 {
		t.Errorf("a result retired before came back: retire %d", got)
	}
	if got := retired.Latch("s2", 0, ids); got != 0 {
		t.Errorf("another session started with %d retired", got)
	}
	var none *contexts.Retired
	if got := none.Latch("s1", 3, ids); got != 3 {
		t.Errorf("no memory widened the retire to %d", got)
	}
}

// A request that carries too many tool pictures sends its oldest results with a note in place of their pictures, every call still paired,
// the pictures the user attached kept, and the messages given unchanged; a later request of the session keeps them retired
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
		t.Fatalf("the evicted history is broken: %s", broken)
	}
	gone := 0
	for i, m := range got {
		if m.GetRole() != sessionsv1.Role_ROLE_TOOL {
			if m != messages[i] {
				t.Errorf("message %d that is no tool result was changed", i)
			}
			continue
		}
		if len(m.GetMedia()) == 0 {
			gone++
			if read := contexts.Text(m); !strings.HasPrefix(read, "screen shot") || !strings.Contains(read, "[screenshot removed to save context]") {
				t.Errorf("a retired result reads %q", read)
			}
		}
	}
	if gone != contexts.RetireBatch || len(got[2].GetMedia()) != 0 || len(got[len(got)-1].GetMedia()) == 0 {
		t.Errorf("retired %d results, the oldest retired %v", gone, len(got[2].GetMedia()) == 0)
	}
	if len(messages[2].GetMedia()) == 0 {
		t.Error("the messages given were changed")
	}
	// Without the attached picture and the two newest results the request fits, and the results retired before stay retired
	shorter := slices.Clone(messages[1 : len(messages)-4])
	if fresh := contexts.EvictToolImages(shorter, nil, "s1"); len(fresh[1].GetMedia()) == 0 {
		t.Fatal("a request that fits retired pictures")
	}
	again := contexts.EvictToolImages(shorter, &retired, "s1")
	if len(again[1].GetMedia()) != 0 || len(again[len(again)-1].GetMedia()) == 0 {
		t.Error("a result retired before came back once the request fit again")
	}
}

// A prune puts the running turn back whole, and is skipped when the index it is given names no user message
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
		t.Fatalf("put back %d, %v", restored, ok)
	}
	for i := 3; i < len(original); i++ {
		if kept[i] != original[i] {
			t.Errorf("message %d of the running turn was pruned", i)
		}
	}
	if all, n, ok := (contexts.Pruning{TurnStart: -1}).Running(original, pruned); !ok || n != 0 || all[5] != pruned[5] {
		t.Error("a prune with no running turn put messages back")
	}
	for _, start := range []int{2, 6, 99} {
		if _, _, ok := (contexts.Pruning{TurnStart: start}).Running(original, pruned); ok {
			t.Errorf("a turn start at %d that names no user message did not skip the prune", start)
		}
	}
	if _, _, ok := (contexts.Pruning{TurnStart: 3}).Running(original, pruned[:5]); ok {
		t.Error("a prune that changed the count of messages was not skipped")
	}
}
