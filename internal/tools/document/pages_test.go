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

// The words on the three pages of the fixtures, one a page, none part of another
var pageWords = []string{"Alpaca", "Walrus", "Toucan"}

// A read whose search path holds no program, so a PDF is read by the converter alone, as on a computer without poppler
var converterAlone = Using{Env: map[string]string{"PATH": ""}}

// The fixtures of PDFs of three pages and the word of their second page: the plain file, the same file with an update appended that gives
// its second page another word, the last trailer winning, and one whose objects lie in an object stream named by a cross-reference stream,
// its pages taking their size and resources from the page tree above them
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

// A fixture PDF whole: the Write tool keeps no space at the end of a line, so each entry of a cross-reference table gets back the space
// before its line feed that makes it the 20 bytes the format asks for. The fixtures' offsets are counted for the file with them
func whole(t *testing.T, name string) []byte {
	t.Helper()
	entry := regexp.MustCompile(`(?m)^(\d{10} \d{5} [nf])$`)
	return entry.ReplaceAll(fixture(t, name), []byte("$1 "))
}

// TestConverterReadsAPDFWhole checks that the converter reads a full PDF: its text has every page without page markers, which is why
// Pages splits out the pages one by one.
func TestConverterReadsAPDFWhole(t *testing.T) {
	text, err := New().Extract(context.Background(), whole(t, "three.pdf"), "three.pdf", converterAlone)
	if err != nil {
		t.Fatalf("the PDF was not read: %v", err)
	}
	for _, word := range pageWords {
		if !strings.Contains(text, word) {
			t.Fatalf("the text lacks %q:\n%q", word, text)
		}
	}
}

// Each fixture is read as three pages, and a page taken out of it is a PDF of that page alone that reads again as one page with what it
// inherited, its words and none of the others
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
			t.Fatalf("%s, page 2 alone: %v", f.name, err)
		}
		page := one.pages[0]
		if _, ok := page["MediaBox"].(pdfArray); !ok {
			t.Errorf("%s, page 2 alone has no size: %v", f.name, page)
		}
		resources, _ := one.file.resolve(page["Resources"]).(pdfDict)
		if fonts, _ := one.file.resolve(resources["Font"]).(pdfDict); fonts["F1"] == nil {
			t.Errorf("%s, page 2 alone has no font: %v", f.name, resources)
		}
		contents, _ := one.file.resolve(page["Contents"]).(*pdfStream)
		if contents == nil || !strings.Contains(string(contents.raw), f.second) || strings.Contains(string(contents.raw), "Alpaca") {
			t.Errorf("%s, page 2 alone holds %v", f.name, contents)
		}
	}
}

// Pages of a range hold their words and no word of another page, read by the converter alone page by page and, where this computer has
// it, by pdftotext. A range past the last page is refused in words
func TestPagesOfARange(t *testing.T) {
	reads := map[string]Using{"the converter": converterAlone}
	if pdftotextFound(searchPath(nil)) {
		reads["pdftotext"] = Using{}
	} else {
		t.Log("pdftotext is not on this computer's search path, so the pages are read by the converter alone")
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
						t.Errorf("%s by %s, pages %d to %d lack %q:\n%q", f.name, by, c.first, c.last, word, text)
					}
				}
				for _, word := range c.lacks {
					if strings.Contains(text, word) {
						t.Errorf("%s by %s, pages %d to %d hold %q:\n%q", f.name, by, c.first, c.last, word, text)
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

// Whether pdftotext is on the search path given
func pdftotextFound(path string) bool {
	_, missing := ocrBinaries(map[string]string{"PATH": path})
	for _, name := range missing {
		if name == "pdftotext" {
			return false
		}
	}
	return true
}

// The splitter refuses a file locked with a password and one with no structure, in words. A PDF it refuses is given whole, said so with
// why. A file that is no PDF has no pages
func TestWhatTheSplitterRefuses(t *testing.T) {
	locked := strings.Replace(string(whole(t, "three.pdf")), "<< /Size 10 /Root 1 0 R >>", "<< /Size 10 /Root 1 0 R /Encrypt << /Filter /Standard >> >>", 1)
	if _, err := splitPDF([]byte(locked)); err == nil || !strings.Contains(err.Error(), "password") {
		t.Fatalf("a locked file: %v", err)
	}
	if _, err := splitPDF([]byte("%PDF-1.4\nnothing of a document here\n%%EOF\n")); err == nil {
		t.Fatal("a file with no objects was split")
	}
	if text := untold("it is locked with a password", "the words"); !strings.HasPrefix(text,
		"[This PDF's pages can't be separated because it is locked with a password, so its full text follows.]") ||
		!strings.HasSuffix(text, "the words") {
		t.Fatalf("%q", text)
	}
	_, err := New().Pages(context.Background(), fixture(t, "table.csv"), "table.csv", 1, 1, converterAlone)
	if failure, ok := errors.AsType[*Error](err); !ok || !strings.Contains(failure.Message, "table.csv is not a PDF") {
		t.Fatalf("a file that is no PDF: %v", err)
	}
}

// A file whose cross-reference table points wrong has its objects found by a scan of it
func TestSplitterFindsObjectsWhereTheTableIsWrong(t *testing.T) {
	broken := strings.Replace(string(whole(t, "three.pdf")), "startxref\n863", "startxref\n123", 1)
	split, err := splitPDF([]byte(broken))
	if err != nil || split.count() != 3 {
		t.Fatalf("%v", err)
	}
	moved := strings.Replace(string(whole(t, "three.pdf")), "0000000466 00000 n", "0000000400 00000 n", 1)
	if split, err = splitPDF([]byte(moved)); err != nil || !strings.Contains(string(split.page(2)), "Walrus") {
		t.Fatalf("an entry that points wrong: %v", err)
	}
}

// A stream in ASCII85 gives back every byte it holds, however many runs of four zero bytes it writes as a z of one character
func TestASCII85IsReadWhole(t *testing.T) {
	text := "<~9jqo^" + strings.Repeat("z", 10) + "9jqo^~>"
	want := "Man " + strings.Repeat("\x00", 40) + "Man "
	if got, err := pdfASCII85([]byte(text)); err != nil || string(got) != want {
		t.Fatalf("%q, %v", got, err)
	}
}

// The other formats the reader takes that a fixture can be written as text: each gives back the words it holds. A notebook and an RTF
// file are documents by their name or their bytes. A CSV file is text, which read_file and @file take as it is, and the converter reads
// it all the same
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
			t.Errorf("%s taken for a document: %v", c.name, !c.document)
		}
		text, err := r.Extract(context.Background(), data, c.name, converterAlone)
		if err != nil {
			t.Errorf("%s was not read: %v", c.name, err)
			continue
		}
		for _, word := range c.words {
			if !strings.Contains(text, word) {
				t.Errorf("%s lacks %q:\n%q", c.name, word, text)
			}
		}
	}
}
