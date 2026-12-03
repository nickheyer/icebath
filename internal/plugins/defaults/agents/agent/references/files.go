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

// Files of a home a reference never attaches, as they hold keys or what runs as the user logs in
var homeFiles = []string{".ssh/authorized_keys", ".ssh/id_rsa", ".ssh/id_ed25519", ".ssh/config", ".bashrc", ".zshrc", ".profile",
	".bash_profile", ".zprofile", ".netrc", ".pgpass", ".npmrc", ".pypirc", ".git-credentials"}

// Folders of a home a reference never attaches anything of, as they hold keys and passwords
var homeFolders = []string{".ssh", ".aws", ".gnupg", ".kube", ".docker", ".azure", ".config/gh", ".config/gcloud"}

// Extensions a file is read as text by whatever their media type says, and the language a fenced block of each is marked with
var (
	textExtensions = strs.Set(".py", ".md", ".txt", ".json", ".yaml", ".yml", ".toml", ".js", ".ts")
	fences         = map[string]string{".py": "python", ".js": "javascript", ".ts": "typescript", ".tsx": "tsx", ".jsx": "jsx",
		".json": "json", ".md": "markdown", ".sh": "bash", ".yml": "yaml", ".yaml": "yaml", ".toml": "toml", ".go": "go", ".rs": "rust",
		".java": "java", ".c": "c", ".h": "c", ".cc": "cpp", ".cpp": "cpp", ".hpp": "cpp", ".rb": "ruby", ".php": "php", ".html": "html",
		".css": "css", ".sql": "sql", ".kt": "kotlin", ".swift": "swift", ".cs": "csharp", ".lua": "lua", ".proto": "protobuf"}
	// Names of SQLite databases and their journals, never opened raw: a process that closes a file of a database it holds open drops the
	// locks its own connection holds on it
	databases = strs.Set(".db", ".sqlite", ".sqlite3", ".db-wal", ".db-shm", ".db-journal", ".sqlite-wal", ".sqlite-shm", ".sqlite-journal",
		".sqlite3-wal", ".sqlite3-shm", ".sqlite3-journal")
)

const (
	// Bytes of a file read to tell text from binary
	sniffed = 4096
	// Characters a token holds in the rough count the budget of a file is measured in before it is read
	charsPerToken = 4
	// Entries a folder's listing names at most, and files of a folder looked at for a listing or a completion
	shownEntries = 200
	scanned      = 5000
	// Bytes of a file whose lines a listing counts, and of every file it counts them of together, past which it gives sizes
	countedFile  = 4 << 20
	countedFiles = 32 << 20
)

// Where the path a reference names lies, the links of it followed, once it may be read for the message: never a file the guards of the
// tools refuse or a key of the home; in the session's folder or in the caches of the profile the agent reads files of, else, beyond them,
// what the settings allow for the place the person wrote from: nothing from a chat app, and nothing a run nobody watches can't be asked of
func (b *builtin) resolve(ctx context.Context, ask references.Ask, target string) (string, error) {
	cfg := ask.Config
	named := fsx.ExpandHome(strings.TrimSpace(target))
	if named == "" {
		return "", errors.New("It names no path.")
	}
	if !filepath.IsAbs(named) {
		if ask.Folder == "" {
			return "", errors.New("The session works in no folder, so a path that does not start at the root names nothing.")
		}
		named = filepath.Join(ask.Folder, named)
	}
	if refusal := b.guards.Unreadable(cfg, named); refusal != "" {
		return "", errors.New(strs.Full(refusal))
	}
	resolved := fsx.Resolved(named)
	if refusal := secret(resolved); refusal != "" {
		return "", errors.New(refusal)
	}
	if ask.Folder != "" && fsx.Within(resolved, fsx.Resolved(ask.Folder)) || cached(cfg, resolved) {
		return resolved, nil
	}
	outside := "It lies outside the folder this session works in, " + ask.Folder + ","
	if ask.Folder == "" {
		outside = "This session works in no folder,"
	}
	switch {
	case ask.Chat:
		return "", fmt.Errorf("%s and people in chat apps attach files of the session's folder and of their chat alone.", outside)
	case cfg.GetString(referencesconfig.Outside) == referencesconfig.OutsideAllow:
		return resolved, nil
	case cfg.GetString(referencesconfig.Outside) == referencesconfig.OutsideNever:
		return "", fmt.Errorf("%s and Outside paths is Never under References in /settings.", outside)
	case ask.Gate == nil:
		return "", fmt.Errorf("%s and nobody is there to allow reading it.", outside)
	}
	subject := "Attaching " + resolved + ", which lies outside the folder of the session, to a message"
	err := ask.Gate(ctx, tools.Gate{Key: "attach_outside:" + resolved, Description: "attach a file outside the session's folder",
		Target: resolved, Subject: subject, Noun: "attachments outside the folder",
		Advice:  "Copy the file into the session's folder, or set Outside paths to Allow under References in /settings.",
		Blocked: "Not attached: " + resolved + " lies outside the session's folder and nobody was there to allow reading it."})
	if err != nil {
		return "", fmt.Errorf("%s and reading it was not allowed: %s", outside, strs.Lower(strs.Full(err.Error())))
	}
	return resolved, nil
}

// Why a path is a key of a home a reference never attaches, empty for one that is none
func secret(resolved string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	home = fsx.Resolved(home)
	for _, name := range homeFiles {
		if resolved == filepath.Join(home, filepath.FromSlash(name)) {
			return "It is a file of your home that holds keys or runs as you sign in, which is never attached."
		}
	}
	for _, folder := range homeFolders {
		if fsx.Within(resolved, filepath.Join(home, filepath.FromSlash(folder))) {
			return "It lies in a folder of your home that holds keys and passwords, which is never attached."
		}
	}
	return ""
}

// Whether a path lies in a cache of the profile the agent reads files of, such as the files sent in a chat or pasted in the app
func cached(cfg *config.Config, resolved string) bool {
	dir := cfg.ProfileDir(cfg.Profile())
	for _, cache := range terminal.CacheDirs {
		if fsx.Within(resolved, fsx.Resolved(filepath.Join(dir, filepath.FromSlash(cache)))) {
			return true
		}
	}
	return false
}

// Where the bytes of a file a reference attaches are read from, and what lets that go: for a reference of a chat's person, the copy of its
// bytes the check of the chat apps made, so what they are brought is what was checked; the file itself for any other. What a chat's person
// may not be sent is not attached for them either, as a reference of theirs brings it to them
func (b *builtin) unsent(ask references.Ask, path string) (string, func(), error) {
	if !ask.Chat || b.chats == nil || b.chats.Host() == nil {
		return path, func() {}, nil
	}
	copied, why := b.chats.Host().Unsendable(ask.Config, path)
	if why != "" {
		return "", nil, errors.New("It is not attached for people in chat apps, as " + strs.Lower(strs.Full(why)))
	}
	return copied.Path, copied.Release, nil
}

// @file: the text of the file, or of the lines it names, fenced with its language; a file that holds no text, a database, or one larger
// than a reference may attach named by where the agent's commands find it
func (b *builtin) file(ctx context.Context, ask references.Ask, ref references.Reference) (string, error) {
	path, err := b.resolve(ctx, ask, ref.Target)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	switch {
	case err != nil:
		return "", fmt.Errorf("There is no file %s.", path)
	case info.IsDir():
		return "", fmt.Errorf("%s is a folder. Attach it with @folder:%s.", path, written(ref.Target))
	case !info.Mode().IsRegular():
		return "", fmt.Errorf("%s is no regular file, such as a device or a pipe.", path)
	}
	// The bytes are read from source, and the file is named by its path
	source, release, err := b.unsent(ask, path)
	if err != nil {
		return "", err
	}
	defer release()
	if databases[strings.ToLower(filepath.Ext(path))] {
		return b.onDisk(ask, ref, path, info.Size(), "SQLite database", "not previewed: reading the file directly would drop the locks the "+
			"connections of a live database hold.", "Use read_file, which reads databases through SQLite, to see its tables and rows."), nil
	}
	if text, read, err := b.documentText(ctx, ask, ref, path, source, info.Size()); read {
		return text, err
	}
	if kind, err := binary(source); err != nil {
		return "", fmt.Errorf("%s could not be read: %s", path, strs.Lower(strs.Full(err.Error())))
	} else if kind != "" {
		return b.onDisk(ask, ref, path, info.Size(), kind, "binary file, not inlined as text.", "Use your tools to work with it (read or "+
			"convert it, extract its text, or view/render it as needed); do not tell the user the file type is unsupported."), nil
	}
	budget := max(ask.Budget, 1) * charsPerToken
	var text string
	if ref.Start > 0 {
		windowed, over, err := lines(source, ref.Start, ref.End, budget)
		switch {
		case err != nil:
			return "", fmt.Errorf("%s could not be read: %s", path, strs.Lower(strs.Full(err.Error())))
		case over > 0:
			return b.oversized(ask, ref, path, info.Size(), over/charsPerToken), nil
		case windowed == "":
			return "", fmt.Errorf("%s holds nothing at lines %d to %d.", path, ref.Start, ref.End)
		}
		text = windowed
	} else {
		if info.Size() > int64(budget) {
			return b.oversized(ask, ref, path, info.Size(), int(info.Size())/charsPerToken), nil
		}
		data, err := os.ReadFile(source)
		if err != nil {
			return "", fmt.Errorf("%s could not be read: %s", path, strs.Lower(strs.Full(err.Error())))
		}
		text = readable(string(data))
	}
	tokens := ask.Tokens(text)
	if tokens > ask.Budget {
		return b.oversized(ask, ref, path, info.Size(), tokens), nil
	}
	return fmt.Sprintf("%s %s (%d tokens)\n```%s\n%s\n```", references.SignFile, ref.Raw, tokens, fences[strings.ToLower(filepath.Ext(path))],
		text), nil
}

// The path as a person writes it after a prefix, quoted when it holds a space
func written(path string) string {
	if !strings.ContainsAny(path, " \t") {
		return path
	}
	if strings.Contains(path, `"`) {
		return "`" + path + "`"
	}
	return `"` + path + `"`
}

// Kind of binary file the path holds by its media type, unless its extension is one of text, or by the bytes it starts with: a signature,
// else a zero byte among them; empty for text
func binary(path string) (string, error) {
	ext := strings.ToLower(filepath.Ext(path))
	kind, _, _ := mime.ParseMediaType(mime.TypeByExtension(ext))
	if kind != "" && !strings.HasPrefix(kind, "text/") && !textExtensions[ext] && !strings.HasSuffix(kind, "json") &&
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

// Lines first to last of the file, those past its end left out, read a piece at a time so a long file is never held whole, empty when
// the file ends before them; past the characters given, nothing and the characters read of the window by then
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

// Marks of UTF-8 text: the byte order mark a file may start with, and the character that stands for bytes that are no text
const (
	byteOrderMark = "\xef\xbb\xbf"
	replacement   = "\xef\xbf\xbd"
)

// Text of a file as the model reads it: bytes that are no UTF-8 replaced, and the byte order mark it starts with left out
func readable(text string) string {
	return strings.TrimPrefix(strings.ToValidUTF8(text, replacement), byteOrderMark)
}

// Block of a file attached by where it is rather than by its text: what it is and its size, why it was not inlined, the path the agent's
// commands find it at, and what to do with it
func (b *builtin) onDisk(ask references.Ask, ref references.Reference, path string, size int64, kind, why, guidance string) string {
	shown := path
	if b.terminal != nil {
		shown = b.terminal.Visible(ask.Config, path)
	}
	return fmt.Sprintf("%s %s (%s, %s) — %s It is available on disk at `%s`. %s", references.SignOnDisk, ref.Raw, kind,
		strs.Size(float64(size)), why, shown, guidance)
}

// Block of a text file larger than one reference may attach, named by where it is with the tokens it takes roughly
func (b *builtin) oversized(ask references.Ask, ref references.Reference, path string, size int64, tokens int) string {
	return b.onDisk(ask, ref, path, size, fmt.Sprintf("text file, approximately %d tokens", tokens), "too large to inline safely.",
		"Use read_file with a narrow line range, search_files, or terminal/code tools to inspect only the relevant parts; do not load the "+
			"entire file into context.")
}

// @folder: the folders and files the folder holds, those git ignores and hidden ones left out, folders first, each file with its lines or
// its size, at most 200 entries
func (b *builtin) folder(ctx context.Context, ask references.Ask, ref references.Reference) (string, error) {
	path, err := b.resolve(ctx, ask, ref.Target)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	switch {
	case err != nil:
		return "", fmt.Errorf("There is no folder %s.", path)
	case !info.IsDir():
		return "", fmt.Errorf("%s is a file. Attach it with @file:%s.", path, written(ref.Target))
	}
	shown := path
	if ask.Folder != "" {
		if rel, err := filepath.Rel(fsx.Resolved(ask.Folder), path); err == nil && filepath.IsLocal(rel) {
			shown = filepath.ToSlash(rel)
		}
	}
	listing := strings.TrimSuffix(shown, "/") + "/\n" + tree(path, listFiles(ctx, path, scanned))
	return references.Block(ask, references.SignFolder, ref.Raw, strings.TrimRight(listing, "\n")), nil
}

// Lines of the listing of the files under a folder, slash separated and relative to it: a line for each folder and file down to the files,
// folders first and in the order of their names, indented by how deep they lie; at most the entries a listing names
func tree(root string, files []string) string {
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
			out.WriteString(indent + "- " + name + " (" + describe(filepath.Join(folder, name), &counted) + ")\n")
		}
		return true
	}
	if !walk(top, root, 0) {
		out.WriteString("- ...\n")
	}
	return out.String()
}

// Lines of a text file, or the size of a binary one, a database or one past what a listing counts lines of; counted holds the bytes
// counted so far
func describe(path string, counted *int) string {
	info, err := os.Stat(path)
	if err != nil {
		return "unknown size"
	}
	size := info.Size()
	if databases[strings.ToLower(filepath.Ext(path))] || size > countedFile || *counted+int(size) > countedFiles {
		return fmt.Sprintf("%d bytes", size)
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
	chunk := make([]byte, 1<<20)
	for {
		read, err := f.Read(chunk)
		n += bytes.Count(chunk[:read], []byte{'\n'})
		if err != nil {
			break
		}
	}
	return fmt.Sprintf("%d lines", n+1)
}

// Files under a folder, slash separated and relative to it, at most the number given: those git does not ignore inside a checkout, else
// every file down the folders, hidden ones and those of the folders broad scans skip left out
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
