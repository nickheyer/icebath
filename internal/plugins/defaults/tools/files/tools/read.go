package tools

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	filesconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/files/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/internal/tools/diff"
	"github.com/nickheyer/icebath/v2/internal/tools/document"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Pagination defaults of read_file and search_files
const (
	readLimit   = 2000
	searchLimit = 50
)

// Past this size a wide read gets a hint toward reading what it needs
const largeFile = 512_000

// hexRow is the byte count per row in a binary file's hex view.
const hexRow = 16

var (
	conflictOpen  = regexp.MustCompile(`(?m)^` + space + `*[0-9]+\|<<<<<<< `)
	conflictClose = regexp.MustCompile(`(?m)^` + space + `*[0-9]+\|>>>>>>> `)
)

// paging returns an argument's paging number, or the default when the argument is missing or not a number.
func paging(value any, fallback int) int {
	switch v := value.(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return fallback
		}
		return int(v)
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	case bool:
		if v {
			return 1
		}
		return 0
	}
	return fallback
}

// conflicts counts a numbered page's merge conflict blocks that have both markers.
func conflicts(page string) int {
	opens := len(conflictOpen.FindAllStringIndex(page, -1))
	if opens == 0 {
		return 0
	}
	return min(opens, len(conflictClose.FindAllStringIndex(page, -1)))
}

// cutToBudget cuts a page to its last complete line within the read result's budget in the model's context, and returns it with the count
// of lines kept. When even the first line does not fit, that line is cut short and marked "...". The result says it was cut and where the
// next read starts.
func cutToBudget(content string, budget int) (string, int, bool) {
	if runes(content) <= budget {
		if content == "" {
			return content, 0, false
		}
		return content, strings.Count(content, "\n") + 1, false
	}
	lines := strings.Split(content, "\n")
	var kept []string
	used := 0
	for _, line := range lines {
		add := runes(line)
		if len(kept) > 0 {
			add++
		}
		if used+add > budget {
			break
		}
		kept = append(kept, line)
		used += add
	}
	if len(kept) == 0 {
		kept = []string{strs.Clip(lines[0], budget)}
	}
	return strings.Join(kept, "\n"), len(kept), true
}

// budget returns the character limit for one read.
func (o *ops) budget() int { return o.cfg.GetInt(filesconfig.ReadMaxChars) }

// budgetHint returns the hint for a read cut at the character budget, and whether only its first line was cut short.
func budgetHint(budget, kept, offset int, total string, firstLine string) (string, bool) {
	next := offset + kept
	hint := fmt.Sprintf("Output truncated at the %s-char read budget after %s (showing lines %d-%d of %s). Use offset=%d to continue.",
		strs.Thousands(budget), strs.Count(kept, "line"), offset, next-1, total, next)
	if runes(firstLine) >= budget {
		hint += " Note: the first line alone exceeded the budget and was clamped mid-line, so its remainder is not retrievable via offset."
		return hint, true
	}
	return hint, false
}

// Text of a file the model reads with its secrets masked when hiding secrets is on, always for icebath's own config files
func (o *ops) redact(text, resolved string) string {
	if text == "" {
		return text
	}
	secret, forced := o.secretFile(resolved)
	if !forced && !o.cfg.GetBool(toolsconfig.RedactSecrets) {
		return text
	}
	return redact.File(text, secret)
}

// hexView returns a binary file's hex view in rows of 16 bytes with their printable characters. offset and limit count rows.
func (o *ops) hexView(resolved string, offset, limit int) string {
	r := o.readRange(resolved, int64(offset-1)*hexRow, limit*hexRow)
	if r.Error != "" {
		r.Error = tools.BoundError(r.Error)
		return result(r)
	}
	var b strings.Builder
	base := int64(offset-1) * hexRow
	for i := 0; i < len(r.data); i += hexRow {
		row := r.data[i:min(i+hexRow, len(r.data))]
		fmt.Fprintf(&b, "%08x: ", base+int64(i))
		for j := range hexRow {
			if j < len(row) {
				fmt.Fprintf(&b, "%02x", row[j])
			} else {
				b.WriteString("  ")
			}
			if j%2 == 1 {
				b.WriteByte(' ')
			}
		}
		b.WriteByte(' ')
		for _, c := range row {
			if c >= 0x20 && c < 0x7f {
				b.WriteByte(c)
			} else {
				b.WriteByte('.')
			}
		}
		b.WriteByte('\n')
	}
	content := strings.TrimRight(b.String(), "\n")
	rows := int((r.FileSize + hexRow - 1) / hexRow)
	end := offset + limit - 1
	view := struct {
		Content        string `json:"content"`
		TotalLines     int    `json:"total_lines"`
		FileSize       int64  `json:"file_size"`
		Truncated      bool   `json:"truncated"`
		HexView        bool   `json:"hex_view"`
		BinaryType     string `json:"binary_type,omitempty"`
		Hint           string `json:"hint,omitempty"`
		TruncatedBy    string `json:"truncated_by,omitempty"`
		NextOffset     int    `json:"next_offset,omitempty"`
		TruncatedLines bool   `json:"truncated_lines,omitempty"`
	}{Content: content, TotalLines: rows, FileSize: r.FileSize, Truncated: rows > end, HexView: true}
	if offset == 1 {
		view.BinaryType = tools.Identify(r.data)
	}
	if rows > end {
		view.Hint = fmt.Sprintf("Use offset=%d to continue reading (showing rows %d-%d of %d, %d bytes per row)", end+1, offset, end, rows, hexRow)
	}
	if budget := o.budget(); runes(content) > budget {
		trimmed, kept, _ := cutToBudget(content, budget)
		line, _, _ := strings.Cut(trimmed, "\n")
		view.Content, view.Truncated, view.TruncatedBy, view.NextOffset = trimmed, true, "bytes", offset+kept
		view.Hint, view.TruncatedLines = budgetHint(budget, kept, offset, strconv.Itoa(rows), line)
	}
	view.Content = o.redact(view.Content, resolved)
	return result(view)
}

// document reads a document as paginated text, detected by its extension, or by its leading bytes when byContent is set. A false second
// result returns the read to the plain read.
func (o *ops) document(raw, resolved string, offset, limit int, byContent bool) (string, bool) {
	bin := o.readBytes(resolved, document.MaxBytes)
	if byContent && (bin.Error != "" || !bin.IsBinary) {
		return "", false
	}
	var text string
	var broke *document.Error
	if bin.Error != "" || !bin.IsBinary {
		message := bin.Error
		if message == "" {
			message = "Document bytes unavailable"
		}
		broke = &document.Error{Message: message}
	} else {
		var err error
		text, err = o.r.documents.Extract(o.ctx, bin.data, resolved, document.Using{Parse: o.r.web.Parse(o.cfg),
			Env: o.r.terminal.SessionEnv(o.cfg, o.call.SessionID), Scratch: terminal.Scratch(o.cfg.ProfileDir(o.cfg.Profile()))})
		switch {
		case errors.Is(err, document.ErrNotDocument):
			return "", false
		case err != nil:
			var ok bool
			if broke, ok = errors.AsType[*document.Error](err); !ok {
				return failure(err.Error()), true
			}
		}
	}
	if broke != nil {
		extension := ext(resolved)
		if extension == "" {
			extension = "no extension"
		}
		if byContent || document.Is(nil, resolved) && ext(resolved) != ".ipynb" {
			return failure(fmt.Sprintf("Cannot read '%s' (%s): document extraction failed: %s. Use terminal utilities to inspect or convert the file.",
				raw, extension, broke.Message)), true
		}
		return "", false
	}
	lines := diff.Split(text)
	total, end := len(lines), offset+limit-1
	lo := min(max(offset-1, 0), total)
	hi := max(min(end, total), lo)
	page := strings.Join(lines[lo:hi], "\n")
	content := ""
	if page != "" {
		content = o.number(page, offset)
	}
	out := struct {
		Content           string `json:"content"`
		TotalLines        int    `json:"total_lines"`
		FileSize          int64  `json:"file_size"`
		Truncated         bool   `json:"truncated"`
		ExtractedDocument bool   `json:"extracted_document"`
		Hint              string `json:"hint,omitempty"`
		TruncatedBy       string `json:"truncated_by,omitempty"`
		NextOffset        int    `json:"next_offset,omitempty"`
		TruncatedLines    bool   `json:"truncated_lines,omitempty"`
	}{Content: content, TotalLines: total, FileSize: bin.FileSize, Truncated: total > end, ExtractedDocument: true}
	if total > end {
		out.Hint = fmt.Sprintf("Use offset=%d to continue reading (showing %d-%d of %d lines)", end+1, offset, min(end, total), total)
	}
	if budget := o.budget(); runes(content) > budget {
		trimmed, kept, _ := cutToBudget(content, budget)
		line, _, _ := strings.Cut(trimmed, "\n")
		out.Content, out.Truncated, out.TruncatedBy, out.NextOffset = trimmed, true, "bytes", offset+kept
		out.Hint, out.TruncatedLines = budgetHint(budget, kept, offset, strconv.Itoa(total), line)
	}
	redacted := false
	if out.Content != "" {
		shown := o.redact(out.Content, resolved)
		redacted, out.Content = shown != out.Content, shown
	}
	if offset == 1 && !out.Truncated && !redacted && !o.longLines(page) && !out.TruncatedLines && o.host {
		o.r.memory.markBaseline(o.track, resolved, "")
		o.r.memory.stamp(o.track, resolved)
		if version, ok := versionOf(resolved); ok && !o.unguarded() {
			o.r.memory.recordRead(o.track, resolved, version, false)
		}
	}
	return result(out), true
}

// stub answers when an unchanged region is read again: the unchanged stub, and a refusal after two stubs.
func (o *ops) stub(key dedupKey, raw string) string {
	m := o.r.memory
	m.mu.Lock()
	hits, _ := o.track.hits.get(key)
	hits++
	o.track.hits.set(key, hits)
	o.track.trim()
	m.mu.Unlock()
	if hits >= 2 {
		return failure(fmt.Sprintf("BLOCKED: You have called read_file on this exact region %d times and the file has NOT changed. STOP calling "+
			"read_file for this path, as the content from your earlier read_file result in this conversation is still current. Proceed with your task "+
			"using the information you already have.", hits+1), "path", raw, "already_read", hits+1, tools.GuardrailRefusal, true)
	}
	return result(struct {
		Status          string `json:"status"`
		Message         string `json:"message"`
		Path            string `json:"path"`
		Dedup           bool   `json:"dedup"`
		ContentReturned bool   `json:"content_returned"`
	}{"unchanged", unchangedMessage, raw, true, false})
}

// noteRead records a read that returned content: the stub candidates, the session's complete reads, and the consecutive read count for
// the same region. Only a file that settled before the read (fsx.Settled) can get the unchanged stub later, because a file
// that changed a moment ago can change again without a new version. The read stores the version from before it, or no version when the
// file changed during the read, so a later write learns that the file changed.
func (o *ops) noteRead(raw, resolved string, offset, limit int, key dedupKey, partial, redacted bool, end, total int, before fileMeta, hasBefore,
	settled bool, snapshot *fileVersion) int {
	m := o.r.memory
	var version fileVersion
	hasVersion := false
	if hasBefore {
		if snapshot != nil {
			version, hasVersion = *snapshot, true
		} else {
			version, hasVersion = readVersion(resolved)
		}
	}
	stable := false
	if hasVersion && version.meta == before {
		current, ok := metadata(resolved)
		stable = ok && current == before
	}
	complete := false
	m.mu.Lock()
	t := o.track
	t.hits.del(key)
	t.served.set(key, struct{}{})
	count := t.repeat(fmt.Sprintf("read\x00%s\x00%d\x00%d", raw, offset, limit))
	seen := ""
	if stable {
		seen = before.version
	}
	t.stamps.set(resolved, seen)
	if stable && count < repeatsBlock {
		if settled {
			t.dedup.set(key, before)
		}
		baseline, has := t.baselines.get(resolved)
		complete = has && baseline == version
		if !complete {
			complete = !partial
			if partial {
				complete, redacted = t.cover(resolved, version, offset, end, total, redacted)
			}
			complete = complete && !redacted
		}
		if complete {
			t.baselines.set(resolved, version)
			t.blind.del(resolved)
		}
	}
	if !complete {
		t.baselines.del(resolved)
	}
	if !stable || !settled || count >= repeatsBlock {
		t.dedup.del(key)
		t.served.del(key)
	}
	t.trim()
	m.mu.Unlock()
	if !o.unguarded() {
		m.recordRead(t, resolved, seen, !complete)
	}
	if complete {
		skills.MarkRead(o.ctx, resolved)
	}
	return count
}

// read reads a file page behind the device, namespace, credential and document guards, with the unchanged stub for a repeated region.
func (o *ops) read(raw string, offset, limit int) string {
	if o.device(raw) {
		return failure(fmt.Sprintf("Cannot read '%s': this is a device file that would block or produce infinite output.", raw))
	}
	resolved := o.resolve(raw)
	if o.host {
		if kind := specialKind(resolved); kind != "" {
			return asciiJSON(map[string]any{"success": false, "note": fmt.Sprintf("'%s' is %s, not a regular file, and reading it would block "+
				"indefinitely, so no read was attempted. Use terminal utilities if you need to interact with it.", raw, kind)})
		}
	}
	if block := o.unreadable(raw, resolved); block != "" {
		return failure(block)
	}
	if document.Is(nil, resolved) {
		if out, handled := o.document(raw, resolved, offset, limit, false); handled {
			return out
		}
	}
	if binaryExtension(resolved) {
		if probe := o.readFile(resolved, 1, 1); probe.document {
			if out, handled := o.document(raw, resolved, offset, limit, true); handled {
				return out
			}
		}
		if image(resolved) {
			return failure(fmt.Sprintf("'%s' is an image (%s), view it with vision_analyze.", raw, ext(resolved)))
		}
		return o.hexView(resolved, offset, limit)
	}
	m := o.r.memory
	if cached, ok := m.cachedMissing(o.track, "read", resolved); ok {
		return cached
	}
	key := dedupKey{resolved, offset, limit}
	m.mu.Lock()
	cached, hasCached := o.track.dedup.get(key)
	served := o.track.served.has(key)
	m.mu.Unlock()
	var before fileMeta
	hasBefore, settled := false, false
	if o.host {
		before, hasBefore, settled = metadataSettled(resolved)
	}
	if hasCached && hasBefore && before == cached && served {
		m.mu.Lock()
		baseline, whole := o.track.baselines.get(resolved)
		m.mu.Unlock()
		if whole && baseline.meta == before {
			skills.MarkRead(o.ctx, resolved)
		}
		return o.stub(key, raw)
	}
	var r *readResult
	if archived := tools.Archived(o.cfg, raw); archived != "" && tools.PrunedArchive(archived) {
		r = o.readArchive(archived, offset, limit)
	} else {
		r = o.readFile(resolved, offset, limit)
	}
	if r.document {
		if out, handled := o.document(raw, resolved, offset, limit, true); handled {
			return out
		}
	}
	if r.IsBinary && !r.IsImage {
		return o.hexView(resolved, offset, limit)
	}
	if r.NotFound {
		if hint := tools.Expired(raw); hint != "" {
			r.Expired, r.Hint = true, hint
		}
		m.rememberMissing(o.track, "read", resolved, result(r))
	}
	if r.Error != "" || r.IsBinary {
		r.Error = tools.BoundError(r.Error)
		return result(r)
	}
	content := r.Content
	if budget := o.budget(); runes(content) > budget {
		total := strconv.Itoa(r.TotalLines)
		trimmed, kept, _ := cutToBudget(content, budget)
		line, _, _ := strings.Cut(trimmed, "\n")
		content, r.Truncated, r.TruncatedBy, r.NextOffset = trimmed, true, "bytes", offset+kept
		var clamped bool
		r.Hint, clamped = budgetHint(budget, kept, offset, total, line)
		r.TruncatedLines = r.TruncatedLines || clamped
	}
	redacted := false
	if content != "" {
		shown := o.redact(content, resolved)
		redacted, content = shown != content, shown
	}
	r.Content = content
	if n := conflicts(content); n > 0 {
		r.ConflictBlocks = n
		r.Note = strs.Count(n, "unresolved git merge-conflict block") + " (<<<<<<< / ======= / >>>>>>>) in this range. Resolve each (keep one " +
			"side or combine, delete the markers) before editing around it."
	}
	if r.FileSize > largeFile && limit > 200 && r.Truncated && r.Note == "" {
		r.Note = fmt.Sprintf("This file is large (%s bytes). Consider reading only the section you need with offset and limit to keep context usage "+
			"efficient.", strs.Thousands(int(r.FileSize)))
	}
	end := offset + limit - 1
	switch {
	case r.TruncatedBy == "bytes":
		end = r.NextOffset - 1
	case r.TotalLines > 0:
		end = min(end, r.TotalLines)
	}
	count := o.noteRead(raw, resolved, offset, limit, key, offset > 1 || r.Truncated, redacted || r.TruncatedLines, end, r.TotalLines, before,
		hasBefore, settled, r.version)
	if count >= repeatsBlock {
		return failure(fmt.Sprintf("BLOCKED: You have read this exact file region %d times in a row. The content has NOT changed. You already have "+
			"this information. STOP re-reading and proceed with your task.", count), "path", raw, "already_read", count, tools.GuardrailRefusal, true)
	}
	if count >= repeatsWarn {
		r.Warning = fmt.Sprintf("You have read this exact file region %d times consecutively. The content has not changed since your last read. "+
			"Use the information you already have. If you are stuck in a loop, stop reading and proceed with writing or responding.", count)
	}
	return result(r)
}
