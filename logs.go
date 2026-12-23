package icebath

import (
	"cmp"
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	logsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/logs/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/logs/v1/logsv1connect"
	terminalv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
)

// The bounds of a log follow when LogOptions sets none, as the log protocol gives them (FollowRequest.offsets): the most records a
// LogFollower holds, and the longest pause between two opens of the follow, which starts at FollowPause.
const (
	// LogKeep is the most records a LogFollower holds
	LogKeep = 5000
	// LogPauseMost is the longest pause between two opens of a log follow
	LogPauseMost = 30 * time.Second
)

// processRunning is the status of a background process that has not ended (Process.status).
const processRunning = "running"

// unjittered returns pause unchanged, for a follower whose protocol gives its waits exactly.
func unjittered(pause time.Duration) time.Duration {
	return pause
}

// LogOptions say how many records a LogFollower holds and how it follows the log.
type LogOptions struct {
	// FollowOptions say how the follower waits after a break and tells what happens. A PauseMost of zero takes LogPauseMost, and a nil
	// Jitter waits each pause whole, as the log protocol gives the waits
	FollowOptions
	// Keep is the most records the follower holds, which drops the oldest past it. Zero takes LogKeep
	Keep int
}

// LogChange is one change in the records a LogFollower holds, which it hands the program after it applied it.
type LogChange struct {
	// Over is set when the follower read the log and held its records in place of those it held: as the follow starts, after the client
	// moved to another server or the window switched profile, and after the server refused the points the follower resumed from
	Over bool
	// Read is the read that replaced the records, on a change with Over set: the log with its size now, the filter the server applied,
	// whether more records passed it than the read returned, and the components, sessions and levels among them. Nil otherwise
	Read *logsv1.ReadResponse
	// Records are the records that joined those the follower holds, oldest first: every record of the read it holds on a change with
	// Over set
	Records []*logsv1.Record
	// Dropped counts the oldest records the follower let go of to stay within LogOptions.Keep
	Dropped int
}

// LogFollower follows one log (LogsService.Read, then LogsService.Follow) across every break, every rotation of its files and every move
// of the client, and holds its newest records, up to LogOptions.Keep. It is safe for use by several goroutines, and the records it holds
// and hands over are shared with the program, which reads them and never changes them.
type LogFollower struct {
	*Follower
	c       *Client
	asked   *logsv1.ReadRequest
	keep    int
	changed func(LogChange)
	mu      sync.Mutex
	read    *logsv1.ReadResponse
	records []*logsv1.Record
	// offsets and marks are where the follow goes on, as the last response gave them
	offsets []int64
	marks   []string
	// cut is set once records that passed the filter are missing before those the follower holds
	cut bool
	// over is set while the next open reads the log again and holds its records in place of those held
	over bool
}

// FollowLog follows the log request reads (LogsService.Read) on its own goroutine until ctx ends, and returns at once. request names the
// profile, the window's profile when empty, the log, the filter, how many of the last records to read, whether the rotated older files
// count, or a line of /logs arguments in their place. The follower reads the log, hands changed its records with Over set, and follows
// the log (LogsService.Follow) with the file and the filter the read applied, from the offsets and marks the read returned. It keeps the
// offsets and marks of every response, also one with no records, and hands changed the records of each response that has some, once
// and in order.
//
// A follow that broke opens again with the offsets and marks of the last response, which brings every record written meanwhile, none
// twice, also when the files of the log rotated in between. Points the server refuses (InvalidArgument), a move of the client to another
// server and a switch of the window's profile read the log again and follow it from the points of that read. A log that is gone
// (NotFound) and a request the server refuses end the follower with that refusal. The first pause is FollowPause and doubles after every
// open that brings no response, up to LogPauseMost, unless opts say otherwise. changed is called on the follower's goroutine, one call
// at a time, and must return quickly. A nil changed hands nothing, and the program reads the follower instead.
func (c *Client) FollowLog(ctx context.Context, request *logsv1.ReadRequest, changed func(LogChange), opts LogOptions) *LogFollower {
	asked := proto.CloneOf(orNew(request))
	f := &LogFollower{c: c, asked: asked, keep: opts.Keep, changed: changed, over: true}
	if f.keep <= 0 {
		f.keep = LogKeep
	}
	follow := opts.FollowOptions
	if follow.PauseMost <= 0 {
		follow.PauseMost = LogPauseMost
	}
	if follow.Jitter == nil {
		follow.Jitter = unjittered
	}
	f.Follower = Follow(ctx, Course[logsv1.FollowRequest, logsv1.FollowResponse]{Open: f.open, Request: f.request, Take: f.take},
		finals(c.tracking(asked.GetProfile(), follow), connect.CodeInvalidArgument))
	return f
}

// Records returns the records the follower holds, oldest first.
func (f *LogFollower) Records() []*logsv1.Record {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.records)
}

// Read returns the last read of the log: the log with its size then, the filter the server applied, and the components, sessions and
// levels among the records that passed it. Nil before the first read.
func (f *LogFollower) Read() *logsv1.ReadResponse {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.read
}

// Points returns where the follow goes on, one offset and one mark for each of the log's files, as the last response gave them. A
// program that keeps them follows the log on from there with LogsService.Follow.
func (f *LogFollower) Points() (offsets []int64, marks []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.offsets), slices.Clone(f.marks)
}

// Cut reports whether records that passed the filter came before those the follower holds: the read returned the last ones only, or the
// follower dropped the oldest to stay within its bound.
func (f *LogFollower) Cut() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cut
}

// request marks the next open as one that reads the log again when the follow starts over, and returns the request that resumes from the
// points the follower holds, which open replaces when it reads.
func (f *LogFollower) request(opening Opening) *logsv1.FollowRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	if opening == OpeningMoved {
		f.over = true
	}
	return f.resumeLocked()
}

// resumeLocked returns the follow request with the file and the filter of the last read and the points the follower holds. Called with
// f.mu held.
func (f *LogFollower) resumeLocked() *logsv1.FollowRequest {
	return &logsv1.FollowRequest{Profile: f.asked.GetProfile(), File: f.read.GetFile().GetName(), Filter: f.read.GetFilter(),
		Offsets: slices.Clone(f.offsets), Marks: slices.Clone(f.marks)}
}

// open reads the log and follows it from the read's points when the follow starts over, and otherwise follows it from the points the
// follower holds. A resumed follow shows at its first response whether the server takes the points, and points it refuses
// (InvalidArgument) read the log again at once, as the protocol says.
func (f *LogFollower) open(ctx context.Context, req *logsv1.FollowRequest) (Stream[logsv1.FollowResponse], error) {
	service := logsv1connect.NewLogsServiceClient(f.c.conn)
	f.mu.Lock()
	over := f.over
	f.mu.Unlock()
	if over {
		return f.start(ctx, service)
	}
	stream, err := service.Follow(ctx, req)
	if err != nil {
		return nil, err
	}
	first, err := stream.Receive()
	if err == nil {
		return &peekedStream[logsv1.FollowResponse]{rest: stream, first: first}, nil
	}
	stream.Close()
	switch {
	case connect.CodeOf(err) == connect.CodeInvalidArgument:
		// The points no longer fit the log, as after its files changed, so the follower reads it again.
		f.mu.Lock()
		f.over = true
		f.mu.Unlock()
		return f.start(ctx, service)
	case errors.Is(err, io.EOF):
		return &peekedStream[logsv1.FollowResponse]{end: io.EOF}, nil
	}
	return nil, err
}

// start reads the log, holds the last records of the read in place of those the follower held, hands them to the program, and follows the
// log from the points of the read.
func (f *LogFollower) start(ctx context.Context, service logsv1connect.LogsServiceClient) (Stream[logsv1.FollowResponse], error) {
	read, err := service.Read(ctx, f.asked)
	if err != nil {
		return nil, err
	}
	records := read.GetRecords()
	dropped := max(0, len(records)-f.keep)
	f.mu.Lock()
	f.over = false
	f.read, f.records, f.cut = read, slices.Clone(records[dropped:]), read.GetCut() || dropped > 0
	f.offsets, f.marks = read.GetOffsets(), read.GetMarks()
	change := LogChange{Over: true, Read: read, Records: slices.Clone(f.records), Dropped: dropped}
	req := f.resumeLocked()
	f.mu.Unlock()
	if f.changed != nil {
		f.changed(change)
	}
	stream, err := service.Follow(ctx, req)
	if err != nil {
		return nil, err
	}
	return stream, nil
}

// take keeps the points of msg and the records it brings, drops the oldest records past the bound, and hands the program the records. Every
// response counts as new, so the pause starts over once one arrives, as the protocol says.
func (f *LogFollower) take(msg *logsv1.FollowResponse) bool {
	records := msg.GetRecords()
	f.mu.Lock()
	f.offsets, f.marks = msg.GetOffsets(), msg.GetMarks()
	dropped := 0
	if len(records) > 0 {
		f.records = append(f.records, records...)
		if dropped = max(0, len(f.records)-f.keep); dropped > 0 {
			f.records, f.cut = f.records[dropped:], true
		}
	}
	f.mu.Unlock()
	if len(records) > 0 && f.changed != nil {
		f.changed(LogChange{Records: records, Dropped: dropped})
	}
	return true
}

// ProcessOutput is one piece of the output of a background process that a ProcessFollower hands the program.
type ProcessOutput struct {
	// Over is set on the first piece after the follow started over from the offset the program asked for, after the client moved to
	// another server or the window switched profile: the program drops the output it shows of the process first
	Over bool
	// Text is output the process wrote, with secrets masked, in the order it wrote it
	Text string
	// Offset is the character offset after this piece in everything the process wrote
	Offset int64
	// Truncated is set when output before this piece was no longer kept by the server, so the program never gets it
	Truncated bool
	// Closed is the process as it ended, on the last piece of a process that ended
	Closed *terminalv1.Process
	// Hidden is the process on the last piece when the agent asked clients to stop showing it. The process keeps running, and a new
	// follow shows it again
	Hidden *terminalv1.Process
}

// ProcessFollower follows the output of one background process (ProcessService.Follow) across every break until the process ends or
// the agent hides it, and holds where the output goes on. It is safe for use by several goroutines.
type ProcessFollower struct {
	*Follower
	asked   *terminalv1.FollowRequest
	changed func(ProcessOutput)
	mu      sync.Mutex
	// offset is where the output goes on, and over is set while the next piece is the first of a follow that started over
	offset int64
	over   bool
	closed *terminalv1.Process
	hidden *terminalv1.Process
}

// FollowProcess follows the output of the background process request names (ProcessService.Follow) on its own goroutine until ctx ends,
// and returns at once. request names the profile, the window's profile when empty, the process by its ID or a unique prefix of it, and
// the character offset to start from, 0 for the oldest output the server keeps. changed gets each piece of output once and in order,
// and a last piece with Closed when the process ended or Hidden when the agent hid it, which completes the follow: the follower then
// ends with no error. A follow that broke opens again from the offset after the last piece, and a move of the client to another server
// or a switch of the window's profile starts it over from the offset of request, with Over set on the first piece. A process the server
// does not know ends the follower with NotFound. changed is called on the follower's goroutine, one call at a time, and must return
// quickly. A nil changed hands nothing.
func (c *Client) FollowProcess(ctx context.Context, request *terminalv1.FollowRequest, changed func(ProcessOutput),
	opts FollowOptions) *ProcessFollower {
	asked := proto.CloneOf(orNew(request))
	p := &ProcessFollower{asked: asked, changed: changed, offset: asked.GetOffset()}
	p.Follower = Follow(ctx, Course[terminalv1.FollowRequest, terminalv1.FollowResponse]{
		Open:    Opens[terminalv1.FollowRequest, terminalv1.FollowResponse](terminalv1connect.NewProcessServiceClient(c.conn).Follow),
		Request: p.request,
		Take:    p.take,
		Ended:   p.ended,
	}, c.tracking(asked.GetProfile(), opts))
	return p
}

// Offset returns the character offset after the last piece the follower handed over, where a follow of the process goes on.
func (p *ProcessFollower) Offset() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.offset
}

// Closed returns the process as it ended, nil while it runs.
func (p *ProcessFollower) Closed() *terminalv1.Process {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

// Hidden returns the process the agent hid from its clients, which ended the follow, nil while it was not hidden.
func (p *ProcessFollower) Hidden() *terminalv1.Process {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hidden
}

// request returns the request that follows the output on from the offset the follower holds, or from the program's offset when the
// follow starts over.
func (p *ProcessFollower) request(opening Opening) *terminalv1.FollowRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	if opening == OpeningMoved {
		p.offset, p.over = p.asked.GetOffset(), true
	}
	return &terminalv1.FollowRequest{Profile: p.asked.GetProfile(), Id: p.asked.GetId(), Offset: p.offset}
}

// take keeps the offset after msg and the end it tells, and hands the program the piece.
func (p *ProcessFollower) take(msg *terminalv1.FollowResponse) bool {
	piece := ProcessOutput{Offset: msg.GetOffset(), Truncated: msg.GetTruncated(), Text: msg.GetOutput(), Closed: msg.GetClosed(),
		Hidden: msg.GetHidden()}
	p.mu.Lock()
	piece.Over, p.over = p.over, false
	p.offset = msg.GetOffset()
	p.closed = cmp.Or(piece.Closed, p.closed)
	p.hidden = cmp.Or(piece.Hidden, p.hidden)
	p.mu.Unlock()
	if p.changed != nil {
		p.changed(piece)
	}
	return true
}

// ended completes the follow once the process ended or the agent hid it, and otherwise opens it again after the pause.
func (p *ProcessFollower) ended(error) After {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed != nil || p.hidden != nil {
		return AfterDone
	}
	return AfterPause
}

// ProcessesFollower follows the background processes of a profile or a session (ProcessService.Watch) across every break and holds them
// by ID. It is safe for use by several goroutines, and the processes it holds and hands over are shared with the program, which reads
// them and never changes them.
type ProcessesFollower struct {
	*Follower
	asked   *terminalv1.WatchRequest
	changed func(*terminalv1.WatchResponse)
	mu      sync.Mutex
	held    procList
	// listed is set once the program got the listed event
	listed bool
	// gathering is set while the stream open now sends the list it begins with, which gathered holds
	gathering bool
	gathered  procList
}

// procList is a list of processes by ID, in the order they joined it.
type procList struct {
	byID  map[string]*terminalv1.Process
	order []string
}

// put holds process, at the end of the list when it is new to it.
func (l *procList) put(process *terminalv1.Process) {
	if l.byID == nil {
		l.byID = map[string]*terminalv1.Process{}
	}
	if _, ok := l.byID[process.GetId()]; !ok {
		l.order = append(l.order, process.GetId())
	}
	l.byID[process.GetId()] = process
}

// drop lets go of the process id.
func (l *procList) drop(id string) {
	if _, ok := l.byID[id]; ok {
		delete(l.byID, id)
		l.order = slices.DeleteFunc(l.order, func(each string) bool { return each == id })
	}
}

// all returns the processes in the order they joined the list.
func (l *procList) all() []*terminalv1.Process {
	out := make([]*terminalv1.Process, 0, len(l.order))
	for _, id := range l.order {
		out = append(out, l.byID[id])
	}
	return out
}

// FollowProcesses follows the background processes of request (ProcessService.Watch) on its own goroutine until ctx ends, and returns at
// once. request names the profile, the window's profile when empty, and a session to watch with the sessions it continues and those of
// its subagents, every process of the profile when empty. Every stream begins with every process the list holds as a started event,
// followed at once by its ended event for one that ended, then listed. The follower gathers that list and holds it in place of the one it
// held: as the follow starts, changed gets a started event for each process, an ended event after each that ended, then listed, and after
// a break, a move of the client to another server or a switch of the window's profile, it gets only the events that turn the list it had
// into the new one, started, ended, moved and removed, and nothing when the lists are the same. After the list, changed gets every event
// of the stream once and in order. changed is called on the follower's goroutine, one call at a time, and must return quickly. A nil
// changed hands nothing, and the program reads the follower instead.
func (c *Client) FollowProcesses(ctx context.Context, request *terminalv1.WatchRequest, changed func(*terminalv1.WatchResponse),
	opts FollowOptions) *ProcessesFollower {
	asked := proto.CloneOf(orNew(request))
	f := &ProcessesFollower{asked: asked, changed: changed}
	f.Follower = Follow(ctx, Course[terminalv1.WatchRequest, terminalv1.WatchResponse]{
		Open:    Opens[terminalv1.WatchRequest, terminalv1.WatchResponse](terminalv1connect.NewProcessServiceClient(c.conn).Watch),
		Request: f.request,
		Take:    f.take,
	}, c.tracking(asked.GetProfile(), opts))
	return f
}

// Processes returns the processes the follower holds, in the order they joined the list.
func (f *ProcessesFollower) Processes() []*terminalv1.Process {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.held.all()
}

// Process returns the process id the follower holds, nil when it holds none.
func (f *ProcessesFollower) Process(id string) *terminalv1.Process {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.held.byID[id]
}

// Listed reports whether the follower holds the whole list, which it does once the first stream sent every process.
func (f *ProcessesFollower) Listed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listed
}

// request starts gathering the list the next stream begins with, and returns the program's request.
func (f *ProcessesFollower) request(Opening) *terminalv1.WatchRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gathering, f.gathered = true, procList{}
	return f.asked
}

// take gathers the list a stream begins with until its listed event, and then hands the program every event it applied.
func (f *ProcessesFollower) take(msg *terminalv1.WatchResponse) bool {
	f.mu.Lock()
	var told []*terminalv1.WatchResponse
	if f.gathering {
		switch event := msg.GetEvent().(type) {
		case *terminalv1.WatchResponse_Listed:
			f.gathering = false
			told = f.settleLocked()
		case *terminalv1.WatchResponse_Removed:
			f.gathered.drop(event.Removed.GetId())
		default:
			if process := procOf(msg); process != nil {
				f.gathered.put(process)
			}
		}
	} else {
		switch event := msg.GetEvent().(type) {
		case *terminalv1.WatchResponse_Removed:
			f.held.drop(event.Removed.GetId())
			told = append(told, msg)
		case *terminalv1.WatchResponse_Listed:
		default:
			if process := procOf(msg); process != nil {
				f.held.put(process)
				told = append(told, msg)
			}
		}
	}
	f.mu.Unlock()
	if f.changed != nil {
		for _, event := range told {
			f.changed(event)
		}
	}
	return len(told) > 0
}

// procOf returns the process an event of the list carries, nil for the listed event.
func procOf(msg *terminalv1.WatchResponse) *terminalv1.Process {
	return cmp.Or(msg.GetStarted(), msg.GetEnded(), msg.GetHidden(), msg.GetMoved(), msg.GetRemoved())
}

// settleLocked holds the list the stream began with in place of the one held, and returns the events that turn the one into the other:
// started, and ended after it for a process that ended, for a process the follower did not hold, moved for one in another session now,
// ended for one that ended, removed for one the list no longer holds, and listed the first time. Called with f.mu held.
func (f *ProcessesFollower) settleLocked() []*terminalv1.WatchResponse {
	var told []*terminalv1.WatchResponse
	for _, now := range f.gathered.all() {
		was, known := f.held.byID[now.GetId()]
		switch {
		case !known:
			told = append(told, &terminalv1.WatchResponse{Event: &terminalv1.WatchResponse_Started{Started: now}})
		case was.GetSessionId() != now.GetSessionId():
			told = append(told, &terminalv1.WatchResponse{Event: &terminalv1.WatchResponse_Moved{Moved: now}})
		}
		if now.GetStatus() != processRunning && (!known || was.GetStatus() == processRunning) {
			told = append(told, &terminalv1.WatchResponse{Event: &terminalv1.WatchResponse_Ended{Ended: now}})
		}
	}
	for _, was := range f.held.all() {
		if _, ok := f.gathered.byID[was.GetId()]; !ok {
			told = append(told, &terminalv1.WatchResponse{Event: &terminalv1.WatchResponse_Removed{Removed: was}})
		}
	}
	f.held, f.gathered = f.gathered, procList{}
	if !f.listed {
		f.listed = true
		told = append(told, &terminalv1.WatchResponse{Event: &terminalv1.WatchResponse_Listed{Listed: true}})
	}
	return told
}
