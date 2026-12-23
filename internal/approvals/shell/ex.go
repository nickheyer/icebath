package shell

import (
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Vim's own languages, read for the commands they run: Ex command lines (-c, --cmd, +command and the lines Ex mode reads on standard
// input), the keys typed in Normal mode, and expressions. Each reading is a closed list: an Ex command, an option, a function or a key
// the reader does not know to run nothing is reported as something the text does not show.

// Reasons Vim text runs something the reader cannot see.
const (
	exUnread  = "vim runs an Ex command that cannot be analyzed"
	exBuilt   = "vim runs a dynamically built command"
	exTyped   = "vim runs keystrokes that may execute a command"
	exShell   = "vim starts a shell"
	exForeign = "vim runs embedded script code that cannot be analyzed"
	exOption  = "vim sets an option that changes which program it runs"
	exDeep    = "vim commands nested deeper than the analyzer allows"
)

// The reader follows Ex text carried inside Ex text (execute, +command) to this depth.
const exDepth = 8

// Ex commands are sorted by how they use their argument.
const (
	// The argument runs nothing.
	exPlain = iota
	// The argument names files, which may hold a +command or a backquoted shell command.
	exFiles
	// The argument is an expression.
	exExprs
	// The argument is another Ex command.
	exModifier
	exGlobal
	exNormal
	exExecute
	exSet
	exLet
	exRead
	exWrite
	exSubstitute
	// The lines after the command are text for the buffer, up to a line holding a dot.
	exText
	exTerminal
	exStarts
	exMake
	exGrep
	exPython
	exLua
	exPerl
	exRuby
	// Code in a language the reader cannot follow.
	exOther
)

// exCommand is one Ex command the reader knows: its full name, the length of its shortest abbreviation, and its kind.
type exCommand struct {
	name string
	min  int
	kind int
}

// exKnown lists the Ex commands the reader knows, the ones that run something first so an abbreviation two of them share reads as the
// one that runs something. Every other command name is reported as unread.
var exKnown = exList(
	exTerminal, "terminal:3",
	exStarts, "shell:2",
	exMake, "make:3 lmake:4",
	exGrep, "grep:2 lgrep:3 grepadd:5 lgrepadd:6",
	exPython, "python:2 pydo:3 pyx:3 pythonx:7 pyxdo:4",
	exLua, "lua:2 luado:4",
	exPerl, "perl:2 perldo:5",
	exRuby, "ruby:3 rubydo:5",
	exOther, "tcl:2 tcldo:4 mzscheme:2",
	exExecute, "execute:3",
	exNormal, "normal:4",
	exGlobal, "global:1 vglobal:1",
	exRead, "read:1",
	exWrite, "write:1",
	exSet, "set:2 setlocal:4 setglobal:4",
	exLet, "let:3",
	exSubstitute, "substitute:1",
	exText, "append:1 insert:1 change:1",
	exModifier, "silent:3 unsilent:3 verbose:4 noautocmd:3 keepalt:5 keepjumps:5 keepmarks:3 keeppatterns:5 lockmarks:3 noswapfile:3 "+
		"hide:3 confirm:4 browse:3 tab:3 vertical:4 horizontal:3 leftabove:5 aboveleft:3 rightbelow:6 belowright:3 topleft:2 botright:2 "+
		"sandbox:3 legacy:3 windo:5 bufdo:5 tabdo:5 argdo:5 cdo:3 cfdo:4 ldo:3 lfdo:4 folddoopen:5 folddoclosed:7",
	exExprs, "echo:2 echon:5 echomsg:5 echoerr:5 call:3 eval:2 if:2 elseif:5 while:2 for:3 return:4 throw:2 unlet:3 const:4 put:2",
	exFiles, "edit:1 enew:3 file:1 saveas:3 view:3 split:2 vsplit:2 new:3 vnew:3 tabnew:6 tabedit:4 next:1 Next:1 args:2 argadd:4 wq:2 "+
		"xit:1 exit:3 update:2 wall:2 wqall:3 xall:2 cd:2 chdir:3 lcd:2 tcd:3 source:2 runtime:2 buffer:1 badd:3 diffsplit:5 find:3 "+
		"sfind:2 drop:2 wnext:2 mksession:3 mkview:5 mkexrc:2 mkvimrc:3 loadview:2 redir:4 packadd:2 colorscheme:4 compiler:4 pyfile:3 "+
		"pyxfile:4 luafile:4 rubyfile:5 tclfile:4 mzfile:3 bnext:2 bprevious:2 bfirst:2 blast:2 previous:4 rewind:3 first:3 last:2",
	exPlain, "delete:1 move:1 copy:2 t:1 join:1 yank:1 print:1 Print:1 number:2 list:1 mark:2 k:1 undo:1 redo:3 retab:3 sort:3 "+
		"center:2 left:2 right:2 nohlsearch:3 quit:1 qall:2 quitall:5 cquit:2 close:3 only:2 bdelete:2 bwipeout:2 bunload:3 "+
		"buffers:7 ls:2 tabclose:4 tabnext:4 tabprevious:4 tabonly:4 "+
		"tablast:4 pwd:2 help:1 echohl:5 stop:2 suspend:3 jumps:2 marks:5 registers:3 display:2 history:3 fold:2 foldopen:5 foldclose:5 "+
		"digraphs:3 wincmd:4 resize:3 language:3 sleep:2 redraw:4 version:2 messages:3 startinsert:4 stopinsert:5 diffthis:5 diffoff:5 "+
		"diffupdate:3 syntax:2 filetype:5 highlight:2 else:2 endif:2 endwhile:4 endfor:5 try:3 catch:3 finally:4 endtry:4 break:4 "+
		"continue:3 function:2 endfunction:4 finish:4 augroup:3 scriptencoding:7",
)

// exList builds the command table from pairs of a kind and its commands, each written name:shortest.
func exList(pairs ...any) []exCommand {
	var out []exCommand
	for i := 0; i+1 < len(pairs); i += 2 {
		for _, entry := range strings.Fields(pairs[i+1].(string)) {
			name, shortest, _ := strings.Cut(entry, ":")
			out = append(out, exCommand{name, int(shortest[0] - '0'), pairs[i].(int)})
		}
	}
	return out
}

// exLookup returns the kind for an Ex command name: the command spelled that way, or else the first one it abbreviates.
func exLookup(name string) (int, bool) {
	hit, found := 0, false
	for _, c := range exKnown {
		if c.name == name {
			return c.kind, true
		}
		if !found && len(name) >= c.min && strings.HasPrefix(c.name, name) {
			hit, found = c.kind, true
		}
	}
	return hit, found
}

var (
	// Options that take a program vim runs later (through !, :make, :grep, = and K).
	exPrograms = strs.Set("shell", "sh", "makeprg", "mp", "grepprg", "gp", "equalprg", "ep", "formatprg", "fp", "keywordprg", "kp")
	// Options that change nothing about what vim runs, by full and short name.
	exOptions = strs.Set("number", "nu", "relativenumber", "rnu", "tabstop", "ts", "shiftwidth", "sw", "softtabstop", "sts", "expandtab",
		"et", "autoindent", "ai", "smartindent", "si", "cindent", "cin", "wrap", "textwidth", "tw", "wrapmargin", "wm", "fileformat", "ff",
		"fileformats", "ffs", "fileencoding", "fenc", "fileencodings", "fencs", "encoding", "enc", "bomb", "binary", "bin", "endofline",
		"eol", "fixendofline", "fixeol", "modified", "mod", "modifiable", "ma", "readonly", "ro", "write", "hidden", "hid", "backup", "bk",
		"writebackup", "wb", "swapfile", "swf", "undofile", "udf", "ignorecase", "ic", "smartcase", "scs", "hlsearch", "hls", "incsearch",
		"is", "magic", "wrapscan", "ws", "list", "paste", "ruler", "ru", "showcmd", "sc", "showmode", "smd", "laststatus", "ls",
		"cmdheight", "ch", "scrolloff", "so", "sidescroll", "ss", "sidescrolloff", "siso", "syntax", "syn", "filetype", "ft",
		"compatible", "cp", "backspace", "bs", "mouse", "clipboard", "cb", "spell", "spelllang", "spl", "foldmethod", "fdm", "foldlevel",
		"fdl", "foldenable", "fen", "foldcolumn", "fdc", "joinspaces", "js", "formatoptions", "fo", "comments", "com", "commentstring",
		"cms", "iskeyword", "isk", "matchpairs", "mps", "virtualedit", "ve", "whichwrap", "ww", "timeout", "to", "timeoutlen", "tm",
		"ttimeout", "ttimeoutlen", "ttm", "updatetime", "ut", "history", "hi", "undolevels", "ul", "shortmess", "shm", "more",
		"lazyredraw", "lz", "visualbell", "vb", "errorbells", "eb", "belloff", "bo", "background", "bg", "termguicolors", "tgc",
		"cursorline", "cul", "cursorcolumn", "cuc", "colorcolumn", "cc", "signcolumn", "scl", "numberwidth", "nuw", "linebreak", "lbr",
		"breakindent", "bri", "showbreak", "sbr", "display", "dy", "listchars", "lcs", "fillchars", "fcs", "conceallevel", "cole",
		"splitbelow", "sb", "splitright", "spr", "autoread", "ar", "autowrite", "aw", "autowriteall", "awa", "confirm", "cf",
		"shiftround", "sr", "smarttab", "sta", "startofline", "sol", "nrformats", "nf", "maxmempattern", "mmp", "regexpengine", "re",
		"redrawtime", "rdt", "synmaxcol", "smc", "columns", "co", "lines", "verbose", "vbs", "backupcopy", "bkc", "backupext", "bex",
		"backupskip", "bsk", "wildmenu", "wmnu", "wildmode", "wim", "wildignore", "wig", "suffixes", "su", "isfname", "isf", "isident",
		"isi", "isprint", "isp", "diff", "diffopt", "dip", "scrollbind", "scb", "cursorbind", "crb", "eventignore", "ei", "title", "icon",
		"termencoding", "tenc", "ttyfast", "tf", "all", "termcap")
	// Functions an expression may call that run nothing and evaluate no text given to them.
	exPure = strs.Set("abs", "and", "append", "bufexists", "bufname", "bufnr", "byteidx", "ceil", "char2nr", "col", "copy", "count",
		"cursor", "deepcopy", "empty", "escape", "exists", "expand", "filereadable", "float2nr", "floor", "fnameescape", "fnamemodify",
		"get", "getbufline", "getcwd", "getfsize", "getftime", "getline", "getpid", "getpos", "has", "has_key", "indent", "index",
		"isdirectory", "items", "join", "keys", "len", "line", "line2byte", "localtime", "match", "matchend", "matchstr", "max", "min",
		"nr2char", "or", "printf", "range", "repeat", "reverse", "round", "search", "searchpos", "setline", "setpos", "sha256",
		"shellescape", "split", "str2nr", "strchars", "strftime", "stridx", "string", "strlen", "strpart", "strwidth", "substitute",
		"tolower", "toupper", "tr", "trim", "type", "values", "virtcol", "winnr", "xor")
)

// exBlock describes lines after an Ex command that vim reads as something other than commands: text for the buffer or code for an
// interpreter, up to a line that is marker alone.
type exBlock struct {
	open   bool
	code   bool
	kind   int
	marker string
}

// exReader gathers what Vim text runs: shell command lines, and the first reason it runs something the text does not show.
type exReader struct {
	commands []string
	unknown  string
	block    exBlock
}

// ExCommands returns the shell commands the Ex command lines in text run, as vim reads the text of -c, --cmd and +command, and the reason
// they run something the text does not show, or "". The lines after a command that takes lines (append, python <<) are not written
// there, so every line is read as a command.
func ExCommands(text string) (commands []string, unknown string) {
	var r exReader
	r.script(text, 0, false)
	return r.commands, r.unknown
}

// ExScript returns the shell commands an Ex script runs, as vim in Ex mode reads its lines on standard input, and the reason it runs
// something the script does not show, or "".
func ExScript(text string) (commands []string, unknown string) {
	var r exReader
	r.script(text, 0, true)
	return r.commands, r.unknown
}

// KeyCommands returns the shell commands keys run when vim outside Ex mode reads them on standard input, and the reason they run
// something the keys do not show, or "".
func KeyCommands(keys string) (commands []string, unknown string) {
	var r exReader
	r.typed(keys)
	return r.commands, r.unknown
}

// run adds one shell command line.
func (r *exReader) run(code string) {
	if code = strings.TrimSpace(code); code != "" {
		r.commands = append(r.commands, code)
	}
}

// unread records why the text runs something it does not show.
func (r *exReader) unread(why string) {
	if r.unknown == "" {
		r.unknown = why
	}
}

// exLines splits text into the lines vim reads it as.
func exLines(text string) []string {
	return strings.Split(strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(text), "\n")
}

// script reads Ex command lines. With blocks, the lines after a command that takes lines are that command's text or code; without, they
// are read as commands, and code a command would take from lines the text does not hold is reported.
func (r *exReader) script(text string, depth int, blocks bool) {
	if depth > exDepth {
		r.unread(exDeep)
		return
	}
	lines := exLines(text)
	for i := 0; i < len(lines); i++ {
		r.block = exBlock{}
		for rest := lines[i]; rest != ""; {
			rest = r.command(rest, depth)
		}
		block := r.block
		r.block = exBlock{}
		switch {
		case !block.open:
		case !blocks:
			if block.code {
				r.unread(exForeign)
			}
		default:
			var body []string
			for i++; i < len(lines) && strings.TrimSpace(lines[i]) != block.marker; i++ {
				body = append(body, lines[i])
			}
			if block.code {
				r.code(block.kind, strings.Join(body, "\n"))
			}
		}
	}
}

// command reads the Ex command at the front of text and returns the text after it on the same line, where the next command starts.
func (r *exReader) command(text string, depth int) string {
	text = exRange(strings.TrimLeft(text, " \t:"))
	if text == "" {
		return ""
	}
	switch c := text[0]; {
	case c == '"':
		return ""
	case c == '|':
		return text[1:]
	case c == '!':
		r.run(strings.TrimLeft(text[1:], "!"))
		return ""
	case c == '@' || c == '*':
		// The text of a register runs as commands.
		r.unread(exBuilt)
		return exAfter(text[1:])
	case strings.IndexByte("&~<>=#{}", c) >= 0:
		return exAfter(text[1:])
	case !exLetter(c):
		r.unread(exUnread)
		r.run(exBang(text))
		return exAfter(text)
	}
	end := 1
	for end < len(text) && exLetter(text[end]) {
		end++
	}
	name := text[:end]
	// The Python commands spell a version inside their name (py3, python3, py3do, py3file).
	if (name == "py" || name == "python") && end < len(text) && text[end] == '3' {
		start := end + 1
		for end = start; end < len(text) && exLetter(text[end]); end++ {
		}
		name += text[start:end]
	}
	rest := text[end:]
	kind, known := exLookup(name)
	if !known {
		// A command outside the list may run anything. A shell command or a system() call written in its argument is still read.
		r.unread(exUnread)
		arg, next := exCut(rest, false)
		r.run(exBang(arg))
		r.expr(arg)
		return next
	}
	bang := strings.HasPrefix(rest, "!")
	if bang {
		rest = rest[1:]
	}
	switch kind {
	case exModifier:
		return rest
	case exGlobal:
		// The command after the pattern runs on each matching line, with the commands after its bars.
		rest = strings.TrimLeft(rest, " \t")
		if rest == "" {
			return ""
		}
		i := 1
		for i < len(rest) && rest[i] != rest[0] {
			if rest[i] == '\\' {
				i++
			}
			i++
		}
		if i >= len(rest) {
			return ""
		}
		return rest[i+1:]
	case exNormal:
		r.keys(rest)
		return ""
	case exExecute:
		arg, next := exCut(rest, true)
		if text, ok := exLiteral(arg); ok {
			r.script(text, depth+1, false)
		} else {
			r.unread(exBuilt)
			r.expr(arg)
		}
		return next
	case exExprs:
		arg, next := exCut(rest, true)
		r.expr(arg)
		return next
	case exLet:
		arg, next := exCut(rest, true)
		r.let(arg)
		return next
	case exSet:
		arg, next := exCut(rest, false)
		r.set(arg)
		return next
	case exRead, exWrite:
		arg := strings.TrimLeft(rest, " \t")
		for strings.HasPrefix(arg, "++") {
			_, arg, _ = strings.Cut(arg, " ")
			arg = strings.TrimLeft(arg, " \t")
		}
		// read !cmd and write !cmd run cmd, and so does r!cmd, where the bang marks a shell command.
		if kind == exRead && bang || strings.HasPrefix(arg, "!") {
			r.run(strings.TrimPrefix(arg, "!"))
			return ""
		}
		arg, next := exCut(rest, false)
		r.files(arg, depth)
		return next
	case exSubstitute:
		// A ! right after the name delimits the pattern.
		if bang {
			rest = "!" + rest
		}
		return r.substitute(rest)
	case exText:
		arg, next := exCut(rest, false)
		if strings.TrimSpace(arg) == "" && next == "" {
			r.block = exBlock{open: true, marker: "."}
		}
		return next
	case exFiles:
		arg, next := exCut(rest, false)
		r.files(arg, depth)
		return next
	case exTerminal:
		arg := strings.TrimLeft(rest, " \t")
		for strings.HasPrefix(arg, "++") {
			_, arg, _ = strings.Cut(arg, " ")
			arg = strings.TrimLeft(arg, " \t")
		}
		if arg == "" {
			r.unread(exShell)
		}
		r.run(arg)
		return ""
	case exStarts:
		r.unread(exShell)
		return exAfter(rest)
	case exMake:
		r.run("make " + strings.TrimSpace(rest))
		return ""
	case exGrep:
		r.run("grep -n " + strings.TrimSpace(rest))
		return ""
	case exPython, exLua, exPerl, exRuby, exOther:
		arg := strings.TrimSpace(rest)
		if here, ok := strings.CutPrefix(arg, "<<"); ok {
			words := strings.Fields(here)
			if len(words) > 0 && words[0] == "trim" {
				words = words[1:]
			}
			r.block = exBlock{open: true, code: true, kind: kind, marker: "."}
			if len(words) > 0 {
				r.block.marker = words[0]
			}
			return ""
		}
		r.code(kind, arg)
		return ""
	}
	return exAfter(rest)
}

// exLetter reports whether c is an ASCII letter.
func exLetter(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// exRange returns text after the line range at its front: line numbers, ., $, %, marks, patterns and offsets, with , or ; between.
func exRange(text string) string {
	for i := 0; i < len(text); {
		switch c := text[i]; {
		case c == ' ' || c == '\t' || c >= '0' && c <= '9' || strings.IndexByte("%.$,;+-", c) >= 0:
			i++
		case c == '\'' && i+1 < len(text):
			i += 2
		case c == '/' || c == '?':
			for i++; i < len(text) && text[i] != c; i++ {
				if text[i] == '\\' {
					i++
				}
			}
			i++
		case c == '\\' && i+1 < len(text) && strings.IndexByte("/?&", text[i+1]) >= 0:
			i += 2
		default:
			return text[i:]
		}
	}
	return ""
}

// exCut splits text at the bar that ends the command at its front, and returns the command's argument and the text after the bar. A bar
// after a backslash or Ctrl-V belongs to the argument. With quoted, so does a bar inside a string, and || is an operator.
func exCut(text string, quoted bool) (arg, next string) {
	for i := 0; i < len(text); i++ {
		switch c := text[i]; {
		case c == '\\' || c == 0x16:
			i++
		case quoted && c == '@':
			// A register name, which may be a quote.
			i++
		case quoted && (c == '\'' || c == '"'):
			i = exStringEnd(text, i)
		case c == '|' && quoted && i+1 < len(text) && text[i+1] == '|':
			i++
		case c == '|':
			return text[:i], text[i+1:]
		}
	}
	return text, ""
}

// exAfter returns the text after the bar that ends the command at the front of text.
func exAfter(text string) string {
	_, next := exCut(text, false)
	return next
}

// exStringEnd returns the index of the quote that closes the string opening at i, or the length of text when none does. A single-quoted
// string doubles a quote inside it, and a double-quoted one escapes with a backslash.
func exStringEnd(text string, i int) int {
	quote := text[i]
	for k := i + 1; k < len(text); k++ {
		switch {
		case quote == '"' && text[k] == '\\':
			k++
		case text[k] != quote:
		case quote == '\'' && k+1 < len(text) && text[k+1] == '\'':
			k++
		default:
			return k
		}
	}
	return len(text)
}

// exWords splits an argument at blanks, except a blank right after a backslash.
func exWords(arg string) []string {
	var out []string
	start := -1
	for i := 0; i < len(arg); i++ {
		switch {
		case arg[i] == ' ' || arg[i] == '\t':
			if start >= 0 {
				out = append(out, arg[start:i])
			}
			start = -1
		default:
			if start < 0 {
				start = i
			}
			if arg[i] == '\\' {
				i++
			}
		}
	}
	if start >= 0 {
		out = append(out, arg[start:])
	}
	return out
}

// exUnescape drops the backslash before each escaped character.
func exUnescape(word string) string {
	var b strings.Builder
	for i := 0; i < len(word); i++ {
		if word[i] == '\\' && i+1 < len(word) {
			i++
		}
		b.WriteByte(word[i])
	}
	return b.String()
}

// files reads an Ex command's file arguments: a +command runs after the file opens, and a backquoted argument is a shell command
// that prints the file names, or an expression after =.
func (r *exReader) files(arg string, depth int) {
	for _, word := range exWords(arg) {
		if strings.HasPrefix(word, "+") && !strings.HasPrefix(word, "++") {
			r.script(exUnescape(word[1:]), depth+1, false)
		}
	}
	if open := strings.IndexByte(arg, '`'); open >= 0 {
		inner := arg[open+1:]
		if end := strings.LastIndexByte(inner, '`'); end >= 0 {
			inner = inner[:end]
		}
		if expr, ok := strings.CutPrefix(inner, "="); ok {
			r.expr(expr)
		} else {
			r.run(inner)
		}
	}
	// vim asks a shell to expand what it cannot expand itself.
	if strings.Contains(arg, "$(") {
		r.unread(exBuilt)
	}
}

// substitute reads the rest of a substitute command: a replacement that starts with \= is an expression.
func (r *exReader) substitute(rest string) string {
	if rest == "" {
		return ""
	}
	delim := rest[0]
	if exLetter(delim) || delim >= '0' && delim <= '9' || strings.IndexByte(" \t\\\"|", delim) >= 0 {
		// The last substitution again, with flags or a count.
		return exAfter(rest)
	}
	i := 1
	part := func() string {
		start := i
		for i < len(rest) && rest[i] != delim {
			if rest[i] == '\\' {
				i++
			}
			i++
		}
		text := rest[start:min(i, len(rest))]
		i++
		return text
	}
	part()
	if expr, ok := strings.CutPrefix(part(), `\=`); ok {
		// The expression ends at its delimiter or at the end of the line, so both readings are made.
		r.expr(expr)
		r.expr(rest)
	}
	if i >= len(rest) {
		return ""
	}
	return exAfter(rest[i:])
}

// set reads the arguments of set: an option that names a program runs it later, and an option the reader does not know is reported.
func (r *exReader) set(arg string) {
	for _, word := range exWords(arg) {
		name, value, valued := word, "", false
		if cut := strings.IndexAny(word, "=:"); cut >= 0 {
			name, value, valued = word[:cut], exUnescape(word[cut+1:]), true
		}
		if cut := strings.IndexAny(name, "&!?<^+-"); cut >= 0 {
			name = name[:cut]
		}
		name = strings.ToLower(name)
		spelled := []string{name, strings.TrimPrefix(name, "no"), strings.TrimPrefix(name, "inv")}
		switch {
		case slices.ContainsFunc(spelled, func(n string) bool { return exPrograms[n] }):
			if valued {
				// The value is a command line, and it changes what the commands after it run.
				r.run(value)
				r.unread(exOption)
			}
		case slices.ContainsFunc(spelled, func(n string) bool { return exOptions[n] }) || strings.HasPrefix(name, "t_"):
		default:
			// An option outside the list may hold an expression or name code vim runs.
			r.unread(exOption)
			r.expr(value)
		}
	}
}

// let reads the argument of let: an option or an environment variable it sets may change what vim runs, and the value is an expression.
func (r *exReader) let(arg string) {
	target := strings.TrimLeft(arg, " \t")
	switch {
	case strings.HasPrefix(target, "&"):
		name := strings.TrimPrefix(strings.TrimPrefix(target[1:], "l:"), "g:")
		end := 0
		for end < len(name) && (exLetter(name[end]) || name[end] == '_') {
			end++
		}
		switch option := strings.ToLower(name[:end]); {
		case exPrograms[option]:
			r.unread(exOption)
			if _, value, ok := strings.Cut(name[end:], "="); ok {
				if text, ok := exLiteral(value); ok {
					r.run(text)
				}
			}
		case !exOptions[option]:
			r.unread(exOption)
		}
	case strings.HasPrefix(target, "$"):
		// An environment variable reaches every program vim runs.
		r.unread(exOption)
	}
	r.expr(arg)
}

// expr reads an expression: system() of a string literal runs it, and a call of anything but a function known to run nothing is
// reported.
func (r *exReader) expr(text string) {
	for _, m := range vimSystem().FindAllStringSubmatch(text, -1) {
		if literal, ok := vimLiteral(m[1]); ok {
			r.run(literal)
		} else {
			r.unread(exBuilt)
		}
	}
	// A backquote or $( in a name given to expand runs a shell, and \= in a substitute replacement is an expression inside a string.
	shelled := strings.Contains(text, "`") || strings.Contains(text, "$(")
	evaluated := strings.Contains(text, `\=`)
	bare := exBare(text)
	for i := 0; i < len(bare); i++ {
		if bare[i] != '(' {
			continue
		}
		start := i
		for start > 0 && (exLetter(bare[start-1]) || bare[start-1] >= '0' && bare[start-1] <= '9' || strings.IndexByte("_:#.", bare[start-1]) >= 0) {
			start--
		}
		switch name := bare[start:i]; {
		case name == "system" || name == "systemlist":
		case name == "":
			// A parenthesis after a value calls it. Any other one groups.
			if i > 0 && strings.IndexByte(")]}'\"", bare[i-1]) >= 0 {
				r.unread(exBuilt)
			}
		case !exPure[name] || name == "expand" && shelled || name == "substitute" && evaluated:
			r.unread(exBuilt)
		}
	}
}

// exBare returns an expression without the text inside its strings, so what is left is code.
func exBare(text string) string {
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		switch c := text[i]; {
		case c == '@' && i+1 < len(text):
			// A register name, which may be a quote.
			b.WriteString("@r")
			i++
		case c == '\'' || c == '"':
			i = exStringEnd(text, i)
			b.WriteString(`""`)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// Keys a double-quoted Vim string spells as \<name>, each with the character it becomes.
var exKeyNames = map[string]string{"cr": "\r", "enter": "\r", "return": "\r", "nl": "\n", "esc": "\x1b", "tab": "\t", "space": " ",
	"lt": "<", "bar": "|", "bslash": `\`}

// exLiteral returns the text an expression made only of string literals joined with . or .. evaluates to, and whether it is one. A
// key spelled another way becomes a control character, which every reader reports.
func exLiteral(expr string) (string, bool) {
	var b strings.Builder
	found := false
	for i := 0; i < len(expr); {
		switch c := expr[i]; {
		case c == ' ' || c == '\t':
			i++
		case c == '.' && found:
			i++
		case c == '\'':
			end := exStringEnd(expr, i)
			if end >= len(expr) {
				return "", false
			}
			b.WriteString(strings.ReplaceAll(expr[i+1:end], "''", "'"))
			i, found = end+1, true
		case c == '"':
			end := exStringEnd(expr, i)
			if end >= len(expr) {
				return "", false
			}
			body := expr[i+1 : end]
			for k := 0; k < len(body); k++ {
				if body[k] != '\\' || k+1 >= len(body) {
					b.WriteByte(body[k])
					continue
				}
				k++
				switch e := body[k]; e {
				case 'n':
					b.WriteByte('\n')
				case 'r':
					b.WriteByte('\r')
				case 't':
					b.WriteByte('\t')
				case 'e':
					b.WriteByte(0x1b)
				case '<':
					width := strings.IndexByte(body[k:], '>')
					if width < 0 {
						b.WriteByte(e)
						continue
					}
					key, ok := exKeyNames[strings.ToLower(body[k+1:k+width])]
					if !ok {
						key = "\x01"
					}
					b.WriteString(key)
					k += width
				default:
					b.WriteByte(e)
				}
			}
			i, found = end+1, true
		default:
			return "", false
		}
	}
	return b.String(), found
}

// code reads code an Ex command gives an interpreter built into vim, as the command line that runs the same code. Code that mentions
// vim may call back into it, which this reading does not follow.
func (r *exReader) code(kind int, code string) {
	if strings.TrimSpace(code) == "" {
		return
	}
	if strings.Contains(strings.ToLower(code), "vim") {
		r.unread(exForeign)
	}
	switch kind {
	case exPython:
		r.run(Join("python3", "-c", code))
	case exLua:
		r.run(Join("lua", "-e", code))
	case exPerl:
		r.run(Join("perl", "-e", code))
	case exRuby:
		r.run(Join("ruby", "-e", code))
	default:
		r.unread(exForeign)
	}
}

// exControl reports whether text holds a control character other than a tab or an escape.
func exControl(text string) bool {
	return strings.ContainsFunc(text, func(c rune) bool { return c < 0x20 && c != '\t' && c != 0x1b || c == 0x7f })
}

// keys reads keys typed in Normal mode on one line. The keys that reach a command line, a filter, a register's text, the keyword
// program or the program that opens a link, and control characters, may run a command.
func (r *exReader) keys(text string) {
	if strings.ContainsAny(text, ":!@KQ") || strings.Contains(text, "gx") || exControl(text) {
		r.unread(exTyped)
		r.run(exBang(text))
		r.expr(text)
	}
}

// typed reads keys vim reads on standard input outside Ex mode: a line that starts with a colon is an Ex command line, and any other
// line is keys.
func (r *exReader) typed(keys string) {
	for _, line := range exLines(keys) {
		line = strings.TrimLeft(line, "\x1b")
		if command, ok := strings.CutPrefix(line, ":"); ok && !exControl(command) {
			r.script(command, 1, false)
			continue
		}
		r.keys(line)
	}
}

// remote reads keys --remote-send types into another vim, where a key is also spelled <name>.
func (r *exReader) remote(keys string) {
	if strings.Contains(keys, "<") {
		r.unread(exTyped)
		r.run(exBang(keys))
		return
	}
	r.typed(keys)
}
