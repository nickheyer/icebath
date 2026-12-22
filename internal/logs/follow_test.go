package logs

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// numbered is the JSON record line of record n.
func numbered(n int) string {
	at := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC).Add(time.Duration(n) * time.Second).Format(time.RFC3339)
	return `{"level":"info","time":"` + at + `","message":"record ` + strconv.Itoa(n) + `"}` + "\n"
}

// numbers returns the lines of the records from up to before to.
func numbers(from, to int) string {
	var b strings.Builder
	for n := from; n < to; n++ {
		b.WriteString(numbered(n))
	}
	return b.String()
}

// appended adds text to the end of the file at path, making it when it is missing.
func appended(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// renamed moves the file at from to to, as a rotation by rename does.
func renamed(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}

// endOfLog returns the point Tail gives after the last record of the log at path.
func endOfLog(t *testing.T, path string, keep int) Point {
	t.Helper()
	read, err := Tail(t.Context(), []string{path}, keep, false, Filter{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if !read.Ends[0].Valid() || read.Ends[0].Mark == "" {
		t.Fatalf("Tail gave the point %+v, want an offset with a mark", read.Ends[0])
	}
	return read.Ends[0]
}

// delivery is one send of a follow.
type delivery struct {
	records []Record
	points  []Point
}

// followed is a follow running in the background for a test.
type followed struct {
	t    *testing.T
	sent chan delivery
	stop context.CancelFunc
	done chan error
	// got holds the numbers of the records sent so far, and points the points of the last send
	got    []int
	points []Point
}

// follow starts Follow on paths from points, or from the end of every file with none, and waits for its first send.
func follow(t *testing.T, paths []string, keep int, points []Point) *followed {
	t.Helper()
	ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
	f := &followed{t: t, sent: make(chan delivery), stop: stop, done: make(chan error, 1)}
	go func() {
		f.done <- Follow(ctx, paths, keep, points, Filter{}, func(records []Record, points []Point) error {
			select {
			case f.sent <- delivery{records: slices.Clone(records), points: slices.Clone(points)}:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	t.Cleanup(f.end)
	first := f.next()
	if len(first.records) != 0 {
		t.Errorf("the first send of a follow carried %d records, want none", len(first.records))
	}
	return f
}

// next returns the next send of the follow.
func (f *followed) next() delivery {
	f.t.Helper()
	select {
	case got := <-f.sent:
		for _, record := range got.records {
			n, err := strconv.Atoi(strings.TrimPrefix(record.Message, "record "))
			if err != nil {
				f.t.Fatalf("the follow sent a record that is not one the test wrote: %q", record.Text)
			}
			f.got = append(f.got, n)
		}
		f.points = got.points
		return got
	case err := <-f.done:
		f.t.Fatalf("the follow ended with %v before the test stopped it", err)
	}
	return delivery{}
}

// until takes sends until the record numbered last arrived.
func (f *followed) until(last int) {
	f.t.Helper()
	for len(f.got) == 0 || f.got[len(f.got)-1] < last {
		f.next()
	}
}

// end stops the follow and waits for it to return.
func (f *followed) end() {
	f.stop()
	if f.done != nil {
		<-f.done
		f.done = nil
	}
}

// want fails the test unless the follow sent the records from up to before to, each once and in order.
func (f *followed) want(from, to int) {
	f.t.Helper()
	var want []int
	for n := from; n < to; n++ {
		want = append(want, n)
	}
	if !slices.Equal(f.got, want) {
		f.t.Errorf("the follow sent records %v, want %v", f.got, want)
	}
}

// TestAFollowGoesOnIntoTheFileThatReplacedIt verifies that a follow under way reads the rest of a file that was renamed away, whether it
// read the last lines before the rotation or not, then the new file at the path.
func TestAFollowGoesOnIntoTheFileThatReplacedIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "probe.log")
	appended(t, path, numbers(0, 3))
	f := follow(t, []string{path}, 3, nil)
	appended(t, path, numbers(3, 5))
	f.until(4)
	appended(t, path, numbers(5, 6))
	renamed(t, path, path+".1")
	appended(t, path, numbers(6, 10))
	f.until(9)
	f.end()
	f.want(3, 10)
}

// TestAFollowResumesInTheFilesThatRotatedWhileNothingFollowed verifies that a point in a file that was renamed twice while nobody
// followed resumes in that file and goes on through the newer ones.
func TestAFollowResumesInTheFilesThatRotatedWhileNothingFollowed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "probe.log")
	appended(t, path, numbers(0, 10))
	point := endOfLog(t, path, 3)
	appended(t, path, numbers(10, 15))
	renamed(t, path, path+".1")
	appended(t, path, numbers(15, 20))
	renamed(t, path+".1", path+".2")
	renamed(t, path, path+".1")
	appended(t, path, numbers(20, 25))
	f := follow(t, []string{path}, 3, []Point{point})
	f.until(24)
	f.end()
	f.want(10, 25)

	// The points of the last send resume after everything it sent.
	appended(t, path, numbers(25, 27))
	again := follow(t, []string{path}, 3, f.points)
	again.until(26)
	again.end()
	again.want(25, 27)
}

// TestAFollowResumesAcrossARotationInPlace verifies the layout an in-place rotation of a file held open leaves (logx.Trim): the whole
// lines copied into the older file, cut from the front of the newer one, and what stayed of them a blank line. A point inside the copy
// resumes in the copy, and a point past it resumes in the newer file, as far in as the cut fell short of it.
func TestAFollowResumesAcrossARotationInPlace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "probe.log")
	appended(t, path, numbers(0, 15))
	inside := endOfLog(t, path, 3)
	appended(t, path, numbers(15, 19))
	past := endOfLog(t, path, 3)
	appended(t, path, numbers(19, 20))
	whole := numbers(0, 20)
	moved, cut := len(numbers(0, 18)), len(numbers(0, 5))
	if err := os.WriteFile(path+".1", []byte(whole[:moved]), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Repeat(" ", moved-cut-1)+"\n"+whole[moved:]), 0o600); err != nil {
		t.Fatal(err)
	}
	appended(t, path, numbers(20, 25))

	f := follow(t, []string{path}, 3, []Point{inside})
	f.until(24)
	f.end()
	f.want(15, 25)

	g := follow(t, []string{path}, 3, []Point{past})
	g.until(24)
	g.end()
	g.want(19, 25)
}

// TestAFollowResumesFromTheStartOfAnEmptiedFile verifies that a point in a file emptied in place with no older file kept goes on from the
// start of what the file holds now.
func TestAFollowResumesFromTheStartOfAnEmptiedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "probe.log")
	appended(t, path, numbers(0, 10))
	point := endOfLog(t, path, 0)
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	appended(t, path, numbers(10, 15))
	f := follow(t, []string{path}, 0, []Point{point})
	f.until(14)
	f.end()
	f.want(10, 15)
}

// TestAFollowSkipsTheFilesBeforeAFileThatWasRemoved verifies that a point in a file someone removed resumes after the file rotated before
// it, not from the start of the chain, so no record is sent twice.
func TestAFollowSkipsTheFilesBeforeAFileThatWasRemoved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "probe.log")
	appended(t, path, numbers(0, 5))
	renamed(t, path, path+".1")
	appended(t, path, numbers(5, 10))
	point := endOfLog(t, path, 3)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	appended(t, path, numbers(10, 15))
	f := follow(t, []string{path}, 3, []Point{point})
	f.until(14)
	f.end()
	f.want(10, 15)
}

// TestAFollowReadsEveryKeptFileWhenItsOwnFileIsGone verifies that a point in a file that rotated beyond the files kept resumes from the
// start of the oldest file kept: everything kept is newer than the point.
func TestAFollowReadsEveryKeptFileWhenItsOwnFileIsGone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "probe.log")
	appended(t, path, numbers(0, 5))
	point := endOfLog(t, path, 1)
	renamed(t, path, path+".1")
	appended(t, path, numbers(5, 10))
	renamed(t, path+".1", path+".2")
	renamed(t, path, path+".1")
	appended(t, path, numbers(10, 15))
	f := follow(t, []string{path}, 1, []Point{point})
	f.until(14)
	f.end()
	f.want(5, 15)
}

// TestAFollowFromTheStartReadsEveryKeptFile verifies that the point at the start of a chain, an offset of zero with no mark, reads every
// kept file from the oldest, and that a follow of a path with no file yet reads the file that appears there from its start.
func TestAFollowFromTheStartReadsEveryKeptFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "probe.log")
	appended(t, path, numbers(0, 5))
	renamed(t, path, path+".1")
	appended(t, path, numbers(5, 10))
	f := follow(t, []string{path}, 3, []Point{{}})
	f.until(9)
	f.end()
	f.want(0, 10)

	later := filepath.Join(dir, "later.log")
	g := follow(t, []string{later}, 3, nil)
	appended(t, later, numbers(0, 3))
	g.until(2)
	g.end()
	g.want(0, 3)
}

// TestTailEndsBeforeALineStillBeingWritten verifies that Tail leaves a last line that no line break ends to the follow while its file
// grows, and that the follow sends it whole once it ends.
func TestTailEndsBeforeALineStillBeingWritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "probe.log")
	line := numbered(3)
	appended(t, path, numbers(0, 3)+line[:20])
	read, err := Tail(t.Context(), []string{path}, 3, false, Filter{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(read.Records) != 3 || read.Ends[0].Offset != int64(len(numbers(0, 3))) {
		t.Fatalf("Tail read %d records and ends at %d, want 3 records and the end of the last whole line", len(read.Records),
			read.Ends[0].Offset)
	}
	f := follow(t, []string{path}, 3, read.Ends)
	appended(t, path, line[20:])
	f.until(3)
	f.end()
	f.want(3, 4)
}

// TestPointsAreValidAsMade verifies which points a follow accepts.
func TestPointsAreValidAsMade(t *testing.T) {
	mark := strings.Repeat("0123456789abcdef", 3)
	for _, c := range []struct {
		point Point
		valid bool
	}{
		{Point{}, true},
		{Point{Offset: 120}, true},
		{Point{Offset: 120, Mark: mark}, true},
		{Point{Offset: -1}, false},
		{Point{Offset: 0, Mark: mark}, false},
		{Point{Offset: 120, Mark: mark[1:]}, false},
		{Point{Offset: 120, Mark: strings.ToUpper(mark)}, false},
		{Point{Offset: 120, Mark: strings.Repeat("z", 48)}, false},
	} {
		if got := c.point.Valid(); got != c.valid {
			t.Errorf("%+v.Valid() = %t, want %t", c.point, got, c.valid)
		}
	}
}
