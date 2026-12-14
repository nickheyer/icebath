package pdfpages

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRange(t *testing.T) {
	cases := []struct {
		spec          string
		total         int
		first, last   int
		refused, says string
	}{
		{"", 3, 1, 3, "", ""},
		{"", 40, 1, 25, "", ""},
		{"7", 40, 7, 7, "", ""},
		{"2-5", 40, 2, 5, "", ""},
		{" 2 - 5 ", 40, 2, 5, "", ""},
		{"16-40", 40, 16, 40, "", ""},
		{"15-40", 40, 0, 0, "refused", "at most 25 PDF pages"},
		{"1-26", 40, 0, 0, "refused", "at most 25 PDF pages"},
		{"1-25", 40, 1, 25, "", ""},
		{"0", 40, 0, 0, "refused", "is out of range. This PDF has 40 pages"},
		{"5-3", 40, 0, 0, "refused", "is out of range"},
		{"41", 40, 0, 0, "refused", "is out of range"},
		{"two", 40, 0, 0, "refused", "Invalid page selection"},
		{"3,4", 40, 0, 0, "refused", "Invalid page selection"},
		{"99999999999999999999", 40, 0, 0, "refused", "is out of range"},
		{"", 0, 0, 0, "refused", "has no pages"},
	}
	for _, c := range cases {
		first, last, err := Range(c.spec, c.total)
		if c.refused == "" && (err != nil || first != c.first || last != c.last) {
			t.Errorf("%q of %d: %d-%d %v", c.spec, c.total, first, last, err)
		}
		if c.refused != "" && (err == nil || !strings.Contains(err.Error(), c.says)) {
			t.Errorf("%q of %d: %v, want %q", c.spec, c.total, err, c.says)
		}
	}
}

func TestPdfinfo(t *testing.T) {
	info := "Title:          Report\nProducer:       LaTeX\nPages:          12\nEncrypted:      no\n"
	if Count(info) != 12 || Count("Title: x\n") != 0 {
		t.Fatal("failed to parse page count from pdfinfo output")
	}
	for stderr, says := range map[string]string{
		"Command Line Error: Incorrect password\n": "password-protected",
		"Syntax Warning: May not be a PDF file (continuing anyway)\nSyntax Error: Couldn't find trailer dictionary\n": "damaged or is not a PDF",
		"I/O Error: Couldn't open file 'x.pdf'\n": "Couldn't open file",
		"": "Poppler could not read",
	} {
		if err := Failure("x.pdf", stderr); !strings.Contains(err.Error(), says) {
			t.Errorf("%q: %v", stderr, err)
		}
	}
	if !Header([]byte("garbage\n%PDF-1.7\n")) || Header([]byte("not a pdf")) {
		t.Fatal("failed to detect PDF header")
	}
}

func TestInfoRefusesWhatIsNoPDF(t *testing.T) {
	dir := t.TempDir()
	text := filepath.Join(dir, "notes.pdf")
	os.WriteFile(text, []byte("plain text"), 0o600)
	never := func(context.Context, []string, time.Duration) (Output, error) {
		t.Fatal("pdfinfo ran")
		return Output{}, nil
	}
	if _, err := Info(context.Background(), never, text); err == nil || !strings.Contains(err.Error(), "is not a PDF") {
		t.Fatalf("%v", err)
	}
	pdf := filepath.Join(dir, "report.pdf")
	os.WriteFile(pdf, []byte("%PDF-1.7\n"), 0o600)
	read := func(_ context.Context, argv []string, _ time.Duration) (Output, error) {
		if !slices.Equal(argv, []string{"pdfinfo", "--", pdf}) {
			t.Fatalf("%v", argv)
		}
		return Output{Stdout: []byte("Pages: 3\n")}, nil
	}
	if pages, err := Info(context.Background(), read, pdf); err != nil || pages != 3 {
		t.Fatalf("%d %v", pages, err)
	}
}

func TestRenderEachPageInTurn(t *testing.T) {
	dir := t.TempDir()
	var picture bytes.Buffer
	png.Encode(&picture, image.NewGray(image.Rect(0, 0, 4, 4)))
	var runs [][]string
	run := func(_ context.Context, argv []string, _ time.Duration) (Output, error) {
		runs = append(runs, argv)
		os.WriteFile(argv[len(argv)-1]+".png", picture.Bytes(), 0o600)
		return Output{}, nil
	}
	var told []int
	files, err := Render(context.Background(), run, "/docs/report.pdf", 9, 11, dir, func(page int) { told = append(told, page) })
	if err != nil || len(files) != 3 || !slices.Equal(told, []int{9, 10, 11}) {
		t.Fatalf("%v %v %v", err, files, told)
	}
	if filepath.Base(files[1]) != "report.pdf page 10.png" {
		t.Fatalf("%s", files[1])
	}
	want := []string{"pdftoppm", "-png", "-r", "150", "-f", "9", "-l", "9", "-singlefile", "--", "/docs/report.pdf", filepath.Join(dir, "report.pdf page 9")}
	if !slices.Equal(runs[0], want) {
		t.Fatalf("%v", runs[0])
	}
	refused := func(context.Context, []string, time.Duration) (Output, error) {
		return Output{Code: 1, Stderr: []byte("Command Line Error: Incorrect password\n")}, nil
	}
	if _, err := Render(context.Background(), refused, "/docs/report.pdf", 1, 1, dir, nil); err == nil || !strings.Contains(err.Error(), "password") {
		t.Fatalf("%v", err)
	}
}

func TestLacks(t *testing.T) {
	if Lacks(func(string) bool { return true }) != nil {
		t.Fatal("expected nil when all poppler binaries are present")
	}
	missing := Lacks(func(program string) bool { return program == "pdfinfo" })
	if missing == nil || !slices.Equal(missing.Programs, []string{"pdftoppm"}) || !strings.Contains(missing.Error(), "pdftoppm from poppler") ||
		missing.Remedy() == "" {
		t.Fatalf("%+v", missing)
	}
}
