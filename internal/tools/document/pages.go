package document

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// blankPage marks a PDF page without an extractable text layer.
const blankPage = "[This page has no text layer: it is a scanned image, or blank.]"

// Pages extracts text for PDF pages first..last using pdftotext if available, or by splitting pages into individual PDFs for anydoc/OCR.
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

// untold prepends a warning explaining why PDF pages could not be split before the full text.
func untold(why, text string) string {
	return "[Could not split PDF pages (" + why + "); returning full text.]\n" + text
}

// paged formats pages first..last from per-page extracted text.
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
