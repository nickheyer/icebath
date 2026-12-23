package extensionsdk

import (
	"bytes"
	"context"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// boxProcess is a long-lived process whose standard output the test writes, ending when it is killed.
type boxProcess struct {
	*io.PipeReader
	out    *io.PipeWriter
	ended  chan struct{}
	once   sync.Once
	forced bool
}

func (p *boxProcess) Wait() int {
	<-p.ended
	return 137
}

func (p *boxProcess) Kill(force bool) error {
	p.once.Do(func() {
		p.forced = force
		close(p.ended)
		p.out.Close()
	})
	return nil
}

// killed reports whether the process was killed, and forcibly.
func (p *boxProcess) killed() (bool, bool) {
	select {
	case <-p.ended:
		return true, p.forced
	default:
		return false, false
	}
}

// boxInput records what a long-lived process receives on its standard input.
type boxInput struct {
	mu     sync.Mutex
	got    []byte
	closed bool
}

func (i *boxInput) Write(data []byte) (int, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.got = append(i.got, data...)
	return len(data), nil
}

func (i *boxInput) Close() error {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.closed = true
	return nil
}

// boxEnvironment is an environment that starts long-lived processes and suspends when idle.
type boxEnvironment struct {
	mu      sync.Mutex
	started []*boxProcess
	inputs  []*boxInput
	argv    [][]string
	cleaned bool
}

func (e *boxEnvironment) Run(context.Context, TerminalRun) (TerminalProcess, error) {
	return TerminalEnded(nil, 0), nil
}

func (e *boxEnvironment) Cleanup(context.Context, bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cleaned = true
	return nil
}

func (e *boxEnvironment) Idle(context.Context) error { return nil }

func (e *boxEnvironment) Start(_ context.Context, argv []string, _ map[string]string) (TerminalProcess, io.WriteCloser, error) {
	read, write := io.Pipe()
	p := &boxProcess{PipeReader: read, out: write, ended: make(chan struct{})}
	in := &boxInput{}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.started, e.inputs, e.argv = append(e.started, p), append(e.inputs, in), append(e.argv, argv)
	return p, in, nil
}

// process returns the i-th process started and its standard input.
func (e *boxEnvironment) process(i int) (*boxProcess, *boxInput) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.started[i], e.inputs[i]
}

// plainEnvironment runs commands and nothing else.
type plainEnvironment struct{}

func (plainEnvironment) Run(context.Context, TerminalRun) (TerminalProcess, error) {
	return TerminalEnded(nil, 0), nil
}
func (plainEnvironment) Cleanup(context.Context, bool) error { return nil }

// Verify a terminal backend declares a folder of each profile's own, long-lived processes, hosted profiles and processes that outlive
// cleanup as set, and refuses declarations that cannot work.
func TestATerminalBackendDeclaresHowItKeepsProfilesAndProcesses(t *testing.T) {
	create := func(context.Context, TerminalSpec) (*TerminalMade, error) {
		return &TerminalMade{Environment: &boxEnvironment{}}, nil
	}
	bound, err := Terminal{Name: "boxes", Home: " ~/.icebath ", PerProfile: true, Processes: true, Idles: true, ServesHosted: true,
		ProcessesOutlive: true, Create: create}.bind()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bound.release)
	spec := bound.spec.(*protocolv1.TerminalBackend)
	if spec.GetHome() != "~/.icebath" || !spec.GetPerProfile() || !spec.GetProcesses() || !spec.GetServesHosted() ||
		!spec.GetProcessesOutlive() {
		t.Errorf("declared home %q, per profile %v, processes %v, hosted %v, outliving %v; want ~/.icebath and all set", spec.GetHome(),
			spec.GetPerProfile(), spec.GetProcesses(), spec.GetServesHosted(), spec.GetProcessesOutlive())
	}
	plain, err := Terminal{Name: "boxes", Home: "~/.icebath", Create: create}.bind()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(plain.release)
	if spec := plain.spec.(*protocolv1.TerminalBackend); spec.GetPerProfile() || spec.GetProcesses() || spec.GetServesHosted() ||
		spec.GetProcessesOutlive() {
		t.Errorf("a backend that sets none declared per profile %v, processes %v, hosted %v, outliving %v", spec.GetPerProfile(),
			spec.GetProcesses(), spec.GetServesHosted(), spec.GetProcessesOutlive())
	}
	for what, wrong := range map[string]Terminal{
		"a folder of each profile's own without Home": {Name: "boxes", PerProfile: true, Create: create},
		"hosted profiles without Processes":           {Name: "boxes", ServesHosted: true, Idles: true, Create: create},
		"hosted profiles without Idles":               {Name: "boxes", ServesHosted: true, Processes: true, Create: create},
	} {
		if bound, err := wrong.bind(); err == nil {
			bound.release()
			t.Errorf("a backend declaring %s was taken", what)
		}
	}

	hostFiles := &boxEnvironment{}
	hosted, err := Terminal{Name: "boxes", Processes: true, Idles: true, ServesHosted: true,
		Create: func(context.Context, TerminalSpec) (*TerminalMade, error) {
			return &TerminalMade{Environment: hostFiles, HostFiles: true}, nil
		}}.bind()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hosted.release)
	if _, err := hosted.serve(t.Context(), &protocolv1.TerminalCreate{Key: "task"}); err == nil || !hostFiles.cleaned {
		t.Errorf("a backend serving hosted profiles made an environment reporting HostFiles (error %v, cleaned %v)", err, hostFiles.cleaned)
	}

	unstarted, err := Terminal{Name: "boxes", Processes: true, Create: func(context.Context, TerminalSpec) (*TerminalMade, error) {
		return &TerminalMade{Environment: plainEnvironment{}}, nil
	}}.bind()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(unstarted.release)
	if _, err := unstarted.serve(t.Context(), &protocolv1.TerminalCreate{Key: "task"}); err == nil {
		t.Error("a backend declaring Processes made an environment that cannot start a process")
	}
	commands, err := Terminal{Name: "boxes", Create: func(context.Context, TerminalSpec) (*TerminalMade, error) {
		return &TerminalMade{Environment: &boxEnvironment{}}, nil
	}}.bind()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(commands.release)
	made, err := commands.serve(t.Context(), &protocolv1.TerminalCreate{Key: "task"})
	if err != nil {
		t.Fatal(err)
	}
	box := made.(*protocolv1.TerminalCreated).GetEnvironment()
	if _, err := commands.serve(t.Context(), &protocolv1.TerminalStart{Environment: box, Name: "mcp", Argv: []string{"serve"}}); err == nil {
		t.Error("a backend without Processes started a long-lived process")
	}
}

// Verify a terminal backend with long-lived processes starts each name once, finds it by name, passes its standard input and output,
// stops it, and stops what still runs when its environment is cleaned up.
func TestATerminalBackendKeepsItsLongLivedProcessesByName(t *testing.T) {
	env := &boxEnvironment{}
	bound, err := Terminal{Name: "boxes", Processes: true, Create: func(context.Context, TerminalSpec) (*TerminalMade, error) {
		return &TerminalMade{Environment: env}, nil
	}}.bind()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bound.release)
	ask := func(request proto.Message) proto.Message {
		t.Helper()
		answer, err := bound.serve(t.Context(), request)
		if err != nil {
			t.Fatalf("%T: %v", request, err)
		}
		return answer
	}
	started := func(request proto.Message) string { return ask(request).(*protocolv1.TerminalProcess).GetProcess() }
	box := ask(&protocolv1.TerminalCreate{Key: "task"}).(*protocolv1.TerminalCreated).GetEnvironment()

	first := started(&protocolv1.TerminalStart{Environment: box, Name: "mcp", Argv: []string{"serve", "--stdio"}})
	if first == "" {
		t.Fatal("the first start of mcp was refused")
	}
	if again := started(&protocolv1.TerminalStart{Environment: box, Name: "mcp", Argv: []string{"serve"}}); again != "" {
		t.Errorf("a second start of mcp while it runs gave process %q, want it refused", again)
	}
	if found := started(&protocolv1.TerminalAttach{Environment: box, Name: "mcp"}); found != first {
		t.Errorf("attaching to mcp found %q, want %q", found, first)
	}
	if found := started(&protocolv1.TerminalAttach{Environment: box, Name: "other"}); found != "" {
		t.Errorf("attaching to a name never started found %q", found)
	}
	if !slices.Equal(env.argv[0], []string{"serve", "--stdio"}) || len(env.argv) != 1 {
		t.Errorf("started %q, want one process running serve --stdio", env.argv)
	}

	ask(&protocolv1.TerminalWrite{Process: first, Data: []byte("ping\n")})
	ask(&protocolv1.TerminalWrite{Process: first, Data: []byte("pong\n"), Close: true})
	process, input := env.process(0)
	input.mu.Lock()
	got, closed := string(input.got), input.closed
	input.mu.Unlock()
	if got != "ping\npong\n" || !closed {
		t.Errorf("standard input got %q and closed %v, want ping and pong, then closed", got, closed)
	}
	if _, err := bound.serve(t.Context(), &protocolv1.TerminalWrite{Process: first, Data: []byte("late")}); err == nil {
		t.Error("a write after standard input closed was taken")
	}
	go process.out.Write([]byte("ready\n"))
	read := ask(&protocolv1.TerminalRead{Process: first, Wait: durationpb.New(time.Minute)}).(*protocolv1.TerminalOutput)
	if string(read.GetData()) != "ready\n" || read.GetExited() {
		t.Errorf("read %q (exited %v), want ready from the running process", read.GetData(), read.GetExited())
	}

	if stopped := ask(&protocolv1.TerminalStop{Environment: box, Name: "mcp"}).(*protocolv1.TerminalStopped); !stopped.GetRunning() {
		t.Error("stopping mcp reported it was not running")
	}
	if killed, forced := process.killed(); !killed || !forced {
		t.Errorf("stopping mcp killed it %v, forcibly %v; want both", killed, forced)
	}
	if found := started(&protocolv1.TerminalAttach{Environment: box, Name: "mcp"}); found != "" {
		t.Errorf("attaching to a stopped mcp found %q", found)
	}
	if stopped := ask(&protocolv1.TerminalStop{Environment: box, Name: "mcp"}).(*protocolv1.TerminalStopped); stopped.GetRunning() {
		t.Error("stopping mcp again reported it was running")
	}
	second := started(&protocolv1.TerminalStart{Environment: box, Name: "mcp", Argv: []string{"serve"}})
	if second == "" || second == first {
		t.Fatalf("starting mcp after it stopped gave process %q, want a new one", second)
	}

	ask(&protocolv1.TerminalCleanup{Environment: box})
	latest, _ := env.process(1)
	if killed, forced := latest.killed(); !killed || !forced {
		t.Errorf("cleaning up the environment killed mcp %v, forcibly %v; want both", killed, forced)
	}
	if !env.cleaned {
		t.Error("the environment was not cleaned up")
	}
	if _, err := bound.serve(t.Context(), &protocolv1.TerminalAttach{Environment: box, Name: "mcp"}); err == nil {
		t.Error("attaching in a cleaned up environment was answered")
	}
	if _, err := bound.serve(t.Context(), &protocolv1.TerminalStart{Environment: box, Name: "mcp", Argv: []string{"serve"}}); err == nil {
		t.Error("starting in a cleaned up environment was answered")
	}
}

// blockingStartEnv wraps boxEnvironment so the first Start call blocks until released, optionally ignoring ctx cancellation.
type blockingStartEnv struct {
	boxEnvironment
	blockOnce sync.Once
	entered   chan struct{}
	release   chan struct{}
	sawCancel chan struct{}
}

func (e *blockingStartEnv) Start(ctx context.Context, argv []string, vars map[string]string) (TerminalProcess, io.WriteCloser, error) {
	blocked := false
	e.blockOnce.Do(func() {
		blocked = true
	})
	if blocked {
		close(e.entered)
		go func() {
			<-ctx.Done()
			close(e.sawCancel)
		}()
		<-e.release
	}
	return e.boxEnvironment.Start(ctx, argv, vars)
}

// TestTerminalStopDuringInFlightStart verifies that TerminalStop arriving while starter.Start is in flight
// cancels the start context, kills the process once Start returns instead of orphaning it, and allows a fresh start.
func TestTerminalStopDuringInFlightStart(t *testing.T) {
	env := &blockingStartEnv{
		entered:   make(chan struct{}),
		release:   make(chan struct{}),
		sawCancel: make(chan struct{}),
	}
	bound, err := Terminal{Name: "boxes", Processes: true, Create: func(context.Context, TerminalSpec) (*TerminalMade, error) {
		return &TerminalMade{Environment: env}, nil
	}}.bind()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bound.release)

	made, err := bound.serve(t.Context(), &protocolv1.TerminalCreate{Key: "task"})
	if err != nil {
		t.Fatal(err)
	}
	box := made.(*protocolv1.TerminalCreated).GetEnvironment()

	type startResult struct {
		msg proto.Message
		err error
	}
	done := make(chan startResult, 1)
	go func() {
		msg, err := bound.serve(t.Context(), &protocolv1.TerminalStart{Environment: box, Name: "mcp", Argv: []string{"serve"}})
		done <- startResult{msg: msg, err: err}
	}()

	<-env.entered

	// Stop arrives while starter.Start is still blocked.
	stopped, err := bound.serve(t.Context(), &protocolv1.TerminalStop{Environment: box, Name: "mcp"})
	if err != nil {
		t.Fatalf("TerminalStop = %v", err)
	}
	if !stopped.(*protocolv1.TerminalStopped).GetRunning() {
		t.Error("TerminalStop during in-flight Start reported Running=false, want true")
	}

	// Start context should be cancelled promptly.
	select {
	case <-env.sawCancel:
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight Start context was not cancelled by TerminalStop")
	}

	// A fresh start for the same name can proceed immediately without being blocked or clobbered by the stopped start.
	freshResp, err := bound.serve(t.Context(), &protocolv1.TerminalStart{Environment: box, Name: "mcp", Argv: []string{"serve-fresh"}})
	if err != nil {
		t.Fatalf("fresh TerminalStart after stop = %v", err)
	}
	freshID := freshResp.(*protocolv1.TerminalProcess).GetProcess()
	if freshID == "" {
		t.Fatal("fresh TerminalStart returned empty process ID")
	}

	// Now allow the first Start (which ignored ctx cancellation) to return its process.
	close(env.release)
	res := <-done
	if res.err == nil {
		t.Fatalf("stopped TerminalStart succeeded with %v, want error", res.msg)
	}

	// The process returned by the stopped Start must have been force-killed rather than orphaned.
	env.mu.Lock()
	var stoppedProc, freshProc *boxProcess
	for i, argv := range env.argv {
		if len(argv) > 0 && argv[0] == "serve" {
			stoppedProc = env.started[i]
		}
		if len(argv) > 0 && argv[0] == "serve-fresh" {
			freshProc = env.started[i]
		}
	}
	env.mu.Unlock()
	if stoppedProc == nil || freshProc == nil {
		t.Fatalf("expected both processes recorded, got argv=%v", env.argv)
	}
	if killed, forced := stoppedProc.killed(); !killed || !forced {
		t.Errorf("stopped in-flight process killed=%v forced=%v, want true/true", killed, forced)
	}
	if killed, _ := freshProc.killed(); killed {
		t.Error("fresh process was killed when stopped Start unwound")
	}

	// Attach must still resolve to the fresh process.
	attached, err := bound.serve(t.Context(), &protocolv1.TerminalAttach{Environment: box, Name: "mcp"})
	if err != nil {
		t.Fatal(err)
	}
	if got := attached.(*protocolv1.TerminalProcess).GetProcess(); got != freshID {
		t.Errorf("TerminalAttach = %q, want %q", got, freshID)
	}
}

// TestOutputRingBackpressureAndWrapAround verifies that outputRing streams data past maxBufferedOutput in exact order
// without growing past the cap or reallocating its backing array once full.
func TestOutputRingBackpressureAndWrapAround(t *testing.T) {
	var ring outputRing
	chunk := make([]byte, 256<<10)
	for i := range chunk {
		chunk[i] = byte(i % 251)
	}

	// Fill to the 8 MiB cap.
	written := 0
	for ring.room() > 0 {
		n := ring.write(chunk)
		if n == 0 {
			t.Fatal("write returned 0 while room remained")
		}
		written += n
	}
	if written != maxBufferedOutput || ring.len() != maxBufferedOutput {
		t.Fatalf("filled = %d (len %d), want %d", written, ring.len(), maxBufferedOutput)
	}
	if ring.write([]byte("overflow")) != 0 {
		t.Fatal("write accepted bytes past maxBufferedOutput")
	}

	// Record backing buffer address once full and verify repeated read/write cycles reuse it without reallocating.
	backing := &ring.buf[0]
	var got bytes.Buffer
	var want bytes.Buffer
	for i := 0; i < written/len(chunk); i++ {
		want.Write(chunk)
	}
	for round := range 24 {
		// Read 1 MiB, then write 1 MiB across the wrap boundary.
		got.Write(ring.read(1 << 20))
		for step := range 4 {
			block := make([]byte, 256<<10)
			fill := byte((round*4 + step + 1) % 251)
			for i := range block {
				block[i] = fill
			}
			want.Write(block)
			if n := ring.write(block); n != len(block) {
				t.Fatalf("round %d step %d: write = %d, want %d", round, step, n, len(block))
			}
		}
		if &ring.buf[0] != backing {
			t.Fatalf("round %d: outputRing reallocated backing buffer under steady backpressure", round)
		}
		if cap(ring.buf) > maxBufferedOutput {
			t.Fatalf("round %d: cap(buf) = %d, exceeds maxBufferedOutput %d", round, cap(ring.buf), maxBufferedOutput)
		}
	}
	for ring.len() > 0 {
		got.Write(ring.read(readMost))
	}
	if !bytes.Equal(got.Bytes(), want.Bytes()) {
		t.Fatalf("ring output mismatch: got %d bytes, want %d bytes", got.Len(), want.Len())
	}

	// Also stream > maxBufferedOutput bytes through a live process and TerminalRead.
	env := &boxEnvironment{}
	bound, err := Terminal{Name: "boxes", Processes: true, Create: func(context.Context, TerminalSpec) (*TerminalMade, error) {
		return &TerminalMade{Environment: env}, nil
	}}.bind()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bound.release)

	made, err := bound.serve(t.Context(), &protocolv1.TerminalCreate{Key: "stream"})
	if err != nil {
		t.Fatal(err)
	}
	box := made.(*protocolv1.TerminalCreated).GetEnvironment()
	started, err := bound.serve(t.Context(), &protocolv1.TerminalStart{Environment: box, Name: "gen", Argv: []string{"gen"}})
	if err != nil {
		t.Fatal(err)
	}
	procID := started.(*protocolv1.TerminalProcess).GetProcess()
	proc, _ := env.process(0)

	total := maxBufferedOutput + (2 << 20)
	expected := make([]byte, total)
	for i := range expected {
		expected[i] = byte(i % 239)
	}
	go func() {
		for off := 0; off < len(expected); {
			end := min(off+(128<<10), len(expected))
			if _, err := proc.out.Write(expected[off:end]); err != nil {
				return
			}
			off = end
		}
		proc.out.Close()
		close(proc.ended)
	}()

	var received bytes.Buffer
	received.Grow(total)
	for {
		resp, err := bound.serve(t.Context(), &protocolv1.TerminalRead{Process: procID, Wait: durationpb.New(5 * time.Second)})
		if err != nil {
			t.Fatal(err)
		}
		out := resp.(*protocolv1.TerminalOutput)
		received.Write(out.GetData())
		if out.GetExited() {
			break
		}
	}
	if !bytes.Equal(received.Bytes(), expected) {
		t.Fatalf("streamed output mismatch: got %d bytes, want %d bytes", received.Len(), len(expected))
	}
}

// patternProcess serves a deterministic byte slice through Read, checking that pump never asks for more bytes than room allows.
type patternProcess struct {
	data     []byte
	maxChunk int
	code     int
	r        *running

	mu       sync.Mutex
	off      int
	overflow int
	shortCap bool
	eof      chan struct{}
	eofOnce  sync.Once
}

func (p *patternProcess) Read(dst []byte) (int, error) {
	if p.r != nil {
		p.r.mu.Lock()
		killed, room := p.r.killed, p.r.data.room()
		p.r.mu.Unlock()
		p.mu.Lock()
		if !killed && len(dst) > room {
			p.overflow++
		}
		if !killed && len(dst) < 64<<10 && len(dst) == room {
			p.shortCap = true
		}
		p.mu.Unlock()
	}
	p.mu.Lock()
	if p.off >= len(p.data) {
		p.mu.Unlock()
		p.eofOnce.Do(func() { close(p.eof) })
		return 0, io.EOF
	}
	n := min(len(dst), p.maxChunk, len(p.data)-p.off)
	copy(dst[:n], p.data[p.off:p.off+n])
	p.off += n
	p.mu.Unlock()
	return n, nil
}

func (p *patternProcess) Wait() int {
	<-p.eof
	return p.code
}

func (p *patternProcess) Kill(bool) error { return nil }

// waitForCap blocks until r reaches maxBufferedOutput or finishes pumping.
func waitForCap(t *testing.T, r *running) bool {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		full, over := r.data.room() == 0, r.over
		r.mu.Unlock()
		if full {
			return true
		}
		if over {
			return false
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("pump did not reach buffer cap before deadline")
	return false
}

// TestPumpPreserves20MBStreamAcrossCap verifies X071: a 20 MiB stream pumped past the 8 MiB cap arrives intact
// and Read never receives a slice larger than the buffer's remaining room.
func TestPumpPreserves20MBStreamAcrossCap(t *testing.T) {
	const total = 20 << 20
	input := make([]byte, total)
	for i := range input {
		input[i] = byte((i*31 + 17) & 0xff)
	}

	// Choose a chunk size under 64 KiB that does not evenly divide 8 MiB so pump must trim the slice right before the cap.
	proc := &patternProcess{
		data:     input,
		maxChunk: 37 << 10,
		code:     0,
		eof:      make(chan struct{}),
	}
	held := &terminals{envs: map[string]*TerminalMade{}, procs: map[string]*running{}, named: map[string]map[string]*namedEntry{}}
	r := &running{
		process: proc,
		nudge:   make(chan struct{}, 1),
		space:   make(chan struct{}, 1),
		closed:  make(chan struct{}),
	}
	proc.r = r
	held.procs["p1"] = r
	t.Cleanup(func() {
		r.unblock()
		r.mu.Lock()
		if r.reapTimer != nil {
			r.reapTimer.Stop()
		}
		r.mu.Unlock()
	})

	go r.pump(held, "p1")

	var got bytes.Buffer
	got.Grow(total)
	capHits := 0
	for {
		// Wait until the pump fills back up to the 8 MiB cap (or finishes) before each 4 MiB read.
		if waitForCap(t, r) {
			capHits++
		}
		out, err := r.read(t.Context(), 5*time.Second)
		if err != nil {
			t.Fatalf("running.read: %v", err)
		}
		got.Write(out.GetData())
		if out.GetExited() {
			break
		}
	}

	if capHits < 3 {
		t.Fatalf("buffer cap reached %d times, want at least 3", capHits)
	}
	proc.mu.Lock()
	overflow, shortCap := proc.overflow, proc.shortCap
	proc.mu.Unlock()
	if overflow != 0 {
		t.Fatalf("pump passed a slice longer than remaining buffer room %d times", overflow)
	}
	if !shortCap {
		t.Fatal("expected pump to trim a Read slice to the remaining room near the 8 MiB cap")
	}
	if !bytes.Equal(got.Bytes(), input) {
		t.Fatalf("concatenated output mismatch: got %d bytes, want %d bytes", got.Len(), len(input))
	}
}

// TestPumpDrainsToEOFAfterMarkKilledAtCap verifies X071: once markKilled is called at the 8 MiB cap,
// the pump drains the process to EOF and running.read reports process exit.
func TestPumpDrainsToEOFAfterMarkKilledAtCap(t *testing.T) {
	input := make([]byte, maxBufferedOutput+(1<<20))
	for i := range input {
		input[i] = byte(i % 251)
	}
	proc := &patternProcess{
		data:     input,
		maxChunk: 64 << 10,
		code:     137,
		eof:      make(chan struct{}),
	}
	held := &terminals{envs: map[string]*TerminalMade{}, procs: map[string]*running{}, named: map[string]map[string]*namedEntry{}}
	r := &running{
		process: proc,
		nudge:   make(chan struct{}, 1),
		space:   make(chan struct{}, 1),
		closed:  make(chan struct{}),
	}
	proc.r = r
	held.procs["p1"] = r
	t.Cleanup(func() {
		r.unblock()
		r.mu.Lock()
		if r.reapTimer != nil {
			r.reapTimer.Stop()
		}
		r.mu.Unlock()
	})

	go r.pump(held, "p1")

	if !waitForCap(t, r) {
		t.Fatal("pump finished before hitting the 8 MiB cap")
	}
	select {
	case <-proc.eof:
		t.Fatal("process reached EOF while buffer was capped before markKilled")
	default:
	}

	// Mark killed without calling read yet. The pump must wake and drain the remaining 1 MiB to EOF.
	r.markKilled()
	select {
	case <-proc.eof:
	case <-time.After(5 * time.Second):
		t.Fatal("pump did not drain killed process to EOF while buffer was at cap")
	}

	var drained int
	var exited bool
	var code int32
	for {
		out, err := r.read(t.Context(), 5*time.Second)
		if err != nil {
			t.Fatalf("running.read: %v", err)
		}
		drained += len(out.GetData())
		if out.GetExited() {
			exited, code = true, out.GetCode()
			break
		}
	}
	if !exited || code != 137 {
		t.Fatalf("exited=%v code=%d, want true/137", exited, code)
	}
	if drained != maxBufferedOutput {
		t.Fatalf("drained %d buffered bytes, want %d", drained, maxBufferedOutput)
	}
}
