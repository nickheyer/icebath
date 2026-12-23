package logs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/logx"
)

// Point is where a follow of one log path goes on: a byte offset in a file of the path's rotation chain, which is the file at the path and
// its rotated older files, with the mark that names that file and the line the offset follows. A point with no mark at offset zero is the
// start of the chain, before every record its files hold. A point with no mark past zero is a byte offset in the file at the path,
// whatever file that is.
type Point struct {
	Offset int64
	Mark   string
}

// A mark is three hashes in hex, markPart digits each: of the first line of the file the point is in, of the line the offset follows,
// and of the first line of the file rotated before it, which is empty when there is none. A first line is hashed to its first markSpan
// bytes and to the bytes before the offset, the line before the offset to its last markSpan bytes.
const (
	markSpan = 4 << 10
	markPart = 16
)

// Valid reports whether a follow can start from p: an offset that is not negative, with a mark Follow or Tail made or with none. No mark
// is made at offset zero.
func (p Point) Valid() bool {
	if p.Mark == "" {
		return p.Offset >= 0
	}
	if p.Offset <= 0 || len(p.Mark) != 3*markPart {
		return false
	}
	return !strings.ContainsFunc(p.Mark, func(r rune) bool { return (r < '0' || r > '9') && (r < 'a' || r > 'f') })
}

// part returns the hex digits of the hash of line that make one part of a mark.
func part(line []byte) string {
	sum := sha256.Sum256(line)
	return hex.EncodeToString(sum[:markPart/2])
}

// short reports whether err says a file held fewer bytes than were asked of it.
func short(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// firstLine returns the first line of f, line break included, to its first markSpan bytes and to the bytes before limit.
func firstLine(f io.ReaderAt, limit int64) ([]byte, error) {
	data := make([]byte, min(max(limit, 0), markSpan))
	n, err := f.ReadAt(data, 0)
	if err != nil && !short(err) {
		return nil, err
	}
	data = data[:n]
	if at := bytes.IndexByte(data, '\n'); at >= 0 {
		data = data[:at+1]
	}
	return data, nil
}

// lastLine returns the line that ends at offset in f, line break included, to its last markSpan bytes. It fails with io.ErrUnexpectedEOF
// when f is shorter than offset.
func lastLine(f io.ReaderAt, offset int64) ([]byte, error) {
	start := max(offset-markSpan, 0)
	data := make([]byte, offset-start)
	if n, err := f.ReadAt(data, start); n < len(data) {
		if err == nil || errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	if len(data) > 1 {
		if at := bytes.LastIndexByte(data[:len(data)-1], '\n'); at >= 0 {
			data = data[at+1:]
		}
	}
	return data, nil
}

// markAt returns the mark of offset, which is past zero, in f, whose rotated predecessor begins with prior.
func markAt(f io.ReaderAt, offset int64, prior []byte) (string, error) {
	first, err := firstLine(f, offset)
	if err != nil {
		return "", err
	}
	last, err := lastLine(f, offset)
	if err != nil {
		return "", err
	}
	return part(first) + part(last) + part(prior), nil
}

// link is one file of the rotation chain of a log path, held open so that a rotation that renames it changes nothing for its reader.
type link struct {
	f    *os.File
	name string
	// at and size are what the file was when it was opened, and live is set for the file at the path
	at   os.FileInfo
	size int64
	live bool
}

// closeLinks closes the file of every link.
func closeLinks(links []link) {
	for _, l := range links {
		l.f.Close()
	}
}

// chainTries bounds how often openChain starts again because a file moved while it opened the chain.
const chainTries = 5

// openChain opens the file at path and up to older of its rotated older files, newest first. It starts again when a file moved while they
// were being opened, so that the files it returns are one chain. A file that does not exist is left out, so the file at the path is first
// only when it exists.
func openChain(path string, older int) []link {
	for try := 1; ; try++ {
		links := chainOnce(path, older)
		if try == chainTries || still(links) {
			return links
		}
		closeLinks(links)
	}
}

// chainOnce opens the files of the rotation chain of path once, newest first.
func chainOnce(path string, older int) []link {
	var links []link
	for i, name := range append([]string{path}, logx.Older(path, older)...) {
		f, err := logx.Open(name)
		if err != nil {
			continue
		}
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			f.Close()
			continue
		}
		links = append(links, link{f: f, name: name, at: info, size: info.Size(), live: i == 0})
	}
	return links
}

// still reports whether every file of links is still at the name it was opened by.
func still(links []link) bool {
	for _, l := range links {
		if now, err := os.Stat(l.name); err != nil || !os.SameFile(now, l.at) {
			return false
		}
	}
	return true
}

// endOf returns the point after every record of the newest file of links, newest first, that holds any, or the start of the chain when
// none does.
func endOf(links []link) (Point, error) {
	for i, l := range links {
		if l.size == 0 {
			continue
		}
		var prior []byte
		if i+1 < len(links) {
			var err error
			if prior, err = firstLine(links[i+1].f, links[i+1].size); err != nil {
				return Point{}, err
			}
		}
		mark, err := markAt(l.f, l.size, prior)
		return Point{Offset: l.size, Mark: mark}, err
	}
	return Point{}, nil
}

// settled is how long a log file stays unwritten before a last line that no line break ends counts as a whole record.
const settled = 2 * time.Second

// carryBack bounds the bytes read back from an offset to find the line it follows or the record the lines after it continue.
const carryBack = 64 << 10

// settledEnd returns where reading l up to its end stops: at its end, or at the start of a last line that no line break ends while the
// file grew within settled.
func settledEnd(l link) int64 {
	if l.size == 0 || time.Since(l.at.ModTime()) >= settled {
		return l.size
	}
	start := max(l.size-carryBack, 0)
	data := make([]byte, l.size-start)
	if n, _ := l.f.ReadAt(data, start); n < len(data) {
		return l.size
	}
	if at := bytes.LastIndexByte(data, '\n'); at >= 0 {
		return start + int64(at) + 1
	}
	if start == 0 {
		return 0
	}
	return l.size
}

// blankFirst returns the length of the first line of l, line break included, when it holds nothing but spaces, and zero otherwise.
func blankFirst(l link) (int64, error) {
	data := make([]byte, min(l.size, markSpan))
	n, err := l.f.ReadAt(data, 0)
	if err != nil && !short(err) {
		return 0, err
	}
	data = data[:n]
	at := bytes.IndexByte(data, '\n')
	if at < 0 || len(bytes.Trim(data[:at], " ")) > 0 {
		return 0, nil
	}
	return int64(at) + 1, nil
}

// locate returns the index in links, newest first, of the file that holds p, which has a mark, and the offset in it to go on from. A
// point that no file holds any more goes on after the file rotated before the point's file, or from the start of the chain when that one
// is gone too: what the chain holds then is newer than the point.
func locate(links []link, p Point) (int, int64, error) {
	if len(links) == 0 {
		return -1, 0, nil
	}
	want := p.Mark[:2*markPart]
	// The file the point was made in, at the same offset: the file at the path, or a rotated file that was renamed or copied whole.
	for i, l := range links {
		if l.size < p.Offset {
			continue
		}
		mark, err := markAt(l.f, p.Offset, nil)
		if err != nil && !short(err) {
			return 0, 0, err
		}
		if err == nil && mark[:2*markPart] == want {
			return i, p.Offset, nil
		}
	}
	// A rotation in place of a file held open (logx.Trim) copies the whole lines at its start into the older file and cuts them from the
	// front of the newer one, where what stays of them becomes one blank line. A point past the copy is in the newer file, as far in as the
	// copy fell short of it.
	for i := 0; i+1 < len(links); i++ {
		first, err := firstLine(links[i+1].f, p.Offset)
		if err != nil {
			return 0, 0, err
		}
		if part(first) != want[:markPart] {
			continue
		}
		blank, err := blankFirst(links[i])
		if err != nil {
			return 0, 0, err
		}
		// The copy ends with a line break of its own when the rotation cut a long run that had none.
		for _, added := range []int64{0, 1} {
			offset := p.Offset - (links[i+1].size - added) + blank
			if offset <= blank || offset > links[i].size {
				continue
			}
			last, err := lastLine(links[i].f, offset)
			if err != nil && !short(err) {
				return 0, 0, err
			}
			if err == nil && part(last) == want[markPart:] {
				return i, offset, nil
			}
		}
	}
	// The point's file is gone: whatever the chain holds after the file rotated before it is newer than the point. Files that begin as the
	// point's file did tell no predecessor apart, and of several that begin as the predecessor did the oldest is taken, so nothing newer
	// than the point is skipped.
	prior := p.Mark[2*markPart:]
	if prior == want[:markPart] {
		return len(links) - 1, 0, nil
	}
	for i := len(links) - 1; i >= 0; i-- {
		if links[i].size == 0 {
			continue
		}
		first, err := firstLine(links[i].f, links[i].size)
		if err != nil {
			return 0, 0, err
		}
		if part(first) == prior {
			return i, links[i].size, nil
		}
	}
	return len(links) - 1, 0, nil
}

// How often a follow looks for new records, and how often at most it sends a response with no records when the filter left out every
// record it read since the last one.
const (
	followEvery = 300 * time.Millisecond
	restEvery   = 10 * time.Second
)

// readMost bounds the bytes one look reads from one log path, so a follow that catches up sends what it reads in parts, and lineMost the
// bytes of a line that no line break ends before it counts as a whole record.
const (
	readMost = 256 << 10
	lineMost = 1 << 20
)

// lastKept is the number of trailing bytes remembered before f.offset to detect file truncation and rewrite.
const lastKept = 64

// Follow sends the records that reach the logs at paths after points, one point for each path, as they are written, until ctx ends or send
// fails. A path with no point starts at the end of its file. The first send carries no records, and each send carries the point of every
// path after the records it sends: a follow started again from the points of the last send it made gets every later record once, also
// when files rotated in between. While the filter leaves out what is read, a send with no records moves the points on at most every
// restEvery.
func Follow(ctx context.Context, paths []string, keep int, points []Point, filter Filter,
	send func(records []Record, points []Point) error) error {
	followers := make([]*follower, 0, len(paths))
	defer func() {
		for _, f := range followers {
			f.drop()
		}
	}()
	for i, at := range paths {
		f := &follower{path: at, keep: max(keep, 0), filter: filter}
		followers = append(followers, f)
		var err error
		if i < len(points) {
			err = f.resume(points[i])
		} else {
			err = f.fresh()
		}
		if err != nil {
			return err
		}
	}
	where := func() []Point {
		out := make([]Point, len(followers))
		for i, f := range followers {
			out[i] = f.point
		}
		return out
	}
	sent := where()
	if err := send(nil, sent); err != nil {
		return err
	}
	told := time.Now()
	tick := time.NewTicker(followEvery)
	defer tick.Stop()
	for {
		var found []Record
		more := false
		for _, f := range followers {
			records, again, err := f.poll()
			if err != nil {
				return err
			}
			found, more = append(found, records...), more || again
		}
		now := where()
		if len(found) > 0 || !slices.Equal(now, sent) && time.Since(told) >= restEvery {
			if len(followers) > 1 {
				slices.SortStableFunc(found, func(a, b Record) int { return a.Time.Compare(b.Time) })
			}
			if err := send(found, now); err != nil {
				return err
			}
			sent, told = now, time.Now()
		}
		if more {
			if ctx.Err() != nil {
				return nil
			}
			continue
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// follower reads one log path for Follow: what its rotation chain holds after a point, then the file at the path as it grows and as it
// rotates.
type follower struct {
	path   string
	keep   int
	filter Filter
	// queue holds the files to read once f was read to its end, oldest first: the newer rotated files of a resume, and last the file at
	// the path when it was opened with them
	queue []link
	// f is the file read now, from offset, at is what it was when opened, and live is set when it was opened as the file at the path
	f      *os.File
	at     os.FileInfo
	live   bool
	offset int64
	// last holds the bytes before offset that tell a rewrite of f from growth, and pending the start of a line not ended yet
	last, pending []byte
	// grew is when f last had bytes to read
	grew time.Time
	// started is set once a line that starts a record was read, and carry while the lines that continue it pass the filter
	started, carry bool
	// prior is the first line of the file rotated before f, nil when there is none
	prior []byte
	// point is where a follow goes on once what was read was sent, and marked the offset in f it names, or -1 while the point is the end
	// of a file before f
	point  Point
	marked int64
}

// fresh makes f start at the end of the file at the path, or at the start of a file that appears there.
func (f *follower) fresh() error {
	links := openChain(f.path, 2)
	switch {
	case len(links) == 0:
		return f.take(nil, -1, 0)
	case links[0].live:
		return f.take(links, 0, settledEnd(links[0]))
	}
	// The newest rotated file, read from its end: the file that appears at the path is read from its start.
	return f.take(links, 0, links[0].size)
}

// resume makes f go on after p: in the file of the rotation chain that holds p, then in each newer one, then in the file at the path.
func (f *follower) resume(p Point) error {
	f.drop()
	links := openChain(f.path, f.keep)
	at, offset := len(links)-1, int64(0)
	switch {
	case len(links) == 0:
	case p.Mark != "":
		var err error
		if at, offset, err = locate(links, p); err != nil {
			closeLinks(links)
			return err
		}
	case p.Offset == 0:
		// The start of the chain: every file from its start, the oldest first.
	case !links[0].live:
		// An offset in a file at the path when none is there: the file that appears is read from its start.
		at, offset = 0, links[0].size
	case p.Offset <= links[0].size:
		at, offset = 0, p.Offset
	default:
		// A file at the path smaller than the offset is not the file the offset was taken in.
		at, offset = 0, 0
	}
	return f.take(links, at, offset)
}

// take makes f read links[at] from offset, then each newer link, closes the older links, and sets the point f starts from. With no link f
// reads the file at the path from its start once one is there.
func (f *follower) take(links []link, at int, offset int64) error {
	f.queue, f.prior, f.point, f.started, f.carry = nil, nil, Point{}, false, false
	f.use(link{}, 0)
	f.f = nil
	if at < 0 {
		closeLinks(links)
		return nil
	}
	err := f.from(links, at, offset)
	if err != nil {
		closeLinks(links[:at+1])
		f.queue, f.f = nil, nil
	}
	closeLinks(links[at+1:])
	return err
}

// from is take once links[at] is known to exist.
func (f *follower) from(links []link, at int, offset int64) error {
	if at+1 < len(links) {
		older := links[at+1]
		prior, err := firstLine(older.f, older.size)
		if err != nil {
			return err
		}
		if f.point, err = endOf(links[at+1:]); err != nil {
			return err
		}
		f.prior = prior
	}
	for i := at - 1; i >= 0; i-- {
		f.queue = append(f.queue, links[i])
	}
	f.use(links[at], offset)
	if offset == 0 {
		return nil
	}
	f.last = make([]byte, min(offset, lastKept))
	if n, err := f.f.ReadAt(f.last, offset-int64(len(f.last))); n < len(f.last) {
		if err == nil || errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return err
	}
	var err error
	if f.started, f.carry, err = f.carried(offset); err != nil {
		return err
	}
	mark, err := markAt(f.f, offset, f.prior)
	if err != nil {
		return err
	}
	f.point, f.marked = Point{Offset: offset, Mark: mark}, offset
	return nil
}

// use makes f read l from offset, with no line begun before it.
func (f *follower) use(l link, offset int64) {
	f.f, f.at, f.live, f.offset = l.f, l.at, l.live, offset
	f.last, f.pending, f.grew, f.marked = nil, nil, time.Now(), -1
}

// carried reports whether a line that starts a record comes before offset in f, and whether the last such line passes the filter, so the
// lines after offset that continue its record are kept or left out with it.
func (f *follower) carried(offset int64) (started, carry bool, err error) {
	start := max(offset-carryBack, 0)
	data := make([]byte, offset-start)
	if n, err := f.f.ReadAt(data, start); n < len(data) {
		if err == nil || errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return false, false, err
	}
	lines := strings.Split(string(data), "\n")
	if start > 0 {
		// The first line may begin before start.
		lines = lines[1:]
	}
	for _, line := range slices.Backward(lines) {
		if record, starts := Parse(strings.ToValidUTF8(strings.TrimSuffix(line, "\r"), "�")); starts {
			return true, f.filter.Pass(record), nil
		}
	}
	return false, false, nil
}

// next makes f read the next file of the queue, or the file at the path from its start once the queue is empty. It reports false when
// there is no file to read yet.
func (f *follower) next() bool {
	if len(f.queue) > 0 {
		l := f.queue[0]
		f.queue = f.queue[1:]
		f.use(l, 0)
		return true
	}
	opened, err := logx.Open(f.path)
	if err != nil {
		return false
	}
	info, err := opened.Stat()
	if err != nil || !info.Mode().IsRegular() {
		opened.Close()
		return false
	}
	f.use(link{f: opened, name: f.path, at: info, size: info.Size(), live: true}, 0)
	return true
}

// finish closes f, which was read to its end, so the next file goes on from it.
func (f *follower) finish() error {
	if f.offset > 0 {
		prior, err := firstLine(f.f, f.offset)
		if err != nil {
			return err
		}
		f.prior = prior
	}
	f.f.Close()
	f.f = nil
	return nil
}

// drop closes every file f holds.
func (f *follower) drop() {
	if f.f != nil {
		f.f.Close()
		f.f = nil
	}
	closeLinks(f.queue)
	f.queue = nil
}

// movesMost bounds how often one look starts a follower again from its point because the file at the path changed under it.
const movesMost = 2

// poll returns the records that pass the filter among the lines written since the last look, at most readMost bytes of them, and whether
// more is waiting.
func (f *follower) poll() ([]Record, bool, error) {
	var out []Record
	budget := readMost
	for moves := 0; ; {
		if f.f == nil && !f.next() {
			return out, false, nil
		}
		if f.live && moves < movesMost && f.moved() {
			// The file at the path rotated or changed under f: what follows f's point is in the rotated files and in the new file.
			moves++
			if err := f.resume(f.point); err != nil {
				return nil, false, err
			}
			continue
		}
		records, n, err := f.read(budget, !f.live)
		if err != nil {
			return nil, false, err
		}
		out = append(out, records...)
		if budget -= n; budget <= 0 {
			return out, true, nil
		}
		if f.live {
			return out, false, nil
		}
		// A rotated file grows no more: once it was read to its end, the next file goes on from it.
		if err := f.finish(); err != nil {
			return nil, false, err
		}
	}
}

// moved reports whether the file at the path is another file than f, or f shrank or changed before offset.
func (f *follower) moved() bool {
	if now, err := os.Stat(f.path); err == nil && !os.SameFile(now, f.at) {
		return true
	}
	info, err := f.f.Stat()
	return err == nil && info.Size() < f.offset || !f.holds()
}

// holds verifies the bytes immediately preceding f.offset match f.last to detect truncation followed by new writes.
func (f *follower) holds() bool {
	if len(f.last) == 0 {
		return true
	}
	start := f.offset - int64(len(f.last))
	if start < 0 {
		return false
	}
	now := make([]byte, len(f.last))
	n, err := f.f.ReadAt(now, start)
	return n == len(now) && (err == nil || errors.Is(err, io.EOF)) && bytes.Equal(now, f.last)
}

// read reads at most most bytes of f after offset and returns the records that pass the filter among the lines they complete, with the
// number of bytes read, and moves the point past those lines. A last line that no line break ends counts as whole at the end of a final
// file, once its file has not grown for settled, or once it reached lineMost bytes.
func (f *follower) read(most int, final bool) ([]Record, int, error) {
	info, err := f.f.Stat()
	if err != nil {
		return nil, 0, err
	}
	var data []byte
	if size := info.Size(); size > f.offset {
		data = make([]byte, min(size-f.offset, int64(most)))
		n, err := f.f.ReadAt(data, f.offset)
		if n < len(data) && err != nil && !errors.Is(err, io.EOF) {
			return nil, 0, err
		}
		data = data[:n]
	}
	if len(data) > 0 {
		f.offset += int64(len(data))
		last := append(f.last, data...)
		f.last = slices.Clone(last[max(len(last)-lastKept, 0):])
		f.grew = time.Now()
	}
	lines := append(f.pending, data...)
	cut := bytes.LastIndexByte(lines, '\n') + 1
	whole := f.offset >= info.Size() && (final || time.Since(f.grew) >= settled)
	if cut < len(lines) && (whole || len(lines)-cut >= lineMost) {
		cut = len(lines)
	}
	f.pending = slices.Clone(lines[cut:])
	records := f.lines(lines[:cut])
	if boundary := f.offset - int64(len(f.pending)); boundary > 0 && boundary != f.marked {
		mark, err := markAt(f.f, boundary, f.prior)
		if err != nil {
			return nil, 0, err
		}
		f.point, f.marked = Point{Offset: boundary, Mark: mark}, boundary
	}
	return records, len(data), nil
}

// lines returns the records among the lines of data that pass the filter. A line that continues a record is kept with the line that
// started it, and a line that continues none passes on its own when no level or time narrows the follow.
func (f *follower) lines(data []byte) []Record {
	var out []Record
	for _, line := range strings.Split(strings.ToValidUTF8(string(data), "�"), "\n") {
		if line = strings.TrimSuffix(line, "\r"); strings.TrimSpace(line) == "" {
			continue
		}
		record, starts := Parse(line)
		keep := false
		switch {
		case starts:
			f.started, f.carry = true, f.filter.Pass(record)
			keep = f.carry
		case f.started:
			keep = f.carry
		default:
			keep = f.filter.Level == "" && f.filter.Since.IsZero() && f.filter.Pass(record)
		}
		if keep {
			out = append(out, record)
		}
	}
	return out
}
