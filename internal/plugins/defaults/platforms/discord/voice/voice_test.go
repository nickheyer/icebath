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

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/discord/voice/voicetest"
)

// plainCodec is a codec that does not need a library
var plainCodec = &Codec{
	Encoder: func() (Encoder, error) { return voicetest.Codec{}, nil },
	Decoder: func() (Decoder, error) { return voicetest.Codec{}, nil },
}

// The bot's own gateway as a test has it: Discord answers what it is told with where the bot is and which voice server takes the call
type exchange struct {
	server *voicetest.Server
	mu     sync.Mutex
	call   *Call
	asked  []string
	// Discord answers nothing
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
	// Discord may answer before the telling returns, which a call has to be ready for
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

// A call joined to the stand-in voice server, and how often it ended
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

// Frames of sound that hold one sample throughout
func tone(sample int16, frames int) []byte {
	out := make([]byte, frames*frameBytes)
	for i := 0; i < len(out); i += 2 {
		binary.LittleEndian.PutUint16(out[i:], uint16(sample))
	}
	return out
}

// What a packet of sound carried, past its header
func carried(packet []byte) []byte { return packet[12:] }

func TestCallsSpeak(t *testing.T) {
	server := voicetest.Start(t)
	call, main, ended := calling(t, server, nil, 40*time.Millisecond)
	if !call.Connected() || call.Channel() != "300" {
		t.Fatalf("the call stands at %v in %q", call.Connected(), call.Channel())
	}
	// The bot said who it is, with the session and the token Discord gave it, and that it speaks no end to end encryption
	said := server.Opened(0)
	if said["server_id"] != "200" || said["user_id"] != "100" || said["session_id"] != "session-1" || said["token"] != "token-1" ||
		said["max_dave_protocol_version"] != float64(0) {
		t.Fatalf("the bot said of itself %v", said)
	}
	if picked := server.Frame(5); picked.D["speaking"] != float64(0) || picked.D["ssrc"] != float64(voicetest.Own) {
		t.Fatalf("the bot began with %v", picked.D)
	}
	// A line of speech is played after the silence that warms the call up, and ended with the silence that closes a stream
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
			t.Fatalf("packet %d carried %v, not %v", i, carried(packet), want)
		}
		if sequence := binary.BigEndian.Uint16(packet[2:]); sequence != uint16(i+1) {
			t.Fatalf("packet %d is numbered %d", i, sequence)
		}
		if stamp := binary.BigEndian.Uint32(packet[4:]); stamp != uint32(i*frameSamples) {
			t.Fatalf("packet %d is stamped %d", i, stamp)
		}
		if source := binary.BigEndian.Uint32(packet[8:]); source != voicetest.Own {
			t.Fatalf("packet %d is of source %d", i, source)
		}
	}
	select {
	case <-line.Done():
	case <-time.After(voicetest.Patience):
		t.Fatal("a line that played never ended")
	}
	if on := server.Frame(5); on.D["speaking"] != float64(1) {
		t.Fatalf("the bot spoke under %v", on.D)
	}
	if off := server.Frame(5); off.D["speaking"] != float64(0) {
		t.Fatalf("the bot went quiet under %v", off.D)
	}
	if !server.Quiet(200 * time.Millisecond) {
		t.Fatal("a bot with nothing to say sends sound")
	}
	// The path to the voice server is kept open by a packet that is no sound
	if err := call.Keep(); err != nil {
		t.Fatal(err)
	}
	// Leaving tells Discord, ends the call once, and plays nothing more
	call.Leave(context.Background())
	select {
	case <-call.Done():
	default:
		t.Fatal("a call that was left is not over")
	}
	if asked := main.channels(); !slices.Equal(asked, []string{"300", ""}) || *ended != 1 || call.Connected() {
		t.Fatalf("Discord was told %q, the call ended %d times and stands at %v", asked, *ended, call.Connected())
	}
	late := call.Mixer().Line()
	late.Write(tone(5, 1))
	select {
	case <-late.Done():
	default:
		t.Fatal("a call that is over takes speech")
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
	// Someone Discord announced speaks: nothing is handed on while they go on, and their piece is once they paused
	server.Say(42, "900", frames(500, 30)...)
	wait("what was said never arrived", func() bool { return buffered(42) == 30*frameBytes })
	if speaking := receiver.Speaking(time.Minute); !speaking["900"] || len(speaking) != 1 {
		t.Fatalf("speaking now: %v", speaking)
	}
	if heard := receiver.Heard(); len(heard) != 0 {
		t.Fatalf("a person still speaking was handed on: %d pieces", len(heard))
	}
	receiver.mu.Lock()
	receiver.last[42] = time.Now().Add(-2 * pause)
	receiver.mu.Unlock()
	heard := receiver.Heard()
	if len(heard) != 1 || heard[0].User != "900" || len(heard[0].PCM) != 30*frameBytes ||
		int16(binary.LittleEndian.Uint16(heard[0].PCM)) != 500 {
		t.Fatalf("heard %d pieces: %+v", len(heard), heard)
	}
	if again := receiver.Heard(); len(again) != 0 || buffered(42) != 0 {
		t.Fatal("a piece was handed on twice")
	}
	// Someone nobody announced is the one other person there, and a blip is no speech
	server.Say(43, "", frames(7, 30)...)
	server.Say(44, "902", frames(9, 3)...)
	wait("what was said never arrived", func() bool { return buffered(43) == 30*frameBytes && buffered(44) == 3*frameBytes })
	flushed := receiver.Flush()
	if len(flushed) != 1 || flushed[0].User != "901" {
		t.Fatalf("flushed %+v", flushed)
	}
	// Nothing is heard while the listening rests, nor of the bot's own source, and a packet that will not open is dropped
	receiver.Pause()
	server.Say(42, "", frames(1, 30)...)
	time.Sleep(200 * time.Millisecond)
	receiver.Resume()
	server.Say(voicetest.Own, "", frames(1, 30)...)
	server.Say(42, "", frames(2, 26)...)
	wait("what was said after the rest never arrived", func() bool { return buffered(42) == 26*frameBytes })
	if buffered(voicetest.Own) != 0 {
		t.Fatal("the bot heard itself")
	}
	receiver.Discard()
	if len(receiver.Flush()) != 0 {
		t.Fatal("what was let go was handed on")
	}
	// A piece that goes on too long is handed on in parts
	receiver.mu.Lock()
	receiver.buffers[42], receiver.last[42] = make([]byte, int(longest*rate*channels*2)), time.Now()
	receiver.mu.Unlock()
	if parts := receiver.Heard(); len(parts) != 1 || parts[0].User != "900" {
		t.Fatalf("a long piece was handed on as %d parts", len(parts))
	}
	receiver.Stop()
	if receiver.Running() {
		t.Fatal("a receiver that stopped still runs")
	}
	server.Say(42, "", frames(3, 30)...)
	time.Sleep(100 * time.Millisecond)
	if buffered(42) != 0 {
		t.Fatal("a receiver that stopped still hears")
	}
	// What people said becomes the 16 kHz mono sound recognizers take
	if speech := Speech(tone(1200, 50)); len(speech) != 50*frameSamples/3*2 || int16(binary.LittleEndian.Uint16(speech[len(speech)/2:])) != 1200 {
		t.Fatalf("a second of sound became %d bytes that begin its middle with %d", len(speech), int16(binary.LittleEndian.Uint16(speech[len(speech)/2:])))
	}
}

// Keys of a call that mark what they encrypt, and keep what they were told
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
		t.Fatalf("the bot said of itself %v", said)
	}
	// The bot tells the group of its keys, takes what the server signs with, and commits what is proposed
	if op, payload := server.Bytes(); op != opKeyPackage || string(payload) != "keys of the bot" {
		t.Fatalf("the bot sent %d %q", op, payload)
	}
	server.Send(opClientsConnect, map[string]any{"user_ids": []string{"900"}})
	server.SendBytes(opExternalSender, []byte("the server"))
	server.SendBytes(opProposals, []byte("a proposal"))
	if op, payload := server.Bytes(); op != opCommitWelcome || string(payload) != "commit of a proposal" {
		t.Fatalf("the bot answered proposals with %d %q", op, payload)
	}
	// Sound is not encrypted from end to end until the group stands
	line := call.Mixer().Line()
	line.Write(tone(300, 1))
	line.End()
	if packet := server.Played(1)[0]; !bytes.Equal(carried(packet), voicetest.Packed(300)) {
		t.Fatalf("before the group stood the bot sent %q", carried(packet))
	}
	server.Played(5)
	// A commit the keys take moves the call on, which the bot says it is ready for and then carries out
	server.SendBytes(opAnnounceCommit, append([]byte{0, 5}, []byte("a commit")...))
	if ready := server.Frame(opTransitionReady); ready.D["transition_id"] != float64(5) {
		t.Fatalf("the bot is ready for %v", ready.D)
	}
	server.Send(opExecuteTransition, map[string]any{"transition_id": 5})
	deadline := time.Now().Add(voicetest.Patience)
	for !strings.Contains(keys.heard(), "execute") {
		if time.Now().After(deadline) {
			t.Fatalf("the transition was never carried out: %s", keys.heard())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if told := keys.heard(); !strings.Contains(told, "open 100 300") || !strings.Contains(told, "recognize 900") ||
		!strings.Contains(told, "sender the server") || !strings.Contains(told, "commit a commit") {
		t.Fatalf("the keys were told: %s", told)
	}
	line = call.Mixer().Line()
	line.Write(tone(300, 1))
	line.End()
	if packet := server.Played(1)[0]; !bytes.Equal(carried(packet), append([]byte("E"), voicetest.Packed(300)...)) {
		t.Fatalf("once the group stood the bot sent %q", carried(packet))
	}
	// What people say is decrypted with the keys of each, and what arrives plain is taken as it is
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
			t.Fatalf("%d bytes of what was said arrived", got)
		}
	}
	// A commit the keys refuse is said to be invalid, and the group starts over
	server.SendBytes(opAnnounceCommit, append([]byte{0, 6}, []byte("bad")...))
	if invalid := server.Frame(opInvalidCommit); invalid.D["transition_id"] != float64(6) {
		t.Fatalf("the bot called invalid %v", invalid.D)
	}
	if op, _ := server.Bytes(); op != opKeyPackage {
		t.Fatalf("the bot started the group over with %d", op)
	}
	server.Send(opClientDisconnect, map[string]any{"user_id": "900"})
	for deadline = time.Now().Add(voicetest.Patience); !strings.Contains(keys.heard(), "forget 900"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("someone who left was never let go of: %s", keys.heard())
		}
	}
	call.Leave(context.Background())
	if told := keys.heard(); !strings.Contains(told, "forget 900") || !strings.HasSuffix(told, "close") {
		t.Fatalf("the keys were told: %s", told)
	}
}

func TestCallsComeBack(t *testing.T) {
	server := voicetest.Start(t)
	call, main, ended := calling(t, server, nil, 0)
	server.Frame(5)
	// A voice server that fell and came back has the session taken up again, from the last frame the bot saw
	server.Hang(4015)
	if again := server.Opened(1); again["session_id"] != "session-1" || again["seq_ack"] == nil || again["user_id"] != nil {
		t.Fatalf("the bot took the session up with %v", again)
	}
	line := call.Mixer().Line()
	line.Write(tone(40, 1))
	line.End()
	if packet := server.Played(1)[0]; !bytes.Equal(carried(packet), voicetest.Packed(40)) {
		t.Fatalf("after the session was taken up the bot sent %q", carried(packet))
	}
	if *ended != 0 || !call.Connected() {
		t.Fatal("a session taken up again ended the call")
	}
	// A bot taken out of the channel is out of the call for good
	call.State("", "")
	select {
	case <-call.Done():
	case <-time.After(voicetest.Patience):
		t.Fatal("a bot taken out of its channel stays in the call")
	}
	if *ended != 1 || call.Connected() {
		t.Fatalf("the call ended %d times", *ended)
	}
	if asked := main.channels(); asked[len(asked)-1] != "" {
		t.Fatalf("Discord was told %q", asked)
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
		t.Fatal("a call Discord never answered was joined")
	}
	select {
	case <-call.Done():
	case <-time.After(voicetest.Patience):
		t.Fatal("a call that was never joined is not over")
	}
	if ended != 1 || call.Connected() {
		t.Fatalf("the call ended %d times", ended)
	}
	// A computer without the codec can't join a call
	if _, err := Join(context.Background(), Options{Main: main, Codec: &Codec{Encoder: func() (Encoder, error) {
		return nil, &Missing{Library: "libopus", Detail: "it is not installed"}
	}}}, "300"); err == nil || !strings.Contains(err.Error(), "libopus") {
		t.Fatalf("joined without a codec: %v", err)
	}
}

func TestMixing(t *testing.T) {
	first := func(pcm []byte) int16 { return int16(binary.LittleEndian.Uint16(pcm)) }
	m := newMixer()
	if _, ok := m.frame(); ok || m.sounding() {
		t.Fatal("a mixer with nothing plays")
	}
	// Lines play one after another in the order they were opened, the last frame of one filled with silence
	one, two := m.Line(), m.Line()
	two.Write(tone(200, 1))
	two.End()
	one.Write(tone(100, 1))
	one.Write(tone(100, 1)[:frameBytes/2])
	if !m.Speaking() || !m.Voicing() || one.Held() != frameLength*time.Millisecond || two.Held() != frameLength*time.Millisecond {
		t.Fatalf("a mixer with speech is quiet, or holds %s and %s", one.Held(), two.Held())
	}
	if pcm, ok := m.frame(); !ok || first(pcm) != 100 {
		t.Fatalf("the first frame holds %d", first(pcm))
	}
	// A line that waits for more of itself holds the call open with silence, and gives way once it is patient no more
	if pcm, ok := m.frame(); !ok || first(pcm) != 0 || m.Voicing() {
		t.Fatalf("a waiting line gave %d", first(pcm))
	}
	one.End()
	if pcm, ok := m.frame(); !ok || first(pcm) != 100 || int16(binary.LittleEndian.Uint16(pcm[frameBytes-2:])) != 0 {
		t.Fatalf("the end of a line holds %d", first(pcm))
	}
	if pcm, ok := m.frame(); !ok || first(pcm) != 200 {
		t.Fatalf("the second line holds %d", first(pcm))
	}
	if _, ok := m.frame(); ok || m.Speaking() {
		t.Fatal("a mixer that played everything plays on")
	}
	for _, line := range []*Line{one, two} {
		select {
		case <-line.Done():
		default:
			t.Fatal("a line that played is not done")
		}
	}
	waiting := m.Line()
	for range linePatient {
		if _, ok := m.frame(); !ok {
			t.Fatal("a line was not waited for")
		}
	}
	if _, ok := m.frame(); ok || m.sounding() {
		t.Fatal("a line is waited for without end")
	}
	// A line that gave nothing for long gives way to the one behind it, and one alone is left to wait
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
		t.Fatal("a stuck line holds up the one behind it")
	}
	if pcm, ok := m.frame(); !ok || first(pcm) != 300 {
		t.Fatalf("the line behind holds %d", first(pcm))
	}
	// A clip is laid over what plays, coming in over its first frames, and speech is as loud as the mixer is tuned
	m.Tune(0.5, 0.25, 2)
	behind.Write(tone(100, 2))
	m.Layer(tone(50, 2), 2*frameLength*time.Millisecond)
	if pcm, _ := m.frame(); first(pcm) != 200+50 {
		t.Fatalf("a clip coming in over speech holds %d", first(pcm))
	}
	if pcm, _ := m.frame(); first(pcm) != 200+100 {
		t.Fatalf("a clip over speech holds %d", first(pcm))
	}
	// The background comes in while nothing is said, gives way at once to speech, comes back up after it, and goes when it is off
	m.Ambient(tone(1000, 2))
	m.Bed(true)
	var levels []int16
	for range 12 {
		pcm, ok := m.frame()
		if !ok {
			t.Fatal("a background that is on does not play")
		}
		levels = append(levels, first(pcm))
	}
	if levels[0] != 50 || levels[9] != 500 || levels[11] != 500 {
		t.Fatalf("the background came in as %v", levels)
	}
	behind.Write(tone(10, 1))
	if pcm, _ := m.frame(); first(pcm) != 20+250 {
		t.Fatalf("the background under speech holds %d", first(pcm))
	}
	if pcm, _ := m.frame(); first(pcm) <= 250 || first(pcm) >= 500 {
		t.Fatalf("the background after speech holds %d", first(pcm))
	}
	m.Bed(false)
	faded := 0
	for {
		if _, ok := m.frame(); !ok {
			break
		}
		if faded++; faded > 50 {
			t.Fatal("a background that is off plays on")
		}
	}
	// Everything said is dropped at once when the mixer is hushed, and nothing is taken once it closed
	behind.Write(tone(10, 5))
	m.Hush()
	select {
	case <-behind.Done():
	default:
		t.Fatal("a hushed line is not done")
	}
	if m.Speaking() {
		t.Fatal("a hushed mixer speaks")
	}
	cut := m.Line()
	cut.Write(tone(10, 5))
	cut.Cut()
	if m.Speaking() {
		t.Fatal("a line that was cut plays")
	}
	m.close()
	m.Bed(true)
	if m.sounding() {
		t.Fatal("a closed mixer plays")
	}
	// The hum loops without a seam: it is whole frames, and ends where it begins
	hum := Hum(time.Second)
	if len(hum) != rate*channels*2 || len(hum)%frameBytes != 0 {
		t.Fatalf("a second of hum is %d bytes", len(hum))
	}
	loud := false
	for i := 0; i < len(hum); i += 2 {
		loud = loud || first(hum[i:]) > 8000 || first(hum[i:]) < -8000
	}
	if !loud {
		t.Fatal("the hum makes no sound")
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
	// Sound at half the rate of a call gives two samples for each of its own, on both sides, however it is cut into pieces
	whole := NewUpsampler(24000).Write(samples(0, 100, 200, 300))
	pieces := NewUpsampler(24000)
	cutUp := append(pieces.Write(samples(0, 100)[:3]), pieces.Write(append(samples(0, 100)[3:], samples(200, 300)...))...)
	if !bytes.Equal(whole, cutUp) {
		t.Fatalf("pieces gave %v, not %v", cutUp, whole)
	}
	var left []int16
	for i := 0; i+3 < len(whole); i += 4 {
		if whole[i] != whole[i+2] || whole[i+1] != whole[i+3] {
			t.Fatal("the two sides differ")
		}
		left = append(left, int16(binary.LittleEndian.Uint16(whole[i:])))
	}
	if !slices.Equal(left, []int16{0, 0, 0, 50, 100, 150, 200, 250}) {
		t.Fatalf("upsampled to %v", left)
	}
	// Sound already at the rate of a call goes through as it is, a sample late
	if same := NewUpsampler(0).Write(samples(5, 6, 7)); len(same) != 12 || int16(binary.LittleEndian.Uint16(same[8:])) != 6 {
		t.Fatalf("sound at 48 kHz became %v", same)
	}
}

func TestTransport(t *testing.T) {
	if mode, err := pick([]string{"xsalsa20_poly1305", modeChaCha, modeAES}); err != nil || mode != modeAES {
		t.Fatalf("picked %q, %v", mode, err)
	}
	if _, err := pick([]string{"xsalsa20_poly1305"}); err == nil {
		t.Fatal("picked a way of encrypting nobody knows")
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
			t.Fatalf("%s sealed a packet as %v", mode, packet)
		}
		opened, err := aead.Open(nil, nonce(aead, packet[len(packet)-4:]), packet[12:len(packet)-4], head)
		if err != nil || string(opened) != "sound" {
			t.Fatalf("%s opened %q, %v", mode, opened, err)
		}
	}
	if _, err := sealer("plain", key); err == nil {
		t.Fatal("sealed with a way of encrypting nobody knows")
	}
	if head := header(513, 960, 7); !bytes.Equal(head, []byte{0x80, 0x78, 2, 1, 0, 0, 3, 192, 0, 0, 0, 7}) {
		t.Fatalf("the header is %v", head)
	}
	ask := discovery(7)
	if len(ask) != 74 || !bytes.Equal(ask[:8], []byte{0, 1, 0, 70, 0, 0, 0, 7}) {
		t.Fatalf("the address check is %v", ask)
	}
	reply := make([]byte, 74)
	copy(reply[8:], "203.0.113.9")
	binary.BigEndian.PutUint16(reply[72:], 50000)
	if ip, port, err := discovered(reply); err != nil || ip != "203.0.113.9" || port != 50000 {
		t.Fatalf("discovered %q %d, %v", ip, port, err)
	}
	if _, _, err := discovered(bytes.Repeat([]byte{1}, 74)); err == nil {
		t.Fatal("an address without an end was taken")
	}
	wait := &backoff{}
	for range 20 {
		if delay := wait.delay(); delay < 0 || delay > 1024*time.Second {
			t.Fatalf("waits %s", delay)
		}
	}
}
