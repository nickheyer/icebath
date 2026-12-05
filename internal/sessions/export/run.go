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
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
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

// File every Markdown or QMD export adds a line to in its folder, and how long one waits for another writing it
const (
	manifest     = "manifest.jsonl"
	manifestWait = 30 * time.Second
)

// What an export writes: which sessions of which profile, in what format, where, and what it does around that
type Request struct {
	Format string
	// One session by id, otherwise the sessions the filter matches, otherwise every session of the profile
	ID     string
	Filter *sessionsv1.Filter
	// Profile whose sessions are written, which every filter takes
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
	// Values of the profile's secrets, masked wherever they stand in what is uploaded
	Known []string
	// Tools whose definitions head a trajectory, as each session was offered them, and the settings they are defined under
	Tools  *tools.Registry
	Config *config.Config
	// Address of the Hugging Face it goes to, huggingface.co for none, and the client that reaches it
	Endpoint string
	Client   *http.Client
	// With md and qmd of one session, the session deleted once its file checks out, and a file there replaced
	DeleteAfter, Force bool
	// File or folder to write, the bytes printed for -, Folder for none
	Output string
	// Folder of the exports of the profile, where an export goes when it names no output
	Folder string
	// Only says what would be written
	DryRun bool
}

// Where an export reports: its lines, the bytes it prints for an output of -, and the sessions a dry run would write
type Out interface {
	Line(text string, tone sessions.Tone)
	Print(data []byte) error
	Preview(filter *sessionsv1.Filter, matches []*sessionsv1.Session)
}

// Calls of the session service an export makes
type Service interface {
	Export(context.Context, *sessionsv1.ExportRequest) (*sessionsv1.ExportResponse, error)
	Prune(context.Context, *sessionsv1.PruneRequest) (*sessionsv1.PruneResponse, error)
	List(context.Context, *sessionsv1.ListRequest) (*sessionsv1.ListResponse, error)
	Delete(context.Context, *sessionsv1.DeleteRequest) (*sessionsv1.DeleteResponse, error)
}

// Folder the exports of a profile go to when none is named, inside the folder of the profile
func Exports(profileDir string) string {
	return filepath.Join(profileDir, "exports")
}

// Writes the sessions the request names in its format, saying what it wrote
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

// Reason of a failed call, as a sentence
func reason(err error) error {
	return errors.New(strs.Sentence(tui.Reason(err)))
}

// Path of an output: the file named, or the default name inside a folder named, the folder made as needed
func inFolder(output, name string) (string, error) {
	if output == "-" {
		return output, nil
	}
	output = fsx.ExpandHome(output)
	if strings.HasSuffix(output, string(filepath.Separator)) || fsx.IsDir(output) {
		if err := os.MkdirAll(output, 0o755); err != nil {
			return "", err
		}
		return filepath.Join(output, name), nil
	}
	return output, nil
}

// Folder an output names, the exports folder of the profile for none
func (e *run) folder() string {
	if e.r.Output == "" {
		return e.r.Folder
	}
	return filepath.Clean(fsx.ExpandHome(e.r.Output))
}

// Output to write, the exports folder of the profile when none is named
func (e *run) output() string {
	if e.r.Output == "" {
		return e.r.Folder + string(filepath.Separator)
	}
	return e.r.Output
}

// Sessions of a filter, ended ones only, as an export finds them
func (e *run) matching(filter *sessionsv1.Filter) ([]*sessionsv1.Session, error) {
	response, err := e.service.Prune(e.ctx, &sessionsv1.PruneRequest{Filter: filter, DryRun: true})
	if err != nil {
		return nil, reason(err)
	}
	return response.GetSessions(), nil
}

// Every session of the profile as an export takes it
func (e *run) every() *sessionsv1.Filter {
	return &sessionsv1.Filter{Profile: e.r.Profile, IncludeArchived: true, IncludePinned: true, IncludeHidden: true}
}

// The sessions of the profile of the ids
func (e *run) ids(ids ...string) *sessionsv1.Filter {
	return &sessionsv1.Filter{Profile: e.r.Profile, Ids: ids}
}

// Transcripts to write: the session named, the sessions a filter matches, or every session of the profile. true when a dry run only
// previewed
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
			return nil, false, reason(err)
		}
		e.out.Preview(nil, listed.GetSessions())
		return nil, true, nil
	default:
		request.Filter = e.every()
	}
	response, err := e.service.Export(e.ctx, request)
	if err != nil {
		return nil, false, reason(err)
	}
	return response.GetTranscripts(), false, nil
}

// Shows the session a dry run of one would write
func (e *run) preview(id string) error {
	filter := e.ids(id)
	filter.IncludeArchived, filter.IncludeHidden, filter.IncludeEmpty, filter.IncludeChildren = true, true, true, true
	listed, err := e.service.List(e.ctx, &sessionsv1.ListRequest{Filter: filter})
	if err != nil {
		return reason(err)
	}
	if len(listed.GetSessions()) == 0 {
		return e.gone()
	}
	e.out.Preview(nil, listed.GetSessions())
	return nil
}

// Writes the bytes where the output says, printing them for -, and whether they went to a file
func (e *run) write(path string, data []byte) (bool, error) {
	if path == "-" {
		return false, e.out.Print(data)
	}
	return true, fsx.Write(path, data, 0o644)
}

// The session named was not found
func (e *run) gone() error {
	return connect.NewError(connect.CodeNotFound, "There is no session "+e.r.ID+". Your sessions are in /sessions.")
}

// JSONL backup, HTML page or the messages you wrote, in one file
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

// Newest of the sessions, nil for none
func newest(list []*sessionsv1.Session) *sessionsv1.Session {
	if len(list) == 0 {
		return nil
	}
	return slices.MaxFunc(list, func(a, b *sessionsv1.Session) int { return a.GetUpdated().AsTime().Compare(b.GetUpdated().AsTime()) })
}

// The session a trace of one is of: the one named, otherwise the newest the filter matches, otherwise the newest of the profile. Empty when
// there is none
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
		return "", reason(err)
	}
	return newest(response.GetSessions()).GetId(), nil
}

// Masks what leaves this computer: every secret the profile keeps wherever it stands and everything the patterns know, unless the user
// asked for the session raw
func (e *run) shared() func(text string) string {
	if e.r.Raw {
		return nil
	}
	return func(text string) string { return redact.Shared(text, e.r.Known...) }
}

// The trace or the trajectory of the session asked for sent to the user's Hugging Face dataset of its kind
func (e *run) upload() error {
	id, err := e.one()
	if err != nil {
		return err
	}
	if id == "" {
		e.out.Line("No session matches, so nothing was uploaded.", sessions.ToneSaid)
		return nil
	}
	response, err := e.service.Export(e.ctx, &sessionsv1.ExportRequest{Filter: e.ids(id), Lineage: e.r.Lineage && e.r.Format == FormatTrajectory})
	if err != nil {
		return fmt.Errorf("The session %s could not be loaded: %w", id, reason(err))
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
	said, tone, err := Upload(ctx, Sending{Dataset: dataset, Path: "sessions/" + id + ".jsonl", Summary: summary, Data: data, Public: e.r.Public,
		Token: e.r.Token, Endpoint: e.r.Endpoint, Client: e.r.Client, Folder: e.r.Folder})
	if err != nil {
		return err
	}
	e.out.Line(said, tone)
	return nil
}

// One transcript of a compression chain, oldest first: the newest session with the messages of every one in order, and the tools it was
// offered last
func Merge(segments []*sessionsv1.Transcript) *sessionsv1.Transcript {
	if len(segments) == 0 {
		return &sessionsv1.Transcript{}
	}
	head := segments[len(segments)-1]
	if len(segments) == 1 {
		return head
	}
	merged := &sessionsv1.Transcript{Session: head.GetSession(), SystemPrompt: head.GetSystemPrompt(), Tools: head.GetTools()}
	for _, segment := range segments {
		merged.Messages = append(merged.Messages, segment.GetMessages()...)
	}
	return merged
}

// One line of a file of trajectories of the session, stamped now, its texts masked by mask, kept for nil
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

// Trajectories written in one file, a line each: of the session named, of the newest of the profile when nothing is named, or of every
// session a filter matches, each with the sessions it continues when Lineage is set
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
			return reason(err)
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

// Claude Code JSONL traces written here: of the session named, of the newest of the profile when nothing is named, or of every session a
// filter matches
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
		path, err := inFolder(e.output(), e.r.ID+".trace.jsonl")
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
	written := 0
	for _, t := range transcripts {
		trace, err := Trace(t, mask)
		if err != nil {
			return err
		}
		if len(trace) == 0 {
			continue
		}
		if err := fsx.Write(filepath.Join(dir, t.GetSession().GetId()+".trace.jsonl"), trace, 0o644); err != nil {
			return err
		}
		written++
	}
	if written == 0 {
		e.out.Line("No session that matches has messages to save yet, so nothing was written.", sessions.ToneSaid)
		return nil
	}
	e.out.Line(fmt.Sprintf("Saved the traces of %s to %s.", strs.Count(written, "session"), dir), sessions.ToneGood)
	return nil
}

// Adds the line to the manifest of the folder, holding its lock so no other export writes it at once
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

// Markdown or QMD transcripts that carry their own digest, one file each with a manifest in its folder, and with DeleteAfter the session
// removed once its file checks out. The one session named goes to the file the output names, or into the folder it names. Several go into
// the folder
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
			return reason(err)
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
		path := filepath.Join(dir, FileName(last, e.r.Format))
		if e.r.ID != "" {
			if path, err = inFolder(e.output(), FileName(last, e.r.Format)); err != nil {
				return err
			}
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
		return fmt.Errorf("The session %s was saved but not deleted. %s", e.r.ID, strs.Sentence(tui.Reason(err)))
	}
	line := "Deleted the saved session " + e.r.ID
	if others := len(deleted.GetIds()) - 1; others > 0 {
		line += " and " + strs.Count(others, "related session")
	}
	e.out.Line(line+".", sessions.ToneGood)
	return nil
}
