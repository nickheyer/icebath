package skills

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// syncedFormat names the layout of the synced record, so a record laid out any other way is never read as one.
const syncedFormat = "icebath bundled skills synced 1"

// witness collects what one sync observed on disk, each observation taken no later than the decision it fed. Given the build, the
// profile folders, the shipped sources and the external skill folders, a sync decides from these observations alone, so a later sync that
// reads every observation the same takes the same path and makes the same decisions.
type witness struct {
	// Whether each path existed, following links
	there map[string]bool
	// Whether each path resolved to a folder
	folders map[string]bool
	// Version stamp of each file whose content a decision read, taken before the read
	versions map[string]string
	// Walk of each skills folder a decision listed
	walks map[string]folderWalk
	// Digest of the entry fingerprint of each skill folder whose content a decision hashed
	prints map[string]string
	// False once an observation is unsettled or unreadable, or differs from an earlier observation of the same path
	whole bool
}

// newWitness returns a witness that has observed nothing yet.
func newWitness() *witness {
	return &witness{there: map[string]bool{}, folders: map[string]bool{}, versions: map[string]string{}, walks: map[string]folderWalk{},
		prints: map[string]string{}, whole: true}
}

// noteIn records value for key in notes, marking the observations untrusted when key already holds another value.
func noteIn[V comparable](w *witness, notes map[string]V, key string, value V) {
	if last, ok := notes[key]; ok && last != value {
		w.whole = false
	}
	notes[key] = value
}

// exists reports whether p exists, following links, and notes the answer.
func (w *witness) exists(p string) bool {
	there := fsx.Exists(p)
	if w != nil {
		noteIn(w, w.there, p, there)
	}
	return there
}

// isDir reports whether p resolves to a folder and notes the answer.
func (w *witness) isDir(p string) bool {
	folder := fsx.IsDir(p)
	if w != nil {
		noteIn(w, w.folders, p, folder)
	}
	return folder
}

// reading notes the version of file p right before a decision reads it, returning the version.
func (w *witness) reading(p string) string {
	if w == nil {
		return ""
	}
	version, settled := fsx.Settled(p)
	w.whole = w.whole && settled
	noteIn(w, w.versions, p, version)
	return version
}

// failed marks the observations untrusted after a read failed in a way a later read might not.
func (w *witness) failed() {
	if w != nil {
		w.whole = false
	}
}

// walked returns the walk of skills folder dir and notes it. A later walk of the same folder in one sync that saw anything else means the
// folder changed while the sync ran.
func (w *witness) walked(dir string) folderWalk {
	walk := skillWalk(dir)
	if w != nil {
		if last, ok := w.walks[dir]; ok && !last.same(walk) || !walk.settled || walk.failed {
			w.whole = false
		}
		w.walks[dir] = walk
	}
	return walk
}

// named returns the name skillMD declares, or fallback, noting the file's version before it is read. A file that exists but cannot be
// read leaves the observations untrusted.
func (w *witness) named(skillMD, fallback string) string {
	version := w.reading(skillMD)
	file, ok := readSkill(skillMD)
	if !ok && version != "" {
		w.failed()
	}
	if ok && file.name != "" {
		return file.name
	}
	return fallback
}

// hashed returns the content digest of skill folder dir, noting the entry fingerprint it is taken under.
func (w *witness) hashed(dir string) string {
	mark, settled, whole := fingerprint(dir)
	digest, read := digestUnder(dir, mark, settled, false)
	w.printed(dir, mark, settled && whole && read)
	return digest
}

// pristine reports whether skill folder dir matches origin, either directly or including runtime caches from older copies, noting the
// entry fingerprint the comparison is taken under.
func (w *witness) pristine(dir, origin string) bool {
	if origin == "" {
		return false
	}
	mark, settled, whole := fingerprint(dir)
	digest, read := digestUnder(dir, mark, settled, false)
	same := digest == origin
	if !same {
		var also bool
		digest, also = digestUnder(dir, mark, settled, true)
		same, read = digest == origin, read && also
	}
	w.printed(dir, mark, settled && whole && read)
	return same
}

// printed notes the entry fingerprint mark of a hashed skill folder, and whether the hash read the folder whole under a settled mark.
func (w *witness) printed(dir, mark string, ok bool) {
	if w == nil {
		return
	}
	w.whole = w.whole && ok
	noteIn(w, w.prints, dir, digestOf(mark))
}

// lockRead notes a hub lock read that failed. Content that does not decode fails the same way every time, while any other failure might
// not repeat, which leaves the observations untrusted.
func (w *witness) lockRead(err error) {
	var syntax *json.SyntaxError
	var typed *json.UnmarshalTypeError
	if err != nil && !errors.As(err, &syntax) && !errors.As(err, &typed) {
		w.failed()
	}
}

// holds reports whether every observation still reads the same on disk.
func (w *witness) holds() bool {
	for p, there := range w.there {
		if fsx.Exists(p) != there {
			return false
		}
	}
	for p, folder := range w.folders {
		if fsx.IsDir(p) != folder {
			return false
		}
	}
	for p, version := range w.versions {
		if fsx.Version(p) != version {
			return false
		}
	}
	for _, walk := range w.walks {
		if !walk.still() {
			return false
		}
	}
	for dir, want := range w.prints {
		if mark, _, _ := fingerprint(dir); digestOf(mark) != want {
			return false
		}
	}
	return true
}

// digestOf returns the hex SHA-256 digest of text.
func digestOf(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// lastSync is the record of the last sync that changed nothing: a digest of what it ran under, how many built-in skills it shipped, and
// what it observed.
type lastSync struct {
	head    string
	shipped int
	seen    *witness
}

// encode lays the record out as NUL-separated fields closed by a digest of them, so a damaged or cut record never reads as whole.
func (r lastSync) encode() []byte {
	w := r.seen
	fields := []string{syncedFormat, r.head, strconv.Itoa(r.shipped)}
	fields = appendNotes(fields, w.there, flag)
	fields = appendNotes(fields, w.folders, flag)
	fields = appendNotes(fields, w.versions, func(version string) string { return version })
	fields = appendNotes(fields, w.prints, func(digest string) string { return digest })
	fields = append(fields, strconv.Itoa(len(w.walks)))
	for _, dir := range slices.Sorted(maps.Keys(w.walks)) {
		walk := w.walks[dir]
		fields = append(fields, walk.dir, walk.root, strconv.Itoa(len(walk.folders)))
		for _, f := range walk.folders {
			fields = append(fields, f.path, f.version, f.listing)
		}
		fields = append(fields, strconv.Itoa(len(walk.links)))
		for _, l := range walk.links {
			fields = append(fields, l.path, l.real, flag(l.dir), flag(l.symlink))
		}
	}
	body := strings.Join(fields, "\x00")
	return []byte(body + "\x00" + digestOf(body))
}

// appendNotes appends the count of notes, then each path with its value in path order.
func appendNotes[V any](fields []string, notes map[string]V, text func(V) string) []string {
	fields = append(fields, strconv.Itoa(len(notes)))
	for _, p := range slices.Sorted(maps.Keys(notes)) {
		fields = append(fields, p, text(notes[p]))
	}
	return fields
}

// flag writes a boolean as one character.
func flag(on bool) string {
	if on {
		return "1"
	}
	return "0"
}

// cursor reads a record's fields in order, noting any field that is missing or malformed.
type cursor struct {
	fields []string
	at     int
	bad    bool
}

// next returns the next field.
func (c *cursor) next() string {
	if c.at >= len(c.fields) {
		c.bad = true
		return ""
	}
	c.at++
	return c.fields[c.at-1]
}

// number returns the next field as a count that is not negative.
func (c *cursor) number() int {
	n, err := strconv.Atoi(c.next())
	if err != nil || n < 0 {
		c.bad = true
		return 0
	}
	return n
}

// count returns the next field as the count of entries that follow, which can never exceed the fields left.
func (c *cursor) count() int {
	n := c.number()
	if n > len(c.fields)-c.at {
		c.bad = true
		return 0
	}
	return n
}

// flag returns the next field as a boolean written by flag.
func (c *cursor) flag() bool {
	switch c.next() {
	case "1":
		return true
	case "0":
		return false
	}
	c.bad = true
	return false
}

// readSynced reads a record written by encode, reporting false when it is damaged, cut short, or laid out another way.
func readSynced(data []byte) (lastSync, bool) {
	text := string(data)
	at := strings.LastIndexByte(text, 0)
	if at < 0 || text[at+1:] != digestOf(text[:at]) {
		return lastSync{}, false
	}
	c := &cursor{fields: strings.Split(text[:at], "\x00")}
	if c.next() != syncedFormat {
		return lastSync{}, false
	}
	r := lastSync{head: c.next(), shipped: c.number(), seen: newWitness()}
	for range c.count() {
		p := c.next()
		r.seen.there[p] = c.flag()
	}
	for range c.count() {
		p := c.next()
		r.seen.folders[p] = c.flag()
	}
	for range c.count() {
		p := c.next()
		r.seen.versions[p] = c.next()
	}
	for range c.count() {
		p := c.next()
		r.seen.prints[p] = c.next()
	}
	for range c.count() {
		walk := folderWalk{dir: c.next(), root: c.next()}
		for range c.count() {
			walk.folders = append(walk.folders, folderTime{path: c.next(), version: c.next(), listing: c.next()})
		}
		for range c.count() {
			walk.links = append(walk.links, linkKind{path: c.next(), real: c.next(), dir: c.flag(), symlink: c.flag()})
		}
		r.seen.walks[walk.dir] = walk
	}
	if c.bad || c.at != len(c.fields) {
		return lastSync{}, false
	}
	return r, true
}

// build identifies the running program by its build settings and its executable's identity stamp, read the first time a sync record is
// compared or written, so a record another build or another binary wrote never passes for a record this program wrote. It is empty when
// the executable cannot be read.
var build = sync.OnceValue(func() string {
	program := running()
	if program == "" {
		return ""
	}
	var b strings.Builder
	if info, ok := debug.ReadBuildInfo(); ok {
		b.WriteString(info.GoVersion + "\x00" + info.Main.Path + "\x00" + info.Main.Version + "\x00" + info.Main.Sum)
		for _, setting := range info.Settings {
			b.WriteString("\x00" + setting.Key + "=" + setting.Value)
		}
	}
	return b.String() + "\x00" + program
})

// contentMark tells the content of a source apart: the size and checksums of an embedded archive, or a digest of the entry fingerprint of
// a folder, which must be settled and fully listed. Any other source has no mark.
func contentMark(source Source) (string, bool) {
	if mark, ok := ArchiveMark(source.Files); ok {
		return mark, true
	}
	if source.Dir == "" {
		return "", false
	}
	mark, settled, whole := fingerprint(source.Dir)
	return digestOf(mark), settled && whole
}

// head digests what a sync runs under apart from the disk it observes: the build, the profile folders, each seeded and offered source
// with a mark of its content, and the external skill folders. It reports false when the build or a source has no mark that tells it
// apart.
func (s *Scope) head(seeded, offered []Source, external []string) (string, bool) {
	program := build()
	if program == "" {
		return "", false
	}
	h := sha256.New()
	field(h, "format", syncedFormat)
	field(h, "build", program)
	field(h, "home", s.Home())
	field(h, "dir", s.Dir())
	marked := func(kind string, sources []Source) bool {
		for _, source := range sources {
			mark, ok := contentMark(source)
			if !ok {
				return false
			}
			field(h, kind, source.Name, source.Dir, mark)
		}
		return true
	}
	if !marked("seeded", seeded) || !marked("offered", offered) {
		return "", false
	}
	field(h, "external", external...)
	return hex.EncodeToString(h.Sum(nil)), true
}

// sources returns the registered seeded and offered skill sources in registration order, without asking registrants that ship neither.
func (s *Scope) sources() (seeded, offered []Source) {
	for _, source := range s.registry.sourcesOf(s.Config, Seeded, Offered) {
		switch source.Kind {
		case Seeded:
			seeded = append(seeded, source)
		case Offered:
			offered = append(offered, source)
		}
	}
	return seeded, offered
}

func (s *Scope) syncedPath() string { return filepath.Join(s.Dir(), syncedRecord) }

// unmoved reports whether the record of the last sync that changed nothing still holds: the build, profile folders, shipped sources and
// external skill folders are the same, and every observation reads the same on disk, so a sync would change nothing either. A done
// context fails the way the sync it stands in for fails.
func (s *Scope) unmoved(ctx context.Context) (bool, error) {
	// Copies a stopped run left partway wait for the sync to put them right.
	if fsx.Lexists(s.copyingPath()) {
		return false, nil
	}
	data, err := os.ReadFile(s.syncedPath())
	if err != nil {
		return false, nil
	}
	last, ok := readSynced(data)
	if !ok {
		return false, nil
	}
	seeded, offered := s.sources()
	if len(seeded) == 0 {
		return false, nil
	}
	if head, ok := s.head(seeded, offered, s.External()); !ok || head != last.head || !last.seen.holds() {
		return false, nil
	}
	if last.shipped > 0 {
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
	return true, nil
}

// keepSynced writes record as the record of the last sync that changed nothing when quiet, and otherwise removes any earlier record, so
// the next start syncs without first checking a record that does not describe the profile. Neither failure changes what the sync did,
// so both are only logged.
func (s *Scope) keepSynced(record lastSync, quiet bool) {
	path := s.syncedPath()
	if !quiet {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Debug().Str("path", path).Err(err).Msg("skills: failed to remove the sync record")
		}
		return
	}
	if err := fsx.Replace(path, record.encode(), 0o644); err != nil {
		log.Debug().Str("path", path).Err(err).Msg("skills: failed to write the sync record")
	}
}
