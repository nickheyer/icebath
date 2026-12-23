package approvals

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"io"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// tarCall holds the parsed flags, archive path, -C directory chains, -T list files, and positional operands for a tar/bsdtar invocation.
type tarCall struct {
	mode                    byte
	archive                 string
	absolute, remove, piped bool
	operands                []string
	// -C directory chains active at each operand and after the final argument, applied left to right.
	at   [][]string
	dirs []string
	// Files passed to -T / --files-from and the -C chains active at each one.
	lists  []string
	listAt [][]string
	// Number of leading path components stripped by --strip-components, and whether --transform/-s rewrites member names.
	strip   int
	renamed bool
	// Whether GNU tar's --one-top-level puts members inside a single directory, and its explicit name when supplied.
	topped bool
	top    string
}

// Long options of tar/bsdtar that take a separate value argument when written without `=`.
var tarLong = []string{"file", "directory", "files-from", "exclude-from", "exclude", "listed-incremental", "starting-file", "newer",
	"after-date", "newer-mtime", "tape-length", "label", "format", "use-compress-program", "owner", "group", "mode", "mtime", "transform",
	"xform", "strip-components", "blocking-factor", "record-size", "index-file", "info-script", "new-volume-script", "volno-file",
	"to-command", "rsh-command", "checkpoint-action", "cd"}

// tarLongName resolves a GNU or BSD tar long option name (or unique abbreviation) via shell.LongMatch, returning name unchanged if
// ambiguous or unrecognized.
func tarLongName(name string) string {
	if full, _, _, ok := shell.LongMatch("--"+name, shell.TarLongNames); ok {
		return full
	}
	return name
}

// readTar parses a tar or bsdtar command line, supporting traditional dashless first-word option clusters, short clusters, and GNU/BSD
// long options with unambiguous abbreviations.
func readTar(args []string) tarCall {
	var t tarCall
	apply := func(c byte, value string) {
		switch c {
		case 'c', 'r', 'u', 'A', 'x', 't', 'd':
			t.mode = c
		case 'P':
			t.absolute = true
		case 'O':
			t.piped = true
		case 'f':
			t.archive = value
		case 'C':
			t.dirs = append(slices.Clip(t.dirs), value)
		case 'T':
			t.lists, t.listAt = append(t.lists, value), append(t.listAt, t.dirs)
		}
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			for _, operand := range args[i+1:] {
				t.operands, t.at = append(t.operands, operand), append(t.at, t.dirs)
			}
			return t
		case i == 0 && arg != "" && arg[0] != '-':
			next := 1
			for _, c := range []byte(arg) {
				value := ""
				if strings.IndexByte(shell.TarValued, c) >= 0 && next < len(args) {
					value, next = args[next], next+1
				}
				apply(c, value)
			}
			i = next - 1
		case strings.HasPrefix(arg, "--"):
			name, value, eq := strings.Cut(arg[2:], "=")
			full := tarLongName(name)
			if !eq && slices.Contains(tarLong, full) && i+1 < len(args) {
				value, i = args[i+1], i+1
			}
			switch full {
			case "create":
				t.mode = 'c'
			case "append":
				t.mode = 'r'
			case "update":
				t.mode = 'u'
			case "catenate", "concatenate":
				t.mode = 'A'
			case "delete":
				t.mode = 'D'
			case "extract", "get":
				t.mode = 'x'
			case "list":
				t.mode = 't'
			case "diff", "compare":
				t.mode = 'd'
			case "file":
				t.archive = value
			case "directory", "cd":
				t.dirs = append(slices.Clip(t.dirs), value)
			case "files-from":
				t.lists, t.listAt = append(t.lists, value), append(t.listAt, t.dirs)
			case "absolute-names", "absolute-paths", "insecure":
				t.absolute = true
			case "remove-files":
				t.remove = true
			case "to-stdout", "to-command":
				t.piped = true
			case "strip-components":
				t.strip, _ = strconv.Atoi(value)
			case "transform", "xform":
				t.renamed = true
			case "one-top-level":
				t.topped, t.top = true, value
			}
		case len(arg) > 1 && arg[0] == '-':
			for j := 1; j < len(arg); j++ {
				if strings.IndexByte(shell.TarValued, arg[j]) < 0 {
					apply(arg[j], "")
					continue
				}
				value := arg[j+1:]
				if value == "" && i+1 < len(args) {
					value, i = args[i+1], i+1
				}
				apply(arg[j], value)
				break
			}
		default:
			t.operands, t.at = append(t.operands, arg), append(t.at, t.dirs)
		}
	}
	return t
}

// tarRemoved checks every operand and `-T` list entry deleted by `tar --remove-files`, honoring active `-C` directory chains.
func (s *lockScope) tarRemoved(t tarCall, w *where) string {
	for i, operand := range t.operands {
		paths, known := s.chained(append(slices.Clip(t.at[i]), operand), w)
		if !known {
			return s.unsure(lockUnknownFolder)
		}
		for _, p := range paths {
			if refusal := s.hitPath(p, anyAbove); refusal != "" {
				return refusal
			}
		}
	}
	for i, list := range t.lists {
		text, known := "", false
		if list != "-" {
			text, known = s.script(list, w)
		}
		if !known {
			return s.unsure(lockUnseenInput)
		}
		dirs, known := s.chained(t.listAt[i], w)
		if !known {
			return s.unsure(lockUnknownFolder)
		}
		sep := "\n"
		if strings.ContainsRune(text, 0) {
			sep = "\x00"
		}
		for _, name := range strings.Split(text, sep) {
			switch {
			case name == "":
				continue
			case name[0] == '-' || strings.ContainsAny(name, `\"`):
				return s.unsure(lockUnseenInput)
			case !s.fromRootPath(name) && slices.Contains(dirs, ""):
				return s.unsure(lockUnknownFolder)
			}
			for _, dir := range dirs {
				if refusal := s.hitPath(s.joinSlash(dir, name), anyAbove); refusal != "" {
					return refusal
				}
			}
		}
	}
	return ""
}

// unpack describes an archive extraction command's source file, path-safety flags, destination chains, and top-level directory rules.
type unpack struct {
	archive, also    string
	absolute, dotdot bool
	strip            int
	junk, renamed    bool
	dests            [][]string
	topped           bool
	top              string
}

// Archive filename suffixes stripped by GNU tar's `--one-top-level` when no directory name is given explicitly.
var tarSuffixes = []string{"tar", "gz", "z", "tgz", "taz", "Z", "taZ", "bz2", "tbz", "tbz2", "tz2", "lz", "lzma", "tlz", "lzo", "tzo", "xz",
	"txz", "zst", "tzst"}

// tarTop returns the directory name GNU tar's `--one-top-level` derives from archive name, or "" if the suffix is unrecognized.
func tarTop(name string) string {
	base := name[strings.LastIndexAny(name, `/`+string(os.PathSeparator))+1:]
	dot := strings.LastIndexByte(base, '.')
	if dot < 0 || !slices.Contains(tarSuffixes, base[dot+1:]) {
		return ""
	}
	stem := base[:dot]
	if len(stem) > 4 && strings.HasSuffix(stem, ".tar") && base[dot+1] != 't' {
		stem = stem[:len(stem)-4]
	}
	return stem
}

// chained resolves a sequence of directory words (such as chained `tar -C` options) left to right starting from w.dirs.
func (s *lockScope) chained(chain []string, w *where) (paths []string, known bool) {
	paths = w.dirs
	for _, word := range chain {
		if paths, known = s.expandIn(word, w, paths); !known || len(paths) == 0 {
			return nil, false
		}
	}
	return paths, true
}

// Short options of cpio and pax that consume a value.
const (
	cpioValued = "CDEFHIMOR"
	paxValued  = "fopsxBEGTU"
)

// unpacking parses archive extraction invocations for tar/gtar/bsdtar, cpio/bsdcpio, pax, unzip, and 7z.
func unpacking(verb string, args []string) (u unpack, ok bool) {
	set := func(letter byte, valued, long string, least int) bool {
		return slices.ContainsFunc(args, func(arg string) bool { return flagged(arg, letter, valued, long, least) })
	}
	switch verb {
	case "tar", "gtar", "bsdtar":
		t := readTar(args)
		if t.mode != 'x' || t.piped {
			return u, false
		}
		u = unpack{archive: t.archive, absolute: t.absolute, dotdot: t.absolute, strip: t.strip, renamed: t.renamed, topped: t.topped,
			top: t.top}
		// bsdtar's -s rewrites member names; treat `-s` before a non-option argument as bsdtar's substitution flag on all platforms.
		if i := slices.Index(args, "-s"); i >= 0 && (verb == "bsdtar" || i+1 < len(args) && !strings.HasPrefix(args[i+1], "-")) {
			u.renamed = true
		}
		for _, chain := range append(slices.Clip(t.at), t.dirs) {
			if len(chain) == 0 {
				chain = []string{"."}
			}
			if !slices.ContainsFunc(u.dests, func(have []string) bool { return slices.Equal(have, chain) }) {
				u.dests = append(u.dests, chain)
			}
		}
		return u, true
	case "cpio", "bsdcpio":
		if !set('i', cpioValued, "extract", 3) || set('t', cpioValued, "list", 3) || slices.Contains(args, "--to-stdout") {
			return u, false
		}
		kept := !slices.Contains(args, "--no-absolute-filenames")
		return unpack{archive: valueOf(args, "FI", []string{"file"}, false, cpioValued),
			dests:    [][]string{{cmp.Or(valueOf(args, "D", []string{"directory"}, false, cpioValued), ".")}},
			absolute: kept, dotdot: kept, renamed: set('r', cpioValued, "rename", 3)}, true
	case "pax":
		if !set('r', paxValued, "", 0) || set('w', paxValued, "", 0) {
			return u, false
		}
		return unpack{archive: valueOf(args, "f", nil, false, paxValued), dests: [][]string{{"."}}, absolute: true, dotdot: true,
			renamed: set('s', paxValued, "", 0) || set('i', paxValued, "", 0)}, true
	case "unzip":
		for _, letter := range []byte("lvtzZpc") {
			if set(letter, "d", "", 0) {
				return u, false
			}
		}
		ops := parted(args, "dx", nil)
		if len(ops) == 0 {
			return u, false
		}
		return unpack{archive: ops[0], also: ops[0] + ".zip", dests: [][]string{{cmp.Or(valueOf(args, "d", nil, false, "d"), ".")}},
			dotdot: set(':', "d", "", 0), junk: set('j', "d", "", 0)}, true
	case "7z", "7za", "7zz", "7zr":
		ops := operands(args)
		if len(ops) < 2 || ops[0] != "x" && ops[0] != "e" {
			return u, false
		}
		u = unpack{archive: ops[1], dests: [][]string{{"."}}, junk: ops[0] == "e"}
		for _, arg := range args {
			switch {
			case strings.HasPrefix(arg, "-o"):
				u.dests = [][]string{{arg[2:]}}
			case arg == "-spf" || arg == "-spf2":
				u.absolute, u.dotdot = true, true
			}
		}
		return u, true
	}
	return u, false
}

// target computes the extracted path for member name inside destination at under optional top-level directory top, without cleaning `..`.
func (u unpack) target(s *lockScope, at, name, top string) (string, bool) {
	name, ok := u.named(name)
	switch rest := strings.TrimLeft(name, "./"); {
	case top == "" && !ok:
		return "", false
	case top == "":
	case rest == "":
		name = top
	case rest != top && !strings.HasPrefix(rest, top+"/"):
		name = top + "/" + name
	}
	return s.joinSlash(at, name), true
}

// named normalizes an archive member name according to the extractor's absolute-path, `..`, `--strip-components`, and junk-paths rules.
func (u unpack) named(name string) (string, bool) {
	if !u.absolute {
		name = strings.TrimLeft(name, "/")
	}
	if !u.dotdot {
		parts := strings.Split(name, "/")
		for i := len(parts) - 1; i >= 0; i-- {
			if parts[i] == ".." {
				name = strings.TrimLeft(strings.Join(parts[i+1:], "/"), "/")
				break
			}
		}
	}
	if u.strip > 0 {
		parts := strings.FieldsFunc(name, func(r rune) bool { return r == '/' })
		if len(parts) <= u.strip {
			return "", false
		}
		name = strings.Join(parts[u.strip:], "/")
	}
	if u.junk {
		name = name[strings.LastIndex(strings.TrimRight(name, "/"), "/")+1:]
	}
	if trimmed := strings.Trim(name, "/"); trimmed == "" || trimmed == "." {
		return "", false
	}
	return name, true
}

// extract checks archive extraction commands: destinations, `--one-top-level` folders, every listable member (including hard links and
// symlinks), and unsafe unlistable archives that preserve absolute paths, `..`, or member renaming.
func (s *lockScope) extract(verb string, args []string, w *where, seg *simple) string {
	u, ok := unpacking(verb, args)
	if !ok {
		return ""
	}
	tops := []string{""}
	if u.topped {
		tops = nil
		for _, form := range s.forms(cmp.Or(u.top, u.archive), w) {
			if u.top == "" {
				form = tarTop(form)
			}
			tops = append(tops, form)
		}
		if len(tops) == 0 || slices.Contains(tops, "") {
			u.renamed, tops = true, []string{""}
		}
	}
	var dests []string
	for _, chain := range u.dests {
		paths, known := s.chained(chain, w)
		if !known {
			return s.unsure(lockUnknownFolder)
		}
		for _, at := range paths {
			for _, top := range tops {
				under := at
				if top != "" {
					under = s.joinSlash(at, top)
				}
				if refusal := s.hitPath(under, insideOnly); refusal != "" {
					return refusal
				}
			}
		}
		dests = append(dests, paths...)
	}
	var list []entry
	whole := false
	archives := []string{u.archive, u.also}
	if u.archive == "" || u.archive == "-" {
		archives = []string{s.inputFile(seg)}
	}
	for _, archive := range archives {
		if paths, known := s.expand(archive, w); archive != "" && known && len(paths) == 1 && !s.wroteHere(archive, w) {
			file := s.onDisk(paths[0])
			if file == "" {
				continue
			}
			if list, whole = members(file); whole || len(list) > 0 {
				break
			}
		}
	}
	for _, at := range dests {
		for _, top := range tops {
			for _, m := range list {
				target, ok := u.target(s, at, m.name, top)
				if !ok {
					continue
				}
				if refusal := s.hitPath(target, insideOnly); refusal != "" {
					return refusal
				}
				s.noted(target, "", false)
				switch {
				case m.link == "":
				case m.hard:
					if linked, ok := u.named(m.link); ok {
						if refusal := s.hitPath(s.joinSlash(at, linked), insideOnly); refusal != "" {
							return refusal
						}
					}
				default:
					parent, name := s.cutPath(target)
					if s.links == nil {
						s.links = map[string]string{}
					}
					s.links[fsx.FoldAll(s.joinClean(s.physical(parent), name))] = m.link
				}
			}
		}
		if (!whole || u.renamed) && (u.absolute || u.dotdot || u.renamed) {
			return s.unsure(s.bounded(coarseArchive))
		}
	}
	return ""
}

// entry describes one member of an archive along with any hard-link or symlink target.
type entry struct {
	name, link string
	hard       bool
}

// members lists entries from a tar (plain or gzip/bzip2/xz/zstd), zip, or cpio (newc/odc) archive file within runtime archive limits.
func members(p string) (list []entry, whole bool) {
	f, info, err := openRegular(p)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	head := make([]byte, 6)
	n, _ := f.ReadAt(head, 0)
	if bytes.HasPrefix(head[:n], []byte("PK\x03\x04")) || bytes.HasPrefix(head[:n], []byte("PK\x05\x06")) {
		return zipList(f, info.Size())
	}
	stream, done, err := decompress(f, info.Size())
	if err != nil {
		return nil, false
	}
	defer done()
	r := bufio.NewReader(io.LimitReader(stream, maxArchiveBytes))
	if magic, _ := r.Peek(5); string(magic) == "07070" {
		return cpioList(r)
	}
	t := tar.NewReader(r)
	for len(list) <= maxMembers {
		h, err := t.Next()
		switch {
		case err == io.EOF:
			return list, true
		case err != nil && !errors.Is(err, tar.ErrInsecurePath):
			return list, false
		}
		m := entry{name: h.Name}
		switch h.Typeflag {
		case tar.TypeLink:
			m.link, m.hard = h.Linkname, true
		case tar.TypeSymlink:
			m.link = h.Linkname
		}
		list = append(list, m)
	}
	return list, false
}

// zipList enumerates zip archive entries, reading symlink targets for symlink members.
func zipList(f io.ReaderAt, size int64) ([]entry, bool) {
	if !zipBounded(f, size) {
		return nil, false
	}
	z, err := zip.NewReader(f, size)
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		return nil, false
	}
	list := make([]entry, 0, len(z.File))
	for _, file := range z.File {
		m := entry{name: file.Name}
		if file.Mode()&fs.ModeSymlink != 0 {
			rc, err := file.Open()
			if err != nil {
				return list, false
			}
			target, err := io.ReadAll(io.LimitReader(rc, 4096))
			rc.Close()
			if err != nil {
				return list, false
			}
			m.link = string(target)
		}
		list = append(list, m)
	}
	return list, true
}

// cpioList enumerates cpio archive entries in newc (070701/070702) or odc (070707) format.
func cpioList(r *bufio.Reader) ([]entry, bool) {
	var list []entry
	for len(list) <= maxMembers {
		head := make([]byte, 6)
		if _, err := io.ReadFull(r, head); err != nil {
			return list, false
		}
		newc := string(head) == "070701" || string(head) == "070702"
		if !newc && string(head) != "070707" {
			return list, false
		}
		fields := make([]byte, 70)
		if newc {
			fields = make([]byte, 104)
		}
		if _, err := io.ReadFull(r, fields); err != nil {
			return list, false
		}
		bad := false
		number := func(from, to, base int) int64 {
			n, err := strconv.ParseInt(string(fields[from:to]), base, 64)
			bad = bad || err != nil || n < 0
			return n
		}
		var mode, names, size int64
		if newc {
			mode, names, size = number(8, 16, 16), number(88, 96, 16), number(48, 56, 16)
		} else {
			mode, names, size = number(12, 18, 8), number(53, 59, 8), number(59, 70, 8)
		}
		if bad || names == 0 || names > 4096 || size > maxArchiveBytes {
			return list, false
		}
		name := make([]byte, names)
		if _, err := io.ReadFull(r, name); err != nil {
			return list, false
		}
		pad := func(n int64) int64 {
			if newc {
				return (4 - n%4) % 4
			}
			return 0
		}
		if _, err := r.Discard(int(pad(110 + names))); err != nil {
			return list, false
		}
		m := entry{name: strings.TrimRight(string(name), "\x00")}
		if m.name == "TRAILER!!!" {
			return list, true
		}
		data := size
		if mode&0o170000 == 0o120000 && size <= 4096 {
			target := make([]byte, size)
			if _, err := io.ReadFull(r, target); err != nil {
				return list, false
			}
			m.link, data = string(target), 0
		}
		if _, err := r.Discard(int(data + pad(size))); err != nil {
			return list, false
		}
		list = append(list, m)
	}
	return list, false
}
