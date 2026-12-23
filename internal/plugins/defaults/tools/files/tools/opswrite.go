package tools

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	notes "github.com/lotekrelay/icebath/v2/internal/memory"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/diff"
	"github.com/lotekrelay/icebath/v2/internal/tools/fuzzy"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// lineEnding detects CRLF or LF in the first 4096 runes of sample, returning "" for single-line text.
func lineEnding(sample string) string {
	head := strs.Head(sample, 4096)
	switch {
	case strings.Contains(head, "\r\n"):
		return "\r\n"
	case strings.Contains(head, "\n"):
		return "\n"
	}
	return ""
}

// normalizeEndings normalizes CRLF, CR, and LF line endings to ending.
func normalizeEndings(text, ending string) string {
	lf := strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	if ending == "\r\n" {
		return strings.ReplaceAll(lf, "\n", "\r\n")
	}
	return lf
}

// osErrorText formats an OS error as "<reason>: <path>", using fallback when the error omits a path.
func osErrorText(err error, fallback string) string {
	message, name := err.Error(), fallback
	var errno syscall.Errno
	if errors.As(err, &errno) {
		message = errno.Error()
		if !windows {
			message = strs.Capital(message)
		}
	}
	var pathErr *os.PathError
	var linkErr *os.LinkError
	switch {
	case errors.As(err, &pathErr):
		if errno == 0 {
			message = pathErr.Err.Error()
		}
		if pathErr.Path != "" {
			name = pathErr.Path
		}
	case errors.As(err, &linkErr):
		if errno == 0 {
			message = linkErr.Err.Error()
		}
		if linkErr.Old != "" {
			name = linkErr.Old
		}
	}
	return message + ": " + name
}

// nativeWrite atomically writes data to target via a temporary file and rename, preserving target permissions and symlink targets.
func nativeWrite(target string, data []byte) string {
	if st, err := os.Lstat(target); err == nil && st.Mode()&os.ModeSymlink != 0 {
		target = fsx.Resolved(target)
	}
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o777); err != nil {
		return osErrorText(err, target)
	}
	var mode *os.FileMode
	if st, err := os.Stat(target); err == nil {
		m := st.Mode().Perm() | st.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky)
		mode = &m
	} else if !os.IsNotExist(err) {
		return osErrorText(err, target)
	}
	tmp := filepath.Join(parent, ".icebath-tmp."+strs.Random(6))
	perm := os.FileMode(0o666)
	if mode != nil {
		perm = 0o600
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return osErrorText(err, target)
	}
	if mode != nil {
		f.Chmod(*mode)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return osErrorText(err, target)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return osErrorText(err, target)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return osErrorText(err, target)
	}
	if err := fsx.Retry(func() error { return os.Rename(tmp, target) }); err != nil {
		os.Remove(tmp)
		return osErrorText(err, target)
	}
	return ""
}

// atomicWrite writes content atomically using nativeWrite or a shell temp-file-and-mv script.
func (o *ops) atomicWrite(path, content string) run {
	if o.native {
		if message := nativeWrite(o.full(path), []byte(content)); message != "" {
			return run{output: message, code: 1}
		}
		return run{}
	}
	parent := o.dir(path)
	if parent == "" {
		parent = "."
	}
	script := "set -e; d=" + o.path(parent) + "; t=" + o.path(path) + "; " +
		`if [ -L "$t" ]; then rt="$(readlink -f "$t" 2>/dev/null || realpath "$t" 2>/dev/null || true)"; ` +
		`[ -n "$rt" ] && { t="$rt"; d="$(dirname "$t")"; }; fi; ` +
		`mkdir -p "$d"; ` +
		`tmp="$(mktemp -p "$d" ` + quote(".icebath-tmp."+strings.Repeat("X", 6)) + ` 2>/dev/null || mktemp "$d/.icebath-tmp.$$.` + strings.Repeat("X", 6) + `" 2>/dev/null || ` +
		`{ tmp="$d/.icebath-tmp.$$"; : > "$tmp" && echo "$tmp"; })"; ` +
		`[ -n "$tmp" ] || { echo "atomic write: could not create temp file" >&2; exit 1; }; ` +
		`trap 'rm -f \"$tmp\"' EXIT; ` +
		`if [ -e "$t" ]; then m="$(stat -c%a "$t" 2>/dev/null || stat -f%Lp "$t" 2>/dev/null || true)"; [ -n "$m" ] && chmod "$m" "$tmp" 2>/dev/null || true; fi; ` +
		`cat > "$tmp"; ` +
		`if [ ! -e "$t" ]; then chmod "=rw" "$tmp" 2>/dev/null || true; fi; ` +
		`mv -f "$tmp" "$t"; trap - EXIT`
	return o.execStdin(script, "", 0, &content)
}

// hasBOM reports whether path begins with a UTF-8 BOM.
func (o *ops) hasBOM(path string) bool {
	head, ok := o.sample(path, 3)
	return ok && strings.HasPrefix(string(head), utf8BOM)
}

// probeTarget inspects the target file for a UTF-8 BOM, existing content (when needed for linting/LSP), and line endings.
func (o *ops) probeTarget(path string, before *string, wantBefore bool) (bool, *string, string) {
	body := ""
	switch {
	case wantBefore && before == nil:
		body = "cat"
	case before == nil || *before == "":
		body = "sample"
	}
	if o.native {
		if f, err := openRegular(o.full(path)); err == nil {
			if f == nil {
				ending := ""
				if before != nil {
					ending = lineEnding(*before)
				}
				return false, before, ending
			}
			defer f.Close()
			var data []byte
			if body == "cat" {
				data, err = io.ReadAll(f)
			} else {
				buffer := make([]byte, 4096)
				var n int
				n, err = io.ReadFull(f, buffer)
				if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
					err = nil
				}
				data = buffer[:n]
			}
			if err == nil {
				text := decode(data)
				if body == "cat" && text != "" {
					before = &text
				}
				sample := ""
				if before != nil && *before != "" {
					sample = *before
				} else if body == "sample" {
					sample = text
				}
				return strings.HasPrefix(string(data), utf8BOM), before, lineEnding(sample)
			}
		}
	}
	mark := sentinel("__ICEBATH_WF_")
	arg := o.path(path)
	command := ":"
	switch body {
	case "cat":
		command = "cat " + arg + " 2>/dev/null"
	case "sample":
		command = "head -c 4096 " + arg + " 2>/dev/null"
	}
	reply := o.exec("if [ -f "+arg+" ];then head -c 3 "+arg+" 2>/dev/null | base64 2>/dev/null;echo "+mark+";"+command+";else echo "+missingMark+";fi", "", 0)
	if !strings.Contains(reply.output, mark) {
		if strings.TrimSpace(clean(reply.output)) == missingMark {
			ending := ""
			if before != nil && *before != "" {
				ending = lineEnding(*before)
			}
			return false, before, ending
		}
		return o.probeTargetSequential(path, before, wantBefore)
	}
	segments := strings.Split(reply.output, mark+"\n")
	if reply.code != 0 || len(segments) != 2 {
		return o.probeTargetSequential(path, before, wantBefore)
	}
	bom := false
	if head, ok := unbase64(segments[0]); ok {
		bom = strings.HasPrefix(string(head), utf8BOM)
	} else {
		bom = o.hasBOM(path)
	}
	if body == "cat" && segments[1] != "" {
		content := segments[1]
		before = &content
	}
	ending := ""
	switch {
	case before != nil && *before != "":
		ending = lineEnding(*before)
	case body == "sample" && segments[1] != "":
		ending = lineEnding(segments[1])
	}
	return bom, before, ending
}

// probeTargetSequential falls back to separate shell commands when the batched probeTarget output cannot be parsed.
func (o *ops) probeTargetSequential(path string, before *string, wantBefore bool) (bool, *string, string) {
	if wantBefore && before == nil {
		if read := o.exec("cat "+o.path(path)+" 2>/dev/null", "", 0); read.code == 0 && read.output != "" {
			before = &read.output
		}
	}
	ending := ""
	if before != nil && *before != "" {
		ending = lineEnding(*before)
	} else if head := o.exec("head -c 4096 "+o.path(path)+" 2>/dev/null", "", 0); head.code == 0 && head.output != "" {
		ending = lineEnding(head.output)
	}
	return o.hasBOM(path), before, ending
}

// diskSha returns the hex SHA-256 digest of path on disk, or "" if unavailable.
func (o *ops) diskSha(path string) string {
	if o.native {
		if data, ok := nativeRead(o.full(path)); ok {
			return digest(data)
		}
	}
	if result := o.exec("sha256sum "+o.path(path)+" 2>/dev/null", "", 0); result.code == 0 {
		if words := fields(result.output); len(words) > 0 {
			return words[0]
		}
	}
	return ""
}

// verify checks that the on-disk SHA-256 digest matches data, returning nil if hashing is unavailable.
func (o *ops) verify(path string, data []byte) (*bool, string) {
	sha := o.diskSha(path)
	if sha == "" {
		return nil, ""
	}
	ok := sha == digest(data)
	if !ok {
		return &ok, "Post-write verification failed for " + path + ": on-disk content hash differs from the intended write. The write did not " +
			"persist correctly, so re-read the file and retry."
	}
	return &ok, ""
}

// writeChecks validates writable rules, structured syntax, deferred execution targets, and JSON constants without touching disk.
func (o *ops) writeChecks(path, content string, before *string) string {
	path = o.expand(path)
	if denied := o.unwritable(path, "Write", false); denied != "" {
		return denied
	}
	if refused := refuseUnparsed(path, content); refused != "" {
		return refused
	}
	// Validate executable, hook, and cron targets through approvals.ActsLater.
	if refused := approvals.ActsLater(o.cfg, o.hostPath(path), content); refused != "" {
		return refused
	}
	if ext(path) == ".json" {
		if before == nil && jsonConstant(content) != "" {
			_, before, _ = o.probeTarget(path, nil, true)
		}
		if refused := refuseConstant(path, content, before); refused != "" {
			return refused
		}
	}
	return ""
}

// writeFile validates, normalizes, and atomically writes content, then verifies the digest and runs linters and LSP diagnostics.
func (o *ops) writeFile(path, content string, before *string) *writeResult {
	started := time.Now()
	path = o.expand(path)
	if refused := o.writeChecks(path, content, before); refused != "" {
		return &writeResult{Error: refused}
	}
	extension := ext(path)
	bom, before, ending := o.probeTarget(path, before, contentChecked(extension) || o.serverHandles(extension))
	if ending == "\r\n" {
		content = normalizeEndings(content, "\r\n")
	}
	// Record post-write state during dry-run trials without the UTF-8 BOM.
	if o.trial != nil {
		o.trial.set(o, path, holding(content))
		return &writeResult{BytesWritten: len(content), sha256: digest([]byte(content))}
	}
	if target, ok := o.notesTarget(o.canonical(path)); ok {
		return o.notesWriteResult(target, o.canonical(path), content)
	}
	if bom && !strings.HasPrefix(content, utf8BOM) {
		content = utf8BOM + content
	}
	data := []byte(content)
	if written := o.atomicWrite(path, content); written.code != 0 {
		return &writeResult{Error: "Failed to write file: " + written.output}
	}
	verified, failed := o.verify(path, data)
	if failed != "" {
		return &writeResult{Error: failed}
	}
	lint := o.lintDelta(path, before, &content)
	diagnostics := ""
	if lint.ok || lint.skipped {
		diagnostics = o.diagnostics(path, before, &content, started)
	}
	return &writeResult{BytesWritten: len(data), DirsCreated: o.dir(path) != "", Verified: verified, Lint: lint, LSPDiagnostics: diagnostics,
		sha256: digest(data)}
}

// noMatch returns a no-op success if the replacement is already present, or an error with nearest-line hints.
func noMatch(path, content, old, new string, count int, reason string) *patchResult {
	if fuzzy.Applied(content, old, new) {
		return &patchResult{Success: true, NoChange: true, Note: "File already contains the target text, so the edit appears to be already applied " +
			"to " + path + ". No write performed. Do not re-send this patch."}
	}
	if reason == "" {
		reason = fuzzy.NoMatchIn(path)
	}
	return &patchResult{Error: reason + fuzzy.NoMatchHint(reason, count, old, content)}
}

// persisted verifies that on-disk content matches content after line-ending normalization.
func (o *ops) persisted(path, content string) *patchResult {
	if o.trial != nil {
		return nil
	}
	data, failed := o.exactBytes(path)
	if failed != nil {
		return &patchResult{Error: "Post-write verification failed: could not re-read " + path}
	}
	onDisk := normalizeEndings(strings.TrimPrefix(string(data), utf8BOM), "\n")
	meant := normalizeEndings(content, "\n")
	if onDisk == meant {
		return nil
	}
	return &patchResult{Error: fmt.Sprintf("Post-write verification failed for %s: on-disk content differs from intended write (wrote %d chars, "+
		"read back %d chars after normalizing line endings). The patch did not persist. Re-read the file and try again.", path,
		utf8.RuneCountInString(meant), utf8.RuneCountInString(onDisk))}
}

// patchReplace applies a fuzzy string replacement and writes the result using writeFile.
func (o *ops) patchReplace(path, old, new string, all bool) *patchResult {
	path = o.expand(path)
	if denied := o.unwritable(path, "Write", false); denied != "" {
		return &patchResult{Error: denied}
	}
	data, failed := o.exactBytes(path)
	if failed != nil {
		message := failed.cwdError
		if message == "" {
			message = "Failed to read file: " + path
		}
		return &patchResult{Error: message}
	}
	raw := string(data)
	content := strings.TrimPrefix(raw, utf8BOM)
	replaced, err := fuzzy.Replace(content, old, new, all)
	if err != nil || replaced.Count == 0 {
		reason := ""
		if err != nil {
			reason = err.Error()
		}
		return noMatch(path, content, old, new, replaced.Count, reason)
	}
	updated := replaced.Content
	if ending := lineEnding(content); ending != "" {
		updated = normalizeEndings(updated, ending)
	}
	written := o.writeFile(path, updated, &raw)
	if written.Error != "" {
		return &patchResult{Error: "Failed to write changes: " + written.Error}
	}
	if _, ok := o.notesTarget(o.canonical(path)); !ok {
		if broken := o.persisted(path, updated); broken != nil {
			return broken
		}
	}
	var notes []string
	for _, note := range []string{replaced.Note, fuzzy.BoundaryNote([]string{replaced.Strategy}, "old_string", "")} {
		if note != "" {
			notes = append(notes, note)
		}
	}
	w := patchWrite{path: path, read: digest(data), readKnown: true}
	if written.sha256 != "" {
		w.written, w.writtenKnown = written.sha256, true
	}
	return &patchResult{Success: true, Diff: diff.Files(content, updated, path), FilesModified: []string{path}, Note: strings.Join(notes, "\n"),
		LSPDiagnostics: written.LSPDiagnostics, Lint: written.Lint, writes: []patchWrite{w}}
}

// pure normalizes p as a lexical POSIX path, collapsing empty and dot segments while preserving a leading //.
func pure(p string) string {
	if p == "" {
		return "."
	}
	root := ""
	switch {
	case strings.HasPrefix(p, "//") && !strings.HasPrefix(p, "///"):
		root = "//"
	case strings.HasPrefix(p, "/"):
		root = "/"
	}
	var parts []string
	for _, part := range strings.Split(p[len(root):], "/") {
		if part != "" && part != "." {
			parts = append(parts, part)
		}
	}
	if out := root + strings.Join(parts, "/"); out != "" {
		return out
	}
	return "."
}

// remove deletes a single file (never a directory) via os.Remove or a Python unlink helper.
func (o *ops) remove(target string) string {
	target = o.expand(target)
	if denied := o.unwritable(target, "Delete", true); denied != "" {
		return denied
	}
	if o.trial != nil {
		o.trial.set(o, target, nil)
		return ""
	}
	if noteTarget, ok := o.notesTarget(o.canonical(target)); ok {
		return o.notesOutcomeError(o.applyNotes(noteTarget, o.canonical(target), ""))
	}
	var output string
	var code int
	if o.native {
		shown := pure(target)
		full := o.full(shown)
		if fsx.IsDir(full) {
			if lst, err := os.Lstat(full); err != nil || lst.Mode()&os.ModeSymlink == 0 {
				output, code = "is a directory: "+shown, 2
			}
		}
		if code == 0 {
			if err := os.Remove(full); err != nil && !os.IsNotExist(err) {
				var errno syscall.Errno
				output, code = err.Error(), 1
				if errors.As(err, &errno) {
					output = errno.Error() + ": " + shown
				}
			}
		}
	} else if o.windowsRemote() {
		result := o.shellRemove(target)
		output, code = result.output, result.code
	} else {
		result := o.snippet("import os, pathlib, sys\n" +
			"p = pathlib.Path(" + pyString(o.toolPath(target)) + ")\n" +
			"try:\n" +
			"    if p.is_dir() and not p.is_symlink():\n" +
			"        print('is a directory: ' + str(p), file=sys.stderr); sys.exit(2)\n" +
			"    p.unlink()\n" +
			"except FileNotFoundError:\n" +
			"    pass\n" +
			"except OSError as exc:\n" +
			"    if exc.errno is None:\n" +
			"        print(str(exc), file=sys.stderr); sys.exit(1)\n" +
			"    reason = os.strerror(exc.errno)\n" +
			"    print(reason[:1].lower() + reason[1:] + ': ' + str(p), file=sys.stderr); sys.exit(1)\n" +
			"except Exception as exc:\n" +
			"    print(str(exc), file=sys.stderr); sys.exit(1)\n")
		if result.code == 127 || result.code == 9009 {
			result = o.shellRemove(target)
		}
		output, code = result.output, result.code
	}
	if code == 0 {
		return ""
	}
	message := strings.TrimSpace(output)
	if message == "" {
		message = "unknown error"
	}
	return "Failed to delete " + target + ": " + message
}

// shellRemove deletes a single non-directory entry through the POSIX shell when native I/O or Python is unavailable.
func (o *ops) shellRemove(target string) run {
	script := "t=" + o.path(target) + "; s=" + quote(pure(target)) +
		`; if [ -d "$t" ] && [ ! -L "$t" ]; then printf 'is a directory: %s\n' "$s" >&2; exit 2; fi; ` +
		`if [ -e "$t" ] || [ -L "$t" ]; then rm -f -- "$t"; fi`
	return o.exec(script, "", 0)
}

// entryExists reports whether path exists as a non-directory entry (including symlinks and binary files), returning an error description on directories or probe failures.
func (o *ops) entryExists(path string) (bool, string) {
	expanded := o.expand(path)
	if o.trial != nil {
		if after, reached := o.trial.after[expanded]; reached {
			return after != nil, ""
		}
	}
	if o.native {
		st, err := os.Lstat(o.full(expanded))
		switch {
		case err == nil && st.IsDir():
			return false, "is a directory"
		case err == nil:
			return true, ""
		case os.IsNotExist(err), errors.Is(err, syscall.ENOTDIR):
			return false, ""
		default:
			return false, err.Error()
		}
	}
	arg := o.path(expanded)
	probe := o.exec("if [ -d "+arg+" ] && [ ! -L "+arg+" ]; then echo dir; elif [ -e "+arg+" ] || [ -L "+arg+" ]; then echo yes; else echo no; fi", "", 0)
	if probe.code != 0 {
		msg := strings.TrimSpace(probe.output)
		if msg == "" {
			msg = "environment probe failed"
		}
		return false, msg
	}
	switch strings.TrimSpace(clean(probe.output)) {
	case "dir":
		return false, "is a directory"
	case "yes":
		return true, ""
	case "no":
		return false, ""
	default:
		return false, "could not inspect path"
	}
}

// move renames or moves from to to after checking write guards on both paths.
func (o *ops) move(from, to string) string {
	from, to = o.expand(from), o.expand(to)
	for _, p := range []string{from, to} {
		if denied := o.unwritable(p, "Move", true); denied != "" {
			return denied
		}
	}
	if o.trial != nil {
		// Use the current dry-run state for the moved entry, preserving binary data on host backends.
		moved, reached := o.trial.read(from)
		if !reached {
			moved = o.found(from)
		} else if moved.NotFound {
			moved = nil
		}
		if moved != nil && !textual(moved) && o.host && len(moved.data) == 0 {
			if raw, ok := nativeRead(o.full(from)); ok {
				moved.data = raw
			}
		}
		o.trial.set(o, to, moved)
		o.trial.set(o, from, nil)
		return ""
	}
	fromTarget, fromNotes := o.notesTarget(o.canonical(from))
	toTarget, toNotes := o.notesTarget(o.canonical(to))
	if fromNotes || toNotes {
		return o.moveNotes(from, to, fromTarget, fromNotes, toTarget, toNotes)
	}
	if o.native {
		if err := moveNative(o.full(from), o.full(to)); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return "Failed to move " + from + " -> " + to + ": destination already exists"
			}
			return "Failed to move " + from + " -> " + to + ": " + err.Error()
		}
		return ""
	}
	script := "src=" + o.path(from) + "; dst=" + o.path(to) + "; " +
		`if [ -e "$dst" ] || [ -L "$dst" ]; then printf 'destination already exists\n' >&2; exit 1; fi; ` +
		`dir=${dst%/*}; if [ -n "$dir" ] && [ "$dir" != "$dst" ]; then mkdir -p -- "$dir" || exit 1; fi; ` +
		`if [ -e "$dst" ] || [ -L "$dst" ]; then printf 'destination already exists\n' >&2; exit 1; fi; ` +
		`mv -- "$src" "$dst"`
	if result := o.exec(script, "", 0); result.code != 0 {
		return "Failed to move " + from + " -> " + to + ": " + strings.TrimSpace(result.output)
	}
	return ""
}

// moveNative moves src to dst without overwriting an existing destination, falling back to a safe copy-and-remove on EXDEV.
func moveNative(src, dst string) error {
	if _, err := os.Lstat(dst); err == nil {
		return fs.ErrExist
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("create destination directory: %w", err)
	}
	if err := fsx.RenameFresh(src, dst); err != nil {
		if errors.Is(err, syscall.EXDEV) {
			return moveCrossDevice(src, dst)
		}
		return err
	}
	return nil
}

// moveCrossDevice moves a regular file or symlink across filesystems without replacing an existing destination.
func moveCrossDevice(src, dst string) error {
	st, err := os.Lstat(src)
	if err != nil {
		return fmt.Errorf("stat source: %w", err)
	}
	if st.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(src)
		if err != nil {
			return fmt.Errorf("read symlink: %w", err)
		}
		if err := os.Symlink(target, dst); err != nil {
			return fmt.Errorf("create symlink: %w", err)
		}
		if err := os.Remove(src); err != nil {
			_ = os.Remove(dst)
			return fmt.Errorf("remove source: %w", err)
		}
		return nil
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("cross-device move is unsupported for non-regular file %s", src)
	}
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open source: %w", err)
	}
	defer in.Close()
	tmp := filepath.Join(filepath.Dir(dst), ".icebath-move."+strs.Random(8))
	mode := st.Mode().Perm() | st.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky)
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return fmt.Errorf("copy file: %w", err)
	}
	if err := out.Chmod(mode); err != nil {
		if mode == st.Mode().Perm() || out.Chmod(st.Mode().Perm()) != nil {
			_ = out.Close()
			return fmt.Errorf("set permissions: %w", err)
		}
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	_ = in.Close()
	if err := fsx.RenameFresh(tmp, dst); err != nil {
		return err
	}
	cleanup = false
	if err := os.Remove(src); err != nil {
		_ = os.Remove(dst)
		return fmt.Errorf("remove source: %w", err)
	}
	return nil
}

type notesOutcome struct {
	noChange  bool
	staged    *notes.Staged
	stagedMsg string
	refused   string
	display   string
	err       string
	added     int
	removed   int
	file      string
}

// notesTarget returns the memory store target for a local path, or false if not a managed notes file.
func (o *ops) notesTarget(resolved string) (string, bool) {
	if !o.host || o.r.notes == nil || resolved == "" {
		return "", false
	}
	return o.r.notes.StoreOf(o.cfg).TargetOf(resolved)
}

// hasNotes reports whether any path in values or entry maps to a managed notes file.
func (o *ops) hasNotes(values []string, entry map[string]string) bool {
	if !o.host || o.r.notes == nil {
		return false
	}
	store := o.r.notes.StoreOf(o.cfg)
	for _, p := range values {
		if _, ok := store.TargetOf(o.canonical(p)); ok {
			return true
		}
	}
	for _, p := range entry {
		if _, ok := store.TargetOf(o.canonical(p)); ok {
			return true
		}
	}
	return false
}

// allNotes reports whether every path in a dry-run trial belongs to managed notes.
func (o *ops) allNotes(t *trial) bool {
	if t == nil || len(t.order) == 0 {
		return false
	}
	for _, p := range t.order {
		if _, ok := o.notesTarget(o.canonical(p)); !ok {
			return false
		}
	}
	return true
}

// applyNotes updates a managed notes file through the memory store and approval gate.
func (o *ops) applyNotes(target, resolved, text string) notesOutcome {
	store := o.r.notes.StoreOf(o.cfg)
	file := filepath.Base(store.Path(target))
	ops := store.OpsTo(target, text)
	if len(ops) == 0 {
		return notesOutcome{noChange: true, file: file}
	}
	host := o.r.notes.Host()
	if host == nil {
		return notesOutcome{err: "The memory gate is unavailable, so nothing was written.", file: file}
	}
	var env *tools.Env
	session := ""
	if o.call != nil {
		env, session = o.call.Env, o.call.SessionID
	}
	gated, err := host.Gate(o.ctx, o.cfg, env, session, target, ops)
	switch {
	case err != nil:
		return notesOutcome{err: strs.Full(err.Error()), file: file}
	case gated.Held != nil:
		return notesOutcome{staged: gated.Held, stagedMsg: gated.Message, display: "Change staged for review in /memory pending.", file: file}
	case gated.Refused != "":
		return notesOutcome{refused: gated.Refused, display: gated.Message, file: file}
	}
	o.starting()
	result, err := store.Apply(o.ctx, target, ops)
	switch {
	case err != nil:
		return notesOutcome{err: strs.Full(err.Error()), file: file}
	case !result.OK():
		return notesOutcome{refused: store.Refused(target, result), display: result.Shown(), file: file}
	}
	host.Mirror(o.ctx, o.cfg, session, target, ops)
	o.trackNotesWrite(store.Path(target), resolved)
	return notesOutcome{added: len(result.Added), removed: len(result.Removed), file: file}
}

// trackNotesWrite updates baseline and write tracking for a notes file modified via the memory store.
func (o *ops) trackNotesWrite(storePath, resolved string) {
	if !o.host || o.track == nil {
		return
	}
	p := fsx.Resolved(storePath)
	o.r.memory.markBaseline(o.track, p, "")
	o.edited([]string{p}, map[string]string{p: p})
	if resolved != "" && resolved != p {
		o.r.memory.markBaseline(o.track, resolved, "")
		o.edited([]string{resolved}, map[string]string{resolved: resolved})
	}
}

// notesWrite formats the JSON response for writing to a managed notes file.
func (o *ops) notesWrite(target, resolved, text string) string {
	if o.trial != nil {
		// Skip gating during dry-run trials; the memory gate prompts during actual execution.
		return tools.JSON(map[string]any{"success": true})
	}
	out := o.applyNotes(target, resolved, text)
	switch {
	case out.noChange:
		return tools.JSON(map[string]any{"success": true, "message": out.file + " already contains these entries, so nothing changed."})
	case out.err != "":
		return failure(out.err)
	case out.staged != nil:
		if o.call != nil {
			o.call.Display = out.display
		}
		return tools.JSON(map[string]any{"success": true, "staged": true, "pending_id": out.staged.ID, "message": out.stagedMsg})
	case out.refused != "":
		if o.call != nil {
			o.call.Display = out.display
		}
		return failure(out.refused)
	}
	return tools.JSON(map[string]any{"success": true, "message": "Saved to " + out.file + " through the memory store: " +
		strs.Count(out.added, "entry") + " added, " + strs.Count(out.removed, "entry") + " removed."})
}

func (o *ops) notesOutcomeError(out notesOutcome) string {
	switch {
	case out.err != "":
		return out.err
	case out.staged != nil:
		if o.call != nil {
			o.call.Display = out.display
		}
		return out.stagedMsg
	case out.refused != "":
		if o.call != nil {
			o.call.Display = out.display
		}
		return out.refused
	}
	return ""
}

func (o *ops) notesWriteResult(target, resolved, content string) *writeResult {
	if err := o.notesOutcomeError(o.applyNotes(target, resolved, content)); err != "" {
		return &writeResult{Error: err}
	}
	verified := true
	return &writeResult{BytesWritten: len(content), Verified: &verified, sha256: digest([]byte(content))}
}

// patchNotes applies a multi-file trial patch when all target files are managed notes.
func (o *ops) patchNotes(t *trial) string {
	if len(t.order) == 1 {
		p := t.order[0]
		resolved := o.canonical(p)
		target, _ := o.notesTarget(resolved)
		text := ""
		if a := t.after[p]; a != nil {
			text = a.Content
		}
		return o.notesWrite(target, resolved, text)
	}
	var messages []string
	stagedID := ""
	staged := false
	for _, p := range t.order {
		resolved := o.canonical(p)
		target, _ := o.notesTarget(resolved)
		text := ""
		if a := t.after[p]; a != nil {
			text = a.Content
		}
		out := o.applyNotes(target, resolved, text)
		switch {
		case out.err != "":
			return failure(out.err)
		case out.refused != "":
			if o.call != nil {
				o.call.Display = out.display
			}
			return failure(out.refused)
		case out.staged != nil:
			staged, stagedID = true, out.staged.ID
			messages = append(messages, out.stagedMsg)
		case out.noChange:
			messages = append(messages, out.file+" already contains these entries, so nothing changed.")
		default:
			messages = append(messages, "Saved to "+out.file+" through the memory store: "+
				strs.Count(out.added, "entry")+" added, "+strs.Count(out.removed, "entry")+" removed.")
		}
	}
	if staged {
		if o.call != nil {
			o.call.Display = "Change staged for review in /memory pending."
		}
		return tools.JSON(map[string]any{"success": true, "staged": true, "pending_id": stagedID, "message": strings.Join(messages, "\n")})
	}
	return tools.JSON(map[string]any{"success": true, "message": strings.Join(messages, "\n")})
}

// moveNotes moves a file when either endpoint is a managed notes file, applying memory-store operations before touching regular files.
func (o *ops) moveNotes(from, to, fromTarget string, fromNotes bool, toTarget string, toNotes bool) string {
	data, failed := o.exactBytes(from)
	if failed != nil {
		return "Failed to move " + from + " -> " + to + ": " + failed.output
	}
	text := strings.TrimPrefix(string(data), utf8BOM)
	if toNotes {
		if err := o.notesOutcomeError(o.applyNotes(toTarget, o.canonical(to), text)); err != "" {
			return err
		}
		if fromNotes {
			return o.notesOutcomeError(o.applyNotes(fromTarget, o.canonical(from), ""))
		}
		return o.remove(from)
	}
	if err := o.notesOutcomeError(o.applyNotes(fromTarget, o.canonical(from), "")); err != "" {
		return err
	}
	if written := o.writeFile(to, text, nil); written.Error != "" {
		return "Failed to move " + from + " -> " + to + ": " + written.Error
	}
	return ""
}

func (o *ops) skillsApproving() bool {
	return o.host && o.r.skills != nil && skillsconfig.Approval(o.cfg)
}

func (o *ops) skillScope() *skills.Scope {
	cwd, session, platform := o.base, "", ""
	if o.call != nil {
		session = o.call.SessionID
		if o.call.Env != nil {
			cwd, platform = o.call.Env.Cwd, o.call.Env.Platform
		}
	}
	scope := o.r.skills.Scope(o.cfg, cwd)
	scope.Session, scope.Platform = session, platform
	return scope
}

func (o *ops) skillOwnedDirs(t *trial) (*skills.Scope, []string) {
	scope := o.skillScope()
	var made []string
	for _, path := range t.order {
		if t.after[path] == nil {
			continue
		}
		if owned, ok := scope.Owner(path); ok && owned.File == "SKILL.md" && !fsx.IsFile(filepath.Join(owned.Dir, "SKILL.md")) {
			made = append(made, owned.Dir)
		}
	}
	return scope, made
}

func pathInSkill(scope *skills.Scope, made []string, path string) bool {
	if _, ok := scope.Owner(path); ok {
		return true
	}
	target := fsx.Resolved(path)
	return slices.ContainsFunc(made, func(dir string) bool { return fsx.Below(target, dir) })
}

// outsidePlanned filters a trial to exclude managed notes and guarded skill files so approveEdits does not double-prompt.
func (o *ops) outsidePlanned(t *trial) *trial {
	if t == nil {
		return nil
	}
	var scope *skills.Scope
	var made []string
	if o.skillsApproving() {
		scope, made = o.skillOwnedDirs(t)
	}
	out := &trial{before: map[string]*readResult{}, after: map[string]*readResult{}}
	for _, path := range t.order {
		if _, isNote := o.notesTarget(o.canonical(path)); isNote {
			continue
		}
		if scope != nil && pathInSkill(scope, made, path) {
			continue
		}
		out.order = append(out.order, path)
		out.before[path] = t.before[path]
		out.after[path] = t.after[path]
	}
	return out
}

func (o *ops) exactText(path string, r *readResult) *string {
	if r == nil {
		return nil
	}
	if textual(r) {
		s := r.Content
		return &s
	}
	if len(r.data) > 0 {
		s := string(bytes.TrimPrefix(r.data, []byte(utf8BOM)))
		return &s
	}
	if o.host {
		if data, ok := nativeRead(path); ok {
			s := string(bytes.TrimPrefix(data, []byte(utf8BOM)))
			return &s
		}
	}
	return nil
}

func (o *ops) skillChanges(t *trial) []skills.FileChange {
	changes := make([]skills.FileChange, 0, len(t.order))
	for _, path := range t.order {
		full := path
		if !filepath.IsAbs(full) {
			full = o.full(full)
		}
		changes = append(changes, skills.FileChange{
			Path:   full,
			Before: o.exactText(full, t.before[path]),
			After:  o.exactText(full, t.after[path]),
		})
	}
	return changes
}

// approveSkillPlanned prompts once for all skill file changes in t, returning a reply and true if blocked or staged.
func (o *ops) approveSkillPlanned(t *trial) (string, bool) {
	if !o.skillsApproving() || t == nil || len(t.order) == 0 {
		return "", false
	}
	scope, made := o.skillOwnedDirs(t)
	if !slices.ContainsFunc(t.order, func(path string) bool { return pathInSkill(scope, made, path) }) {
		return "", false
	}
	var env *tools.Env
	if o.call != nil {
		env = o.call.Env
	}
	gated, err := scope.ApproveFiles(o.ctx, env, o.skillChanges(t))
	switch {
	case err != nil, gated.Refused:
		return failure(gated.Message), true
	case gated.Held:
		return tools.JSON(map[string]any{"success": true, "staged": true, "message": gated.Message}), true
	}
	return "", false
}
