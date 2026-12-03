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
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	batchconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// Files of a batch in its folder: the trajectories of each batch of rows, every one combined, where the run got to and the statistics, as
// training tools read them; and what icebath keeps of the batch itself: what it runs and how it stands, each row as it came out, its log
// and the lock the icebath that runs it holds
const (
	stateFile      = "batch.json"
	rowsFile       = "rows.jsonl"
	logFile        = "batch.log"
	lockFile       = "batch.lock"
	checkpointFile = "checkpoint.json"
	statisticsFile = "statistics.json"
	combinedFile   = "trajectories.jsonl"
)

// Time as a batch stamps its files, to the microsecond with the offset of the zone
const microStamp = "2006-01-02T15:04:05.000000Z07:00"

// What a batch's name may be: a name of a folder on every system
var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Folder returns the absolute folder the profile's batches keep their files in.
func Folder(cfg *config.Config) string {
	return cfg.GetPath(batchconfig.Folder)
}

// What a batch runs and how, as it was asked and the settings filled in
type Options struct {
	Name    string `json:"run_name"`
	Dataset string `json:"dataset_file"`
	Size    int    `json:"batch_size"`
	Workers int    `json:"num_workers"`
	// Distribution of each row's toolsets, unused while Restricted holds every row to Toolsets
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
	// Seconds one row may take at most, none when zero
	Timeout   int  `json:"row_timeout_seconds,omitempty"`
	Retries   int  `json:"retries,omitempty"`
	Reasoning bool `json:"require_reasoning"`
	Compress  bool `json:"compress,omitempty"`
	// How fast the provider serves the rows: normal, slow, fast or ultrafast, filled in from Speed of the batch settings when asked for none
	Speed string `json:"speed,omitempty"`
	// Writable lists the folders its rows change without asking, besides each row's folder.
	Writable []string `json:"writable,omitempty"`
}

// Longest one row may take, none when zero
func (o Options) limit() time.Duration {
	return time.Duration(o.Timeout) * time.Second
}

// Tokens and money of a row or a batch
type Usage struct {
	Input      int64   `json:"input_tokens,omitempty"`
	Output     int64   `json:"output_tokens,omitempty"`
	CacheRead  int64   `json:"cache_read_tokens,omitempty"`
	CacheWrite int64   `json:"cache_write_tokens,omitempty"`
	Reasoning  int64   `json:"reasoning_tokens,omitempty"`
	Calls      int64   `json:"api_calls,omitempty"`
	Cost       float64 `json:"cost_usd,omitempty"`
}

// Adds what other took to the usage
func (u *Usage) add(other Usage) {
	u.Input += other.Input
	u.Output += other.Output
	u.CacheRead += other.CacheRead
	u.CacheWrite += other.CacheWrite
	u.Reasoning += other.Reasoning
	u.Calls += other.Calls
	u.Cost += other.Cost
}

// States of a batch
const (
	Running = "running"
	Stopped = "stopped"
	Done    = "done"
	Failed  = "failed"
	// It was running when the icebath that ran it ended
	Cut = "cut"
)

// States of a row
const (
	rowRunning   = "running"
	rowDone      = "done"
	rowDiscarded = "discarded"
	rowFailed    = "failed"
	rowStopped   = "stopped"
)

// A batch as its folder keeps it: what it runs, how it stands, how many rows ended each way and what they took, and where its combined
// trajectories are
type Record struct {
	Options
	State   string    `json:"state"`
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended,omitzero"`
	Reason  string    `json:"reason,omitempty"`
	// Rows of the dataset, those of this run of it that ended each way, and those done before it
	Total     int `json:"total"`
	Done      int `json:"done"`
	Discarded int `json:"discarded"`
	Failed    int `json:"failed"`
	Skipped   int `json:"skipped"`
	// Batches of rows of this run of it, and those that ended
	Batches     int   `json:"batches"`
	BatchesDone int   `json:"batches_done"`
	Usage       Usage `json:"usage"`
	// Model the rows ran on, as the first that ran says
	Ran          string `json:"ran,omitempty"`
	Trajectories string `json:"trajectories,omitempty"`
	// The compression of the trajectories its Compress option started, the sha256 of the combined file it compresses, and the file it wrote
	// once it ended
	Compression string `json:"compression,omitempty"`
	Digest      string `json:"compressed_from,omitempty"`
	Compressed  string `json:"compressed,omitempty"`
	// Process of this computer that runs it while it does
	PID int `json:"pid,omitempty"`
	// It stopped because icebath stopped, not because a person stopped it, so it goes on once icebath runs again
	Resume bool `json:"resume,omitempty"`
	// Folder of its files, not kept in them
	Folder string `json:"-"`
}

// One row of a batch as it came out
type Row struct {
	Index   int    `json:"index"`
	Batch   int    `json:"batch"`
	State   string `json:"state"`
	Session string `json:"session,omitempty"`
	// Sessions of its attempts before the last, which a removal of the batch deletes with it
	Tried    []string  `json:"tried,omitempty"`
	Run      string    `json:"run,omitempty"`
	Attempts int       `json:"attempts"`
	Error    string    `json:"error,omitempty"`
	Started  time.Time `json:"started"`
	Ended    time.Time `json:"ended,omitzero"`
	Usage    Usage     `json:"usage"`
	Toolsets []string  `json:"toolsets,omitempty"`
	// Its last reply ended in an answer, or it used every model call it may make
	Completed bool `json:"completed,omitempty"`
	Partial   bool `json:"partial,omitempty"`
	// Tool calls it made
	Calls  int    `json:"tool_calls,omitempty"`
	Prompt string `json:"prompt,omitempty"`
}

// Reads the record of the batch in the folder; an error for a folder that holds no batch
func readRecord(dir string) (*Record, error) {
	data, err := os.ReadFile(filepath.Join(dir, stateFile))
	if err != nil {
		return nil, err
	}
	var record Record
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, fmt.Errorf("The record of the batch in %s does not read: %v. Fix or remove the folder.", dir, err)
	}
	record.Folder = dir
	if record.State == Running && !held(dir) {
		record.State = Cut
		record.Reason = cmp.Or(record.Reason, "The icebath that ran it ended before the batch did.")
	}
	return &record, nil
}

// Keeps the record in the batch's folder, replaced whole so a reader never sees half of it
func writeRecord(record *Record) error {
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Replace(filepath.Join(record.Folder, stateFile), append(data, '\n'), 0o600)
}

// When the batch in the folder last showed it moved: the newest change of its record, its rows, its log and its checkpoint
func moved(dir string) time.Time {
	var last time.Time
	for _, name := range []string{stateFile, rowsFile, logFile, checkpointFile} {
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil && info.ModTime().After(last) {
			last = info.ModTime()
		}
	}
	return last
}

// Whether an icebath holds the lock of the batch in the folder, so it runs there now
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

// Batches of the profile, newest first, those whose folder does not read left out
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

// Appends the line to the file and syncs it, so a stop never loses a row the batch counted as done
func appendLine(path string, line []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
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

// Appends the row as it came out to the rows of the batch
func appendRow(dir string, row Row) error {
	data, err := json.Marshal(row)
	if err != nil {
		return err
	}
	return appendLine(filepath.Join(dir, rowsFile), data)
}

// Every row the rows of the batch hold, in the order they came out: a row run again by a later run of the batch as often as it came out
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

// Rows of the batch as their latest run came out, by their place in the dataset: of a row that came out more than once, the one that
// started last, whatever order they came out in
func readRows(dir string) map[int]Row {
	out := map[int]Row{}
	for _, row := range rowLines(dir) {
		if kept, ok := out[row.Index]; !ok || !row.Started.Before(kept.Started) {
			out[row.Index] = row
		}
	}
	return out
}

// Sessions the rows of the batch ran in, each once: those of every attempt of every row of every run of it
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

// Last lines of the batch's log, at most n, oldest first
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

// What the batch had recorded as done when it last stopped: the rows of the dataset by their place, with the counts of each batch of rows
type checkpoint struct {
	name      string
	completed map[int]bool
	stats     *jsonx.Object
}

// The checkpoint of the batch in its folder, an empty one when there is none, it does not read or it is of another run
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
		return out, []string{"The checkpoint of the batch does not read, so it starts from what the batch files hold: " + err.Error()}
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

// Records one batch of rows that ended: its rows done in the checkpoint and its counts, written whole so a stop keeps the progress
func (c *checkpoint) record(dir string, batch, processed, skipped, discarded int, completed []int) error {
	for _, index := range completed {
		c.completed[index] = true
	}
	c.stats.Set(strconv.Itoa(batch), jsonx.NewObject("processed", processed, "skipped", skipped, "discarded_no_reasoning", discarded))
	return c.write(dir)
}

// Writes the checkpoint with the time now, indented as training tools write it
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

// The batch files of the batch, in order of their names
func batchFiles(dir string) []string {
	files, _ := filepath.Glob(filepath.Join(dir, "batch_*.jsonl"))
	sort.Strings(files)
	return files
}

// Path of the file of the trajectories of one batch of rows
func batchFile(dir string, batch int) string {
	return filepath.Join(dir, "batch_"+strconv.Itoa(batch)+".jsonl")
}

// Lines of a text read as Python reads lines: every kind of line end, the last line kept without one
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

// Prompt texts the batch files hold already, of rows that did not fail, by which a batch continued after a stop leaves out the rows it ran
// whatever their places
func completedPrompts(dir string, warn func(text string)) map[string]bool {
	completed := map[string]bool{}
	files := batchFiles(dir)
	if len(files) == 0 {
		return completed
	}
	warn(fmt.Sprintf("Looking through %d batch files for the rows done.", len(files)))
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			warn(fmt.Sprintf("%s could not be read: %v.", filepath.Base(file), err))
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

// Batch number in the name of a batch file, for the lines that name an entry left out
func batchNumber(file string) string {
	stem := strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))
	if parts := strings.Split(stem, "_"); len(parts) > 1 {
		return parts[1]
	}
	return stem
}

// Every batch file of the batch, of earlier runs too, combined into its trajectories: invalid JSON, rows discarded and rows naming a tool
// that is not here left out. How many rows went in and how many files were read
func combine(dir string, known map[string]bool, say func(text string)) (kept, found int, err error) {
	path := filepath.Join(dir, combinedFile)
	say("Combining every batch file into " + combinedFile + ".")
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
				say("Left out an entry of batch " + number + " that is not JSON.")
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
				if len([]rune(invalid)) > 50 {
					invalid = string([]rune(invalid)[:50]) + "..."
				}
				say("Left out an entry of batch " + number + " that names the tool '" + invalid + "', which is not here.")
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
		say(fmt.Sprintf("Left out %d entries of %d that could not be used.", filtered, total))
	}
	kept = total - filtered - discarded
	say(fmt.Sprintf("Combined %d batch files into %s, %d entries.", found, combinedFile, kept))
	return kept, found, nil
}

// First tool a row's statistics name that is not here, empty when every one is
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
