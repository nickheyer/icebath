package approvals

import (
	"cmp"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

var (
	// Verbs that write or alter every file operand (including attribute/ACL tools that could remove OS-level lock protection).
	writesEveryOperand = strs.Set("rm", "rmdir", "unlink", "link", "truncate", "shred", "touch", "chmod", "chown", "chgrp", "chattr", "setfacl",
		"mkdir", "mv", "patch", "dos2unix", "unix2dos", "xattr", "ed", "ex", "vi", "vim", "nvim", "nano", "emacs", "chflags", "icacls",
		"cacls", "takeown", "attrib")
	writesLastOperand = strs.Set("cp", "install", "ln", "rsync", "scp")
	// File verbs that delete targets rather than rewrite them in place.
	removers = strs.Set("rm", "rmdir", "unlink", "shred")
	// Verbs that recursively affect locked skills beneath a named ancestor directory. Mode and owner changes (chmod, chown, chgrp)
	// are excluded because post-command seal verification restores modes/owners when run over a parent project directory.
	recursiveVerbs = strs.Set("rm", "mv", "chattr", "setfacl", "rsync", "find", "chflags", "icacls", "takeown", "attrib")
	// Programs that only read their file operands (iconv is handled separately in outputs because `iconv -o` writes files).
	readOnlyVerbs = strs.Set("cat", "head", "tail", "less", "more", "most", "bat", "batcat", "grep", "egrep", "fgrep", "zgrep", "rg", "ag",
		"ack", "ugrep", "ls", "dir", "exa", "eza", "lsd", "tree", "stat", "file", "wc", "du", "df", "diff", "sdiff", "diff3", "cmp", "comm",
		"md5sum", "md5", "sha1sum", "sha224sum", "sha256sum", "sha384sum", "sha512sum", "shasum", "b2sum", "cksum", "sum", "realpath",
		"readlink", "basename", "dirname", "echo", "printf", "test", "[", "[[", "pwd", "which", "whereis", "type", "column", "nl", "od",
		"hexdump", "strings", "cut", "paste", "join", "fold", "fmt", "tr", "expand", "unexpand", "tac", "rev", "jq", "gojq", "jless", "open",
		"xdg-open", "code", "glow", "mdcat", "true", "false", "sleep", "date", "id", "whoami", "uname", "hostname", "printenv", "locale",
		"nproc", "seq", "expr", "lsattr", "getfacl", "namei", "zcat", "bzcat", "xzcat", "zstdcat", "lz4cat", "zless", "zmore", "lsof", "pgrep",
		"ps", "look", "numfmt")
	// Compressors that replace each input file or write a compressed/decompressed sibling file.
	compressors = strs.Set("gzip", "gunzip", "bzip2", "bunzip2", "xz", "unxz", "lzma", "unlzma", "zstd", "unzstd", "lz4", "unlz4", "brotli",
		"compress", "uncompress", "pigz", "unpigz", "pbzip2", "lzip", "lunzip", "lzop", "zopfli", "pixz")
	// Vi-family editors that may modify opened files unless run read-only.
	editors = strs.Set("vi", "vim", "nvim", "ex", "view", "nview", "vimdiff", "gvim", "gview", "gvimdiff", "evim", "eview", "rvim", "rview",
		"rgvim", "rgview", "nvi", "nex")
	// Vi-family invocation names that open files read-only by default.
	viewers = strs.Set("view", "nview", "gview", "rview", "rgview", "eview")
	// Environment variables listing read-only search paths, exempt from prefix-assignment write checks.
	searchPaths = strs.Set("PATH", "PYTHONPATH", "NODE_PATH", "PERL5LIB", "PERLLIB", "RUBYLIB", "CLASSPATH", "LD_LIBRARY_PATH",
		"DYLD_LIBRARY_PATH", "MANPATH", "INFOPATH", "CDPATH", "PKG_CONFIG_PATH", "LIBRARY_PATH", "CPATH", "C_INCLUDE_PATH",
		"CPLUS_INCLUDE_PATH", "GEM_PATH", "FPATH", "XDG_DATA_DIRS", "XDG_CONFIG_DIRS", "OLDPWD", "PWD")
	// Generic output-path flags checked on unmodeled programs.
	valuedOutputs = strs.Set("-o", "--output", "-O", "--output-document", "-f", "--file", "-P", "--directory-prefix", "--output-dir")
)

// copyValued lists short and long value-taking options for file copying commands.
var copyValued = map[string]struct {
	short string
	long  []string
}{
	"cp":      {"St", []string{"suffix", "target-directory"}},
	"install": {"gmoSt", []string{"group", "mode", "owner", "suffix", "target-directory", "strip-program"}},
	"ln":      {"St", []string{"suffix", "target-directory"}},
	"rsync": {"efTBM@", []string{"rsh", "filter", "exclude", "include", "temp-dir", "link-dest", "compare-dest", "copy-dest", "backup-dir",
		"suffix", "chmod", "chown", "block-size", "timeout", "contimeout", "port", "partial-dir", "log-file", "password-file", "exclude-from",
		"include-from", "files-from", "remote-option", "max-size", "min-size", "bwlimit", "usermap", "groupmap", "info", "debug", "out-format",
		"log-file-format", "iconv", "checksum-choice", "compress-choice", "compress-level", "skip-compress", "max-delete", "max-alloc",
		"modify-window", "rsync-path", "sockopts", "outbuf", "stop-after", "stop-at", "write-batch", "only-write-batch", "read-batch",
		"protocol", "checksum-seed", "address", "early-input"}},
	"scp": {"cDFiJloPSX", nil},
}

// Maximum entries inspected during a single recursive copy check into a directory holding locked skills.
const mostCopied = 100_000

// editor checks Ex commands supplied on a vi-family editor command line (-c, --cmd, +cmd) for locked targets.
func (s *lockScope) editor(verb string, args []string, w *where) string {
	if !editors[verb] {
		return ""
	}
	var texts []string
	for i, arg := range args {
		switch {
		case arg == "--":
			return s.exText(texts, w)
		case strings.HasPrefix(arg, "+") && len(arg) > 1:
			texts = append(texts, arg[1:])
		case strings.HasPrefix(arg, "--cmd="):
			texts = append(texts, strings.TrimPrefix(arg, "--cmd="))
		case arg == "--cmd" && i+1 < len(args):
			texts = append(texts, args[i+1])
		case len(arg) > 1 && arg[0] == '-' && arg[1] != '-':
			if at := strings.IndexByte(arg, 'c'); at == len(arg)-1 && i+1 < len(args) {
				texts = append(texts, args[i+1])
			} else if at > 0 {
				texts = append(texts, arg[at+1:])
			}
		}
	}
	return s.exText(texts, w)
}

// exText checks Ex command lines for mentions of locked skills or skills records.
func (s *lockScope) exText(texts []string, w *where) string {
	if len(texts) == 0 {
		return ""
	}
	return s.mentions(strings.Join(texts, "\n"), w)
}

// xargsFile returns the filename passed to xargs via -a or --arg-file, or "".
func xargsFile(args []string) string {
	for i, arg := range args {
		switch {
		case arg == "--":
			return ""
		case strings.HasPrefix(arg, "--arg-file="):
			return strings.TrimPrefix(arg, "--arg-file=")
		case (arg == "-a" || arg == "--arg-file") && i+1 < len(args):
			return args[i+1]
		case strings.HasPrefix(arg, "-a") && len(arg) > 2:
			return arg[2:]
		case !strings.HasPrefix(arg, "-"):
			return ""
		}
	}
	return ""
}

func operands(args []string) []string {
	var out []string
	for _, arg := range args {
		if arg != "" && !strings.HasPrefix(arg, "-") {
			out = append(out, arg)
		}
	}
	return out
}

// targetDirectory extracts the -t / --target-directory destination for cp, mv, install, and ln, returning the remaining arguments.
func targetDirectory(args []string, valued string) (string, bool, []string) {
	for i, arg := range args {
		if arg == "--" {
			break
		}
		if name, ok := strings.CutPrefix(arg, "--"); ok {
			name, value, eq := strings.Cut(name, "=")
			if name == "" || !strings.HasPrefix("target-directory", name) {
				continue
			}
			if eq {
				return value, true, slices.Delete(slices.Clone(args), i, i+1)
			}
			if i+1 < len(args) {
				return args[i+1], true, slices.Delete(slices.Clone(args), i, i+2)
			}
			continue
		}
		if len(arg) < 2 || arg[0] != '-' {
			continue
		}
		for j := 1; j < len(arg); j++ {
			if arg[j] != 't' {
				if strings.IndexByte(valued, arg[j]) >= 0 {
					break
				}
				continue
			}
			value, drop := arg[j+1:], 0
			if value == "" {
				if i+1 >= len(args) {
					break
				}
				value, drop = args[i+1], 1
			}
			rest := slices.Delete(slices.Clone(args), i+1, i+1+drop)
			if j == 1 {
				return value, true, slices.Delete(rest, i, i+1)
			}
			rest[i] = arg[:j]
			return value, true, rest
		}
	}
	return "", false, slices.Clone(args)
}

// parted extracts positional operands from args while skipping short options (stopping clusters at letters in short) and long options
// in long (consuming the next word when written without `=`).
func parted(args []string, short string, long []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			return append(out, args[i+1:]...)
		case strings.HasPrefix(arg, "--"):
			if name, _, eq := strings.Cut(arg[2:], "="); !eq && slices.Contains(long, name) {
				i++
			}
		case len(arg) > 1 && arg[0] == '-':
			for j := 1; j < len(arg); j++ {
				if strings.IndexByte(short, arg[j]) >= 0 {
					if j == len(arg)-1 {
						i++
					}
					break
				}
			}
		default:
			out = append(out, arg)
		}
	}
	return out
}

// elsewhere reports whether word is a remote address for rsync or scp (rsync://, scp://, or host:path excluding Windows drive letters).
func elsewhere(verb, word string) bool {
	if verb != "rsync" && verb != "scp" {
		return false
	}
	if strings.HasPrefix(word, "rsync://") || strings.HasPrefix(word, "scp://") {
		return true
	}
	colon, slash := strings.IndexByte(word, ':'), strings.IndexAny(word, `/\`)
	return colon > 0 && (slash < 0 || colon < slash) && !(colon == 1 && filepath.VolumeName(word) != "")
}

// bounded returns a coarse refusal for an uncheckable write when skills are locked, or recordRefusal when only the record is damaged.
func (s *lockScope) bounded(reason string) string {
	if len(s.locked) > 0 {
		return lockCoarse(reason)
	}
	return recordRefusal
}

// holds returns the first refusal for any locked skill or skills record located at or beneath p, or "".
func (s *lockScope) holds(p string) string {
	for _, host := range s.hosts(p, true) {
		spot := fsx.Place(host)
		for _, record := range s.held {
			if record.In(spot) {
				return recordRefusal
			}
		}
		for _, l := range s.locked {
			if l.spot.In(spot) {
				return skills.LockRefusal(l.name)
			}
		}
	}
	return ""
}

// copied tracks visited entry counts and dereferenced directory inodes during a recursive copy walk.
type copied struct {
	count int
	seen  map[[2]uint64]bool
}

// copies checks cp, install, ln, rsync, and scp destinations and (when copying into an ancestor of locked skills) walks source trees
// entry by entry to ensure nothing lands inside a locked skill or skills record.
func (s *lockScope) copies(verb string, args []string, w *where) string {
	spec := copyValued[verb]
	dest, into, rest := "", false, args
	if verb != "rsync" && verb != "scp" {
		dest, into, rest = targetDirectory(args, spec.short)
	}
	ops := parted(rest, spec.short, spec.long)
	set := func(letter byte, long string, least int) bool {
		return slices.ContainsFunc(rest, func(arg string) bool { return flagged(arg, letter, spec.short, long, least) })
	}
	if verb == "install" && set('d', "directory", 3) {
		return s.firstHit(append(ops, dest), w, insideOnly)
	}
	switch {
	case into:
	case verb == "ln" && len(ops) == 1:
		dest, into = ".", true
	case len(ops) < 2:
		return ""
	default:
		dest, ops = ops[len(ops)-1], ops[:len(ops)-1]
	}
	if elsewhere(verb, dest) {
		return ""
	}
	if refusal := s.hit(dest, w, insideOnly); refusal != "" {
		return refusal
	}
	recursive, follow := false, false
	switch verb {
	case "cp":
		recursive = set('r', "recursive", 3) || set('R', "", 0) || set('a', "archive", 2)
		follow = set('L', "dereference", 3)
	case "rsync":
		recursive = set('r', "recursive", 3) || set('a', "archive", 2)
		follow = set('L', "copy-links", 6) || set('k', "copy-dirlinks", 6)
		if slices.ContainsFunc(rest, func(arg string) bool { return strings.HasPrefix(arg, "--del") }) {
			if refusal := s.hit(dest, w, anyAbove); refusal != "" {
				return refusal
			}
		}
		if slices.Contains(rest, "--remove-source-files") {
			for _, src := range ops {
				if !elsewhere(verb, src) {
					if refusal := s.hit(src, w, anyAbove); refusal != "" {
						return refusal
					}
				}
			}
		}
	case "scp":
		recursive, follow = set('r', "", 0), true
	}
	whole := verb == "cp" && set('T', "no-target-directory", 4) || verb == "install" && set('T', "no-target-directory", 4) ||
		verb == "ln" && set('T', "no-target-directory", 4)
	dests, _ := s.expand(dest, w)
	walk := &copied{seen: map[[2]uint64]bool{}}
	for _, at := range dests {
		covering := s.holds(at)
		info, err := s.stat(s.physical(at))
		folder := into || len(ops) > 1 || err == nil && info.IsDir()
		for _, src := range ops {
			trimmed := strings.TrimRight(filepath.ToSlash(src), "/")
			contents := whole || strings.HasSuffix(trimmed, "/.") || trimmed == "." || verb == "rsync" && strings.HasSuffix(src, "/")
			landing := func(name string) []string {
				switch {
				case contents:
					return []string{at}
				case folder || verb == "rsync":
					return []string{s.joinPath(at, name)}
				}
				return []string{at, s.joinPath(at, name)}
			}
			sources, known := []string{src}, true
			if !elsewhere(verb, src) && verb != "ln" {
				sources, known = s.expand(src, w)
			}
			switch {
			case !known && covering != "":
				return lockUnknownFolder
			case !known:
				continue
			case elsewhere(verb, src) && recursive && covering != "":
				return covering
			case elsewhere(verb, src) || verb == "ln":
				_, name := s.cutPath(s.cleanPath(s.tilde(s.expandVars(src[strings.IndexByte(src, ':')+1:]), w)[0]))
				for _, root := range landing(name) {
					if refusal := s.hitPath(root, insideOnly); refusal != "" {
						return refusal
					}
				}
				continue
			}
			for _, from := range sources {
				_, name := s.cutPath(s.cleanPath(from))
				if refusal := s.copiedFrom(from, landing(name), covering, recursive, follow, walk); refusal != "" {
					return refusal
				}
			}
		}
	}
	return ""
}

// copiedFrom checks one local copy source against its landing destinations roots and walks source directories when covering != "".
func (s *lockScope) copiedFrom(from string, roots []string, covering string, recursive, follow bool, walk *copied) string {
	stat := s.lstat
	if follow {
		stat = s.stat
	}
	info, err := stat(s.physical(from))
	switch {
	case err != nil && covering != "":
		return s.unsure(covering)
	case err == nil && info.IsDir() && !recursive:
		return ""
	}
	for _, root := range roots {
		if refusal := s.hitPath(root, insideOnly); refusal != "" {
			return refusal
		}
		s.noted(root, "", false)
		if err != nil || !info.IsDir() {
			if s.sources == nil {
				s.sources = map[string]string{}
			}
			s.sources[s.landing(root)] = from
		}
		if err != nil || !info.IsDir() || covering == "" {
			continue
		}
		if refusal := s.tree(s.physical(from), root, follow, walk); refusal != "" {
			return refusal
		}
		for _, made := range s.wrote {
			if rel, ok := s.relPath(s.resolved(from), s.resolved(made)); ok {
				if refusal := s.hitPath(s.joinPath(root, rel), insideOnly); refusal != "" {
					return refusal
				}
			}
		}
	}
	return ""
}

// tree recursively checks entries of directory src copied into root against locked skills, records, hard links, and copy bounds.
func (s *lockScope) tree(src, root string, follow bool, walk *copied) string {
	names := map[string]string{}
	for _, host := range s.hosts(root, false) {
		place := fsx.Place(host)
		if refusal := s.placedAt(place, host, insideOnly); refusal != "" {
			return refusal
		}
		for _, c := range s.parents {
			if c.parent.In(place) && place.In(c.parent) {
				names[c.name] = cmp.Or(names[c.name], c.refusal)
			}
		}
	}
	entries, err := s.readDir(src)
	if err != nil {
		if s.box != nil && s.onDisk(src) == "" {
			return s.unsure(s.bounded(coarseUnseen))
		}
		return ""
	}
	for _, e := range entries {
		if walk.count++; walk.count > mostCopied {
			return s.bounded(coarseCopy)
		}
		from, to := s.joinClean(src, e.Name()), s.joinPath(root, e.Name())
		if refusal := names[fsx.FoldAll(e.Name())]; refusal != "" {
			return refusal
		}
		dir := e.IsDir()
		if e.Type()&fs.ModeSymlink != 0 && follow {
			node, err := s.inspect(from)
			switch {
			case err == nil && node.Mode.IsDir():
				key := [2]uint64{node.Device, node.Inode}
				if node.Inode != 0 && walk.seen[key] {
					continue
				}
				walk.seen[key], dir = true, true
			case err != nil && s.box != nil && s.onDisk(from) == "":
				return s.unsure(s.bounded(coarseUnseen))
			}
		}
		if dir {
			if refusal := s.tree(from, to, follow, walk); refusal != "" {
				return refusal
			}
			continue
		}
		for _, host := range s.hosts(to, false) {
			if refusal := s.linked(host); refusal != "" {
				return refusal
			}
		}
	}
	return ""
}

// cli refuses icebath CLI subcommands that unlock or modify locked skills (curator unlock/archive/restore/purge/undo/revert/prune/run,
// skills reset/uninstall/repair-official/delete/update/snapshot import).
func (s *lockScope) cli(verb string, args []string) string {
	program := strings.TrimSuffix(strings.ToLower(verb), ".exe")
	named := program == "icebath" || slices.Contains(s.names, program)
	for _, group := range []string{"curator", "skills"} {
		at := slices.Index(args, group)
		if at < 0 || at > 2 || !named && (group == "skills" || shell.DataSinks[program]) {
			continue
		}
		if group == "curator" && slices.Contains(args[at:], "unlock") {
			return unlockRefusal
		}
		words := operands(args[at+1:])
		if len(words) == 0 {
			continue
		}
		sub, names := words[0], words[1:]
		locked := s.damaged && len(names) > 0 || slices.ContainsFunc(names, s.lockedName)
		changes := false
		switch group + " " + sub {
		case "curator archive", "curator restore", "curator purge", "skills reset", "skills uninstall", "skills repair-official",
			"skills delete":
			changes = locked
		case "curator undo", "curator revert", "skills update":
			changes = locked || len(names) == 0
		case "curator prune", "curator run":
			changes = true
		case "skills snapshot":
			changes = len(names) > 0 && names[0] == "import"
		}
		if changes {
			return cliRefusal
		}
	}
	return ""
}

// lockedName reports whether name matches a locked skill's lock name or directory basename.
func (s *lockScope) lockedName(name string) bool {
	return slices.ContainsFunc(s.locked, func(l lockedSkill) bool {
		return fsx.FoldAll(l.name) == fsx.FoldAll(name) || fsx.FoldAll(filepath.Base(l.root)) == fsx.FoldAll(name)
	})
}

// output describes where a read-mostly program writes output files (flags, key=value args, or specific positional operands).
type output struct {
	short   string
	long    []string
	single  bool
	keys    []string
	written []int
	valued  string
	more    []string
}

// Programs that read plain operands and write only through specific output flags or operand positions.
var outputs = map[string]output{
	"dd": {keys: []string{"of"}},
	"sort": {short: "oT", long: []string{"output", "temporary-directory"}, valued: "kSt",
		more: []string{"key", "buffer-size", "field-separator", "files0-from", "batch-size", "parallel", "compress-program", "random-source"}},
	"uniq": {written: []int{1}, valued: "fsw", more: []string{"skip-fields", "skip-chars", "check-chars"}},
	"split": {written: []int{1}, valued: "abClnt",
		more: []string{"suffix-length", "additional-suffix", "bytes", "line-bytes", "lines", "number", "separator", "filter"}},
	"csplit": {short: "f", long: []string{"prefix"}, valued: "bn", more: []string{"suffix-format", "digits"}},
	"curl": {short: "oDc", long: []string{"output", "dump-header", "cookie-jar", "trace", "trace-ascii", "stderr", "etag-save", "hsts",
		"alt-svc", "libcurl", "output-dir"}, valued: "dHuXAeFTKbEmrwxyYzCUQt"},
	"wget": {short: "OoaP",
		long: []string{"output-document", "output-file", "append-output", "directory-prefix", "save-cookies", "warc-file"}},
	"xxd":    {written: []int{1}, valued: "cglosnC", more: []string{"cols", "groupsize", "len", "seek", "name"}},
	"base64": {short: "o", long: []string{"output"}, valued: "bwi", more: []string{"wrap", "input"}},
	"iconv":  {short: "o", long: []string{"output"}, valued: "ft", more: []string{"from-code", "to-code"}},
	"gpg":    {short: "o", long: []string{"output"}, valued: "ruk", more: []string{"recipient", "local-user", "homedir"}},
	"gpg2":   {short: "o", long: []string{"output"}, valued: "ruk", more: []string{"recipient", "local-user", "homedir"}},
	"pandoc": {short: "o", long: []string{"output", "extract-media"}, valued: "fFtrwMVLHABcT",
		more: []string{"from", "to", "read", "write", "filter", "lua-filter", "metadata", "variable", "template", "data-dir", "resource-path",
			"css", "include-in-header", "include-before-body", "include-after-body", "title-prefix", "reference-doc", "bibliography", "csl"}},
	"convert": {written: []int{-1}},
	"magick":  {written: []int{-1}},
	"openssl": {long: []string{"out", "keyout", "certout"}, single: true},
	"zip": {short: "O", long: []string{"output-file"}, written: []int{0}, valued: "bntZP",
		more: []string{"temp-path", "suffixes", "compression-method", "password"}},
}

// writes checks programs not covered by dedicated handlers: read-only tools are skipped, compressors/tar/7z/ffmpeg/strip/objcopy and
// outputs-table commands check their output targets, and unknown programs check every path-like argument.
func (s *lockScope) writes(verb string, args []string, w *where) string {
	switch {
	case s.modelled(verb), readOnly(verb, args):
		return ""
	case compressors[verb]:
		keep := slices.ContainsFunc(args, func(arg string) bool {
			return flagged(arg, 'c', "oSDTB", "stdout", 4) || flagged(arg, 't', "oSDTB", "test", 3) || flagged(arg, 'l', "oSDTB", "list", 3) ||
				arg == "--to-stdout"
		})
		if out := valueOf(args, "o", []string{"output"}, false, "SDTB"); out != "" {
			return s.hit(out, w, insideOnly)
		}
		if keep {
			return ""
		}
		return s.firstHit(parted(args, "oSDTB", []string{"suffix", "output"}), w, insideOnly)
	case verb == "tar" || verb == "gtar" || verb == "bsdtar":
		t := readTar(args)
		switch t.mode {
		case 'c', 'r', 'u', 'A', 'D':
			if t.archive != "" && t.archive != "-" {
				if refusal := s.hit(t.archive, w, insideOnly); refusal != "" {
					return refusal
				}
			}
			if t.remove {
				return s.tarRemoved(t, w)
			}
		}
		return ""
	case verb == "7z" || verb == "7za" || verb == "7zz" || verb == "7zr":
		ops := operands(args)
		if len(ops) >= 2 && strings.ContainsAny(ops[0][:1], "audr") && ops[0] != "e" {
			return s.hit(ops[1], w, insideOnly)
		}
		return ""
	case verb == "ffmpeg":
		if n := len(args); n > 1 && !strings.HasPrefix(args[n-1], "-") && args[n-2] != "-i" {
			return s.hit(args[n-1], w, insideOnly)
		}
		return ""
	case verb == "strip" || verb == "objcopy":
		if out := valueOf(args, "o", nil, false, "FIOjKNRLW"); out != "" {
			return s.hit(out, w, insideOnly)
		}
		ops := parted(args, "FIOjKNRLW", nil)
		if verb == "objcopy" && len(ops) > 1 {
			ops = ops[1:2]
		}
		return s.firstHit(ops, w, insideOnly)
	}
	if out, ok := outputs[verb]; ok {
		return s.outputs(verb, out, args, w)
	}
	return s.passed(args, w)
}

// passed checks path-like arguments, key=value values, short-option attached values, and valuedOutputs arguments for unmodeled commands.
func (s *lockScope) passed(args []string, w *where) string {
	for i, arg := range args {
		if valuedOutputs[arg] && i+1 < len(args) {
			if refusal := s.hit(args[i+1], w, insideOnly); refusal != "" {
				return refusal
			}
		}
		var words []string
		if name, value, ok := strings.Cut(arg, "="); ok {
			if valuedOutputs[name] {
				if refusal := s.hit(value, w, insideOnly); refusal != "" {
					return refusal
				}
			}
			words = append(words, value)
		}
		switch {
		case len(arg) > 2 && arg[0] == '-' && arg[1] != '-':
			words = append(words, arg[2:])
		case !strings.HasPrefix(arg, "-"):
			words = append(words, arg)
		}
		for _, word := range words {
			if !s.pathish(word, w) {
				continue
			}
			if refusal := s.hit(word, w, insideOnly); refusal != "" {
				return refusal
			}
		}
	}
	return ""
}

// outputs checks output flags, key=value operands, and written positional operands for commands registered in the outputs table.
func (s *lockScope) outputs(verb string, out output, args []string, w *where) string {
	var written []string
	for i, arg := range args {
		if key, value, ok := strings.Cut(arg, "="); ok && slices.Contains(out.keys, key) {
			written = append(written, value)
		}
		if out.single && len(arg) > 1 && arg[0] == '-' && arg[1] != '-' && slices.Contains(out.long, arg[1:]) && i+1 < len(args) {
			written = append(written, args[i+1])
		}
	}
	if value := valueOf(args, out.short, out.long, true, out.valued); value != "" {
		written = append(written, value)
	}
	ops := parted(args, out.short+out.valued, append(slices.Clone(out.long), out.more...))
	for _, at := range out.written {
		if at < 0 {
			at += len(ops)
		}
		if at >= 0 && at < len(ops) {
			written = append(written, ops[at])
		}
	}
	switch verb {
	case "split":
		if len(ops) < 2 {
			written = append(written, "x")
		}
		for i, word := range written {
			written[i] = word + "aa"
		}
	case "csplit":
		if len(written) == 0 {
			written = append(written, "xx")
		}
		for i, word := range written {
			written[i] = word + "00"
		}
	case "zip":
		if slices.ContainsFunc(args, func(arg string) bool { return flagged(arg, 'm', out.valued, "move", 3) }) && len(ops) > 1 {
			return s.firstHit(ops[1:], w, anyAbove)
		}
	case "curl", "wget":
		named := verb == "wget" && valueOf(args, "O", []string{"output-document"}, true, "") == "" && !slices.Contains(args, "--spider") ||
			verb == "curl" && slices.ContainsFunc(args, func(arg string) bool {
				return flagged(arg, 'O', out.valued, "remote-name", 8) || arg == "--remote-name-all"
			})
		if named {
			dir := cmp.Or(valueOf(args, "P", []string{"directory-prefix"}, true, ""), valueOf(args, "", []string{"output-dir"}, true, ""), ".")
			written = append(written, dir+"/"+"downloaded")
		}
	}
	if refusal := s.firstHit(written, w, insideOnly); refusal != "" {
		return refusal
	}
	for _, word := range written {
		s.note(word, w)
	}
	return ""
}

// valueOf returns the value assigned to any short letter in short or long name in long before `--`.
// When all is true, returns the last match instead of the first.
func valueOf(args []string, short string, long []string, all bool, valued string) string {
	found := ""
	for i := 0; i < len(args); i++ {
		arg, value := args[i], ""
		switch {
		case arg == "--":
			return found
		case strings.HasPrefix(arg, "--"):
			name, v, eq := strings.Cut(arg[2:], "=")
			if !slices.Contains(long, name) {
				continue
			}
			if value = v; !eq && i+1 < len(args) {
				value, i = args[i+1], i+1
			}
		case len(arg) > 1 && arg[0] == '-':
			for j := 1; j < len(arg); j++ {
				if strings.IndexByte(short, arg[j]) >= 0 {
					if value = arg[j+1:]; value == "" && i+1 < len(args) {
						value, i = args[i+1], i+1
					}
					break
				}
				if strings.IndexByte(valued, arg[j]) >= 0 {
					break
				}
			}
		}
		if value != "" {
			if !all {
				return value
			}
			found = value
		}
	}
	return found
}

// pathish reports whether word looks like a path (contains a separator, starts with `.`, `~`, or root, or exists on disk).
func (s *lockScope) pathish(word string, w *where) bool {
	if word == "" {
		return false
	}
	if strings.ContainsAny(word, "/"+string(os.PathSeparator)) || word[0] == '.' || word[0] == '~' || s.fromRootPath(word) {
		return true
	}
	paths, known := s.expand(word, w)
	if !known {
		return false
	}
	for _, p := range paths {
		if _, err := s.lstat(p); err == nil {
			return true
		}
	}
	return false
}

// readOnly reports whether verb with args only reads its file operands.
func readOnly(verb string, args []string) bool {
	if verb == "yq" {
		return !slices.ContainsFunc(args, func(arg string) bool { return flagged(arg, 'i', "", "inplace", 3) })
	}
	return readOnlyVerbs[verb]
}

// modelled reports whether verb is already covered by a specialized skill-lock handler.
func (s *lockScope) modelled(verb string) bool {
	_, posix := shell.ShellName(verb)
	_, power := shell.PowerShellName(verb)
	return writesEveryOperand[verb] || writesLastOperand[verb] || inplaceEditors[verb] || editors[verb] || awks[verb] || posix || power ||
		codeInterpreters().MatchString(verb) || strs.Set("tee", "find", "git", "unzip", "pax", "cpio", "icebath")[verb]
}

// viewing reports whether a vi-family editor invocation is strictly read-only (`view`, `-R`, or `-M` without write/command flags).
func viewing(verb string, args []string) bool {
	if slices.ContainsFunc(args, func(arg string) bool {
		return strings.HasPrefix(arg, "+") || arg == "--cmd" || len(arg) > 1 && arg[0] == '-' && arg[1] != '-' && strings.ContainsAny(arg[1:], "csSwW")
	}) {
		return false
	}
	return viewers[verb] || slices.ContainsFunc(args, func(arg string) bool {
		return len(arg) > 1 && arg[0] == '-' && arg[1] != '-' && strings.ContainsAny(arg[1:], "RM")
	})
}

// assigned checks path values in prefix NAME=VALUE assignments (e.g. DESTDIR, PREFIX, TMPDIR) for commands that can write files.
func (s *lockScope) assigned(verb string, args, words []string, w *where) string {
	if len(words) == 0 || verb == "git" || readOnly(verb, args) {
		return ""
	}
	for _, word := range words {
		name, value, _ := strings.Cut(word, "=")
		if searchPaths[name] {
			continue
		}
		for _, part := range strings.FieldsFunc(s.expandVars(value), func(r rune) bool { return r == ':' || r == os.PathListSeparator }) {
			if !s.pathish(part, w) {
				continue
			}
			if refusal := s.hit(part, w, insideOnly); refusal != "" {
				return refusal
			}
		}
	}
	return ""
}

// fed checks commands fed items by xargs or parallel, evaluating concrete input items or probing locked skills covered by listing commands.
func (s *lockScope) fed(run wrapped, seg *simple, w *where, depth int) string {
	verb := verbOf(run.argv[0])
	if readOnly(verb, run.argv[1:]) || inplaceEditor(verb) && onlyReads(verb, run.argv[1:]) || editors[verb] && viewing(verb, run.argv[1:]) {
		return ""
	}
	text, known := "", false
	if run.from != "" {
		text, known = s.script(run.from, w)
	} else {
		text, known, _ = s.input(seg, w)
		if producer := s.stripWrappers(seg.producer); !known && len(producer) > 0 {
			if starts, ok := listed(producer[len(producer)-1].argv); ok {
				text, known = s.probes(starts, w, cmp.Or(run.feed.Split, "\n")), true
			}
		}
	}
	if !known {
		return s.unsure(lockUnseenInput)
	}
	for _, argv := range run.feed.Fed(run.args, text) {
		if len(argv) == 0 {
			continue
		}
		if refusal := s.argv(argv, w, depth, nil, nil); refusal != "" {
			return refusal
		}
	}
	return ""
}

// input returns the statically known stdin of seg (literal producer, `<` file redirect, or `cat` upstream in a pipeline) and whether stdin
// comes from a pipe/redirection/heredoc (`fed`).
func (s *lockScope) input(seg *simple, w *where) (text string, known, fed bool) {
	if seg == nil || seg.stdin == nil {
		return "", false, false
	}
	in := seg.stdin()
	switch {
	case in.Known:
		return in.Text, true, true
	case in.File != "":
		text, known = s.script(in.File, w)
		return text, known, true
	}
	producer := s.stripWrappers(seg.producer)
	if len(producer) == 0 {
		return "", false, in.Fed
	}
	last := producer[len(producer)-1].argv
	files := operands(last[1:])
	if verbOf(last[0]) != "cat" || len(files) == 0 {
		return "", false, true
	}
	var b strings.Builder
	for _, file := range files {
		part, ok := s.script(file, w)
		if !ok {
			return "", false, true
		}
		b.WriteString(part)
	}
	return b.String(), true, true
}

// inputFile returns the single file path feeding seg's stdin via `<` or an upstream `cat`, or "".
func (s *lockScope) inputFile(seg *simple) string {
	if seg == nil || seg.stdin == nil {
		return ""
	}
	if in := seg.stdin(); in.File != "" || in.Known {
		return in.File
	}
	if producer := s.stripWrappers(seg.producer); len(producer) > 0 {
		last := producer[len(producer)-1].argv
		if files := operands(last[1:]); verbOf(last[0]) == "cat" && len(files) == 1 {
			return files[0]
		}
	}
	return ""
}

// listed returns the starting directories of path-listing commands (find, ls, tree, du, fd, grep -l, rg --files, git ls-files).
func listed(argv []string) ([]string, bool) {
	verb, args := verbOf(argv[0]), argv[1:]
	ops := operands(args)
	switch verb {
	case "find":
		var starts []string
		for _, arg := range args {
			if strings.HasPrefix(arg, "-") || arg == "!" || arg == "(" {
				break
			}
			starts = append(starts, arg)
		}
		return here(starts), true
	case "ls", "tree", "du":
		return here(ops), true
	case "fd", "fdfind":
		if len(ops) > 1 {
			return ops[1:], true
		}
		return []string{"."}, true
	case "grep", "egrep", "fgrep", "rg":
		files := slices.ContainsFunc(args, func(arg string) bool {
			return arg == "--files" || arg == "--files-with-matches" || arg == "--files-without-match" || flagged(arg, 'l', "efmABCD", "", 0) ||
				flagged(arg, 'L', "efmABCD", "", 0)
		})
		if !files {
			return nil, false
		}
		if slices.Contains(args, "--files") {
			return here(ops), true
		}
		if len(ops) > 1 {
			return ops[1:], true
		}
		return []string{"."}, true
	case "git":
		return []string{"."}, len(args) > 0 && args[0] == "ls-files"
	}
	return nil, false
}

// here returns paths, or `["."]` when paths is empty.
func here(paths []string) []string {
	if len(paths) == 0 {
		return []string{"."}
	}
	return paths
}

// probes returns representative file paths inside every locked skill and skills record reachable under starts, joined by sep.
func (s *lockScope) probes(starts []string, w *where, sep string) string {
	var out []string
	for _, start := range starts {
		reached := []string{s.skills}
		if paths, known := s.expand(start, w); known {
			reached = nil
			for _, p := range paths {
				reached = append(reached, s.hosts(p, true)...)
			}
		}
		for _, host := range reached {
			spot := fsx.Place(host)
			for i, record := range s.held {
				if record.In(spot) || spot.In(record) {
					out = append(out, s.shown[i]...)
				}
			}
			for _, l := range s.locked {
				if l.spot.In(spot) || spot.In(l.spot) {
					for _, name := range l.seen {
						out = append(out, s.fileIn(name, "SKILL.md"))
					}
				}
			}
		}
	}
	return strings.Join(slices.Compact(out), sep)
}

func (s *lockScope) fileVerbs(verb string, args []string, w *where) string {
	if editors[verb] && viewing(verb, args) {
		return ""
	}
	if writesEveryOperand[verb] || verb == "tee" || editors[verb] {
		reach := insideOnly
		if recursiveVerbs[verb] {
			reach = anyAbove
		}
		if refusal := s.firstHit(operands(args), w, reach); refusal != "" {
			return refusal
		}
		if !removers[verb] && !strs.Set("chmod", "chown", "chgrp", "chattr", "setfacl", "xattr", "touch", "mkdir", "chflags", "icacls", "cacls",
			"takeown", "attrib")[verb] {
			for _, word := range operands(args) {
				s.note(word, w)
			}
		}
		return ""
	}
	if refusal := s.hardLinks(verb, args, w); refusal != "" {
		return refusal
	}
	if verb == "pax" {
		return s.paxCopy(args, w)
	}
	if !writesLastOperand[verb] {
		return ""
	}
	return s.copies(verb, args, w)
}

// paxCopy checks `pax -rw` directory copies, walking sources into destinations holding locked skills or skills records.
func (s *lockScope) paxCopy(args []string, w *where) string {
	set := func(letter byte) bool {
		return slices.ContainsFunc(args, func(arg string) bool { return flagged(arg, letter, "fopsxBEGTU", "", 0) })
	}
	ops := parted(args, "fopsxBEGTU", nil)
	if !set('r') || !set('w') || len(ops) == 0 {
		return ""
	}
	dest, srcs := ops[len(ops)-1], ops[:len(ops)-1]
	if refusal := s.hit(dest, w, insideOnly); refusal != "" {
		return refusal
	}
	dests, _ := s.expand(dest, w)
	walk := &copied{seen: map[[2]uint64]bool{}}
	for _, at := range dests {
		covering := s.holds(at)
		if set('s') || set('i') {
			if covering != "" {
				return s.unsure(covering)
			}
			continue
		}
		for _, src := range srcs {
			sources, known := s.expand(src, w)
			if !known {
				if covering != "" {
					return s.unsure(lockUnknownFolder)
				}
				continue
			}
			rel := strings.TrimLeft(filepath.ToSlash(s.tilde(s.expandVars(src), w)[0]), "/")
			for _, from := range sources {
				if refusal := s.copiedFrom(from, []string{s.joinPath(at, rel)}, covering, true, set('L'), walk); refusal != "" {
					return refusal
				}
			}
		}
	}
	return ""
}

// hardLinks refuses commands that create hard links to files inside locked skills or skills records (`ln`, `cp -l`, `pax -rwl`,
// `cpio -pl`, `rsync --link-dest`).
func (s *lockScope) hardLinks(verb string, args []string, w *where) string {
	set := func(letter byte, valued, long string, least int) bool {
		return slices.ContainsFunc(args, func(arg string) bool { return flagged(arg, letter, valued, long, least) })
	}
	switch verb {
	case "ln":
		if set('s', "St", "symbolic", 2) {
			return ""
		}
		_, _, rest := targetDirectory(args, "St")
		return s.firstHit(parted(rest, "St", copyValued["ln"].long), w, insideOnly)
	case "cp":
		if !set('l', "St", "link", 1) {
			return ""
		}
		reach := insideOnly
		if set('r', "St", "recursive", 3) || set('R', "St", "", 0) || set('a', "St", "archive", 2) {
			reach = anyAbove
		}
		_, _, rest := targetDirectory(args, "St")
		return s.firstHit(parted(rest, "St", copyValued["cp"].long), w, reach)
	case "pax":
		if set('r', "fopsxBEGTU", "", 0) && set('w', "fopsxBEGTU", "", 0) && set('l', "fopsxBEGTU", "", 0) {
			return s.firstHit(operands(args), w, anyAbove)
		}
	case "cpio":
		if set('p', "CDEFHIMOR", "pass-through", 2) && set('l', "CDEFHIMOR", "link", 1) && len(s.locked) > 0 {
			return lockUnseenInput
		}
	case "rsync":
		for i, arg := range args {
			dir, ok := strings.CutPrefix(arg, "--link-dest=")
			if !ok && arg == "--link-dest" && i+1 < len(args) {
				dir, ok = args[i+1], true
			}
			if ok {
				if refusal := s.hit(dir, w, anyAbove); refusal != "" {
					return refusal
				}
			}
		}
	}
	return ""
}

// flagged reports whether arg enables short option letter (stopping clusters at any letter in valued) or long option long (matching any
// prefix of at least least characters).
func flagged(arg string, letter byte, valued, long string, least int) bool {
	if name, ok := strings.CutPrefix(arg, "--"); ok {
		name, _, _ = strings.Cut(name, "=")
		return long != "" && len(name) >= least && strings.HasPrefix(long, name)
	}
	if len(arg) < 2 || arg[0] != '-' {
		return false
	}
	for _, c := range []byte(arg[1:]) {
		if c == letter {
			return true
		}
		if strings.IndexByte(valued, c) >= 0 {
			return false
		}
	}
	return false
}

func (s *lockScope) inplace(verb string, args []string, w *where) string {
	if !inplaceEditor(verb) || !inplaced(args) {
		return ""
	}
	return s.firstHit(operands(args), w, insideOnly)
}

// inplaced reports whether sed, perl, or ruby was invoked with an in-place edit flag (`-i` or `--in-place`).
func inplaced(args []string) bool {
	return slices.ContainsFunc(args, func(arg string) bool {
		return strings.HasPrefix(arg, "--in-place") || strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && strings.Contains(arg, "i")
	})
}

// find checks `find` commands for `-fprint*`/`-fls` output files, `-delete`, and `-exec`/`-execdir`/`-ok`/`-okdir` actions that write,
// allowing expressions that provably spare every locked skill and record (`findSpares`).
func (s *lockScope) find(verb string, args []string, w *where, depth int) string {
	if verb != "find" && verb != "gfind" {
		return ""
	}
	at, follows := 0, false
	for at < len(args) && (args[at] == "-H" || args[at] == "-L" || args[at] == "-P" || args[at] == "-D" ||
		strings.HasPrefix(args[at], "-O") && len(args[at]) > 2) {
		switch args[at] {
		case "-D":
			at++
		case "-L":
			follows = true
		case "-P":
			follows = false
		}
		at++
	}
	if at < len(args) && args[at] == "--" {
		at++
	}
	var starts []string
	expression := min(at, len(args))
	for _, arg := range args[expression:] {
		if arg == "" || strings.IndexByte("-(!,", arg[0]) >= 0 {
			break
		}
		starts = append(starts, arg)
		expression++
	}
	if len(starts) == 0 {
		starts = []string{"."}
	}
	for i, arg := range args {
		if (arg == "-fprint" || arg == "-fprint0" || arg == "-fprintf" || arg == "-fls") && i+1 < len(args) {
			if refusal := s.hit(args[i+1], w, insideOnly); refusal != "" {
				return refusal
			}
		}
	}
	writes := slices.Contains(args, "-delete")
	target := s.probe()
	links, wrote, texts := s.links, s.wrote, s.texts
	s.links, s.wrote, s.texts = maps.Clone(links), slices.Clone(wrote), maps.Clone(texts)
	for _, run := range s.lex.Runs(verb, args) {
		if run.Shell {
			writes = true
			continue
		}
		run.Fill = target
		probe := run.Argv(args)
		writes = writes || len(probe) > 0 && s.argv(probe, w, depth, nil, nil) != ""
	}
	s.links, s.wrote, s.texts = links, wrote, texts
	if !writes {
		return ""
	}
	refusal := s.firstHit(starts, w, anyAbove)
	if refusal == "" || s.findSpares(starts, args[expression:], follows, w, depth) {
		return ""
	}
	return refusal
}
