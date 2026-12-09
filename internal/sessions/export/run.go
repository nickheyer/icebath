package export

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Formats an export writes, by name
const (
	FormatJSONL      = "jsonl"
	FormatMD         = "md"
	FormatQMD        = "qmd"
	FormatHTML       = "html"
	FormatTrace      = "trace"
	FormatTrajectory = "trajectory"
)

// Formats in the order they are offered
var Formats = []string{FormatMD, FormatJSONL, FormatHTML, FormatQMD, FormatTrace, FormatTrajectory}

// manifest is the file in an export folder where every Markdown or QMD export adds a line, and manifestWait is how long an export waits
// for another export that is writing it.
const (
	manifest     = "manifest.jsonl"
	manifestWait = 30 * time.Second
)

// Request describes an export: which sessions from which profile, in what format, where it writes them, and what it does around that.
type Request struct {
	Format string
	// ID picks one session, otherwise Filter picks the sessions it matches, otherwise the export takes every session in the profile
	ID     string
	Filter *sessionsv1.Filter
	// Profile is the profile to export from, and Run sets it on the filter
	Profile string
	// Only the messages you wrote, for jsonl and md
	Prompts bool
	// API keys, tokens and passwords hidden, which a trace does unless Raw is set
	Redact bool
	Raw    bool
	// With md, qmd and trajectory, the sessions one continues written into its file
	Lineage bool
	// With trace and trajectory, the newest session asked for sent to the user's Hugging Face dataset instead of a file, public when asked,
	// with the token given
	Upload, Public bool
	Token          string
	// Known lists the values of the profile's secrets, masked wherever they appear in an upload
	Known []string
	// Tools defines the tools at the head of a trajectory, in the form each session was offered them, and Config has the settings used to
	// build those definitions
	Tools  *tools.Registry
	Config *config.Config
	// Endpoint is the Hugging Face address to upload to, huggingface.co when empty, and Client is the HTTP client that reaches it
	Endpoint string
	Client   *http.Client
	// DeleteAfter deletes a single exported session once its md or qmd file checks out, and Force replaces existing files
	DeleteAfter, Force bool
	// Output is the file or folder to write, - to print the bytes, or empty to write into Folder
	Output string
	// Folder is the profile's exports folder, where an export goes when Output is empty
	Folder string
	// Only says what would be written
	DryRun bool
}

// Out receives what an export reports: its lines, the bytes it prints when Output is -, and the dry run preview.
type Out interface {
	Line(text string, tone sessions.Tone)
	Print(data []byte) error
	Preview(filter *sessionsv1.Filter, matches []*sessionsv1.Session)
}

// Service has the session service calls that an export makes.
type Service interface {
	Export(context.Context, *sessionsv1.ExportRequest) (*sessionsv1.ExportResponse, error)
	Prune(context.Context, *sessionsv1.PruneRequest) (*sessionsv1.PruneResponse, error)
	List(context.Context, *sessionsv1.ListRequest) (*sessionsv1.ListResponse, error)
	Delete(context.Context, *sessionsv1.DeleteRequest) (*sessionsv1.DeleteResponse, error)
}

// Exports returns the exports folder inside a profile folder, where exports go when no output is given.
func Exports(profileDir string) string {
	return filepath.Join(profileDir, "exports")
}

// Run writes the sessions the request asks for in its format and reports what it wrote to out. A failed service call gives an error worded
// in the language that ctx carries.
func Run(ctx context.Context, service Service, r Request, out Out) error {
	if r.Filter != nil {
		r.Filter = proto.Clone(r.Filter).(*sessionsv1.Filter)
		r.Filter.Profile = r.Profile
	}
	e := &run{ctx: ctx, service: service, r: r, out: out}
	switch {
	case r.Prompts && r.Format != FormatJSONL && r.Format != FormatMD:
		return errors.New("Only your messages can be saved as JSONL or Markdown.")
	case r.Upload && r.Format != FormatTrace && r.Format != FormatTrajectory:
		return errors.New("Only a trace or a trajectory goes to Hugging Face.")
	case r.Upload:
		return e.upload()
	case r.Format == FormatTrace:
		return e.trace()
	case r.Format == FormatTrajectory:
		return e.trajectories()
	case r.Format == FormatJSONL || r.Format == FormatHTML:
		return e.flat()
	case r.Format == FormatMD || r.Format == FormatQMD:
		return e.memory()
	}
	return fmt.Errorf("“%s” is not a format of an export. Choose %s.", r.Format, strs.Or(Formats))
}

type run struct {
	ctx     context.Context
	service Service
	r       Request
	out     Out
}

// reason turns a failed service call into an error with one sentence, worded in the language that the export context carries.
func (e *run) reason(err error) error {
	return errors.New(strs.Sentence(rpcerr.Reason(e.ctx, err)))
}

// Names that an export writes around a session id
var (
	// traceFile is the trace file name for each session
	traceFile = sessions.Filename{After: ".trace.jsonl"}
	// uploadFile is the file name for each session in the sessions folder in a Hugging Face dataset
	uploadFile = sessions.Filename{After: ".jsonl"}
)

// inside reports whether name, a file name built from a session id, is one file inside its folder. A stored id can carry a separator or a
// parent step, because an import keeps ids unchanged, and such a name would put the file in another folder
func inside(name string) bool {
	_, ok := sessions.Filename{}.For(name)
	return ok
}

// inFolder returns the path to write: the output file itself, or the default name inside an output folder, which it creates when needed. A
// folder is an output ending in a path separator or an existing folder. A name that would put the file outside that folder is refused
// before anything is made. An output of - is returned unchanged.
func inFolder(output, name string) (string, error) {
	if output == "-" {
		return output, nil
	}
	output = fsx.ExpandHome(output)
	if strings.HasSuffix(output, string(filepath.Separator)) || fsx.IsDir(output) {
		if !inside(name) {
			return "", fmt.Errorf("The file name %s would put the file outside %s, so nothing was written.", name, filepath.Clean(output))
		}
		if err := os.MkdirAll(output, 0o755); err != nil {
			return "", err
		}
		return filepath.Join(output, name), nil
	}
	return output, nil
}

// folder returns the folder the output gives, or the profile's exports folder when Output is empty.
func (e *run) folder() string {
	if e.r.Output == "" {
		return e.r.Folder
	}
	return filepath.Clean(fsx.ExpandHome(e.r.Output))
}

// output returns the output to write, or the profile's exports folder with a trailing separator when Output is empty.
func (e *run) output() string {
	if e.r.Output == "" {
		return e.r.Folder + string(filepath.Separator)
	}
	return e.r.Output
}

// matching returns the ended sessions the filter matches, from a dry run prune.
func (e *run) matching(filter *sessionsv1.Filter) ([]*sessionsv1.Session, error) {
	response, err := e.service.Prune(e.ctx, &sessionsv1.PruneRequest{Filter: filter, DryRun: true})
	if err != nil {
		return nil, e.reason(err)
	}
	return response.GetSessions(), nil
}

// every returns a filter that takes every session in the profile, including archived, pinned and hidden sessions.
func (e *run) every() *sessionsv1.Filter {
	return &sessionsv1.Filter{Profile: e.r.Profile, IncludeArchived: true, IncludePinned: true, IncludeHidden: true}
}

// ids returns a filter for the sessions with the given ids in the profile.
func (e *run) ids(ids ...string) *sessionsv1.Filter {
	return &sessionsv1.Filter{Profile: e.r.Profile, Ids: ids}
}

// collect returns the transcripts to write: the named session, the sessions the filter matches, or every session in the profile. It
// returns true when a dry run only showed a preview.
func (e *run) collect(capped, lineage bool) ([]*sessionsv1.Transcript, bool, error) {
	request := &sessionsv1.ExportRequest{Capped: capped, Lineage: lineage}
	switch {
	case e.r.ID != "" && e.r.DryRun:
		return nil, true, e.preview(e.r.ID)
	case e.r.ID != "":
		request.Filter = e.ids(e.r.ID)
	case e.r.Filter != nil:
		list, err := e.matching(e.r.Filter)
		if err != nil {
			return nil, false, err
		}
		if e.r.DryRun {
			e.out.Preview(e.r.Filter, list)
			return nil, true, nil
		}
		if len(list) == 0 {
			return nil, false, nil
		}
		ids := make([]string, len(list))
		for i, s := range list {
			ids[i] = s.GetId()
		}
		request.Filter = e.ids(ids...)
	case e.r.DryRun:
		listed, err := e.service.List(e.ctx, &sessionsv1.ListRequest{Filter: e.every()})
		if err != nil {
			return nil, false, e.reason(err)
		}
		e.out.Preview(nil, listed.GetSessions())
		return nil, true, nil
	default:
		request.Filter = e.every()
	}
	response, err := e.service.Export(e.ctx, request)
	if err != nil {
		return nil, false, e.reason(err)
	}
	return response.GetTranscripts(), false, nil
}

// preview shows the one session a dry run would write, and fails with not found when there is no such session.
func (e *run) preview(id string) error {
	filter := e.ids(id)
	filter.IncludeArchived, filter.IncludeHidden, filter.IncludeEmpty, filter.IncludeChildren = true, true, true, true
	listed, err := e.service.List(e.ctx, &sessionsv1.ListRequest{Filter: filter})
	if err != nil {
		return e.reason(err)
	}
	if len(listed.GetSessions()) == 0 {
		return e.gone()
	}
	e.out.Preview(nil, listed.GetSessions())
	return nil
}

// write writes the bytes to the path, or prints them when the path is -, and reports whether they went to a file.
func (e *run) write(path string, data []byte) (bool, error) {
	if path == "-" {
		return false, e.out.Print(data)
	}
	return true, fsx.Write(path, data, 0o644)
}

// gone is the not found error for the named session.
func (e *run) gone() error {
	return connect.NewError(connect.CodeNotFound, "There is no session "+e.r.ID+". Your sessions are in /sessions.")
}

// flat writes a JSONL backup, an HTML page or the messages you wrote, all in one file.
func (e *run) flat() error {
	format := e.r.Format
	if format == FormatHTML && e.r.Output == "-" {
		return errors.New("A web page export goes to a file, so it can't be printed.")
	}
	transcripts, previewed, err := e.collect(format == FormatJSONL && !e.r.Prompts, false)
	if err != nil || previewed {
		return err
	}
	if e.r.ID != "" && len(transcripts) == 0 {
		return e.gone()
	}
	if len(transcripts) == 0 {
		e.out.Line("No session matches, so nothing was written.", sessions.ToneSaid)
		return nil
	}
	if e.r.Redact {
		transcripts = Redact(transcripts)
	}
	if e.r.Prompts || format == FormatHTML {
		for _, t := range transcripts {
			t.Messages = Kept(t.GetMessages())
		}
	}
	name := "icebath_sessions." + format
	if len(transcripts) == 1 {
		name = DefaultName(transcripts[0].GetSession().GetId(), format)
	}
	path, err := inFolder(e.output(), name)
	if err != nil {
		return err
	}
	var data []byte
	prompts := 0
	switch {
	case e.r.Prompts && format == FormatJSONL:
		data, prompts, err = PromptsJSONL(transcripts)
	case e.r.Prompts:
		data = PromptsMarkdown(transcripts)
	case format == FormatHTML:
		data, err = HTML(transcripts)
	default:
		data, err = JSONL(transcripts)
	}
	if err != nil {
		return err
	}
	toFile, err := e.write(path, data)
	if err != nil || !toFile {
		return err
	}
	switch {
	case e.r.Prompts && format == FormatJSONL:
		e.out.Line(fmt.Sprintf("Saved %s to %s.", strs.Count(prompts, "message"), path), sessions.ToneGood)
	case e.r.Prompts:
		e.out.Line(fmt.Sprintf("Saved your messages from %s to %s.", strs.Count(len(transcripts), "session"), path), sessions.ToneGood)
	case format == FormatHTML:
		e.out.Line(fmt.Sprintf("Saved %s as a web page to %s.", strs.Count(len(transcripts), "session"), path), sessions.ToneGood)
	default:
		e.out.Line(fmt.Sprintf("Saved %s to %s.", strs.Count(len(transcripts), "session"), path), sessions.ToneGood)
	}
	return nil
}

// newest returns the most recently updated session in the list, or nil when the list is empty.
func newest(list []*sessionsv1.Session) *sessionsv1.Session {
	if len(list) == 0 {
		return nil
	}
	return slices.MaxFunc(list, func(a, b *sessionsv1.Session) int { return a.GetUpdated().AsTime().Compare(b.GetUpdated().AsTime()) })
}

// one returns the single session id to export: the named session, otherwise the newest session the filter matches, otherwise the newest
// session in the profile. It returns an empty id when there is no session.
func (e *run) one() (string, error) {
	switch {
	case e.r.ID != "":
		return e.r.ID, nil
	case e.r.Filter != nil:
		list, err := e.matching(e.r.Filter)
		if err != nil {
			return "", err
		}
		return newest(list).GetId(), nil
	}
	response, err := e.service.List(e.ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{Profile: e.r.Profile, Limit: 1}})
	if err != nil {
		return "", e.reason(err)
	}
	return newest(response.GetSessions()).GetId(), nil
}

// shared returns the mask for what leaves this computer: it hides every secret the profile keeps, wherever it appears, and everything the
// redaction patterns know. It returns nil when the user asked for the raw session.
func (e *run) shared() func(text string) string {
	if e.r.Raw {
		return nil
	}
	return func(text string) string { return redact.Shared(text, e.r.Known...) }
}

// upload sends the trace or trajectory for the requested session to the user's Hugging Face dataset for that format.
func (e *run) upload() error {
	id, err := e.one()
	if err != nil {
		return err
	}
	if id == "" {
		e.out.Line("No session matches, so nothing was uploaded.", sessions.ToneSaid)
		return nil
	}
	name, ok := uploadFile.For(id)
	if !ok {
		return fmt.Errorf("The session id %s would put its file outside the sessions folder in the dataset, so nothing was uploaded.", id)
	}
	response, err := e.service.Export(e.ctx, &sessionsv1.ExportRequest{Filter: e.ids(id), Lineage: e.r.Lineage && e.r.Format == FormatTrajectory})
	if err != nil {
		return fmt.Errorf("The session %s could not be loaded: %w", id, e.reason(err))
	}
	transcripts := response.GetTranscripts()
	if len(transcripts) == 0 {
		return connect.NewError(connect.CodeNotFound, "There is no session "+id+". Your sessions are in /sessions.")
	}
	t := Merge(transcripts)
	if e.r.DryRun {
		e.out.Preview(nil, []*sessionsv1.Session{t.GetSession()})
		return nil
	}
	if len(t.GetMessages()) == 0 {
		e.out.Line("The session "+id+" has no messages to upload yet.", sessions.ToneSaid)
		return nil
	}
	dataset, summary := TraceDataset, "add session trace "+id
	var data []byte
	if e.r.Format == FormatTrajectory {
		dataset, summary = TrajectoryDataset, "add session trajectory "+id
		data, err = e.trajectoryLine(t, e.shared())
	} else {
		data, err = Trace(t, e.shared())
	}
	if err != nil {
		return errors.New("Nothing was uploaded, because hiding the secrets failed, so the session may still hold API keys or other private " +
			"data. Check the session yourself, and only then send it with its secrets kept.")
	}
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Minute)
	defer cancel()
	said, tone, err := Upload(ctx, Sending{Dataset: dataset, Path: "sessions/" + name, Summary: summary, Data: data, Public: e.r.Public,
		Token: e.r.Token, Endpoint: e.r.Endpoint, Client: e.r.Client, Folder: e.r.Folder})
	if err != nil {
		return err
	}
	e.out.Line(said, tone)
	return nil
}

// Merge joins the transcripts of a compression chain, given oldest first, into one transcript: the newest session with its stored row,
// system prompt and tools, and every message in the chain in order. An empty chain gives an empty transcript.
func Merge(segments []*sessionsv1.Transcript) *sessionsv1.Transcript {
	if len(segments) == 0 {
		return &sessionsv1.Transcript{}
	}
	head := segments[len(segments)-1]
	if len(segments) == 1 {
		return head
	}
	merged := &sessionsv1.Transcript{Session: head.GetSession(), SystemPrompt: head.GetSystemPrompt(), Tools: head.GetTools(), Row: head.GetRow()}
	for _, segment := range segments {
		merged.Messages = append(merged.Messages, segment.GetMessages()...)
	}
	return merged
}

// trajectoryLine returns one trajectory file line for the transcript, stamped with the current time. A non-nil mask masks its texts.
func (e *run) trajectoryLine(t *sessionsv1.Transcript, mask func(text string) string) ([]byte, error) {
	turns, err := Trajectory(t, Tools(e.r.Tools, e.r.Config, t))
	if err != nil {
		return nil, err
	}
	var entry any = Entry(turns, t.GetSession().GetModel(), Completed(t), time.Now())
	if mask != nil {
		entry = Mask(entry, mask)
	}
	line, err := jsonx.Encode(entry)
	if err != nil {
		return nil, err
	}
	return append(line, '\n'), nil
}

// trajectories writes trajectories into one file, one line per session: the named session, the newest session in the profile when nothing
// is named, or every session the filter matches, each with the sessions it continues when Lineage is set.
func (e *run) trajectories() error {
	var mask func(text string) string
	if !e.r.Raw {
		mask = FileMask
	}
	if e.r.ID == "" && e.r.Filter == nil {
		id, err := e.one()
		if err != nil {
			return err
		}
		if id == "" {
			e.out.Line("You have no session to save yet.", sessions.ToneSaid)
			return nil
		}
		e.r.ID = id
	}
	var heads []string
	switch {
	case e.r.ID != "" && e.r.DryRun:
		return e.preview(e.r.ID)
	case e.r.ID != "":
		heads = []string{e.r.ID}
	default:
		list, err := e.matching(e.r.Filter)
		if err != nil {
			return err
		}
		if e.r.DryRun {
			e.out.Preview(e.r.Filter, list)
			return nil
		}
		for _, s := range list {
			heads = append(heads, s.GetId())
		}
	}
	var b bytes.Buffer
	written := 0
	for _, head := range heads {
		if e.ctx.Err() != nil {
			return e.ctx.Err()
		}
		response, err := e.service.Export(e.ctx, &sessionsv1.ExportRequest{Filter: e.ids(head), Lineage: e.r.Lineage})
		if err != nil {
			return e.reason(err)
		}
		if len(response.GetTranscripts()) == 0 {
			if e.r.ID != "" {
				return e.gone()
			}
			continue
		}
		t := Merge(response.GetTranscripts())
		if len(trajectoryMessages(t)) == 0 {
			if e.r.ID != "" {
				return fmt.Errorf("The session %s has no messages to save yet.", e.r.ID)
			}
			continue
		}
		line, err := e.trajectoryLine(t, mask)
		if err != nil {
			return err
		}
		b.Write(line)
		written++
	}
	if written == 0 {
		e.out.Line("No session matches, so nothing was written.", sessions.ToneSaid)
		return nil
	}
	name := "icebath_sessions." + FormatTrajectory + ".jsonl"
	if e.r.ID != "" {
		name = DefaultName(e.r.ID, FormatTrajectory+".jsonl")
	}
	path, err := inFolder(e.output(), name)
	if err != nil {
		return err
	}
	toFile, err := e.write(path, b.Bytes())
	if err != nil || !toFile {
		return err
	}
	if e.r.ID != "" {
		e.out.Line("Saved the session's trajectory to "+path+".", sessions.ToneGood)
		return nil
	}
	e.out.Line(fmt.Sprintf("Saved trajectories for %s to %s.", strs.Count(written, "session"), path), sessions.ToneGood)
	return nil
}

// trace writes JSONL agent traces, the format that the Hugging Face Agent Trace Viewer reads, for the named session, for the newest session
// in the profile when nothing is named, or for every session the filter matches, one file per session.
func (e *run) trace() error {
	var mask func(text string) string
	if !e.r.Raw {
		mask = FileMask
	}
	if e.r.ID == "" && e.r.Filter == nil {
		id, err := e.one()
		if err != nil {
			return err
		}
		if id == "" {
			e.out.Line("You have no session to save yet.", sessions.ToneSaid)
			return nil
		}
		e.r.ID = id
	}
	transcripts, previewed, err := e.collect(false, false)
	if err != nil || previewed {
		return err
	}
	if e.r.ID != "" {
		if len(transcripts) == 0 {
			return e.gone()
		}
		if len(transcripts[0].GetMessages()) == 0 {
			return fmt.Errorf("The session %s has no messages to save yet.", e.r.ID)
		}
		trace, err := Trace(transcripts[0], mask)
		if err != nil {
			return err
		}
		name, _ := traceFile.For(e.r.ID)
		path, err := inFolder(e.output(), name)
		if err != nil {
			return err
		}
		toFile, err := e.write(path, trace)
		if err == nil && toFile {
			e.out.Line("Saved the trace of the session to "+path+".", sessions.ToneGood)
		}
		return err
	}
	if len(transcripts) == 0 {
		e.out.Line("No session matches, so nothing was written.", sessions.ToneSaid)
		return nil
	}
	if e.r.Output == "-" {
		return errors.New("Traces of several sessions are written a file each, so only the trace of one session can be printed.")
	}
	dir := e.folder()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	written, skipped := 0, 0
	for _, t := range transcripts {
		id := t.GetSession().GetId()
		name, ok := traceFile.For(id)
		if !ok {
			e.out.Line("Skipped the session "+id+", because its id would put its trace file outside the folder.", sessions.ToneSaid)
			skipped++
			continue
		}
		trace, err := Trace(t, mask)
		if err != nil {
			return err
		}
		if len(trace) == 0 {
			continue
		}
		if err := fsx.Write(filepath.Join(dir, name), trace, 0o644); err != nil {
			return err
		}
		written++
	}
	switch {
	case written == 0 && skipped > 0:
		e.out.Line("No trace was written.", sessions.ToneSaid)
		return nil
	case written == 0:
		e.out.Line("No session that matches has messages to save yet, so nothing was written.", sessions.ToneSaid)
		return nil
	}
	e.out.Line(fmt.Sprintf("Saved the traces of %s to %s.", strs.Count(written, "session"), dir), sessions.ToneGood)
	return nil
}

// note adds the line to the manifest file in the folder while holding its lock, so no other export writes the manifest at the same time.
func (e *run) note(dir string, line []byte) error {
	path := filepath.Join(dir, manifest)
	release, err := fsx.Lock(e.ctx, path+".lock", manifestWait)
	if err != nil {
		return fmt.Errorf("The manifest in %s could not be written because another export had it locked: %w", dir, err)
	}
	defer release()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(line)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// memory writes Markdown or QMD transcripts that carry their own digest, one file per session with a manifest line in its folder, and with
// DeleteAfter it deletes the session once its file checks out. A single named session goes to the file the output gives, or into the
// folder it gives. Several sessions go into the folder.
func (e *run) memory() error {
	if e.r.Output == "-" {
		return errors.New("Markdown and QMD exports write files, so only JSONL can be printed.")
	}
	if e.r.DeleteAfter && e.r.ID == "" {
		return errors.New("Deleting after export works on one session at a time. Give a session.")
	}
	dir := e.folder()
	var heads []string
	switch {
	case e.r.ID != "" && e.r.DryRun:
		return e.preview(e.r.ID)
	case e.r.ID != "":
		heads = []string{e.r.ID}
	default:
		filter := e.r.Filter
		if filter == nil {
			filter = &sessionsv1.Filter{Profile: e.r.Profile, IncludeArchived: true, IncludePinned: true}
		}
		list, err := e.matching(filter)
		if err != nil {
			return err
		}
		if e.r.DryRun {
			e.out.Preview(e.r.Filter, list)
			return nil
		}
		for _, s := range list {
			heads = append(heads, s.GetId())
		}
	}
	if e.r.ID == "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	type written struct {
		path, id string
		count    int
	}
	var files []written
	messages := 0
	for _, head := range heads {
		if e.ctx.Err() != nil {
			return e.ctx.Err()
		}
		response, err := e.service.Export(e.ctx, &sessionsv1.ExportRequest{Filter: e.ids(head), Lineage: e.r.Lineage})
		if err != nil {
			return e.reason(err)
		}
		segments := response.GetTranscripts()
		if len(segments) == 0 {
			if e.r.ID != "" {
				return fmt.Errorf("The session %s was gone before it could be saved, so nothing was deleted.", head)
			}
			continue
		}
		for _, t := range segments {
			t.Messages = Kept(t.GetMessages())
		}
		if e.r.Redact {
			segments = Redact(segments)
		}
		last := segments[len(segments)-1].GetSession()
		name := FileName(last, e.r.Format)
		path := filepath.Join(dir, name)
		if e.r.ID != "" {
			if path, err = inFolder(e.output(), name); err != nil {
				return err
			}
		} else if !inside(name) {
			e.out.Line("Skipped the session "+last.GetId()+", because its id would put its file outside the folder.", sessions.ToneSaid)
			continue
		}
		if fsx.Exists(path) && !e.r.Force {
			if e.r.ID != "" {
				return fmt.Errorf("%s already exists, so it was not overwritten.", path)
			}
			e.out.Line("Skipped "+path+", which is there already.", sessions.ToneSaid)
			continue
		}
		now := time.Now()
		data, count := Memory(segments, e.r.Format, now)
		if err := fsx.Write(path, data, 0o644); err != nil {
			return err
		}
		var chain []string
		if len(segments) > 1 {
			for _, t := range segments {
				chain = append(chain, t.GetSession().GetId())
			}
		}
		line, err := ManifestLine(last, chain, e.r.Format, path, count, data, now)
		if err != nil {
			return err
		}
		if err := e.note(filepath.Dir(path), line); err != nil {
			return err
		}
		files = append(files, written{path: path, id: last.GetId(), count: count})
		messages += count
		if e.r.ID == "" && len(heads) > 1 {
			e.out.Line("Saved "+filepath.Base(path)+".", sessions.ToneSaid)
		}
	}
	if e.r.ID == "" {
		e.out.Line(fmt.Sprintf("Saved %s to %s.", strs.Count(len(files), "session"), dir), sessions.ToneGood)
		return nil
	}
	destination := dir
	if len(files) == 1 {
		destination = files[0].path
	}
	e.out.Line(fmt.Sprintf("Saved %s with %s to %s.", strs.Count(len(files), "session"), strs.Count(messages, "message"), destination), sessions.ToneGood)
	if !e.r.DeleteAfter {
		return nil
	}
	for _, file := range files {
		data, err := os.ReadFile(file.path)
		if err != nil {
			return fmt.Errorf("The session %s was not deleted, because its file %s is missing.", e.r.ID, file.path)
		}
		if err := Verify(data, file.id, file.count); err != nil {
			return fmt.Errorf("The session %s was not deleted, because its file did not check out: %s", e.r.ID, strs.Sentence(err.Error()))
		}
	}
	deleted, err := e.service.Delete(e.ctx, &sessionsv1.DeleteRequest{Id: e.r.ID, Profile: e.r.Profile})
	if err != nil {
		return fmt.Errorf("The session %s was saved but not deleted. %w", e.r.ID, e.reason(err))
	}
	line := "Deleted the saved session " + e.r.ID
	if others := len(deleted.GetIds()) - 1; others > 0 {
		line += " and " + strs.Count(others, "related session")
	}
	e.out.Line(line+".", sessions.ToneGood)
	return nil
}
