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

// Extracts text from document files (PDF, Word, Excel, EPUB) using the read_file document reader, returning false for non-documents.
func (b *builtin) documentText(ctx context.Context, ask references.Ask, ref references.Reference, path, source string, size int64) (string,
	bool, error) {
	f, err := os.Open(source)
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
	data, err := os.ReadFile(source)
	if err != nil {
		return "", true, fmt.Errorf("%s could not be read: %s", path, strs.Lower(strs.Full(err.Error())))
	}
	var using document.Using
	if ask.Config != nil {
		using.Scratch = terminal.Scratch(ask.Config.ProfileDir(ask.Config.Profile()))
	}
	if b.pages != nil {
		using.Parse = b.pages.Parse(ask.Config)
	}
	var text string
	last := max(ref.End, ref.Start)
	if ref.Start > 0 && bytes.Contains(head[:n], []byte("%PDF-")) {
		// PDF ranges specify page numbers.
		text, err = b.documents.Pages(ctx, data, path, ref.Start, last, using)
	} else if text, err = b.documents.Extract(ctx, data, path, using); err == nil && ref.Start > 0 {
		// Other document ranges specify text line numbers.
		lines := strings.Split(text, "\n")
		if ref.Start > len(lines) {
			return "", true, fmt.Errorf("%s has no lines %d to %d.", path, ref.Start, last)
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
			"Use read_file with a narrow line range, or add a PDF page range after the path, such as :3-5."), true, nil
	}
	return fmt.Sprintf("%s %s (%d tokens)\n```\n%s\n```", references.SignFile, ref.Raw, tokens, text), true, nil
}
