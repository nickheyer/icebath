package voice

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/discord/voice/voicetest"
)

// plainCodec is a codec that does not need a library
var plainCodec = &Codec{
	Encoder: func() (Encoder, error) { return voicetest.Codec{}, nil },
	Decoder: func() (Decoder, error) { return voicetest.Codec{}, nil },
}

// exchange mocks Discord gateway voice state/server signaling for tests.
type exchange struct {
	server *voicetest.Server
	mu     sync.Mutex
	call   *Call
	asked  []string
	// Suppresses state/server responses to simulate join timeouts.
	mute bool
}

func (e *exchange) Voice(server, channel string, mute, deaf bool) error {
	e.mu.Lock()
	e.asked = append(e.asked, channel)
	call, silent := e.call, e.mute
	e.mu.Unlock()
	if call == nil || silent {
		return nil
	}
	// Deliver events synchronously to verify race-free handshake handling.
	call.State(channel, "session-1")
	if channel != "" {
		call.Server("token-1", e.server.Endpoint())
	}
	return nil
}

func (e *exchange) channels() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.asked)
}

// calling connects a test Call to server and returns it with the mock gateway and ended counter.
func calling(t *testing.T, server *voicetest.Server, e2ee E2EE, lead time.Duration) (*Call, *exchange, *int) {
	t.Helper()
	main := &exchange{server: server}
	ended := new(int)
	var counting sync.Mutex
	call, err := Join(context.Background(), Options{Main: main, Dialer: server.Dialer(), E2EE: e2ee, Codec: plainCodec, Self: "100",
		Server: "200", Lead: lead, Ended: func() {
			counting.Lock()
			*ended++
			counting.Unlock()
		}}, "300")
	if err != nil {
		t.Fatal(err)
	}
	main.mu.Lock()
	main.call = call
	main.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), voicetest.Patience)
	defer cancel()
	if err := call.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { call.Leave(context.Background()) })
	return call, main, ended
}

// tone generates frames of constant 16-bit PCM sample values.
func tone(sample int16, frames int) []byte {
	out := make([]byte, frames*frameBytes)
	for i := 0; i < len(out); i += 2 {
		binary.LittleEndian.PutUint16(out[i:], uint16(sample))
	}
	return out
}

// carried strips the 12-byte RTP header from packet.
func carried(packet []byte) []byte { return packet[12:] }

func TestCallsSpeak(t *testing.T) {
	server := voicetest.Start(t)
	call, main, ended := calling(t, server, nil, 40*time.Millisecond)
	if !call.Connected() || call.Channel() != "300" {
		t.Fatalf("unexpected call state: connected=%v, channel=%q", call.Connected(), call.Channel())
	}
	// Identify payload carries server/user/session/token and max DAVE protocol version 0.
	said := server.Opened(0)
	if said["server_id"] != "200" || said["user_id"] != "100" || said["session_id"] != "session-1" || said["token"] != "token-1" ||
		said["max_dave_protocol_version"] != float64(0) {
		t.Fatalf("unexpected identify payload: %v", said)
	}
	if picked := server.Frame(5); picked.D["speaking"] != float64(0) || picked.D["ssrc"] != float64(voicetest.Own) {
		t.Fatalf("unexpected initial speaking frame: %v", picked.D)
	}
	// Mixer lines play after lead-in silence and end with trailing silence frames.
	line := call.Mixer().Line()
	line.Write(tone(1000, 3))
	line.End()
	packets := server.Played(10)
	for i, packet := range packets {
		want := voicetest.Packed(0)
		switch {
		case i >= 2 && i < 5:
			want = voicetest.Packed(1000)
		case i >= 5:
			want = silence
		}
		if !bytes.Equal(carried(packet), want) {
			t.Fatalf("packet %d = %v, want %v", i, carried(packet), want)
		}
		if sequence := binary.BigEndian.Uint16(packet[2:]); sequence != uint16(i+1) {
			t.Fatalf("packet %d sequence = %d, want %d", i, sequence, i+1)
		}
		if stamp := binary.BigEndian.Uint32(packet[4:]); stamp != uint32(i*frameSamples) {
			t.Fatalf("packet %d timestamp = %d, want %d", i, stamp, i*frameSamples)
		}
		if source := binary.BigEndian.Uint32(packet[8:]); source != voicetest.Own {
			t.Fatalf("packet %d ssrc = %d, want %d", i, source, voicetest.Own)
		}
	}
	select {
	case <-line.Done():
	case <-time.After(voicetest.Patience):
		t.Fatal("line.Done() did not close after playback")
	}
	if on := server.Frame(5); on.D["speaking"] != float64(1) {
		t.Fatalf("expected speaking=1, got %v", on.D)
	}
	if off := server.Frame(5); off.D["speaking"] != float64(0) {
		t.Fatalf("expected speaking=0, got %v", off.D)
	}
	if !server.Quiet(200 * time.Millisecond) {
		t.Fatal("call sent audio while idle")
	}
	// Keep sends a UDP keepalive packet.
	if err := call.Keep(); err != nil {
		t.Fatal(err)
	}
	// Leave notifies Discord, invokes Ended once, and closes the mixer.
	call.Leave(context.Background())
	select {
	case <-call.Done():
	default:
		t.Fatal("call.Done() did not close after Leave")
	}
	if asked := main.channels(); !slices.Equal(asked, []string{"300", ""}) || *ended != 1 || call.Connected() {
		t.Fatalf("unexpected leave state: channels=%q, ended=%d, connected=%v", asked, *ended, call.Connected())
	}
	late := call.Mixer().Line()
	late.Write(tone(5, 1))
	select {
	case <-late.Done():
	default:
		t.Fatal("mixer accepted writes after Leave")
	}
}

func TestCallsHear(t *testing.T) {
	server := voicetest.Start(t)
	call, _, _ := calling(t, server, nil, 0)
	receiver, err := call.Listen(func() string { return "901" })
	if err != nil {
		t.Fatal(err)
	}
	frames := func(sample int16, count int) [][]byte {
		out := make([][]byte, count)
		for i := range out {
			out[i] = voicetest.Packed(sample)
		}
		return out
	}
	wait := func(what string, done func() bool) {
		t.Helper()
		deadline := time.Now().Add(voicetest.Patience)
		for !done() {
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	buffered := func(ssrc uint32) int {
		receiver.mu.Lock()
		defer receiver.mu.Unlock()
		return len(receiver.buffers[ssrc])
	}
	// Announced speaker buffers audio while speaking and emits an utterance after pause.
	server.Say(42, "900", frames(500, 30)...)
	wait("buffered audio never arrived", func() bool { return buffered(42) == 30*frameBytes })
	if speaking := receiver.Speaking(time.Minute); !speaking["900"] || len(speaking) != 1 {
		t.Fatalf("unexpected speaking set: %v", speaking)
	}
	if heard := receiver.Heard(); len(heard) != 0 {
		t.Fatalf("Heard returned %d utterances before pause", len(heard))
	}
	receiver.mu.Lock()
	receiver.last[42] = time.Now().Add(-2 * pause)
	receiver.mu.Unlock()
	heard := receiver.Heard()
	if len(heard) != 1 || heard[0].User != "900" || len(heard[0].PCM) != 30*frameBytes ||
		int16(binary.LittleEndian.Uint16(heard[0].PCM)) != 500 {
		t.Fatalf("unexpected heard utterances: %+v", heard)
	}
	if again := receiver.Heard(); len(again) != 0 || buffered(42) != 0 {
		t.Fatal("utterance was returned twice")
	}
	// Unannounced SSRC attributes to the sole permitted speaker, and short blips below minimum duration are dropped.
	server.Say(43, "", frames(7, 30)...)
	server.Say(44, "902", frames(9, 3)...)
	wait("unannounced audio never arrived", func() bool { return buffered(43) == 30*frameBytes && buffered(44) == 3*frameBytes })
	flushed := receiver.Flush()
	if len(flushed) != 1 || flushed[0].User != "901" {
		t.Fatalf("unexpected flushed utterances: %+v", flushed)
	}
	// Paused receiver and bot's own SSRC are ignored.
	receiver.Pause()
	server.Say(42, "", frames(1, 30)...)
	time.Sleep(200 * time.Millisecond)
	receiver.Resume()
	server.Say(voicetest.Own, "", frames(1, 30)...)
	server.Say(42, "", frames(2, 26)...)
	wait("post-resume audio never arrived", func() bool { return buffered(42) == 26*frameBytes })
	if buffered(voicetest.Own) != 0 {
		t.Fatal("receiver buffered bot's own SSRC")
	}
	receiver.Discard()
	if len(receiver.Flush()) != 0 {
		t.Fatal("Flush returned audio after Discard")
	}
	// Utterances exceeding max duration flush immediately without waiting for a pause.
	receiver.mu.Lock()
	receiver.buffers[42], receiver.last[42] = make([]byte, int(longest*rate*channels*2)), time.Now()
	receiver.mu.Unlock()
	if parts := receiver.Heard(); len(parts) != 1 || parts[0].User != "900" {
		t.Fatalf("unexpected long-utterance chunk count: %d", len(parts))
	}
	receiver.Stop()
	if receiver.Running() {
		t.Fatal("Running returned true after Stop")
	}
	server.Say(42, "", frames(3, 30)...)
	time.Sleep(100 * time.Millisecond)
	if buffered(42) != 0 {
		t.Fatal("receiver buffered audio after Stop")
	}
	// Speech downsamples 48 kHz stereo to 16 kHz mono.
	if speech := Speech(tone(1200, 50)); len(speech) != 50*frameSamples/3*2 || int16(binary.LittleEndian.Uint16(speech[len(speech)/2:])) != 1200 {
		t.Fatalf("unexpected Speech output: len=%d, mid=%d", len(speech), int16(binary.LittleEndian.Uint16(speech[len(speech)/2:])))
	}
}

// marking is a mock E2EE provider that prefixes frames with "E" and records lifecycle calls.
type marking struct {
	mu    sync.Mutex
	told  []string
	ready bool
}

func (m *marking) Version() int { return 1 }

func (m *marking) Open(version int, self, channel string) (Session, error) {
	m.note("open " + self + " " + channel)
	return m, nil
}

func (m *marking) note(what string) {
	m.mu.Lock()
	m.told = append(m.told, what)
	m.mu.Unlock()
}

func (m *marking) heard() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return strings.Join(m.told, ", ")
}

func (m *marking) Restart(version int, self, channel string) { m.note("restart") }
func (m *marking) Reset()                                    { m.note("reset") }
func (m *marking) Ready() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ready
}
func (m *marking) Passthrough(on bool, seconds float64) {}
func (m *marking) Recognize(users []string)             { m.note("recognize " + strings.Join(users, "+")) }
func (m *marking) Forget(user string)                   { m.note("forget " + user) }
func (m *marking) ExternalSender(data []byte)           { m.note("sender " + string(data)) }
func (m *marking) Proposals(data []byte) []byte         { return append([]byte("commit of "), data...) }
func (m *marking) Commit(data []byte) error {
	if string(data) == "bad" {
		return errors.New("refused")
	}
	m.mu.Lock()
	m.ready = true
	m.mu.Unlock()
	m.note("commit " + string(data))
	return nil
}
func (m *marking) Welcome(data []byte) error       { m.note("welcome " + string(data)); return nil }
func (m *marking) KeyPackage() []byte              { return []byte("keys of the bot") }
func (m *marking) Prepare(transition, version int) { m.note("prepare") }
func (m *marking) Execute(transition int)          { m.note("execute") }
func (m *marking) Encrypt(ssrc uint32, frame []byte) ([]byte, error) {
	return append([]byte("E"), frame...), nil
}
func (m *marking) Decrypt(user string, frame []byte) ([]byte, error) {
	if !bytes.HasPrefix(frame, []byte("E")) {
		return nil, errUnencrypted
	}
	return frame[1:], nil
}
func (m *marking) Close() { m.note("close") }

func TestCallsKeepTheirKeys(t *testing.T) {
	server := voicetest.Start(t)
	server.Dave = 1
	keys := &marking{}
	call, _, _ := calling(t, server, keys, 0)
	if said := server.Opened(0); said["max_dave_protocol_version"] != float64(1) {
		t.Fatalf("unexpected identify payload: %v", said)
	}
	// Bot sends key package, accepts external sender, and commits incoming proposals.
	if op, payload := server.Bytes(); op != opKeyPackage || string(payload) != "keys of the bot" {
		t.Fatalf("unexpected binary frame: op=%d, payload=%q", op, payload)
	}
	server.Send(opClientsConnect, map[string]any{"user_ids": []string{"900"}})
	server.SendBytes(opExternalSender, []byte("the server"))
	server.SendBytes(opProposals, []byte("a proposal"))
	if op, payload := server.Bytes(); op != opCommitWelcome || string(payload) != "commit of a proposal" {
		t.Fatalf("unexpected proposal response: op=%d, payload=%q", op, payload)
	}
	// Frames stay unencrypted until the MLS group becomes ready.
	line := call.Mixer().Line()
	line.Write(tone(300, 1))
	line.End()
	if packet := server.Played(1)[0]; !bytes.Equal(carried(packet), voicetest.Packed(300)) {
		t.Fatalf("expected unencrypted frame before ready, got %q", carried(packet))
	}
	server.Played(5)
	// Valid commit triggers opTransitionReady and opExecuteTransition activates E2EE encryption.
	server.SendBytes(opAnnounceCommit, append([]byte{0, 5}, []byte("a commit")...))
	if ready := server.Frame(opTransitionReady); ready.D["transition_id"] != float64(5) {
		t.Fatalf("unexpected ready frame: %v", ready.D)
	}
	server.Send(opExecuteTransition, map[string]any{"transition_id": 5})
	deadline := time.Now().Add(voicetest.Patience)
	for !strings.Contains(keys.heard(), "execute") {
		if time.Now().After(deadline) {
			t.Fatalf("transition was not executed: %s", keys.heard())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if told := keys.heard(); !strings.Contains(told, "open 100 300") || !strings.Contains(told, "recognize 900") ||
		!strings.Contains(told, "sender the server") || !strings.Contains(told, "commit a commit") {
		t.Fatalf("unexpected E2EE calls: %s", told)
	}
	line = call.Mixer().Line()
	line.Write(tone(300, 1))
	line.End()
	if packet := server.Played(1)[0]; !bytes.Equal(carried(packet), append([]byte("E"), voicetest.Packed(300)...)) {
		t.Fatalf("expected encrypted frame after ready, got %q", carried(packet))
	}
	// Incoming encrypted packets are decrypted with the speaker's session.
	receiver, err := call.Listen(nil)
	if err != nil {
		t.Fatal(err)
	}
	sealed := make([][]byte, 30)
	for i := range sealed {
		sealed[i] = append([]byte("E"), voicetest.Packed(77)...)
	}
	server.Say(42, "900", sealed...)
	for deadline = time.Now().Add(voicetest.Patience); ; time.Sleep(10 * time.Millisecond) {
		receiver.mu.Lock()
		got := len(receiver.buffers[42])
		receiver.mu.Unlock()
		if got == 30*frameBytes {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected %d buffered bytes, got %d", 30*frameBytes, got)
		}
	}
	// Rejected commit sends opInvalidCommit and restarts the MLS group.
	server.SendBytes(opAnnounceCommit, append([]byte{0, 6}, []byte("bad")...))
	if invalid := server.Frame(opInvalidCommit); invalid.D["transition_id"] != float64(6) {
		t.Fatalf("unexpected invalid commit frame: %v", invalid.D)
	}
	if op, _ := server.Bytes(); op != opKeyPackage {
		t.Fatalf("expected key package after recovery, got op %d", op)
	}
	server.Send(opClientDisconnect, map[string]any{"user_id": "900"})
	for deadline = time.Now().Add(voicetest.Patience); !strings.Contains(keys.heard(), "forget 900"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("disconnect did not trigger Forget: %s", keys.heard())
		}
	}
	call.Leave(context.Background())
	if told := keys.heard(); !strings.Contains(told, "forget 900") || !strings.HasSuffix(told, "close") {
		t.Fatalf("unexpected E2EE teardown sequence: %s", told)
	}
}

func TestCallsComeBack(t *testing.T) {
	server := voicetest.Start(t)
	call, main, ended := calling(t, server, nil, 0)
	server.Frame(5)
	// Voice gateway close 4015 resumes the existing session using seq_ack.
	server.Hang(4015)
	if again := server.Opened(1); again["session_id"] != "session-1" || again["seq_ack"] == nil || again["user_id"] != nil {
		t.Fatalf("unexpected resume payload: %v", again)
	}
	line := call.Mixer().Line()
	line.Write(tone(40, 1))
	line.End()
	if packet := server.Played(1)[0]; !bytes.Equal(carried(packet), voicetest.Packed(40)) {
		t.Fatalf("unexpected frame after resume: %q", carried(packet))
	}
	if *ended != 0 || !call.Connected() {
		t.Fatal("session resume unexpectedly ended the call")
	}
	// Channel disconnect (empty channel ID) terminates the call permanently.
	call.State("", "")
	select {
	case <-call.Done():
	case <-time.After(voicetest.Patience):
		t.Fatal("call.Done() did not close after disconnect")
	}
	if *ended != 1 || call.Connected() {
		t.Fatalf("unexpected state after disconnect: ended=%d, connected=%v", *ended, call.Connected())
	}
	if asked := main.channels(); asked[len(asked)-1] != "" {
		t.Fatalf("unexpected channel updates: %q", asked)
	}
}

func TestCallsThatNeverJoin(t *testing.T) {
	server := voicetest.Start(t)
	main := &exchange{server: server, mute: true}
	ended := 0
	call, err := Join(context.Background(), Options{Main: main, Dialer: server.Dialer(), Codec: plainCodec, Self: "100", Server: "200",
		Ended: func() { ended++ }}, "300")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := call.Connect(ctx); err == nil {
		t.Fatal("expected Connect timeout error when Discord never answers")
	}
	select {
	case <-call.Done():
	case <-time.After(voicetest.Patience):
		t.Fatal("call.Done() did not close after failed Connect")
	}
	if ended != 1 || call.Connected() {
		t.Fatalf("unexpected state after failed Connect: ended=%d, connected=%v", ended, call.Connected())
	}
	// Join fails if the codec cannot be initialized.
	if _, err := Join(context.Background(), Options{Main: main, Codec: &Codec{Encoder: func() (Encoder, error) {
		return nil, &Missing{Library: "libopus", Detail: "not installed"}
	}}}, "300"); err == nil || !strings.Contains(err.Error(), "libopus") {
		t.Fatalf("expected libopus error, got %v", err)
	}
}

func TestMixing(t *testing.T) {
	first := func(pcm []byte) int16 { return int16(binary.LittleEndian.Uint16(pcm)) }
	m := newMixer()
	if _, ok := m.frame(); ok || m.sounding() {
		t.Fatal("empty mixer should not produce frames")
	}
	// Lines play sequentially in creation order, zero-padding the final partial frame.
	one, two := m.Line(), m.Line()
	two.Write(tone(200, 1))
	two.End()
	one.Write(tone(100, 1))
	one.Write(tone(100, 1)[:frameBytes/2])
	if !m.Speaking() || !m.Voicing() || one.Held() != frameLength*time.Millisecond || two.Held() != frameLength*time.Millisecond {
		t.Fatalf("unexpected mixer state: speaking=%v, voicing=%v, held=%s/%s", m.Speaking(), m.Voicing(), one.Held(), two.Held())
	}
	if pcm, ok := m.frame(); !ok || first(pcm) != 100 {
		t.Fatalf("first frame sample = %d, want 100", first(pcm))
	}
	// A waiting incomplete line emits silence frames up to linePatient before stopping.
	if pcm, ok := m.frame(); !ok || first(pcm) != 0 || m.Voicing() {
		t.Fatalf("waiting line emitted sample %d (voicing=%v)", first(pcm), m.Voicing())
	}
	one.End()
	if pcm, ok := m.frame(); !ok || first(pcm) != 100 || int16(binary.LittleEndian.Uint16(pcm[frameBytes-2:])) != 0 {
		t.Fatalf("padded end frame sample = %d", first(pcm))
	}
	if pcm, ok := m.frame(); !ok || first(pcm) != 200 {
		t.Fatalf("second line sample = %d, want 200", first(pcm))
	}
	if _, ok := m.frame(); ok || m.Speaking() {
		t.Fatal("mixer should be idle after all lines finish")
	}
	for _, line := range []*Line{one, two} {
		select {
		case <-line.Done():
		default:
			t.Fatal("finished line did not close Done()")
		}
	}
	waiting := m.Line()
	for range linePatient {
		if _, ok := m.frame(); !ok {
			t.Fatal("waiting line stopped before linePatient")
		}
	}
	if _, ok := m.frame(); ok || m.sounding() {
		t.Fatal("waiting line did not time out after linePatient")
	}
	// Unstick drops a stalled head line when another line is waiting behind it.
	m.Unstick(time.Nanosecond)
	behind := m.Line()
	behind.Write(tone(300, 1))
	waiting.mixer.mu.Lock()
	waiting.fed = time.Now().Add(-time.Hour)
	waiting.mixer.mu.Unlock()
	m.Unstick(time.Minute)
	select {
	case <-waiting.Done():
	default:
		t.Fatal("stalled head line was not dropped by Unstick")
	}
	if pcm, ok := m.frame(); !ok || first(pcm) != 300 {
		t.Fatalf("next line sample = %d, want 300", first(pcm))
	}
	// Overlay clips fade in over speech, and Tune scales speech gain.
	m.Tune(0.5, 0.25, 2)
	behind.Write(tone(100, 2))
	m.Layer(tone(50, 2), 2*frameLength*time.Millisecond)
	if pcm, _ := m.frame(); first(pcm) != 200+50 {
		t.Fatalf("first layered frame sample = %d, want 250", first(pcm))
	}
	if pcm, _ := m.frame(); first(pcm) != 200+100 {
		t.Fatalf("second layered frame sample = %d, want 300", first(pcm))
	}
	// Ambient bed fades in, ducks during speech, releases afterward, and fades out when disabled.
	m.Ambient(tone(1000, 2))
	m.Bed(true)
	var levels []int16
	for range 12 {
		pcm, ok := m.frame()
		if !ok {
			t.Fatal("enabled ambient bed stopped")
		}
		levels = append(levels, first(pcm))
	}
	if levels[0] != 50 || levels[9] != 500 || levels[11] != 500 {
		t.Fatalf("unexpected ambient fade-in levels: %v", levels)
	}
	behind.Write(tone(10, 1))
	if pcm, _ := m.frame(); first(pcm) != 20+250 {
		t.Fatalf("ducked ambient + speech sample = %d, want 270", first(pcm))
	}
	if pcm, _ := m.frame(); first(pcm) <= 250 || first(pcm) >= 500 {
		t.Fatalf("released ambient sample = %d, expected between 250 and 500", first(pcm))
	}
	m.Bed(false)
	faded := 0
	for {
		if _, ok := m.frame(); !ok {
			break
		}
		if faded++; faded > 50 {
			t.Fatal("disabled ambient bed did not fade out")
		}
	}
	// Hush and close immediately clear queued speech and stop playback.
	behind.Write(tone(10, 5))
	m.Hush()
	select {
	case <-behind.Done():
	default:
		t.Fatal("Hush did not close queued line")
	}
	if m.Speaking() {
		t.Fatal("Speaking returned true after Hush")
	}
	cut := m.Line()
	cut.Write(tone(10, 5))
	cut.Cut()
	if m.Speaking() {
		t.Fatal("Speaking returned true after Cut")
	}
	m.close()
	m.Bed(true)
	if m.sounding() {
		t.Fatal("closed mixer should not sound")
	}
	// Hum produces frame-aligned non-silent PCM.
	hum := Hum(time.Second)
	if len(hum) != rate*channels*2 || len(hum)%frameBytes != 0 {
		t.Fatalf("unexpected Hum length: %d", len(hum))
	}
	loud := false
	for i := 0; i < len(hum); i += 2 {
		loud = loud || first(hum[i:]) > 8000 || first(hum[i:]) < -8000
	}
	if !loud {
		t.Fatal("Hum produced silent audio")
	}
}

func TestUpsampling(t *testing.T) {
	samples := func(values ...int16) []byte {
		var out []byte
		for _, v := range values {
			out = binary.LittleEndian.AppendUint16(out, uint16(v))
		}
		return out
	}
	// 24 kHz mono doubles each sample to 48 kHz stereo identically across split Write calls.
	whole := NewUpsampler(24000).Write(samples(0, 100, 200, 300))
	pieces := NewUpsampler(24000)
	cutUp := append(pieces.Write(samples(0, 100)[:3]), pieces.Write(append(samples(0, 100)[3:], samples(200, 300)...))...)
	if !bytes.Equal(whole, cutUp) {
		t.Fatalf("split Write = %v, want %v", cutUp, whole)
	}
	var left []int16
	for i := 0; i+3 < len(whole); i += 4 {
		if whole[i] != whole[i+2] || whole[i+1] != whole[i+3] {
			t.Fatal("left and right stereo channels differ")
		}
		left = append(left, int16(binary.LittleEndian.Uint16(whole[i:])))
	}
	if !slices.Equal(left, []int16{0, 0, 0, 50, 100, 150, 200, 250}) {
		t.Fatalf("upsampled = %v", left)
	}
	// 48 kHz input passes through 1:1 (delayed by one sample for interpolation state).
	if same := NewUpsampler(0).Write(samples(5, 6, 7)); len(same) != 12 || int16(binary.LittleEndian.Uint16(same[8:])) != 6 {
		t.Fatalf("48 kHz pass-through = %v", same)
	}
}

func TestTransport(t *testing.T) {
	if mode, err := pick([]string{"xsalsa20_poly1305", modeChaCha, modeAES}); err != nil || mode != modeAES {
		t.Fatalf("pick = %q, err=%v", mode, err)
	}
	if _, err := pick([]string{"xsalsa20_poly1305"}); err == nil {
		t.Fatal("expected error when no supported encryption mode is offered")
	}
	key := bytes.Repeat([]byte{9}, 32)
	for _, mode := range modes {
		aead, err := sealer(mode, key)
		if err != nil {
			t.Fatal(err)
		}
		head := header(513, 960, 7)
		packet := seal(aead, head, []byte("sound"), 3)
		if !bytes.Equal(packet[:12], head) || !bytes.Equal(packet[len(packet)-4:], []byte{0, 0, 0, 3}) {
			t.Fatalf("%s sealed packet = %v", mode, packet)
		}
		opened, err := aead.Open(nil, nonce(aead, packet[len(packet)-4:]), packet[12:len(packet)-4], head)
		if err != nil || string(opened) != "sound" {
			t.Fatalf("%s decrypted %q, err=%v", mode, opened, err)
		}
	}
	if _, err := sealer("plain", key); err == nil {
		t.Fatal("expected error for unsupported encryption mode")
	}
	if head := header(513, 960, 7); !bytes.Equal(head, []byte{0x80, 0x78, 2, 1, 0, 0, 3, 192, 0, 0, 0, 7}) {
		t.Fatalf("header = %v", head)
	}
	ask := discovery(7)
	if len(ask) != 74 || !bytes.Equal(ask[:8], []byte{0, 1, 0, 70, 0, 0, 0, 7}) {
		t.Fatalf("discovery = %v", ask)
	}
	reply := make([]byte, 74)
	copy(reply[8:], "203.0.113.9")
	binary.BigEndian.PutUint16(reply[72:], 50000)
	if ip, port, err := discovered(reply); err != nil || ip != "203.0.113.9" || port != 50000 {
		t.Fatalf("discovered = %q, %d, err=%v", ip, port, err)
	}
	if _, _, err := discovered(bytes.Repeat([]byte{1}, 74)); err == nil {
		t.Fatal("expected error for unterminated IP discovery response")
	}
	wait := &backoff{}
	for range 20 {
		if delay := wait.delay(); delay < 0 || delay > 1024*time.Second {
			t.Fatalf("backoff delay out of range: %s", delay)
		}
	}
}
