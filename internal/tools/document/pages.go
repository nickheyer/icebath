package document

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Says a page held no text
const blankPage = "[This page has no text layer: it is a scanned image, or blank.]"

// Pages returns the text of a PDF's pages from first to last, each headed by its page number. It uses pdftotext page by page when
// pdftotext is on the read's search path. Otherwise it splits each requested page into its own PDF file (split.go) and reads that file
// with the converter, because the converter reads a full PDF without page markers. A page without a text layer goes to OCR, the same as
// a full document. For a PDF with an unreadable structure, it returns the full text with a note that gives the reason. A *Error gives
// the reason when there is no text.
func (r *Reader) Pages(ctx context.Context, data []byte, name string, first, last int, using Using) (string, error) {
	if !isPDF(data) {
		return "", fail("%s is not a PDF, so it has no pages", name)
	}
	if len(data) > MaxBytes {
		return "", fail("Document too large to convert (%d bytes, limit is %d)", len(data), MaxBytes)
	}
	file, remove, err := temporary(using.Scratch, data, ".pdf")
	if err != nil {
		return "", err
	}
	defer remove()
	if texts := pageTexts(ctx, using, file); len(texts) > 0 {
		return paged(texts, first, last, name)
	}
	split, err := splitPDF(data)
	if err != nil {
		text, err2 := r.Extract(ctx, data, name, using)
		if err2 != nil {
			return "", err2
		}
		return untold(err.Error(), text), nil
	}
	if first > split.count() {
		return "", fail("%s has %d pages, so it has no page %d", name, split.count(), first)
	}
	var b strings.Builder
	for n := first; n <= min(last, split.count()); n++ {
		text, err := r.Extract(ctx, split.page(n), name, using)
		var failure *Error
		switch {
		case err != nil && ctx.Err() != nil:
			return "", ctx.Err()
		case errors.As(err, &failure) && failure.Message == noText:
			text = blankPage
		case err != nil:
			text = "[This page could not be read: " + strings.TrimSuffix(err.Error(), ".") + ".]"
		case strings.TrimSpace(text) == "":
			text = blankPage
		}
		fmt.Fprintf(&b, "## Page %d\n\n%s\n\n", n, strings.TrimSpace(text))
	}
	return strings.TrimRight(b.String(), "\n") + "\n", nil
}

// noText is the error message for a document without extractable text.
const noText = "Document has no extractable text"

// The whole text of a PDF whose pages can't be told apart, headed by why
func untold(why, text string) string {
	return "[This PDF's pages can't be separated because " + why + ", so its full text follows.]\n" + text
}

// The pages of the range from the text of each page, a page with no text at all said so
func paged(texts []string, first, last int, name string) (string, error) {
	if first > len(texts) {
		return "", fail("%s has %d pages, so it has no page %d", name, len(texts), first)
	}
	var b strings.Builder
	for n := first; n <= min(last, len(texts)); n++ {
		text := strings.TrimSpace(texts[n-1])
		if text == "" {
			text = blankPage
		}
		fmt.Fprintf(&b, "## Page %d\n\n%s\n\n", n, text)
	}
	return strings.TrimRight(b.String(), "\n") + "\n", nil
}
