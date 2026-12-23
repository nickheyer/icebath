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

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Maximum bytes written to a single spill file.
const spillCap = 5_000_000

// TruncationNotice formats the marker inserted between retained head and tail segments.
func TruncationNotice(omitted, total int, label, unit string) string {
	if label == "" {
		label = "OUTPUT"
	}
	if unit == "" {
		unit = "chars"
	}
	return "\n\n... [" + label + " TRUNCATED: " + strs.Thousands(omitted) + " " + unit + " omitted out of " + strs.Thousands(total) + " total] ...\n\n"
}

// HeadTail splits budget into 40% head and 60% tail.
func HeadTail(budget int) (int, int) {
	head := int(float64(budget) * 0.4)
	return head, budget - head
}

// Truncate masks profile secrets before cutting text exceeding max into head and tail segments.
func Truncate(profile, text string, max int, label string) string {
	head, tail := HeadTail(max)
	if utf8.RuneCountInString(text) <= head+tail {
		return text
	}
	return strs.Middle(Exact(profile, text), head, tail, func(omitted, total int) string { return TruncationNotice(omitted, total, label, "chars") })
}

// Decode converts data to valid UTF-8, replacing invalid bytes with U+FFFD.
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

// SpillDir creates the spillover directory, rejecting symlink leaves and enforcing 0700 when private.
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

// OpenExclusive creates a file without following symlinks, replacing existing files when overwrite is true.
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

// WriteExclusive writes text to path via OpenExclusive.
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

// Maximum trailing bytes buffered while scanning for closing marker lines.
const controlScan = 4096

// Maximum incomplete line length buffered by rawWatch.
const watchLineMax = 4096

// rawWatch scans raw output lines for diagnostic patterns using cheap substring cues first.
type rawWatch struct {
	pattern *regexp.Regexp
	cues    []string
}

// cued reports whether text contains any cue required by pattern.
func (w *rawWatch) cued(text string) bool {
	for _, cue := range w.cues {
		if strings.Contains(text, cue) {
			return true
		}
	}
	return false
}

// collector maintains a 40/60 head/tail output window, spills overflow to disk, masks tracked secrets,
// and extracts closing marker lines and rawWatch diagnostics.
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
	closed    bool
	// Secret scrubber for streamed output; nil disables masking and control parsing.
	scrub *scrubber
	// Line-prefixed closing markers and trailing raw bytes buffered across chunks.
	openers []string
	trail   string
	// Extracted closing marker values keyed by marker, or nil if empty.
	controls map[string]*string
	// Diagnostic pattern matcher on raw output, or nil if disabled.
	watch *rawWatch
	// Incomplete trailing raw line and flag indicating it exceeded watchLineMax.
	watchLine string
	skipping  bool
	// Matched phrases mapped to [firstOffset, lastOffset] in stored output.
	hits map[string][2]int
	// Total raw bytes received and raw bytes passed to the scrubber.
	raw, fed int
	// Sorted diagnostic phrases wholly within the visible output window.
	seen []string
	// Marker of the control line the wrapper prints before the command runs (a cwd fallback), cut out of the leading output before the
	// head/tail window can truncate it.
	lead string
	// Leading output held back while it may still be the control line, or nil once released.
	pending *string
	// Value of the leading control line, or nil if none was printed.
	leadValue *string
}

// leading makes the collector cut the control line marked by marker out of the start of the stream.
func (c *collector) leading(marker string) {
	if marker == "" {
		return
	}
	c.mu.Lock()
	c.lead, c.pending = marker, new(string)
	c.mu.Unlock()
}

// takeLead cuts a leading control line out of the held-back prefix and reports whether the prefix may be released.
func (c *collector) takeLead(final bool) bool {
	pending, opener := *c.pending, "\n"+c.lead
	if !strings.HasPrefix(pending, opener) {
		return final || !strings.HasPrefix(opener, pending)
	}
	end := -1
	closing := strings.Index(pending[len(opener):], c.lead)
	if closing >= 0 {
		closing += len(opener)
		if i := strings.IndexByte(pending[closing+len(c.lead):], '\n'); i >= 0 {
			end = closing + len(c.lead) + i
		}
	}
	if end == -1 {
		return final || len(pending) > controlScan
	}
	// Verbatim: a directory name may end in a space.
	if value := pending[len(opener):closing]; value != "" {
		c.leadValue = &value
	}
	*c.pending = pending[end+1:]
	return true
}

// releasePending stores the held-back prefix once the leading control line is settled. Caller holds c.mu.
func (c *collector) releasePending(final bool) {
	if c.pending != nil && c.takeLead(final) {
		held := *c.pending
		c.pending = nil
		c.ingest(held)
	}
}

// fallback returns the value of the leading control line, or "" if none was printed.
func (c *collector) fallback() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.leadValue == nil {
		return ""
	}
	return *c.leadValue
}

// newCollector creates a 40/60 head/tail collector (unbounded when max <= 0) with optional spillover,
// secret masking, closing markers, and rawWatch.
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

// toSpill initializes and appends text to the spill file up to spillCap.
func (c *collector) toSpill(text string) {
	if c.closed || c.spillPath == "" || c.capped {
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
	if budget <= 0 || len(text) > budget {
		cut := max(budget, 0)
		for cut > 0 && cut < len(text) && !utf8.RuneStart(text[cut]) {
			cut--
		}
		var err error
		if cut > 0 {
			_, err = c.spill.WriteString(text[:cut])
		}
		if err == nil {
			_, err = c.spill.WriteString("\n... [spill capped at 5,000,000 chars] ...\n")
		}
		c.capped = true
		c.spilled += cut
		return
	}
	if _, err := c.spill.WriteString(text); err != nil {
		c.capped = true
		return
	}
	c.spilled += len(text)
}

// add ingests a raw output chunk, running rawWatch, buffering potential closing markers, and storing scrubbed output.
func (c *collector) add(text string) {
	if text == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	if c.pending != nil {
		*c.pending += text
		c.releasePending(false)
		return
	}
	c.ingest(text)
}

// ingest runs rawWatch, buffers potential closing markers, and stores scrubbed output. Caller holds c.mu.
func (c *collector) ingest(text string) {
	if text == "" {
		return
	}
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

// watchRaw scans completed lines (all remaining text when final) for rawWatch matches and records stored offsets.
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
	// Map match offsets to stored output; masking changes lengths only behind the scrubber buffer.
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

// settle records rawWatch matches wholly within [0, headEnd) or [tailStart, total).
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

// nextOpener returns the earliest index of any opener at or after from, or -1.
func (c *collector) nextOpener(text string, from int) int {
	found := -1
	for _, opener := range c.openers {
		if at := strings.Index(text[from:], opener); at >= 0 && (found < 0 || from+at < found) {
			found = from + at
		}
	}
	return found
}

// trailStart returns the split index in raw before any potential closing marker or trailing partial opener.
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

// releaseTrail extracts final closing marker lines from c.trail and scrubs the surrounding segments independently.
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

// cutControl extracts the last closing marker line matching opener from segments, preserving trailing whitespace in values.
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

// store appends text to the head/tail window and copies overflow to the spill file.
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

// render formats the windowed output with suffix; when final is true, it strips closing markers, flushes the scrubber,
// and settles rawWatch hits. Non-final renders omit buffered trailing bytes.
func (c *collector) render(suffix string, final bool) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.releasePending(true)
		if c.scrub != nil && final {
			if c.watch != nil && c.watchLine != "" {
				c.watchRaw("", true)
			}
			c.releaseTrail()
			c.store(c.scrub.flush())
		}
		if final {
			c.closed = true
		}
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
	// Align head and tail cuts to UTF-8 rune boundaries.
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

// held returns unmasked trailing bytes from the scrubber and closing-marker buffer for background job handoff.
func (c *collector) held() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.scrub == nil {
		return ""
	}
	return c.scrub.held() + c.trail
}

// closeSpill closes the spill file, marks the collector closed, and returns its path if written.
func (c *collector) closeSpill() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	if c.spill == nil {
		return ""
	}
	c.spill.Close()
	c.spill = nil
	return c.spillPath
}

// result builds a Result with captured rawWatch signals, closing markers, and spillover metadata.
func (c *collector) result(output string, code int) *Result {
	result := &Result{Output: output, Code: code}
	c.mu.Lock()
	c.closed = true
	result.Signals = slices.Clone(c.seen)
	if len(c.controls) > 0 {
		result.controls = maps.Clone(c.controls)
	}
	if c.spill != nil {
		c.spill.Close()
		c.spill = nil
		result.Total, result.Spilled = c.total, c.spillPath
	}
	c.mu.Unlock()
	return result
}

// decoder incrementally decodes UTF-8 bytes, buffering incomplete trailing sequences.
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

// finish flushes any incomplete trailing UTF-8 sequence as replacement characters.
func (d *decoder) finish() string {
	n := len(d.pending)
	d.pending = nil
	return strings.Repeat(string(utf8.RuneError), n)
}

// drain coordinates asynchronous reading of a process's output pipe.
type drain struct {
	done chan struct{}
	// Active reader tap on the output pipe, or nil when the process has no output pipe.
	tap     *tap
	stopped atomic.Bool
}

// stop ends reading immediately and leaves the pipe with any buffered data for the next reader.
func (d *drain) stop() {
	d.stopped.Store(true)
	if d.tap != nil {
		d.tap.rouse()
	}
}

func (d *drain) join(timeout time.Duration) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-d.done:
	case <-timer.C:
	}
}

// draining reads the output of p into output until the pipe ends, until stop, or until the pipe has stayed quiet for 300 ms after the
// process exited. While the process runs the reader waits for output with no timer: the exit and stop end that wait.
func draining(p Proc, output *collector) *drain {
	d := &drain{done: make(chan struct{})}
	stream := p.Output()
	if stream == nil {
		close(d.done)
		return d
	}
	d.tap = newTap(stream)
	gone := exitOf(p)
	go func() {
		select {
		case <-gone:
			d.tap.rouse()
		case <-d.done:
		}
	}()
	go func() {
		defer close(d.done)
		defer d.tap.end()
		dec := &decoder{}
		defer func() { output.add(dec.finish()) }()
		buf := make([]byte, 4096)
		idle := 0
		for !d.stopped.Load() {
			var n int
			var ready bool
			var err error
			if d.tap.isRoused() {
				n, ready, err = d.tap.within(buf, 100*time.Millisecond)
			} else {
				n, ready, err = d.tap.wait(buf)
			}
			if err != nil {
				return
			}
			if ready {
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
