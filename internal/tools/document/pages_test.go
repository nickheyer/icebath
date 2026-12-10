package document

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Distinct marker words on pages 1, 2, and 3 of the PDF fixtures.
var pageWords = []string{"Alpaca", "Walrus", "Toucan"}

// converterAlone clears PATH so extraction runs via anydoc without poppler.
var converterAlone = Using{Env: map[string]string{"PATH": ""}}

// Three-page PDF fixtures and the expected page-2 marker word (plain, incremental update, and object-stream/xref-stream variants).
var pdfFixtures = []struct{ name, second string }{
	{"three.pdf", "Walrus"},
	{"three-update.pdf", "Wombat"},
	{"three-stream.pdf", "Walrus"},
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// whole restores the trailing space on 20-byte xref table entries stripped by editors.
func whole(t *testing.T, name string) []byte {
	t.Helper()
	entry := regexp.MustCompile(`(?m)^(\d{10} \d{5} [nf])$`)
	return entry.ReplaceAll(fixture(t, name), []byte("$1 "))
}

// TestConverterReadsAPDFWhole verifies that Extract returns text from all pages of a PDF.
func TestConverterReadsAPDFWhole(t *testing.T) {
	text, err := New().Extract(context.Background(), whole(t, "three.pdf"), "three.pdf", converterAlone)
	if err != nil {
		t.Fatalf("Extract failed: %v", err)
	}
	for _, word := range pageWords {
		if !strings.Contains(text, word) {
			t.Fatalf("extracted text missing %q:\n%q", word, text)
		}
	}
}

// TestSplitterTakesOutOnePage verifies splitting a single page preserves inherited attributes and excludes other pages.
func TestSplitterTakesOutOnePage(t *testing.T) {
	for _, f := range pdfFixtures {
		split, err := splitPDF(whole(t, f.name))
		if err != nil {
			t.Fatalf("%s: %v", f.name, err)
		}
		if split.count() != 3 {
			t.Fatalf("%s: %d pages", f.name, split.count())
		}
		one, err := splitPDF(split.page(2))
		if err != nil || one.count() != 1 {
			t.Fatalf("%s, page 2 only: %v", f.name, err)
		}
		page := one.pages[0]
		if _, ok := page["MediaBox"].(pdfArray); !ok {
			t.Errorf("%s, page 2 only is missing MediaBox size: %v", f.name, page)
		}
		resources, _ := one.file.resolve(page["Resources"]).(pdfDict)
		if fonts, _ := one.file.resolve(resources["Font"]).(pdfDict); fonts["F1"] == nil {
			t.Errorf("%s, page 2 only is missing font F1: %v", f.name, resources)
		}
		contents, _ := one.file.resolve(page["Contents"]).(*pdfStream)
		if contents == nil || !strings.Contains(string(contents.raw), f.second) || strings.Contains(string(contents.raw), "Alpaca") {
			t.Errorf("%s, page 2 only contains %v", f.name, contents)
		}
	}
}

// TestPagesOfARange verifies page-range extraction via anydoc and pdftotext (when installed) and out-of-range errors.
func TestPagesOfARange(t *testing.T) {
	reads := map[string]Using{"the converter": converterAlone}
	if pdftotextFound(searchPath(nil)) {
		reads["pdftotext"] = Using{}
	} else {
		t.Log("pdftotext not on PATH; testing converter-only path")
	}
	r := New()
	for _, f := range pdfFixtures {
		words := []string{"Alpaca", f.second, "Toucan"}
		cases := []struct {
			first, last int
			has, lacks  []string
		}{
			{2, 2, []string{words[1], "## Page 2"}, []string{words[0], words[2], "## Page 1", "## Page 3"}},
			{1, 2, []string{words[0], words[1], "## Page 1", "## Page 2"}, []string{words[2], "## Page 3"}},
			{3, 3, []string{words[2], "## Page 3"}, []string{words[0], words[1]}},
		}
		if f.second != "Walrus" {
			cases[0].lacks = append(cases[0].lacks, "Walrus")
		}
		data := whole(t, f.name)
		for by, using := range reads {
			for _, c := range cases {
				text, err := r.Pages(context.Background(), data, f.name, c.first, c.last, using)
				if err != nil {
					t.Fatalf("%s by %s, pages %d to %d: %v", f.name, by, c.first, c.last, err)
				}
				for _, word := range c.has {
					if !strings.Contains(text, word) {
						t.Errorf("%s (%s) pages %d-%d missing %q:\n%q", f.name, by, c.first, c.last, word, text)
					}
				}
				for _, word := range c.lacks {
					if strings.Contains(text, word) {
						t.Errorf("%s (%s) pages %d-%d unexpectedly contain %q:\n%q", f.name, by, c.first, c.last, word, text)
					}
				}
			}
			_, err := r.Pages(context.Background(), data, f.name, 4, 5, using)
			failure, ok := errors.AsType[*Error](err)
			if !ok || !strings.Contains(failure.Message, f.name+" has 3 pages, so it has no page 4") {
				t.Errorf("%s by %s, pages 4 to 5 of 3: %v", f.name, by, err)
			}
		}
	}
}

// pdftotextFound reports whether pdftotext is available on path.
func pdftotextFound(path string) bool {
	_, missing := ocrBinaries(map[string]string{"PATH": path})
	for _, name := range missing {
		if name == "pdftotext" {
			return false
		}
	}
	return true
}

// TestWhatTheSplitterRefuses verifies error handling for encrypted PDFs, malformed PDFs, and non-PDF files.
func TestWhatTheSplitterRefuses(t *testing.T) {
	locked := strings.Replace(string(whole(t, "three.pdf")), "<< /Size 10 /Root 1 0 R >>", "<< /Size 10 /Root 1 0 R /Encrypt << /Filter /Standard >> >>", 1)
	if _, err := splitPDF([]byte(locked)); err == nil || !strings.Contains(err.Error(), "password") {
		t.Fatalf("encrypted PDF error: %v", err)
	}
	if _, err := splitPDF([]byte("%PDF-1.4\nnot a document\n%%EOF\n")); err == nil {
		t.Fatal("splitPDF succeeded on PDF with no objects")
	}
	if text := untold("the PDF is password protected", "sample text"); !strings.HasPrefix(text,
		"[Could not split PDF pages (the PDF is password protected); returning full text.]") ||
		!strings.HasSuffix(text, "sample text") {
		t.Fatalf("%q", text)
	}
	_, err := New().Pages(context.Background(), fixture(t, "table.csv"), "table.csv", 1, 1, converterAlone)
	if failure, ok := errors.AsType[*Error](err); !ok || !strings.Contains(failure.Message, "table.csv is not a PDF") {
		t.Fatalf("non-PDF error: %v", err)
	}
}

// TestSplitterFindsObjectsWhereTheTableIsWrong verifies fallback object scanning when xref offsets are invalid.
func TestSplitterFindsObjectsWhereTheTableIsWrong(t *testing.T) {
	broken := strings.Replace(string(whole(t, "three.pdf")), "startxref\n863", "startxref\n123", 1)
	split, err := splitPDF([]byte(broken))
	if err != nil || split.count() != 3 {
		t.Fatalf("%v", err)
	}
	moved := strings.Replace(string(whole(t, "three.pdf")), "0000000466 00000 n", "0000000400 00000 n", 1)
	if split, err = splitPDF([]byte(moved)); err != nil || !strings.Contains(string(split.page(2)), "Walrus") {
		t.Fatalf("broken xref entry recovery failed: %v", err)
	}
}

// TestASCII85IsReadWhole verifies decoding of ASCII85 streams containing multiple 'z' zero-run shorthands.
func TestASCII85IsReadWhole(t *testing.T) {
	text := "<~9jqo^" + strings.Repeat("z", 10) + "9jqo^~>"
	want := "Man " + strings.Repeat("\x00", 40) + "Man "
	if got, err := pdfASCII85([]byte(text)); err != nil || string(got) != want {
		t.Fatalf("%q, %v", got, err)
	}
}

// TestOtherFormats verifies Is and Extract across notebook, CSV, and RTF fixtures.
func TestOtherFormats(t *testing.T) {
	r := New()
	for _, c := range []struct {
		name     string
		document bool
		words    []string
	}{
		{"notebook.ipynb", true, []string{"Quokka", "Narwhal"}},
		{"table.csv", false, []string{"Ocelot", "Pangolin"}},
		{"letter.rtf", true, []string{"Marmoset"}},
	} {
		data := fixture(t, c.name)
		if Is(data, c.name) != c.document {
			t.Errorf("Is(%s) = %v, want %v", c.name, !c.document, c.document)
		}
		text, err := r.Extract(context.Background(), data, c.name, converterAlone)
		if err != nil {
			t.Errorf("Extract(%s) failed: %v", c.name, err)
			continue
		}
		for _, word := range c.words {
			if !strings.Contains(text, word) {
				t.Errorf("%s missing %q:\n%q", c.name, word, text)
			}
		}
	}
}
