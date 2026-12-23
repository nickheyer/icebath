package server

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	batchconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/batch/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Per-batch state, trajectory, log, checkpoint, and lock filenames.
const (
	stateFile      = "batch.json"
	rowsFile       = "rows.jsonl"
	logFile        = "batch.log"
	lockFile       = "batch.lock"
	checkpointFile = "checkpoint.json"
	statisticsFile = "statistics.json"
	combinedFile   = "trajectories.jsonl"
)

// Timestamp layout used in batch output files.
const microStamp = "2006-01-02T15:04:05.000000Z07:00"

// nameLimit is the longest batch name, in bytes.
const nameLimit = 64

// validName reports whether name is a folder-safe batch name: an ASCII letter or digit followed by up to 63 ASCII letters, digits,
// dots, dashes, or underscores.
func validName(name string) bool {
	if name == "" || len(name) > nameLimit {
		return false
	}
	for i := range len(name) {
		switch c := name[i]; {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		case (c == '.' || c == '_' || c == '-') && i > 0:
		default:
			return false
		}
	}
	return true
}

// Folder returns the profile's batch storage directory.
func Folder(cfg *config.Config) string {
	return cfg.GetPath(batchconfig.Folder)
}

// Options configures a batch run, merged with profile defaults.
type Options struct {
	Name    string `json:"run_name"`
	Dataset string `json:"dataset_file"`
	Size    int    `json:"batch_size"`
	Workers int    `json:"num_workers"`
	// Distribution for sampling row toolsets; unused when Restricted is true.
	Distribution string   `json:"distribution"`
	Toolsets     []string `json:"toolsets,omitempty"`
	Restricted   bool     `json:"restricted,omitempty"`
	Turns        int      `json:"max_turns,omitempty"`
	Provider     string   `json:"provider,omitempty"`
	Model        string   `json:"model,omitempty"`
	Effort       string   `json:"reasoning_effort,omitempty"`
	Instructions string   `json:"ephemeral_system_prompt,omitempty"`
	Prefill      string   `json:"prefill_messages_file,omitempty"`
	Samples      int      `json:"max_samples,omitempty"`
	// Maximum duration per row in seconds (0 means unlimited).
	Timeout   int  `json:"row_timeout_seconds,omitempty"`
	Retries   int  `json:"retries,omitempty"`
	Reasoning bool `json:"require_reasoning"`
	Compress  bool `json:"compress,omitempty"`
	// Provider processing tier (normal, slow, fast, or ultrafast).
	Speed string `json:"speed,omitempty"`
	// Writable lists folders rows may modify without confirmation, in addition to each row's working directory.
	Writable []string `json:"writable,omitempty"`
	// By is the chat sender who started the batch, or zero when started locally or by a client. Rows run under this author so commands
	// stay within their permissions and cannot relax session protections.
	By tools.Author `json:"started_by,omitzero"`
	// Asked is the originating chat session used to verify row commands and ongoing access for By, or empty for local batches.
	Asked string `json:"started_in,omitempty"`
}

// limit returns the per-row timeout duration, or 0 if unlimited.
func (o Options) limit() time.Duration {
	return time.Duration(o.Timeout) * time.Second
}

// Usage tracks token consumption, API call count, and cost for a row or batch.
type Usage struct {
	Input      int64   `json:"input_tokens,omitempty"`
	Output     int64   `json:"output_tokens,omitempty"`
	CacheRead  int64   `json:"cache_read_tokens,omitempty"`
	CacheWrite int64   `json:"cache_write_tokens,omitempty"`
	Reasoning  int64   `json:"reasoning_tokens,omitempty"`
	Calls      int64   `json:"api_calls,omitempty"`
	Cost       float64 `json:"cost_usd,omitempty"`
}

// add accumulates token usage and cost from another Usage record.
func (u *Usage) add(other Usage) {
	u.Input += other.Input
	u.Output += other.Output
	u.CacheRead += other.CacheRead
	u.CacheWrite += other.CacheWrite
	u.Reasoning += other.Reasoning
	u.Calls += other.Calls
	u.Cost += other.Cost
}

// Batch lifecycle states.
const (
	Running = "running"
	Stopped = "stopped"
	Done    = "done"
	Failed  = "failed"
	// Interrupted when the running process exited unexpectedly.
	Cut = "cut"
)

// Row lifecycle states.
const (
	rowRunning   = "running"
	rowDone      = "done"
	rowDiscarded = "discarded"
	rowFailed    = "failed"
	rowStopped   = "stopped"
)

// Record stores persistent state, progress counts, usage, and output paths for a batch.
type Record struct {
	Options
	State   string    `json:"state"`
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended,omitzero"`
	Reason  string    `json:"reason,omitempty"`
	// Total dataset rows, outcome counts for the current run, and previously completed rows.
	Total     int `json:"total"`
	Done      int `json:"done"`
	Discarded int `json:"discarded"`
	Failed    int `json:"failed"`
	Skipped   int `json:"skipped"`
	// Total row chunks and completed chunks in the current run.
	Batches     int   `json:"batches"`
	BatchesDone int   `json:"batches_done"`
	Usage       Usage `json:"usage"`
	// Model recorded by the first completed row.
	Ran          string `json:"ran,omitempty"`
	Trajectories string `json:"trajectories,omitempty"`
	// Compression job ID, SHA-256 digest of the source trajectories file, and compressed output path.
	Compression string `json:"compression,omitempty"`
	Digest      string `json:"compressed_from,omitempty"`
	Compressed  string `json:"compressed,omitempty"`
	// PID of the process actively running this batch.
	PID int `json:"pid,omitempty"`
	// True when stopped by an icebath shutdown rather than user action, so it resumes on restart.
	Resume bool `json:"resume,omitempty"`
	// On-disk batch folder path (not serialized).
	Folder string `json:"-"`
}

// Row records the execution state and outcome of a single dataset row.
type Row struct {
	Index   int    `json:"index"`
	Batch   int    `json:"batch"`
	State   string `json:"state"`
	Session string `json:"session,omitempty"`
	// Session IDs from prior retry attempts, deleted when the batch is removed.
	Tried    []string  `json:"tried,omitempty"`
	Run      string    `json:"run,omitempty"`
	Attempts int       `json:"attempts"`
	Error    string    `json:"error,omitempty"`
	Started  time.Time `json:"started"`
	Ended    time.Time `json:"ended,omitzero"`
	Usage    Usage     `json:"usage"`
	Toolsets []string  `json:"toolsets,omitempty"`
	// True when the final reply finished normally, or Partial when max turns were reached.
	Completed bool `json:"completed,omitempty"`
	Partial   bool `json:"partial,omitempty"`
	// Number of tool calls made.
	Calls  int    `json:"tool_calls,omitempty"`
	Prompt string `json:"prompt,omitempty"`
}

// readRecord loads a batch record from dir, marking stale running batches as Cut.
func readRecord(dir string) (*Record, error) {
	data, err := os.ReadFile(filepath.Join(dir, stateFile))
	if err != nil {
		return nil, err
	}
	var record Record
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, fmt.Errorf("Batch record in %s is invalid: %v. Fix or remove the folder.", dir, err)
	}
	record.Folder = dir
	if record.State == Running && !held(dir) {
		record.State = Cut
		record.Reason = cmp.Or(record.Reason, "The running process exited before the batch finished.")
	}
	return &record, nil
}

// writeRecord atomically writes the batch record to stateFile.
func writeRecord(record *Record) error {
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Replace(filepath.Join(record.Folder, stateFile), append(data, '\n'), 0o600)
}

// moved returns the most recent modification time across the batch's state, row, log, and checkpoint files.
func moved(dir string) time.Time {
	var last time.Time
	for _, name := range []string{stateFile, rowsFile, logFile, checkpointFile} {
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil && info.ModTime().After(last) {
			last = info.ModTime()
		}
	}
	return last
}

// held reports whether another process currently holds the batch lock file.
func held(dir string) bool {
	release, ok, err := fsx.TryLock(filepath.Join(dir, lockFile))
	if err != nil {
		return false
	}
	if ok {
		release()
		return false
	}
	return true
}

// records lists all readable batch records for the profile, newest first.
func records(cfg *config.Config) []*Record {
	root := Folder(cfg)
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var out []*Record
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if record, err := readRecord(filepath.Join(root, entry.Name())); err == nil {
			out = append(out, record)
		}
	}
	slices.SortFunc(out, func(a, b *Record) int { return b.Started.Compare(a.Started) })
	return out
}

// appendLine appends a line and fsyncs the file so completed row progress is durable. A line a process died partway through writing is
// closed off first, so the line appended after it is read on its own.
func appendLine(path string, line []byte) error {
	f, err := fsx.OpenRecords(path, 0o600, '\n')
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// appendRow appends a finished row record to rowsFile.
func appendRow(dir string, row Row) error {
	data, err := json.Marshal(row)
	if err != nil {
		return err
	}
	return appendLine(filepath.Join(dir, rowsFile), data)
}

// rowLines reads all recorded row outcomes from rowsFile in append order.
func rowLines(dir string) []Row {
	f, err := os.Open(filepath.Join(dir, rowsFile))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []Row
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64<<10), 16<<20)
	for scanner.Scan() {
		var row Row
		if json.Unmarshal(scanner.Bytes(), &row) == nil {
			out = append(out, row)
		}
	}
	return out
}

// readRows returns the latest outcome per row index based on start timestamp.
func readRows(dir string) map[int]Row {
	out := map[int]Row{}
	for _, row := range rowLines(dir) {
		if kept, ok := out[row.Index]; !ok || !row.Started.Before(kept.Started) {
			out[row.Index] = row
		}
	}
	return out
}

// rowSessions returns all deduplicated session IDs across all attempts of all rows.
func rowSessions(dir string) []string {
	seen := map[string]bool{}
	var out []string
	for _, row := range rowLines(dir) {
		for _, id := range append(row.Tried, row.Session) {
			if id != "" && !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	return out
}

// tailLog returns up to the last n lines from the batch log, oldest first.
func tailLog(dir string, n int) []string {
	data, err := os.ReadFile(filepath.Join(dir, logFile))
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return nil
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}

// checkpoint tracks completed dataset row indices and per-chunk counts.
type checkpoint struct {
	name      string
	completed map[int]bool
	stats     *jsonx.Object
}

// readCheckpoint loads checkpointFile for name, returning an empty checkpoint if missing, unreadable, or mismatched.
func readCheckpoint(dir, name string) (*checkpoint, []string) {
	out := &checkpoint{name: name, completed: map[int]bool{}, stats: jsonx.NewObject()}
	data, err := os.ReadFile(filepath.Join(dir, checkpointFile))
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	var decoded any
	if err == nil {
		decoded, err = jsonx.Decode(data)
	}
	if err != nil {
		return out, []string{"Batch checkpoint is unreadable; resuming from batch files: " + err.Error()}
	}
	object, ok := decoded.(*jsonx.Object)
	if !ok || object.Value("run_name") != name {
		return out, nil
	}
	if list, ok := object.Value("completed_prompts").([]any); ok {
		for _, item := range list {
			if index, ok := jsonx.Int(item); ok {
				out.completed[int(index)] = true
			}
		}
	}
	if stats, ok := object.Value("batch_stats").(*jsonx.Object); ok {
		out.stats = stats
	}
	return out, nil
}

// record updates completed row indices and chunk stats, then atomically writes the checkpoint.
func (c *checkpoint) record(dir string, batch, processed, skipped, discarded int, completed []int) error {
	for _, index := range completed {
		c.completed[index] = true
	}
	c.stats.Set(strconv.Itoa(batch), jsonx.NewObject("processed", processed, "skipped", skipped, "discarded_no_reasoning", discarded))
	return c.write(dir)
}

// unwritten drops from the completed rows each of entries whose line is not in the batch files of dir, and returns how many it dropped.
// A row the checkpoint lists without its line has no trajectory to combine, as a snapshot, which holds no batch files, laid over a folder
// without them leaves it: it runs again instead of being skipped. Only rows the checkpoint lists are looked for, so a batch whose rows
// were all found by prompt reads no batch file again.
func (c *checkpoint) unwritten(dir string, entries []entry) int {
	var listed []int
	for _, e := range entries {
		if c.completed[e.index] {
			listed = append(listed, e.index)
		}
	}
	if len(listed) == 0 {
		return 0
	}
	written := writtenRows(dir)
	dropped := 0
	for _, index := range listed {
		if !written[index] {
			delete(c.completed, index)
			dropped++
		}
	}
	return dropped
}

// writtenRows returns the dataset row indices that have a line in the batch files of dir that did not fail: a trajectory, or the marker
// of a row discarded for want of reasoning. A batch file that cannot be read gives none, as combining it would fail.
func writtenRows(dir string) map[int]bool {
	written := map[int]bool{}
	for _, file := range batchFiles(dir) {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		for _, line := range splitLines(string(data)) {
			decoded, err := jsonx.Decode([]byte(strings.TrimSpace(line)))
			if err != nil {
				continue
			}
			object, ok := decoded.(*jsonx.Object)
			if !ok || jsonx.Truthy(object.Value("failed")) {
				continue
			}
			if index, ok := jsonx.Int(object.Value("prompt_index")); ok {
				written[int(index)] = true
			}
		}
	}
	return written
}

// write atomically saves the checkpoint with the current microsecond timestamp.
func (c *checkpoint) write(dir string) error {
	indices := make([]int, 0, len(c.completed))
	for index := range c.completed {
		indices = append(indices, index)
	}
	sort.Ints(indices)
	list := make([]any, len(indices))
	for i, index := range indices {
		list[i] = index
	}
	data, err := jsonx.Indent(jsonx.NewObject("run_name", c.name, "completed_prompts", list, "batch_stats", c.stats,
		"last_updated", time.Now().Format(microStamp)), false)
	if err != nil {
		return err
	}
	return fsx.Replace(filepath.Join(dir, checkpointFile), data, 0o600)
}

// batchFiles returns sorted batch_*.jsonl paths in dir.
func batchFiles(dir string) []string {
	files, _ := filepath.Glob(filepath.Join(dir, "batch_*.jsonl"))
	sort.Strings(files)
	return files
}

// batchFile returns the trajectory JSONL path for a batch chunk index.
func batchFile(dir string, batch int) string {
	return filepath.Join(dir, "batch_"+strconv.Itoa(batch)+".jsonl")
}

// splitLines splits text on CRLF, CR, or LF, omitting a trailing empty element after a final newline.
func splitLines(text string) []string {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// completedPrompts scans batch_*.jsonl files for non-failed prompt texts so resumed batches skip completed rows.
func completedPrompts(dir string, warn func(text string)) map[string]bool {
	completed := map[string]bool{}
	files := batchFiles(dir)
	if len(files) == 0 {
		return completed
	}
	warn(fmt.Sprintf("Scanning %d batch files for completed rows.", len(files)))
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			warn(fmt.Sprintf("Could not read %s: %v.", filepath.Base(file), err))
			continue
		}
		for _, line := range splitLines(string(data)) {
			decoded, err := jsonx.Decode([]byte(strings.TrimSpace(line)))
			if err != nil {
				continue
			}
			object, ok := decoded.(*jsonx.Object)
			if !ok || jsonx.Truthy(object.Value("failed")) {
				continue
			}
			if text := promptText(object); text != "" {
				completed[text] = true
			}
		}
	}
	return completed
}

// batchNumber extracts the numeric chunk suffix from a batch filename for log messages.
func batchNumber(file string) string {
	stem := strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))
	if parts := strings.Split(stem, "_"); len(parts) > 1 {
		return parts[1]
	}
	return stem
}

// combine merges all batch_*.jsonl files into combinedFile, excluding invalid JSON, discarded rows, and unknown tools.
func combine(dir string, known map[string]bool, say func(text string)) (kept, found int, err error) {
	path := filepath.Join(dir, combinedFile)
	say("Combining batch files into " + combinedFile + ".")
	var out bytes.Buffer
	total, filtered, discarded := 0, 0, 0
	for _, file := range batchFiles(dir) {
		found++
		number := batchNumber(file)
		data, err := os.ReadFile(file)
		if err != nil {
			return 0, found, err
		}
		for _, line := range splitLines(string(data)) {
			total++
			decoded, err := jsonx.Decode([]byte(line))
			if err != nil {
				filtered++
				say("Skipped invalid JSON entry in batch " + number + ".")
				continue
			}
			row, ok := decoded.(*jsonx.Object)
			if !ok {
				filtered++
				continue
			}
			if jsonx.Truthy(row.Value("discarded")) {
				discarded++
				continue
			}
			if invalid := unknownTool(row, known); invalid != "" {
				filtered++
				say("Skipped entry in batch " + number + " referencing unknown tool '" + invalid + "'.")
				continue
			}
			out.WriteString(line)
			out.WriteByte('\n')
		}
	}
	if err := fsx.Replace(path, out.Bytes(), 0o600); err != nil {
		return 0, found, err
	}
	if filtered > 0 {
		say(fmt.Sprintf("Skipped %d of %d unusable entries.", filtered, total))
	}
	kept = total - filtered - discarded
	say(fmt.Sprintf("Combined %d batch files into %s (%d entries).", found, combinedFile, kept))
	return kept, found, nil
}

// unknownTool returns the first tool name in tool_stats not present in known, or empty if all are recognized.
func unknownTool(row *jsonx.Object, known map[string]bool) string {
	stats, ok := row.Value("tool_stats").(*jsonx.Object)
	if !ok {
		return ""
	}
	for _, name := range stats.Keys() {
		if !known[name] {
			return name
		}
	}
	return ""
}
