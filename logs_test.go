package icebath

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	logsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/logs/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/logs/v1/logsv1connect"
	terminalv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
	"github.com/nickheyer/icebath/v2/pkg/logx"
)

// logLine is the JSON line of record n of a log a test writes.
func logLine(n int) string {
	at := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC).Add(time.Duration(n) * time.Second).Format(time.RFC3339)
	return `{"level":"info","time":"` + at + `","message":"record ` + strconv.Itoa(n) + `"}` + "\n"
}

// logNumbers returns the numbers of records, which a test wrote with logLine, and fails the test on a record it did not write.
func logNumbers(t *testing.T, records []*logsv1.Record) []int {
	t.Helper()
	var out []int
	for _, record := range records {
		n, err := strconv.Atoi(strings.TrimPrefix(record.GetMessage(), "record "))
		if err != nil {
			t.Fatalf("the log holds a record the test did not write: %q", record.GetText())
		}
		out = append(out, n)
	}
	return out
}

// logRun returns the numbers from first to last, in order.
func logRun(first, last int) []int {
	var out []int
	for n := first; n <= last; n++ {
		out = append(out, n)
	}
	return out
}

// logFollowedAcrossBreaksRotationsAndMoves follows a log of a real embedded server, a file in the profile's logs folder that rotates by
// rename every few records as a log a process writes by path does: the read it starts from, the records written after it, a break while
// records are written and the file rotates, the resume that brings each of them once, the bound on the records held, and a move that
// reads the log again. The log's files are removed once it ended.
func logFollowedAcrossBreaksRotationsAndMoves(t *testing.T, j *journey) {
	srv := j.srv
	ctx := timed(t)
	c, drops := droppingClient(t, srv, ClientOptions{})
	files, err := logsv1connect.NewLogsServiceClient(c.Conn()).Files(ctx, &logsv1.FilesRequest{})
	if err != nil {
		t.Fatalf("LogsService.Files failed: %v", err)
	}
	at := slices.IndexFunc(files.GetFiles(), func(file *logsv1.File) bool { return file.GetName() == "icebath" })
	if at < 0 || len(files.GetFiles()[at].GetPaths()) == 0 {
		t.Fatalf("LogsService.Files lists %v, want the icebath log with its files", files.GetFiles())
	}
	probe := filepath.Join(filepath.Dir(files.GetFiles()[at].GetPaths()[0]), "probe.log")
	out := logx.NewFile(probe, 512, 20)
	t.Cleanup(func() {
		out.Close()
		rotated, _ := filepath.Glob(probe + "*")
		for _, path := range rotated {
			os.Remove(path)
		}
	})
	write := func(from, to int) {
		t.Helper()
		for n := from; n < to; n++ {
			if _, err := out.Write([]byte(logLine(n))); err != nil {
				t.Fatal(err)
			}
		}
	}
	reaches := func(n int) func(LogChange) bool {
		return func(change LogChange) bool { return slices.Contains(logNumbers(t, change.Records), n) }
	}

	write(0, 10)
	changes := newInbox[LogChange]()
	told := newFollowed()
	opts, release := pausing(told)
	f := c.FollowLog(ctx, &logsv1.ReadRequest{File: "probe", Older: true}, changes.put, LogOptions{FollowOptions: opts, Keep: 25})
	changes.fedBy(f.Follower)
	first := changes.await(t, "the read of the log", func(change LogChange) bool { return change.Over })
	if got := logNumbers(t, first.Records); !slices.Equal(got, logRun(0, 9)) || first.Read.GetFile().GetName() != "probe" {
		t.Fatalf("the read handed records %v of %q, want records 0 to 9 of probe", got, first.Read.GetFile().GetName())
	}
	write(10, 20)
	changes.await(t, "record 19", reaches(19))
	// Records written while the stream is down, across a rotation of the file, come with the stream that opens again.
	drops.cut()
	told.await(t, FollowBroke, 1)
	write(20, 30)
	release()
	told.await(t, FollowResumed, 1)
	write(30, 35)
	changes.await(t, "record 34", reaches(34))
	var handed []int
	for _, change := range changes.all() {
		if change.Over {
			handed = nil
		}
		handed = append(handed, logNumbers(t, change.Records)...)
	}
	if !slices.Equal(handed, logRun(0, 34)) {
		t.Fatalf("the follower handed records %v, want every record from 0 to 34 once and in order", handed)
	}
	if holds := logNumbers(t, f.Records()); !slices.Equal(holds, logRun(10, 34)) || !f.Cut() {
		t.Fatalf("the follower holds records %v (cut %t), want the last 25 and the earlier ones cut", holds, f.Cut())
	}
	if offsets, marks := f.Points(); len(offsets) != 1 || len(marks) != 1 {
		t.Errorf("the follower holds offsets %v and marks %q, want one of each for the log's one file", offsets, marks)
	}
	// A move reads the log again, and the follow goes on from that read.
	moveOn(t, c, srv)
	told.await(t, FollowMoved, 1)
	over := changes.await(t, "the read after the move", func(change LogChange) bool { return change.Over })
	if got := logNumbers(t, over.Records); len(got) == 0 || len(got) > 25 || !slices.Equal(got, logRun(got[0], 34)) {
		t.Fatalf("the read after the move handed records %v, want the newest ones up to 34, at most 25, in order", got)
	}
	write(35, 37)
	changes.await(t, "record 36 after the move", reaches(36))
	f.Stop()
}

// logScript answers LogsService.Read with its reads in order and LogsService.Follow with its turns in order, the last of each for every
// later call, and keeps the follow requests.
type logScript struct {
	logsv1connect.UnimplementedLogsServiceHandler
	mu      sync.Mutex
	reads   []*logsv1.ReadResponse
	refused error
	read    int
	follows []*logsv1.FollowRequest
	turns   []func(stream logsv1connect.LogsServiceFollowServerStream) error
}

func (s *logScript) Read(context.Context, *logsv1.ReadRequest) (*logsv1.ReadResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.read++
	if s.refused != nil {
		return nil, s.refused
	}
	return s.reads[min(s.read, len(s.reads))-1], nil
}

func (s *logScript) Follow(_ context.Context, req *logsv1.FollowRequest, stream logsv1connect.LogsServiceFollowServerStream) error {
	s.mu.Lock()
	turn := s.turns[min(len(s.follows), len(s.turns)-1)]
	s.follows = append(s.follows, proto.CloneOf(req))
	s.mu.Unlock()
	return turn(stream)
}

// calls returns how many reads the script answered and the follow requests it got, in order.
func (s *logScript) calls() (int, []*logsv1.FollowRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.read, slices.Clone(s.follows)
}

// logSends returns a turn that sends responses in order and then ends the stream with end.
func logSends(end error, responses ...*logsv1.FollowResponse) func(logsv1connect.LogsServiceFollowServerStream) error {
	return func(stream logsv1connect.LogsServiceFollowServerStream) error {
		for _, response := range responses {
			if err := stream.Send(response); err != nil {
				return err
			}
		}
		return end
	}
}

// logRecords returns records numbered from first to last, as logLine writes them.
func logRecords(first, last int) []*logsv1.Record {
	var out []*logsv1.Record
	for n := first; n <= last; n++ {
		out = append(out, &logsv1.Record{Message: "record " + strconv.Itoa(n)})
	}
	return out
}

// TestALogFollowReadsAgainWhenItsPointsAreRefused verifies, against a scripted server, that a follow resumes from the offsets and marks of
// the last response, that points the server refuses read the log again and follow it from that read's points, that a log that is gone
// ends the follower with NotFound, and that a read the server refuses ends it at once.
func TestALogFollowReadsAgainWhenItsPointsAreRefused(t *testing.T) {
	probe := &logsv1.File{Name: "probe", Paths: []string{"probe.log"}}
	script := &logScript{
		reads: []*logsv1.ReadResponse{
			{File: probe, Records: logRecords(1, 1), Offsets: []int64{10}, Marks: []string{"a"}},
			{File: probe, Records: logRecords(1, 3), Offsets: []int64{30}, Marks: []string{"c"}},
		},
		turns: []func(logsv1connect.LogsServiceFollowServerStream) error{
			logSends(connect.NewError(connect.CodeUnavailable, "The server restarted."),
				&logsv1.FollowResponse{Offsets: []int64{10}, Marks: []string{"a"}},
				&logsv1.FollowResponse{Records: logRecords(2, 2), Offsets: []int64{20}, Marks: []string{"b"}}),
			logSends(connect.NewError(connect.CodeInvalidArgument, "Offset 1 of the follow, with its mark, is not one this server gave.")),
			logSends(connect.NewError(connect.CodeNotFound, "Log probe not found."),
				&logsv1.FollowResponse{Offsets: []int64{30}, Marks: []string{"c"}}),
		},
	}
	c := scriptedClient(t, func(services *connect.Server) { logsv1connect.RegisterLogsServiceHandler(services, script) })
	changes := newInbox[LogChange]()
	told := newFollowed()
	f := c.FollowLog(timed(t), &logsv1.ReadRequest{File: "probe"}, changes.put, LogOptions{FollowOptions: promptly(told)})
	if err := f.Wait(); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("the follow of a log that went ended with %v, want NotFound", err)
	}
	reads, follows := script.calls()
	var points []string
	for _, follow := range follows {
		points = append(points, follow.GetFile()+" "+strconv.FormatInt(follow.GetOffsets()[0], 10)+" "+follow.GetMarks()[0])
	}
	if want := []string{"probe 10 a", "probe 20 b", "probe 30 c"}; !slices.Equal(points, want) || reads != 2 {
		t.Errorf("the follower followed from %v after %d reads, want %v after 2", points, reads, want)
	}
	handed := changes.all()
	if len(handed) != 3 || !handed[0].Over || handed[0].Read == nil || !slices.Equal(logNumbers(t, handed[0].Records), []int{1}) ||
		handed[1].Over || !slices.Equal(logNumbers(t, handed[1].Records), []int{2}) || !handed[2].Over ||
		!slices.Equal(logNumbers(t, handed[2].Records), []int{1, 2, 3}) {
		t.Fatalf("the follower handed %+v, want the read, record 2, and the read after the refusal", handed)
	}
	wantTold := []FollowKind{FollowOpened, FollowBroke, FollowResumed, FollowEnded}
	if kinds := told.kinds(); !slices.Equal(kinds, wantTold) {
		t.Errorf("the follower told %v, want %v", kinds, wantTold)
	}

	refused := &logScript{refused: connect.NewError(connect.CodeInvalidArgument, "The level loud is not a log level.")}
	c = scriptedClient(t, func(services *connect.Server) { logsv1connect.RegisterLogsServiceHandler(services, refused) })
	f = c.FollowLog(timed(t), &logsv1.ReadRequest{File: "probe", Filter: &logsv1.Filter{Level: "loud"}}, nil,
		LogOptions{FollowOptions: promptly(newFollowed())})
	err := f.Wait()
	if reads, follows := refused.calls(); connect.CodeOf(err) != connect.CodeInvalidArgument || reads != 1 || len(follows) != 0 {
		t.Errorf("a follow whose read was refused ended with %v after %d reads and %d follows, want the refusal after one read",
			err, reads, len(follows))
	}
}

// sayCount is what makes the mock provider start a process in the background that counts from 1, a number a line, until it is killed,
// and countCommand is that command. A trailing & starts a command in the background.
const (
	sayCount     = "Count in the background"
	countCommand = "bash -c 'seq 100000 | while read n; do echo $n; sleep 0.01; done' &"
)

// countText returns the output of the count up to the length of text, which the output of a count that missed nothing and repeated
// nothing equals.
func countText(text string) string {
	var b strings.Builder
	for n := 1; b.Len() < len(text); n++ {
		b.WriteString(strconv.Itoa(n) + "\n")
	}
	return b.String()[:len(text)]
}

// backgroundProcessesFollowed follows a background process the agent started on a real embedded server, and the process list it joins:
// the list as the follow starts, the process joining it, the output, a break of both streams while the process writes, the resume of
// the output from its offset, a move that starts the output over and leaves the list as it was, and the end of the process, which
// completes the output follow and ends it in the list. The session runs through a client that approves every tool call itself (Yolo),
// and the mock provider's script holds the exchange that starts the count (TestEveryFollowerOnOneServer adds it).
func backgroundProcessesFollowed(t *testing.T, j *journey) {
	ctx := timed(t)
	agent, err := j.srv.Client(ctx, ClientOptions{Yolo: true})
	if err != nil {
		t.Fatalf("Server.Client(Yolo) failed: %v", err)
	}
	t.Cleanup(func() { agent.Close() })
	c, drops := droppingClient(t, j.srv, ClientOptions{})
	listed := newInbox[*terminalv1.WatchResponse]()
	listTold := newFollowed()
	listOpts, listGo := pausing(listTold)
	processes := c.FollowProcesses(ctx, &terminalv1.WatchRequest{}, listed.put, listOpts)
	listed.fedBy(processes.Follower)
	listed.await(t, "the list as the follow starts", (*terminalv1.WatchResponse).GetListed)
	// Other subtests may have left ended processes in the list. The counting process is the one that starts after it.
	earlier := map[string]bool{}
	for _, process := range processes.Processes() {
		earlier[process.GetId()] = true
	}
	session, _ := opened(t, ctx, agent, "")
	say(t, ctx, agent, session, sayCount)
	started := listed.await(t, "the counting process", func(event *terminalv1.WatchResponse) bool {
		return event.GetStarted() != nil && !earlier[event.GetStarted().GetId()]
	})
	id := started.GetStarted().GetId()

	pieces := newInbox[ProcessOutput]()
	outTold := newFollowed()
	outOpts, outGo := pausing(outTold)
	out := c.FollowProcess(ctx, &terminalv1.FollowRequest{Id: id}, pieces.put, outOpts)
	pieces.fedBy(out.Follower)
	// The count up to 5 is ten characters.
	pieces.await(t, "the count up to 5", func(piece ProcessOutput) bool { return piece.Offset >= 10 })
	before := out.Offset()
	drops.cut()
	outTold.await(t, FollowBroke, 1)
	listTold.await(t, FollowBroke, 1)
	outGo()
	listGo()
	outTold.await(t, FollowResumed, 1)
	listTold.await(t, FollowResumed, 1)
	pieces.await(t, "the count after the break", func(piece ProcessOutput) bool { return piece.Offset > before })
	var text strings.Builder
	for _, piece := range pieces.all() {
		if piece.Truncated {
			t.Fatalf("a piece of the output says output before it was lost: %+v", piece)
		}
		text.WriteString(piece.Text)
	}
	if got := text.String(); got != countText(got) {
		t.Fatalf("the output across the break is %q, want the count from 1 with nothing missed and nothing twice", got)
	}

	// A move starts the output over from the offset the program asked for, and leaves the list as it was.
	moveOn(t, c, j.srv)
	outTold.await(t, FollowMoved, 1)
	listTold.await(t, FollowMoved, 1)
	over := pieces.await(t, "the output from its start after the move", func(piece ProcessOutput) bool { return piece.Over })
	if !strings.HasPrefix(over.Text, "1\n") {
		t.Fatalf("the output after the move starts with %q, want the count from 1", over.Text)
	}
	listTold.await(t, FollowResumed, 2)

	killed, err := terminalv1connect.NewProcessServiceClient(j.c.Conn()).Kill(ctx, &terminalv1.KillRequest{Id: id})
	if err != nil || killed.GetStatus() != "killed" {
		t.Fatalf("ProcessService.Kill answered %v (%v), want killed", killed, err)
	}
	pieces.await(t, "the end of the process", func(piece ProcessOutput) bool { return piece.Closed != nil })
	if err := out.Wait(); err != nil || out.Closed() == nil {
		t.Fatalf("the output follow of a process that ended ended with %v, holding %v, want no error and the ended process", err,
			out.Closed())
	}
	text.Reset()
	for _, piece := range pieces.all()[slices.IndexFunc(pieces.all(), func(piece ProcessOutput) bool { return piece.Over }):] {
		text.WriteString(piece.Text)
	}
	if got := text.String(); got != countText(got) {
		t.Fatalf("the output since the move is %q, want the count from 1 with nothing missed and nothing twice", got)
	}
	listed.await(t, "the end of the process in the list", func(event *terminalv1.WatchResponse) bool {
		return event.GetEnded().GetId() == id
	})
	kinds := map[string]int{}
	for _, event := range listed.all() {
		switch {
		case event.GetListed():
			kinds["listed"]++
		case event.GetStarted().GetId() == id:
			kinds["started"]++
		case event.GetEnded().GetId() == id:
			kinds["ended"]++
		}
	}
	if kinds["listed"] != 1 || kinds["started"] != 1 || kinds["ended"] != 1 {
		t.Errorf("the list follower handed %v, want the list, the start and the end once each across the break and the move", kinds)
	}
	if process := processes.Process(id); process == nil || process.GetStatus() == processRunning {
		t.Errorf("the list holds %v, want the process as it ended", process)
	}
	processes.Stop()
}
