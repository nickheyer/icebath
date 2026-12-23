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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/rpcerr"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Export format identifiers.
const (
	FormatJSONL      = "jsonl"
	FormatMD         = "md"
	FormatQMD        = "qmd"
	FormatHTML       = "html"
	FormatTrace      = "trace"
	FormatTrajectory = "trajectory"
)

// Formats lists supported export formats in display order.
var Formats = []string{FormatMD, FormatJSONL, FormatHTML, FormatQMD, FormatTrace, FormatTrajectory}

// manifest is the index file updated on Markdown/QMD exports; manifestWait bounds lock contention.
const (
	manifest     = "manifest.jsonl"
	manifestWait = 30 * time.Second
)

// Request configures a session export or upload operation.
type Request struct {
	Format string
	// ID exports one session; otherwise Filter selects matching sessions, or all sessions if nil.
	ID     string
	Filter *sessionsv1.Filter
	// Profile specifies the source profile and is applied to Filter by Run.
	Profile string
	// Prompts exports only user prompt messages (supported for jsonl and md).
	Prompts bool
	// Redact masks API keys, tokens, and passwords (enabled by default for traces unless Raw is set).
	Redact bool
	Raw    bool
	// Lineage includes ancestor compaction segments for md, qmd, and trajectory exports.
	Lineage bool
	// Upload pushes the latest matching trace or trajectory to Hugging Face instead of writing locally.
	Upload, Public bool
	Token          string
	// Known lists profile secret values to redact from uploads.
	Known []string
	// Tools and Config provide tool definitions for trajectory headers.
	Tools  *tools.Registry
	Config *config.Config
	// Endpoint overrides the Hugging Face base URL; Client performs the HTTP requests.
	Endpoint string
	Client   *http.Client
	// DeleteAfter removes the exported session after verifying its md/qmd file; Force overwrites existing files.
	DeleteAfter, Force bool
	// Output is a destination path, "-" to hand every file the export makes to Out.Print instead of writing it, or "" to write under
	// Folder.
	Output string
	// Folder is the default profile exports directory when Output is empty.
	Folder string
	// DryRun reports matching sessions without writing files or uploading.
	DryRun bool
}

// Out receives export status lines, the files an export with output "-" returns to the client, and dry-run previews.
type Out interface {
	Line(text string, tone sessions.Tone)
	// Print takes the whole content of the file named name.
	Print(name string, data []byte) error
	Preview(filter *sessionsv1.Filter, matches []*sessionsv1.Session)
}

// Service defines the session store RPCs used by export.Run.
type Service interface {
	Export(context.Context, *sessionsv1.ExportRequest) (*sessionsv1.ExportResponse, error)
	Prune(context.Context, *sessionsv1.PruneRequest) (*sessionsv1.PruneResponse, error)
	List(context.Context, *sessionsv1.ListRequest) (*sessionsv1.ListResponse, error)
	Delete(context.Context, *sessionsv1.DeleteRequest) (*sessionsv1.DeleteResponse, error)
}

// Exports returns the default exports directory under profileDir.
func Exports(profileDir string) string {
	return filepath.Join(profileDir, "exports")
}

// Run executes the export request and streams progress/results to out.
func Run(ctx context.Context, service Service, r Request, out Out) error {
	if r.Filter != nil {
		r.Filter = proto.Clone(r.Filter).(*sessionsv1.Filter)
		r.Filter.Profile = r.Profile
	}
	e := &run{ctx: ctx, service: service, r: r, out: out}
	switch {
	case r.Prompts && r.Format != FormatJSONL && r.Format != FormatMD:
		return errors.New("Prompt-only export supports only JSONL and Markdown.")
	case r.Upload && r.Format != FormatTrace && r.Format != FormatTrajectory:
		return errors.New("Only trace and trajectory exports can be uploaded to Hugging Face.")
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
	return fmt.Errorf("Unknown export format %q. Choose %s.", r.Format, strs.Or(Formats))
}

type run struct {
	ctx     context.Context
	service Service
	r       Request
	out     Out
}

// reason formats a service error as a localized sentence.
func (e *run) reason(err error) error {
	return errors.New(strs.Sentence(rpcerr.Reason(e.ctx, err)))
}

var (
	// traceFile formats per-session trace filenames.
	traceFile = sessions.Filename{After: ".trace.jsonl"}
	// uploadFile formats dataset session filenames for Hugging Face uploads.
	uploadFile = sessions.Filename{After: ".jsonl"}
)

// inside reports whether name stays within a single directory without path traversal.
func inside(name string) bool {
	_, ok := sessions.Filename{}.For(name)
	return ok
}

// inFolder resolves the destination path from output and default name, creating output directories if needed.
func inFolder(output, name string) (string, error) {
	if output == "-" {
		return output, nil
	}
	output = fsx.ExpandHome(output)
	if strings.HasSuffix(output, string(filepath.Separator)) || fsx.IsDir(output) {
		if !inside(name) {
			return "", fmt.Errorf("File name %s would place the file outside %s, so nothing was written.", name, filepath.Clean(output))
		}
		if err := os.MkdirAll(output, 0o755); err != nil {
			return "", err
		}
		return filepath.Join(output, name), nil
	}
	return output, nil
}

// folder returns the resolved output directory, defaulting to r.Folder.
func (e *run) folder() string {
	if e.r.Output == "" {
		return e.r.Folder
	}
	return filepath.Clean(fsx.ExpandHome(e.r.Output))
}

// output returns r.Output, or r.Folder with a trailing separator when empty.
func (e *run) output() string {
	if e.r.Output == "" {
		return e.r.Folder + string(filepath.Separator)
	}
	return e.r.Output
}

// matching returns ended sessions matching filter via a dry-run prune, which matches every ended session when filter sets no condition.
func (e *run) matching(filter *sessionsv1.Filter) ([]*sessionsv1.Session, error) {
	response, err := e.service.Prune(e.ctx, &sessionsv1.PruneRequest{Filter: filter, DryRun: true, Every: true})
	if err != nil {
		return nil, e.reason(err)
	}
	return response.GetSessions(), nil
}

// every returns a filter matching all sessions in the profile, including archived, pinned, and hidden ones.
func (e *run) every() *sessionsv1.Filter {
	return &sessionsv1.Filter{Profile: e.r.Profile, IncludeArchived: true, IncludePinned: true, IncludeHidden: true}
}

// ids returns a filter for specific session IDs within the profile.
func (e *run) ids(ids ...string) *sessionsv1.Filter {
	return &sessionsv1.Filter{Profile: e.r.Profile, Ids: ids}
}

// collect loads matching transcripts or runs a dry-run preview (returning true when previewed).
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

// preview emits a dry-run preview for id, returning NotFound if it does not exist.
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

// write writes data to path, or with path "-" returns it to the client as the file named name, and reports whether a file was written.
func (e *run) write(path, name string, data []byte) (bool, error) {
	if path == "-" {
		return false, e.out.Print(name, data)
	}
	return true, fsx.Write(path, data, 0o644)
}

// toClient reports whether the export returns its files to the client instead of writing them.
func (e *run) toClient() bool {
	return e.r.Output == "-"
}

func (e *run) gone() error {
	return connect.NewError(connect.CodeNotFound, "Session "+e.r.ID+" not found. View sessions in /sessions.")
}

// flat writes a single-file export (JSONL backup, HTML page, or user prompts).
func (e *run) flat() error {
	format := e.r.Format
	transcripts, previewed, err := e.collect(format == FormatJSONL && !e.r.Prompts, false)
	if err != nil || previewed {
		return err
	}
	if e.r.ID != "" && len(transcripts) == 0 {
		return e.gone()
	}
	if len(transcripts) == 0 {
		e.out.Line("No matching sessions found, so nothing was written.", sessions.ToneSaid)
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
	toFile, err := e.write(path, name, data)
	if err != nil || !toFile {
		return err
	}
	switch {
	case e.r.Prompts && format == FormatJSONL:
		e.out.Line(fmt.Sprintf("Saved %s to %s.", strs.Count(prompts, "message"), path), sessions.ToneGood)
	case e.r.Prompts:
		e.out.Line(fmt.Sprintf("Saved user prompts from %s to %s.", strs.Count(len(transcripts), "session"), path), sessions.ToneGood)
	case format == FormatHTML:
		e.out.Line(fmt.Sprintf("Saved HTML export for %s to %s.", strs.Count(len(transcripts), "session"), path), sessions.ToneGood)
	default:
		e.out.Line(fmt.Sprintf("Saved %s to %s.", strs.Count(len(transcripts), "session"), path), sessions.ToneGood)
	}
	return nil
}

// newest returns the most recently updated session in list, or nil if empty.
func newest(list []*sessionsv1.Session) *sessionsv1.Session {
	if len(list) == 0 {
		return nil
	}
	return slices.MaxFunc(list, func(a, b *sessionsv1.Session) int { return a.GetUpdated().AsTime().Compare(b.GetUpdated().AsTime()) })
}

// one resolves the target session ID from r.ID, r.Filter, or the most recent session in the profile.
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

// shared returns the redaction function for uploads, or nil when Raw is enabled.
func (e *run) shared() func(text string) string {
	if e.r.Raw {
		return nil
	}
	return func(text string) string { return redact.Shared(text, e.r.Known...) }
}

// upload pushes a trace or trajectory for the selected session to Hugging Face.
func (e *run) upload() error {
	id, err := e.one()
	if err != nil {
		return err
	}
	if id == "" {
		e.out.Line("No matching sessions found, so nothing was uploaded.", sessions.ToneSaid)
		return nil
	}
	name, ok := uploadFile.For(id)
	if !ok {
		return fmt.Errorf("Session ID %s would place the file outside the dataset's sessions directory, so nothing was uploaded.", id)
	}
	response, err := e.service.Export(e.ctx, &sessionsv1.ExportRequest{Filter: e.ids(id), Lineage: e.r.Lineage && e.r.Format == FormatTrajectory})
	if err != nil {
		return fmt.Errorf("Failed to load session %s: %w", id, e.reason(err))
	}
	transcripts := response.GetTranscripts()
	if len(transcripts) == 0 {
		return connect.NewError(connect.CodeNotFound, "Session "+id+" not found. View sessions in /sessions.")
	}
	t := Merge(transcripts)
	if e.r.DryRun {
		e.out.Preview(nil, []*sessionsv1.Session{t.GetSession()})
		return nil
	}
	if len(t.GetMessages()) == 0 {
		e.out.Line("Session "+id+" has no messages to upload.", sessions.ToneSaid)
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
		return errors.New("Upload aborted because secret redaction failed, and the session may still contain sensitive data. " +
			"Inspect it yourself before uploading it raw.")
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

// Merge combines compaction-chain segments (oldest first) into a single transcript.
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

// trajectoryLine encodes a single trajectory JSONL line, applying mask if non-nil.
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

// trajectories writes a JSONL file containing one trajectory line per selected session.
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
			e.out.Line("No sessions available to export.", sessions.ToneSaid)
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
				return fmt.Errorf("Session %s has no messages to export.", e.r.ID)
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
		e.out.Line("No matching sessions found, so nothing was written.", sessions.ToneSaid)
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
	toFile, err := e.write(path, name, b.Bytes())
	if err != nil || !toFile {
		return err
	}
	if e.r.ID != "" {
		e.out.Line("Saved session trajectory to "+path+".", sessions.ToneGood)
		return nil
	}
	e.out.Line(fmt.Sprintf("Saved trajectories for %s to %s.", strs.Count(written, "session"), path), sessions.ToneGood)
	return nil
}

// trace writes JSONL agent trace files for the selected session(s).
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
			e.out.Line("No sessions available to export.", sessions.ToneSaid)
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
			return fmt.Errorf("Session %s has no messages to export.", e.r.ID)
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
		toFile, err := e.write(path, name, trace)
		if err == nil && toFile {
			e.out.Line("Saved session trace to "+path+".", sessions.ToneGood)
		}
		return err
	}
	if len(transcripts) == 0 {
		e.out.Line("No matching sessions found, so nothing was written.", sessions.ToneSaid)
		return nil
	}
	dir := e.folder()
	if !e.toClient() {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	written, skipped := 0, 0
	for _, t := range transcripts {
		id := t.GetSession().GetId()
		name, ok := traceFile.For(id)
		if !ok {
			e.out.Line("Skipped session "+id+" because its ID would place the trace file outside the directory.", sessions.ToneSaid)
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
		path := "-"
		if !e.toClient() {
			path = filepath.Join(dir, name)
		}
		if _, err := e.write(path, name, trace); err != nil {
			return err
		}
		written++
	}
	switch {
	case written == 0 && skipped > 0:
		e.out.Line("No traces were written.", sessions.ToneSaid)
		return nil
	case written == 0:
		e.out.Line("No matching sessions have messages to export, so nothing was written.", sessions.ToneSaid)
		return nil
	case e.toClient():
		e.out.Line(fmt.Sprintf("Returned traces for %s to the client.", strs.Count(written, "session")), sessions.ToneGood)
		return nil
	}
	e.out.Line(fmt.Sprintf("Saved traces for %s to %s.", strs.Count(written, "session"), dir), sessions.ToneGood)
	return nil
}

// note appends a manifest entry to dir under a file lock.
func (e *run) note(dir string, line []byte) error {
	path := filepath.Join(dir, manifest)
	release, err := fsx.Lock(e.ctx, path+".lock", manifestWait)
	if err != nil {
		return fmt.Errorf("Failed to lock manifest in %s: %w", dir, err)
	}
	defer release()
	// An entry a process died partway through writing is closed off first, so this entry is read on its own.
	f, err := fsx.OpenRecords(path, 0o644, '\n')
	if err != nil {
		return err
	}
	_, err = f.Write(line)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// memory writes verified Markdown or QMD transcripts with manifest entries, or returns them to the client with output "-", and deletes
// the source session if DeleteAfter is set once its file checks out.
func (e *run) memory() error {
	if e.r.DeleteAfter && e.r.ID == "" {
		return errors.New("Deleting after export only supports one session at a time. Specify a session.")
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
	if e.r.ID == "" && !e.toClient() {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	type written struct {
		path, id string
		count    int
		// data is the file content when it went to the client and no file holds it.
		data []byte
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
				return fmt.Errorf("Session %s was deleted before it could be saved, so nothing was deleted.", head)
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
		if e.toClient() {
			if !inside(name) {
				e.out.Line("Skipped session "+last.GetId()+" because its ID would place the file outside the directory.", sessions.ToneSaid)
				continue
			}
			data, count := Memory(segments, e.r.Format, time.Now())
			if err := e.out.Print(name, data); err != nil {
				return err
			}
			files = append(files, written{path: name, id: last.GetId(), count: count, data: data})
			messages += count
			continue
		}
		path := filepath.Join(dir, name)
		if e.r.ID != "" {
			if path, err = inFolder(e.output(), name); err != nil {
				return err
			}
		} else if !inside(name) {
			e.out.Line("Skipped session "+last.GetId()+" because its ID would place the file outside the directory.", sessions.ToneSaid)
			continue
		}
		if fsx.Exists(path) && !e.r.Force {
			if e.r.ID != "" {
				return fmt.Errorf("%s already exists, so it was not overwritten. Export again with force to replace it.", path)
			}
			e.out.Line("Skipped "+path+" (already exists).", sessions.ToneSaid)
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
	switch {
	case e.toClient():
		e.out.Line(fmt.Sprintf("Returned %s with %s to the client.", strs.Count(len(files), "session"), strs.Count(messages, "message")),
			sessions.ToneGood)
	case e.r.ID == "":
		e.out.Line(fmt.Sprintf("Saved %s to %s.", strs.Count(len(files), "session"), dir), sessions.ToneGood)
		return nil
	default:
		destination := dir
		if len(files) == 1 {
			destination = files[0].path
		}
		e.out.Line(fmt.Sprintf("Saved %s with %s to %s.", strs.Count(len(files), "session"), strs.Count(messages, "message"), destination),
			sessions.ToneGood)
	}
	if !e.r.DeleteAfter {
		return nil
	}
	for _, file := range files {
		data := file.data
		if data == nil {
			read, err := os.ReadFile(file.path)
			if err != nil {
				return fmt.Errorf("Session %s was not deleted because %s is missing.", e.r.ID, file.path)
			}
			data = read
		}
		if err := Verify(data, file.id, file.count); err != nil {
			return fmt.Errorf("Session %s was not deleted because verification failed: %s", e.r.ID, strs.Sentence(err.Error()))
		}
	}
	deleted, err := e.service.Delete(e.ctx, &sessionsv1.DeleteRequest{Id: e.r.ID, Profile: e.r.Profile})
	if err != nil {
		return fmt.Errorf("Saved session %s, but failed to delete it: %w", e.r.ID, e.reason(err))
	}
	line := "Deleted the saved session " + e.r.ID
	if others := len(deleted.GetIds()) - 1; others > 0 {
		line += " and " + strs.Count(others, "related session")
	}
	e.out.Line(line+".", sessions.ToneGood)
	return nil
}
