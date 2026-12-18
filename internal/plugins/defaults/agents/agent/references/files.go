package references

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	pathpkg "path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/references"
	referencesconfig "github.com/nickheyer/icebath/v2/internal/references/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Shell startup files of a home, never attached because they hold login scripts and often exported keys.
var startupFiles = []string{".bashrc", ".zshrc", ".profile", ".bash_profile", ".zprofile", ".zshenv", ".zlogin", ".bash_login"}

var (
	// Extensions treated as text regardless of MIME type.
	textExtensions = []string{".py", ".md", ".txt", ".json", ".yaml", ".yml", ".toml", ".js", ".ts"}
	// SQLite database and journal extensions never opened raw to avoid dropping connection locks on close.
	databases = []string{".db", ".sqlite", ".sqlite3", ".db-wal", ".db-shm", ".db-journal", ".sqlite-wal", ".sqlite-shm", ".sqlite-journal",
		".sqlite3-wal", ".sqlite3-shm", ".sqlite3-journal"}
)

// fence returns the syntax-highlighting fence language for a lowercased file extension, or "" for an extension without one.
func fence(ext string) string {
	switch ext {
	case ".py":
		return "python"
	case ".js":
		return "javascript"
	case ".ts":
		return "typescript"
	case ".tsx":
		return "tsx"
	case ".jsx":
		return "jsx"
	case ".json":
		return "json"
	case ".md":
		return "markdown"
	case ".sh":
		return "bash"
	case ".yml", ".yaml":
		return "yaml"
	case ".toml":
		return "toml"
	case ".go":
		return "go"
	case ".rs":
		return "rust"
	case ".java":
		return "java"
	case ".c", ".h":
		return "c"
	case ".cc", ".cpp", ".hpp":
		return "cpp"
	case ".rb":
		return "ruby"
	case ".php":
		return "php"
	case ".html":
		return "html"
	case ".css":
		return "css"
	case ".sql":
		return "sql"
	case ".kt":
		return "kotlin"
	case ".swift":
		return "swift"
	case ".cs":
		return "csharp"
	case ".lua":
		return "lua"
	case ".proto":
		return "protobuf"
	}
	return ""
}

const (
	// Bytes read when sniffing text vs. binary files.
	sniffed = 4096
	// Approximate characters per token used for budget checks before reading.
	charsPerToken = 4
	// Maximum entries shown in a @folder listing and maximum files scanned.
	shownEntries = 200
	scanned      = 5000
	// Per-file and cumulative byte limits for counting lines in @folder listings.
	countedFile  = 4 << 20
	countedFiles = 32 << 20
)

// Resolves target to an admitted absolute path (following symlinks), rejecting guarded files, home secrets, and disallowed outside paths.
func (b *builtin) resolve(ctx context.Context, ask references.Ask, target string) (string, error) {
	cfg := ask.Config
	named := fsx.ExpandHome(strings.TrimSpace(target))
	if named == "" {
		return "", errors.New("Reference path is empty.")
	}
	if !filepath.IsAbs(named) {
		if ask.Folder == "" {
			return "", errors.New("Session has no working directory, so the path must be absolute.")
		}
		named = filepath.Join(ask.Folder, named)
	}
	if refusal := b.guards.Unreadable(cfg, named); refusal != "" {
		return "", errors.New(strs.Full(refusal))
	}
	resolved := fsx.Resolved(named)
	if refusal := secret(cfg, resolved); refusal != "" {
		return "", errors.New(refusal)
	}
	if ask.Folder != "" && fsx.Within(resolved, fsx.Resolved(ask.Folder)) || cached(cfg, resolved) {
		return resolved, nil
	}
	outside := "Path lies outside the session directory (" + ask.Folder + "),"
	if ask.Folder == "" {
		outside = "Session has no working directory,"
	}
	switch {
	case ask.Chat:
		return "", fmt.Errorf("%s and chat users can only attach files from the session directory or their chat.", outside)
	case cfg.GetString(referencesconfig.Outside) == referencesconfig.OutsideAllow:
		return resolved, nil
	case cfg.GetString(referencesconfig.Outside) == referencesconfig.OutsideNever:
		return "", fmt.Errorf("%s and Outside paths is set to Never under References in /settings.", outside)
	case ask.Gate == nil:
		return "", fmt.Errorf("%s and no interactive approver is available.", outside)
	}
	subject := "Attaching " + resolved + " (outside the session directory) to a message"
	err := ask.Gate(ctx, tools.Gate{Key: "attach_outside:" + resolved, Description: "attach a file outside the session directory",
		Target: resolved, Subject: subject, Noun: "attachments outside the session directory",
		Advice:  "Copy the file into the session directory, or set Outside paths to Allow under References in /settings.",
		Blocked: "Not attached: " + resolved + " is outside the session directory and no approver is available."})
	if err != nil {
		return "", fmt.Errorf("%s and reading it was not allowed: %s", outside, strs.Lower(strs.Full(err.Error())))
	}
	return resolved, nil
}

// Secret returns why resolved cannot be attached when it is a shell startup file or a credential location (config.Secrets) of a home, or
// "" when nothing forbids it. Attachments staged by path apply the same rule as references typed into a message.
func Secret(cfg *config.Config, resolved string) string { return secret(cfg, resolved) }

// Returns a refusal message if resolved points to a shell startup file or a credential location of a home.
func secret(cfg *config.Config, resolved string) string {
	homes := terminal.Homes(cfg)
	for _, home := range homes {
		if slices.ContainsFunc(startupFiles, func(name string) bool { return fsx.Fold(resolved) == fsx.Fold(filepath.Join(home, name)) }) {
			return "File in your home directory contains login scripts and cannot be attached."
		}
	}
	if cfg.Secrets().Held(resolved, homes, nil) {
		return "File or folder in your home directory holds keys or credentials and cannot be attached."
	}
	return ""
}

// Reports whether resolved is inside a profile cache directory readable by the agent.
func cached(cfg *config.Config, resolved string) bool {
	dir := cfg.ProfileDir(cfg.Profile())
	for _, cache := range terminal.CacheDirs {
		if fsx.Within(resolved, fsx.Resolved(filepath.Join(dir, filepath.FromSlash(cache)))) {
			return true
		}
	}
	return false
}

// Returns the source path to read from and a release callback; for chat users, checks gateway sendability and uses the copied snapshot.
func (b *builtin) unsent(ask references.Ask, path string) (string, func(), error) {
	if !ask.Chat || b.chats == nil || b.chats.Host() == nil {
		return path, func() {}, nil
	}
	copied, why := b.chats.Host().Unsendable(ask.Config, path)
	if why != "" {
		return "", nil, errors.New("Not attached for chat users because " + strs.Lower(strs.Full(why)))
	}
	return copied.Path, copied.Release, nil
}

// Expands @file: references to fenced text (or line ranges), delegating binaries, databases, and oversized files to on-disk notices.
func (b *builtin) file(ctx context.Context, ask references.Ask, ref references.Reference) (string, error) {
	// path is the local file to read. For sandbox files, path is a fetched local copy and boxed is the sandbox path reported to the agent.
	path, boxed, done, err := b.located(ctx, ask, ref.Target)
	if err != nil {
		return "", err
	}
	defer done()
	info, err := os.Stat(path)
	switch {
	case err != nil:
		return "", fmt.Errorf("File not found: %s.", strs.Filled(boxed, path))
	case info.IsDir():
		return "", fmt.Errorf("%s is a directory. Attach it with @folder:%s.", strs.Filled(boxed, path), written(ref.Target))
	case !info.Mode().IsRegular():
		return "", fmt.Errorf("%s is not a regular file (may be a device or pipe).", strs.Filled(boxed, path))
	}
	// Read bytes from source while labeling the output with the original path.
	source, release, err := b.unsent(ask, path)
	if err != nil {
		return "", err
	}
	defer release()
	// Labels the file using the path visible to the agent (its sandbox path if fetched from a sandbox).
	named := strs.Filled(boxed, path)
	if slices.Contains(databases, strings.ToLower(filepath.Ext(named))) {
		return b.onDisk(ask, ref, named, info.Size(), "SQLite database", "not previewed: reading the file directly would drop a live "+
			"database's connection locks.", "Use read_file, which reads databases through SQLite, to see its tables and rows."), nil
	}
	if text, read, err := b.documentText(ctx, ask, ref, named, source, info.Size()); read {
		return text, err
	}
	if kind, err := binary(source); err != nil {
		return "", fmt.Errorf("%s could not be read: %s", named, strs.Lower(strs.Full(err.Error())))
	} else if kind != "" {
		return b.onDisk(ask, ref, named, info.Size(), kind, "binary file, not inlined as text.", "Use your tools to work with it (read or "+
			"convert it, extract its text, or view/render it as needed). Do not tell the user the file type is unsupported."), nil
	}
	budget := max(ask.Budget, 1) * charsPerToken
	var text string
	if ref.Start > 0 {
		windowed, over, err := lines(source, ref.Start, ref.End, budget)
		switch {
		case err != nil:
			return "", fmt.Errorf("%s could not be read: %s", named, strs.Lower(strs.Full(err.Error())))
		case over > 0:
			return b.oversized(ask, ref, named, info.Size(), over/charsPerToken), nil
		case windowed == "":
			return "", fmt.Errorf("%s has no lines %d to %d.", named, ref.Start, ref.End)
		}
		text = windowed
	} else {
		if info.Size() > int64(budget) {
			return b.oversized(ask, ref, named, info.Size(), int(info.Size())/charsPerToken), nil
		}
		data, err := os.ReadFile(source)
		if err != nil {
			return "", fmt.Errorf("%s could not be read: %s", named, strs.Lower(strs.Full(err.Error())))
		}
		text = readable(string(data))
	}
	tokens := ask.Tokens(text)
	if tokens > ask.Budget {
		return b.oversized(ask, ref, named, info.Size(), tokens), nil
	}
	return fmt.Sprintf("%s %s (%d tokens)\n```%s\n%s\n```", references.SignFile, ref.Raw, tokens, fence(strings.ToLower(filepath.Ext(named))),
		text), nil
}

// Formats a path for reference syntax, quoting if it contains whitespace.
func written(path string) string {
	if !strings.ContainsAny(path, " \t") {
		return path
	}
	if strings.Contains(path, `"`) {
		return "`" + path + "`"
	}
	return `"` + path + `"`
}

// Returns the MIME or magic-signature type for binary files, or empty for text.
func binary(path string) (string, error) {
	ext := strings.ToLower(filepath.Ext(path))
	kind, _, _ := mime.ParseMediaType(mime.TypeByExtension(ext))
	if kind != "" && !strings.HasPrefix(kind, "text/") && !slices.Contains(textExtensions, ext) && !strings.HasSuffix(kind, "json") &&
		!strings.HasSuffix(kind, "xml") && !strings.HasSuffix(kind, "javascript") {
		return kind, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	head := make([]byte, sniffed)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", err
	}
	head = head[:n]
	if found := tools.Identify(head); found != "" {
		return found, nil
	}
	if bytes.IndexByte(head, 0) >= 0 {
		return cmp.Or(kind, "application/octet-stream"), nil
	}
	return "", nil
}

// Reads lines [first, last] within a char budget without loading the entire file; returns over > 0 if exceeded.
func lines(path string, first, last, chars int) (string, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	reader := bufio.NewReaderSize(f, 64<<10)
	var out strings.Builder
	line := 1
	for line <= last {
		chunk, err := reader.ReadSlice('\n')
		if line >= first {
			if out.Len()+len(chunk) > chars {
				return "", out.Len() + len(chunk), nil
			}
			out.Write(chunk)
		}
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			line = last + 1
		case err != nil:
			return "", 0, err
		default:
			line++
		}
	}
	return readable(out.String()), 0, nil
}

// UTF-8 BOM and replacement character constants.
const (
	byteOrderMark = "\xef\xbb\xbf"
	replacement   = "\xef\xbf\xbd"
)

// Normalizes text to valid UTF-8 and strips any leading BOM.
func readable(text string) string {
	return strings.TrimPrefix(strings.ToValidUTF8(text, replacement), byteOrderMark)
}

// Formats a reference block pointing to an on-disk file when content cannot be inlined.
func (b *builtin) onDisk(ask references.Ask, ref references.Reference, path string, size int64, kind, why, guidance string) string {
	shown := path
	if b.terminal != nil {
		shown = b.terminal.Visible(ask.Config, path)
	}
	return fmt.Sprintf("%s %s (%s, %s): %s Available on disk at `%s`. %s", references.SignOnDisk, ref.Raw, kind,
		strs.Size(float64(size)), why, shown, guidance)
}

// Formats an on-disk notice for text files exceeding the token budget.
func (b *builtin) oversized(ask references.Ask, ref references.Reference, path string, size int64, tokens int) string {
	return b.onDisk(ask, ref, path, size, fmt.Sprintf("text file, approximately %d tokens", tokens), "too large to inline safely.",
		"Use read_file with a narrow line range, search_files, or terminal/code tools to inspect only the relevant parts. Do not load the "+
			"entire file into context.")
}

// Expands @folder: references to an indented directory listing of up to 200 entries.
func (b *builtin) folder(ctx context.Context, ask references.Ask, ref references.Reference) (string, error) {
	here, there := b.placed(ask, ref.Target)
	if there != "" {
		return b.boxedFolder(ctx, ask, ref, there)
	}
	path, err := b.resolve(ctx, ask, here)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	switch {
	case err != nil:
		return "", fmt.Errorf("Directory not found: %s.", path)
	case !info.IsDir():
		return "", fmt.Errorf("%s is a file. Attach it with @file:%s.", path, written(ref.Target))
	}
	shown := path
	if ask.Folder != "" {
		if rel, err := filepath.Rel(fsx.Resolved(ask.Folder), path); err == nil && filepath.IsLocal(rel) {
			shown = filepath.ToSlash(rel)
		}
	}
	listing := strings.TrimSuffix(shown, "/") + "/\n" + tree(path, listFiles(ctx, path, scanned), true)
	return references.Block(ask, references.SignFolder, ref.Raw, strings.TrimRight(listing, "\n")), nil
}

// boxedFolder expands @folder: for a sandbox directory listed via a command inside the sandbox. Chat users are restricted to the
// session's working folder.
func (b *builtin) boxedFolder(ctx context.Context, ask references.Ask, ref references.Reference, at string) (string, error) {
	title, _ := b.sandboxed(ask)
	lease, start, err := b.leased(ctx, ask)
	if err != nil {
		return "", err
	}
	home := strings.TrimSuffix(lease.Env.SandboxHome(), "/")
	lease.Release()
	switch {
	case at == "~" || strings.HasPrefix(at, "~/"):
		if home == "" {
			return "", fmt.Errorf("The %s sandbox home folder is unknown. Specify an absolute path starting with /.", title)
		}
		at = home + at[1:]
	case !strings.HasPrefix(at, "/"):
		at = pathpkg.Join(start, at)
	}
	at = pathpkg.Clean(at)
	if ask.Chat && at != start && !strings.HasPrefix(at, strings.TrimSuffix(start, "/")+"/") {
		return "", fmt.Errorf("Path lies outside the session directory (%s), and chat users can only attach folders from the session "+
			"directory.", start)
	}
	files, err := b.boxedFiles(ctx, ask, at, scanned)
	if err != nil {
		return "", fmt.Errorf("%s could not be listed in the %s sandbox: %s", at, title, strs.Lower(err.Error()))
	}
	shown := at
	if rel, ok := strings.CutPrefix(at, strings.TrimSuffix(start, "/")+"/"); ok {
		shown = rel
	}
	listing := strings.TrimSuffix(shown, "/") + "/\n" + tree(at, files, false)
	return references.Block(ask, references.SignFolder, ref.Raw, strings.TrimRight(listing, "\n")), nil
}

// Renders an indented tree of relative slash-separated file paths, directories first. sized says the files are on this computer,
// where each is shown with its line count or size.
func tree(root string, files []string, sized bool) string {
	type node struct {
		dirs  map[string]*node
		files []string
	}
	top := &node{dirs: map[string]*node{}}
	for _, file := range files {
		at := top
		parts := strings.Split(file, "/")
		for _, part := range parts[:len(parts)-1] {
			next, ok := at.dirs[part]
			if !ok {
				next = &node{dirs: map[string]*node{}}
				at.dirs[part] = next
			}
			at = next
		}
		at.files = append(at.files, parts[len(parts)-1])
	}
	var out strings.Builder
	shown, counted := 0, 0
	var walk func(at *node, folder string, depth int) bool
	walk = func(at *node, folder string, depth int) bool {
		indent := strings.Repeat("  ", depth)
		names := make([]string, 0, len(at.dirs))
		for name := range at.dirs {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			if shown >= shownEntries {
				return false
			}
			shown++
			out.WriteString(indent + "- " + name + "/\n")
			if !walk(at.dirs[name], filepath.Join(folder, name), depth+1) {
				return false
			}
		}
		slices.Sort(at.files)
		for _, name := range at.files {
			if shown >= shownEntries {
				return false
			}
			shown++
			if !sized {
				out.WriteString(indent + "- " + name + "\n")
				continue
			}
			out.WriteString(indent + "- " + name + " (" + describe(filepath.Join(folder, name), &counted) + ")\n")
		}
		return true
	}
	if !walk(top, root, 0) {
		out.WriteString("- ...\n")
	}
	return out.String()
}

// Returns a line count for text files or a byte-size label for binaries, databases, and large files.
func describe(path string, counted *int) string {
	info, err := os.Stat(path)
	if err != nil {
		return "unknown size"
	}
	size := info.Size()
	if slices.Contains(databases, strings.ToLower(filepath.Ext(path))) || size > countedFile || *counted+int(size) > countedFiles {
		return fmt.Sprintf("%d bytes", size)
	}
	if size == 0 {
		return "0 lines"
	}
	if kind, err := binary(path); err != nil || kind != "" {
		return fmt.Sprintf("%d bytes", size)
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Sprintf("%d bytes", size)
	}
	defer f.Close()
	*counted += int(size)
	n := 0
	var last byte
	readAny := false
	chunk := make([]byte, 1<<20)
	for {
		read, err := f.Read(chunk)
		if read > 0 {
			n += bytes.Count(chunk[:read], []byte{'\n'})
			last = chunk[read-1]
			readAny = true
		}
		if err != nil {
			break
		}
	}
	if !readAny {
		return "0 lines"
	}
	if last != '\n' {
		n++
	}
	return strs.Count(n, "line")
}

// Lists up to most relative file paths under folder, preferring git ls-files when inside a repo.
func listFiles(ctx context.Context, folder string, most int) []string {
	if files, ok := tracked(ctx, folder, most); ok {
		return files
	}
	var out []string
	filepath.WalkDir(folder, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if len(out) >= most {
			return filepath.SkipAll
		}
		name := entry.Name()
		if path != folder && (strings.HasPrefix(name, ".") || entry.IsDir() && tools.Skipped(name)) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !entry.IsDir() {
			if rel, err := filepath.Rel(folder, path); err == nil {
				out = append(out, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	return out
}
