package terminal

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Hard ceiling of one spill file
const spillCap = 5_000_000

// Marker between the kept head and tail of output that was cut
func TruncationNotice(omitted, total int, label, unit string) string {
	if label == "" {
		label = "OUTPUT"
	}
	if unit == "" {
		unit = "chars"
	}
	return "\n\n... [" + label + " TRUNCATED: " + strs.Thousands(omitted) + " " + unit + " omitted out of " + strs.Thousands(total) + " total] ...\n\n"
}

// Head and tail budgets of a total budget, 40 percent head
func HeadTail(budget int) (int, int) {
	head := int(float64(budget) * 0.4)
	return head, budget - head
}

// Head and tail of text around a truncation notice once it passes max characters. Text over max has the values held for the profile masked
// first, as a cut through one would leave a piece no later scrub matches, and is kept whole when it fits then
func Truncate(profile, text string, max int, label string) string {
	head, tail := HeadTail(max)
	if utf8.RuneCountInString(text) <= head+tail {
		return text
	}
	return strs.Middle(Exact(profile, text), head, tail, func(omitted, total int) string { return TruncationNotice(omitted, total, label, "chars") })
}

// Bytes as text, one replacement character per invalid byte
func Decode(data []byte) string {
	if utf8.Valid(data) {
		return string(data)
	}
	var b strings.Builder
	for len(data) > 0 {
		r, size := utf8.DecodeRune(data)
		b.WriteRune(r)
		data = data[size:]
	}
	return b.String()
}

// Creates a folder for spill files, refusing a symlinked leaf and keeping a private one to its owner
func SpillDir(path string, private bool) error {
	mode := os.FileMode(0o777)
	if private {
		mode = 0o700
	}
	if err := os.MkdirAll(path, mode); err != nil {
		return err
	}
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("spill dir is not a directory (symlink?): %s", path)
	}
	if private && st.Mode().Perm() != 0o700 {
		return os.Chmod(path, 0o700)
	}
	return nil
}

// Creates the file for writing, never following a link, replacing what is there when overwrite is set
func OpenExclusive(path string, private, overwrite bool) (*os.File, error) {
	if overwrite {
		st, err := os.Lstat(path)
		switch {
		case err == nil && st.IsDir():
			return nil, fmt.Errorf("refusing to overwrite a directory: %s", path)
		case err == nil:
			if err := os.Remove(path); err != nil {
				return nil, err
			}
		case !os.IsNotExist(err):
			return nil, err
		}
	}
	mode := os.FileMode(0o666)
	if private {
		mode = 0o600
	}
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|noFollow, mode)
}

// Writes text through OpenExclusive
func WriteExclusive(path, text string, private, overwrite bool) error {
	f, err := OpenExclusive(path, private, overwrite)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(text); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Longest closing line a kept window holds back raw, a path: past it the held text is the command's own output
const controlScan = 4096

// Longest open line the raw watch keeps, far past any line of sudo's own
const watchLineMax = 4096

// Messages looked for line by line in the raw output, before it is masked. Every match holds one of the cues, so a line that holds none
// is never searched
type rawWatch struct {
	pattern *regexp.Regexp
	cues    []string
}

// Whether the text holds a cue, which every match of the pattern holds
func (w *rawWatch) cued(text string) bool {
	for _, cue := range w.cues {
		if strings.Contains(text, cue) {
			return true
		}
	}
	return false
}

// Head and tail window of streamed output, the whole of it copied to a spill file once it overflows. A kept window masks the values held
// for its profile on the way in, so neither its cuts nor the spill file split one, and reads what the shell printed for icebath out of
// the raw stream: the closing marker lines, held back raw and cut out at the end, and the watch's messages, which masking may hide
type collector struct {
	mu        sync.Mutex
	max       int
	headLimit int
	tailLimit int
	head      []string
	tail      []string
	headChars int
	tailChars int
	total     int
	spillPath string
	spill     *os.File
	spilled   int
	capped    bool
	// Masks the values held for the profile as they arrive, nil for a collector that keeps everything
	scrub *scrubber
	// A line break and a marker the wrapper opens each closing line with, and the raw end held back while it may be those lines
	openers []string
	trail   string
	// Value of each closing line cut out of the raw stream at its end by its marker, nil for a line with none
	controls map[string]*string
	// Messages looked for in the raw stream, nil for none
	watch *rawWatch
	// The raw line still open at the end of the last piece, and whether the watch skips to its end as too long to search
	watchLine string
	skipping  bool
	// Each phrase the watch matched, with the first and the last offset in the stored output it was found at
	hits map[string][2]int
	// Raw bytes seen, and raw bytes fed to the scrubber
	raw, fed int
	// Phrases matched wholly inside the part of the output the last final render showed, sorted
	seen []string
}

// Collector keeping a 40/60 head and tail window of at most max characters, everything when max is zero. A kept window masks the values
// held for the profile, holds back the closing lines of the markers to cut them out raw, and looks for the watch's messages in the raw
// output
func newCollector(max int, spill, profile string, markers []string, watch *rawWatch) *collector {
	if max <= 0 {
		max = int(^uint(0) >> 1)
		head, _ := HeadTail(max)
		return &collector{max: max, headLimit: head, tailLimit: max - head}
	}
	head, _ := HeadTail(max)
	c := &collector{max: max, headLimit: head, tailLimit: max - head, spillPath: spill, scrub: newScrubber(profile), watch: watch}
	for _, marker := range markers {
		if marker != "" {
			c.openers = append(c.openers, "\n"+marker)
		}
	}
	return c
}

// Copies text to the spill file, opened on the first overflow with what came before
func (c *collector) toSpill(text string) {
	if c.spillPath == "" || c.capped {
		return
	}
	if c.spill == nil {
		if err := SpillDir(filepath.Dir(c.spillPath), true); err != nil {
			c.capped = true
			return
		}
		f, err := OpenExclusive(c.spillPath, true, false)
		if err != nil {
			c.capped = true
			return
		}
		c.spill = f
		backlog := strings.Join(c.head, "") + strings.Join(c.tail, "")
		if _, err := f.WriteString(backlog); err != nil {
			c.capped = true
			return
		}
		c.spilled = len(backlog)
	}
	budget := spillCap - c.spilled
	var err error
	if budget <= 0 || len(text) > budget {
		_, err = c.spill.WriteString(text[:max(budget, 0)])
		if err == nil {
			_, err = c.spill.WriteString("\n... [spill capped at 5,000,000 chars] ...\n")
		}
		c.capped = true
	} else {
		_, err = c.spill.WriteString(text)
	}
	if err != nil {
		c.capped = true
		return
	}
	c.spilled += len(text)
}

// Takes a piece of the output. A kept window looks for the watch's messages in it raw, holds back what may be the closing lines, and
// stores what the scrubber releases of the rest
func (c *collector) add(text string) {
	if text == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.scrub == nil {
		c.store(text)
		return
	}
	if c.watch != nil {
		c.watchRaw(text, false)
	}
	raw := c.trail + text
	cut := c.trailStart(raw)
	c.trail = raw[cut:]
	if cut > 0 {
		c.fed += cut
		c.store(c.scrub.feed(raw[:cut]))
	}
}

// Searches the lines the text completes, all of it when final, for the watch's messages, recording where each falls in the stored output
func (c *collector) watchRaw(text string, final bool) {
	start := c.raw - len(c.watchLine)
	c.raw += len(text)
	if c.skipping {
		skip := strings.IndexByte(text, '\n') + 1
		if skip == 0 {
			return
		}
		c.skipping, text, start = false, text[skip:], start+skip
	}
	window := c.watchLine + text
	end := len(window)
	if !final {
		end = strings.LastIndexByte(window, '\n') + 1
	}
	if rest := window[end:]; len(rest) <= watchLineMax {
		c.watchLine = rest
	} else {
		c.watchLine, c.skipping = "", true
	}
	lines := window[:end]
	if !c.watch.cued(lines) {
		return
	}
	// The raw text up to what the scrubber still holds is stored, and masks change lengths only behind that
	stored := start + c.total - (c.fed - len(c.scrub.held()))
	for _, match := range c.watch.pattern.FindAllStringIndex(lines, -1) {
		phrase, at := strings.Clone(lines[match[0]:match[1]]), stored+match[0]
		hit, ok := c.hits[phrase]
		if !ok {
			hit = [2]int{at, at}
		}
		if c.hits == nil {
			c.hits = map[string][2]int{}
		}
		c.hits[phrase] = [2]int{min(hit[0], at), max(hit[1], at)}
	}
}

// Keeps the phrases the watch matched wholly inside the stored output's [0, headEnd) or from tailStart on
func (c *collector) settle(headEnd, tailStart int) {
	var seen []string
	for phrase, hit := range c.hits {
		if hit[0]+len(phrase) <= headEnd || hit[1] >= tailStart {
			seen = append(seen, phrase)
		}
	}
	slices.Sort(seen)
	c.seen = seen
}

// First opener in the text at or after from, -1 when there is none
func (c *collector) nextOpener(text string, from int) int {
	found := -1
	for _, opener := range c.openers {
		if at := strings.Index(text[from:], opener); at >= 0 && (found < 0 || from+at < found) {
			found = from + at
		}
	}
	return found
}

// Where the closing lines may begin in raw: at an opener, one farther than the bound from the end being the command's own output, else at
// the longest end that starts a line and is the start of an opener
func (c *collector) trailStart(raw string) int {
	if len(c.openers) == 0 {
		return len(raw)
	}
	longest := 0
	for _, opener := range c.openers {
		longest = max(longest, len(opener))
	}
	bound := 2 * (controlScan + 2*longest)
	start := c.nextOpener(raw, 0)
	for start >= 0 && len(raw)-start > bound {
		start = c.nextOpener(raw, start+1)
	}
	if start >= 0 {
		return start
	}
	held := 0
	for _, opener := range c.openers {
		tail := raw[max(len(raw)-len(opener)+1, 0):]
		at := strings.IndexByte(tail, '\n')
		for at >= 0 && !strings.HasPrefix(opener, tail[at:]) {
			if next := strings.IndexByte(tail[at+1:], '\n'); next >= 0 {
				at += next + 1
			} else {
				at = -1
			}
		}
		if at >= 0 {
			held = max(held, len(tail)-at)
		}
	}
	return len(raw) - held
}

// The stream ended: cuts each marker's closing line out of the held text, then stores the rest masked. As the output is read for a marker,
// only its last line counts, and only a whole line of it with its value between two markers: any other marker text is the command's own
// output. The pieces on either side of a cut line are masked apart, so no value is completed across it
func (c *collector) releaseTrail() {
	segments := []string{c.trail}
	c.trail = ""
	for _, opener := range c.openers {
		segments = c.cutControl(segments, opener)
	}
	for i, segment := range segments {
		released := c.scrub.feed(segment)
		if i < len(segments)-1 {
			released += c.scrub.flush()
		}
		c.store(released)
	}
}

// The segments with the last closing line of the opener's marker cut out, its value recorded raw, nil when empty, as a folder name may
// end in a space
func (c *collector) cutControl(segments []string, opener string) []string {
	marker := opener[1:]
	for index := len(segments) - 1; index >= 0; index-- {
		text := segments[index]
		for at := strings.LastIndex(text, opener); at >= 0; at = strings.LastIndex(text[:at], opener) {
			from := at + len(opener)
			line, after := text[from:], ""
			if end := strings.IndexByte(line, '\n'); end >= 0 {
				line, after = line[:end], line[end+1:]
			}
			if strings.Index(line, marker) != len(line)-len(marker) || len(line) < len(marker) {
				continue
			}
			var value *string
			if held := line[:len(line)-len(marker)]; held != "" {
				value = &held
			}
			if c.controls == nil {
				c.controls = map[string]*string{}
			}
			c.controls[marker] = value
			return slices.Concat(segments[:index], []string{text[:at], after}, segments[index+1:])
		}
	}
	return segments
}

// Keeps text in the window, copying it to the spill file once the output overflowed
func (c *collector) store(text string) {
	if text == "" {
		return
	}
	n := len(text)
	if c.spillPath != "" && (c.spill != nil || c.total+n > c.max) {
		c.toSpill(text)
	}
	c.total += n
	start := 0
	if c.headChars < c.headLimit {
		if take := min(c.headLimit-c.headChars, n); take > 0 {
			c.head = append(c.head, text[:take])
			c.headChars += take
			start = take
		}
	}
	if n-start <= 0 || c.tailLimit <= 0 {
		return
	}
	if n-start >= c.tailLimit {
		c.tail, c.tailChars = []string{text[n-c.tailLimit:]}, c.tailLimit
		return
	}
	c.tail = append(c.tail, text[start:])
	c.tailChars += n - start
	for excess := c.tailChars - c.tailLimit; excess > 0; excess = c.tailChars - c.tailLimit {
		if first := c.tail[0]; len(first) <= excess {
			c.tail = c.tail[1:]
			c.tailChars -= len(first)
		} else {
			c.tail[0] = first[excess:]
			c.tailChars -= excess
		}
	}
}

func (c *collector) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.total
}

// Output within the window with a status suffix kept whole. A final render ends the stream: the closing lines are cut out, what the
// scrubber held is released, and the watch's phrases are kept to those inside the part shown. A render that is not final, a snapshot of a
// stream that goes on, leaves the held end out, so a value completed by a later piece is still masked whole
func (c *collector) render(suffix string, final bool) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.scrub != nil && final {
		if c.watch != nil && c.watchLine != "" {
			c.watchRaw("", true)
		}
		c.releaseTrail()
		c.store(c.scrub.flush())
	}
	if len(suffix) >= c.max {
		if final {
			c.settle(0, c.total+1)
		}
		return suffix[len(suffix)-c.max:]
	}
	head, tail := strings.Join(c.head, ""), strings.Join(c.tail, "")
	available := c.max - len(suffix)
	if c.total <= available {
		if final {
			c.settle(c.total, 0)
		}
		return head + tail + suffix
	}
	notice := ""
	for range 4 {
		updated := TruncationNotice(max(c.total-max(available-len(notice), 0), 0), c.total, "", "")
		if updated == notice {
			break
		}
		notice = updated
	}
	headBytes, tailBytes := HeadTail(max(available-len(notice), 0))
	// Both cuts fall between characters, never inside one
	headBytes = min(headBytes, len(head))
	for headBytes < len(head) && headBytes > 0 && !utf8.RuneStart(head[headBytes]) {
		headBytes--
	}
	from := len(tail) - min(max(tailBytes, 0), len(tail))
	for from < len(tail) && !utf8.RuneStart(tail[from]) {
		from++
	}
	if final {
		c.settle(headBytes, c.total-(len(tail)-from))
	}
	return head[:headBytes] + notice[:min(len(notice), available)] + tail[from:] + suffix
}

// The raw end a render that is not final left out: what the scrubber holds and the held closing lines. It seeds the job that reads the
// stream on and is never a result
func (c *collector) held() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.scrub == nil {
		return ""
	}
	return c.scrub.held() + c.trail
}

// Closes the spill file, its path when it was written
func (c *collector) closeSpill() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.spill == nil {
		return ""
	}
	c.spill.Close()
	c.spill = nil
	return c.spillPath
}

// Result of a finished wait, with the watch's phrases in the part shown, the closing lines cut out of the raw stream, and the spill file
// when the output overflowed
func (c *collector) result(output string, code int) *Result {
	result := &Result{Output: output, Code: code}
	c.mu.Lock()
	result.Signals = slices.Clone(c.seen)
	if len(c.controls) > 0 {
		result.controls = maps.Clone(c.controls)
	}
	c.mu.Unlock()
	if spill := c.closeSpill(); spill != "" {
		result.Total, result.Spilled = c.count(), spill
	}
	return result
}

// Incremental UTF-8 decoding, an incomplete trailing sequence kept for the next chunk
type decoder struct {
	pending []byte
}

func (d *decoder) decode(chunk []byte) string {
	data := chunk
	if len(d.pending) > 0 {
		data, d.pending = append(d.pending, chunk...), nil
	}
	var b strings.Builder
	b.Grow(len(data))
	for i := 0; i < len(data); {
		r, size := utf8.DecodeRune(data[i:])
		if r == utf8.RuneError && size == 1 {
			if !utf8.FullRune(data[i:]) {
				d.pending = append([]byte{}, data[i:]...)
				return b.String()
			}
			b.WriteRune(utf8.RuneError)
			i++
			continue
		}
		b.Write(data[i : i+size])
		i += size
	}
	return b.String()
}

// Replacement characters for a dangling incomplete sequence
func (d *decoder) finish() string {
	n := len(d.pending)
	d.pending = nil
	return strings.Repeat(string(utf8.RuneError), n)
}

// Goroutine reading a process's output into a collector
type drain struct {
	done chan struct{}
}

func (d *drain) join(timeout time.Duration) {
	select {
	case <-d.done:
	case <-time.After(timeout):
	}
}

// Reads output until it closes, stop is set, or about 300ms after the process exited with nothing more coming
func startDrain(p Proc, output *collector, stop *atomic.Bool) *drain {
	d := &drain{done: make(chan struct{})}
	go func() {
		defer close(d.done)
		stream := p.Output()
		if stream == nil {
			return
		}
		dec := &decoder{}
		defer func() { output.add(dec.finish()) }()
		buf := make([]byte, 4096)
		idle := 0
		for stop == nil || !stop.Load() {
			n, ready, err := readChunk(stream, buf, 100*time.Millisecond)
			if err != nil {
				return
			}
			if ready {
				if n == 0 {
					return
				}
				output.add(dec.decode(buf[:n]))
				idle = 0
				continue
			}
			if _, exited := p.Poll(); exited {
				if idle++; idle >= 3 {
					return
				}
			}
		}
	}()
	return d
}
