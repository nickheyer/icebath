package references

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/references"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools/document"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// @file: of a document the reader of the read_file tool reads, such as a PDF, a Word or an Excel file or an EPUB: its text as that reader
// makes it, a PDF with a range its pages; false for a file that is no document, which is attached as any other file
func (b *builtin) documentText(ctx context.Context, ask references.Ask, ref references.Reference, path string, size int64) (string, bool,
	error) {
	f, err := os.Open(path)
	if err != nil {
		return "", false, nil
	}
	head := make([]byte, 1024)
	n, _ := io.ReadFull(f, head)
	f.Close()
	if !document.Is(head[:n], path) {
		return "", false, nil
	}
	if size > document.MaxBytes {
		return b.onDisk(ask, ref, path, size, "document", "too large to convert to text.", "Use read_file, which reads documents, on the "+
			"parts you need."), true, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", true, fmt.Errorf("%s could not be read: %s", path, strs.Lower(strs.Full(err.Error())))
	}
	using := document.Using{Parse: b.pages.Parse(ask.Config), Scratch: terminal.Scratch(ask.Config.ProfileDir(ask.Config.Profile()))}
	var text string
	last := max(ref.End, ref.Start)
	if ref.Start > 0 && bytes.Contains(head[:n], []byte("%PDF-")) {
		// The range of a PDF names its pages
		text, err = b.documents.Pages(ctx, data, path, ref.Start, last, using)
	} else if text, err = b.documents.Extract(ctx, data, path, using); err == nil && ref.Start > 0 {
		// The range of any other document names lines of its text
		lines := strings.Split(text, "\n")
		if ref.Start > len(lines) {
			return "", true, fmt.Errorf("The text of %s holds nothing at lines %d to %d.", path, ref.Start, last)
		}
		text = strings.Join(lines[ref.Start-1:min(last, len(lines))], "\n")
	}
	switch {
	case errors.Is(err, document.ErrNotDocument):
		return "", false, nil
	case err != nil && ctx.Err() != nil:
		return "", true, ctx.Err()
	case err != nil:
		return "", true, fmt.Errorf("%s could not be read as a document: %s", path, strs.Lower(strs.Full(err.Error())))
	}
	tokens := ask.Tokens(text)
	if tokens > ask.Budget {
		return b.onDisk(ask, ref, path, size, fmt.Sprintf("document, approximately %d tokens of text", tokens), "too large to inline safely.",
			"Use read_file with a narrow line range, or name the pages of a PDF after its path, such as :3-5."), true, nil
	}
	return fmt.Sprintf("%s %s (%d tokens)\n```\n%s\n```", references.SignFile, ref.Raw, tokens, text), true, nil
}
