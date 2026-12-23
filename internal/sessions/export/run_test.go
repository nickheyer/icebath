package export

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// shelf is an in-memory test Service backed by transcripts keyed by ID.
type shelf struct {
	transcripts map[string]*sessionsv1.Transcript
	order       []string
	deleted     []string
}

// shelved returns a test Service seeded with two-message sessions titled "Plan" for each ID.
func shelved(ids ...string) *shelf {
	s := &shelf{transcripts: map[string]*sessionsv1.Transcript{}, order: ids}
	for i, id := range ids {
		s.transcripts[id] = &sessionsv1.Transcript{
			Session: &sessionsv1.Session{Id: id, Title: "Plan", Messages: 2, Updated: timestamppb.New(time.Unix(int64(1_800_000_000+i), 0))},
			Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "hello"},
				{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "hi"}},
		}
	}
	return s
}

func (s *shelf) Export(_ context.Context, request *sessionsv1.ExportRequest) (*sessionsv1.ExportResponse, error) {
	response := &sessionsv1.ExportResponse{}
	for _, id := range request.GetFilter().GetIds() {
		if t, ok := s.transcripts[id]; ok {
			response.Transcripts = append(response.Transcripts, proto.Clone(t).(*sessionsv1.Transcript))
		}
	}
	return response, nil
}

// listed returns cloned sessions in order.
func (s *shelf) listed() []*sessionsv1.Session {
	var list []*sessionsv1.Session
	for _, id := range s.order {
		list = append(list, proto.Clone(s.transcripts[id].GetSession()).(*sessionsv1.Session))
	}
	return list
}

func (s *shelf) Prune(_ context.Context, request *sessionsv1.PruneRequest) (*sessionsv1.PruneResponse, error) {
	if !request.GetDryRun() {
		return nil, errors.New("unexpected non-dry-run prune from export")
	}
	return &sessionsv1.PruneResponse{Sessions: s.listed()}, nil
}

func (s *shelf) List(context.Context, *sessionsv1.ListRequest) (*sessionsv1.ListResponse, error) {
	return &sessionsv1.ListResponse{Sessions: s.listed()}, nil
}

func (s *shelf) Delete(_ context.Context, request *sessionsv1.DeleteRequest) (*sessionsv1.DeleteResponse, error) {
	s.deleted = append(s.deleted, request.GetId())
	return &sessionsv1.DeleteResponse{Ids: []string{request.GetId()}}, nil
}

// heard records status lines emitted during export, and the files an export returned to the client in the order they came.
type heard struct {
	lines []string
	named []string
	files map[string][]byte
}

func (h *heard) Line(text string, _ sessions.Tone) { h.lines = append(h.lines, text) }

func (h *heard) Print(name string, data []byte) error {
	if h.files == nil {
		h.files = map[string][]byte{}
	}
	h.named = append(h.named, name)
	h.files[name] = append(h.files[name], data...)
	return nil
}

func (h *heard) Preview(*sessionsv1.Filter, []*sessionsv1.Session) {}

// offline is an HTTP RoundTripper that fails the test on any outbound request.
type offline struct{ t *testing.T }

func (o offline) RoundTrip(request *http.Request) (*http.Response, error) {
	o.t.Errorf("unexpected outbound request to %s", request.URL)
	return nil, errors.New("offline test transport rejects all requests")
}

// under returns sorted slash-separated file paths under root.
func under(t *testing.T, root string) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, path)
		found = append(found, filepath.ToSlash(rel))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(found)
	return found
}

// hostileIDs returns session IDs containing path separators or traversal segments.
func hostileIDs() []string {
	separator := string(filepath.Separator)
	return []string{"../x", "../../x", "a/b", "/x", ".." + separator + "x", "a" + separator + "b"}
}

// Verify that single-session export rejects path-escaping IDs before creating directories, writing files, or deleting sessions.
func TestOneSessionRefusesIDsOutsideFolder(t *testing.T) {
	for _, id := range hostileIDs() {
		for _, format := range []string{FormatTrace, FormatMD, FormatQMD} {
			root := t.TempDir()
			exports := filepath.Join(root, "profile", "exports")
			service, out := shelved(id), &heard{}
			err := Run(context.Background(), service, Request{Format: format, ID: id, Folder: exports, DeleteAfter: format != FormatTrace}, out)
			if err == nil || !strings.Contains(err.Error(), "would place the file outside "+exports+", so nothing was written.") {
				t.Errorf("exporting %q as %s: err = %v, want traversal refusal", id, format, err)
			}
			if got := under(t, root); len(got) != 0 {
				t.Errorf("exporting %q as %s wrote %v", id, format, got)
			}
			if _, err := os.Stat(exports); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("exporting %q as %s created exports dir: %v", id, format, err)
			}
			if len(service.deleted) != 0 {
				t.Errorf("exporting %q as %s deleted %v", id, format, service.deleted)
			}
		}
	}
}

// Verify that directory outputs reject unsafe session IDs, whereas explicit file paths succeed regardless of ID.
func TestOneSessionOutputs(t *testing.T) {
	root := t.TempDir()
	chosen := filepath.Join(root, "chosen")
	if err := os.MkdirAll(chosen, 0o755); err != nil {
		t.Fatal(err)
	}
	err := Run(context.Background(), shelved("../x"), Request{Format: FormatTrace, ID: "../x", Output: chosen}, &heard{})
	if err == nil || !strings.Contains(err.Error(), "outside "+chosen+",") {
		t.Fatalf("trace into %s: err = %v, want traversal refusal", chosen, err)
	}
	named := filepath.Join(chosen, "named.jsonl")
	out := &heard{}
	if err := Run(context.Background(), shelved("../x"), Request{Format: FormatTrace, ID: "../x", Output: named}, out); err != nil {
		t.Fatal(err)
	}
	if got := under(t, root); !slices.Equal(got, []string{"chosen/named.jsonl"}) {
		t.Fatalf("trace to %s wrote %v", named, got)
	}
	if want := "Saved session trace to " + named + "."; !slices.Contains(out.lines, want) {
		t.Fatalf("trace lines = %q, want %q", out.lines, want)
	}
	exports := filepath.Join(root, "exports")
	if err := Run(context.Background(), shelved("20261208_120000_abcdef"), Request{Format: FormatTrace, ID: "20261208_120000_abcdef",
		Folder: exports}, &heard{}); err != nil {
		t.Fatal(err)
	}
	if got := under(t, exports); !slices.Equal(got, []string{"20261208_120000_abcdef.trace.jsonl"}) {
		t.Fatalf("trace with minted ID wrote %v", got)
	}
}

// Verify that multi-session exports skip and report unsafe IDs while writing valid sessions.
func TestSeveralSessionsSkipIDsOutsideFolder(t *testing.T) {
	good := []string{"20261208_120000_aaaaaa", "20261208_120001_bbbbbb"}
	ids := append(slices.Clone(good), hostileIDs()...)
	for _, format := range []string{FormatTrace, FormatMD, FormatQMD} {
		root := t.TempDir()
		exports := filepath.Join(root, "profile", "exports")
		out := &heard{}
		if err := Run(context.Background(), shelved(ids...), Request{Format: format, Filter: &sessionsv1.Filter{}, Folder: exports}, out); err != nil {
			t.Fatalf("%s export failed: %v", format, err)
		}
		found := under(t, root)
		for _, path := range found {
			if !strings.HasPrefix(path, "profile/exports/") {
				t.Errorf("%s export wrote %s outside exports directory", format, path)
			}
		}
		for _, id := range good {
			name := id + ".trace.jsonl"
			if format != FormatTrace {
				name = id + "-plan." + format
			}
			if !slices.Contains(found, "profile/exports/"+name) {
				t.Errorf("%s export files = %v, missing %s", format, found, name)
			}
		}
		said := "file"
		if format == FormatTrace {
			said = "trace file"
		}
		for _, id := range hostileIDs() {
			want := "Skipped session " + id + " because its ID would place the " + said + " outside the directory."
			if !slices.Contains(out.lines, want) {
				t.Errorf("%s export lines = %q, missing %q", format, out.lines, want)
			}
		}
	}
	root := t.TempDir()
	out := &heard{}
	if err := Run(context.Background(), shelved(hostileIDs()...), Request{Format: FormatTrace, Filter: &sessionsv1.Filter{},
		Folder: filepath.Join(root, "exports")}, out); err != nil {
		t.Fatal(err)
	}
	if got := under(t, root); len(got) != 0 {
		t.Fatalf("tracing only hostile IDs wrote %v", got)
	}
	if last := out.lines[len(out.lines)-1]; last != "No traces were written." {
		t.Fatalf("last line = %q, want %q", last, "No traces were written.")
	}
}

// Verify that upload (and dry-run upload) reject path-escaping session IDs before making HTTP requests or writing files.
func TestUploadRefusesIDsOutsideFolder(t *testing.T) {
	for _, id := range hostileIDs() {
		for _, dry := range []bool{false, true} {
			root := t.TempDir()
			request := Request{Format: FormatTrace, ID: id, Upload: true, Token: "token", Client: &http.Client{Transport: offline{t}},
				Folder: filepath.Join(root, "exports"), DryRun: dry}
			err := Run(context.Background(), shelved(id), request, &heard{})
			want := "Session ID " + id + " would place the file outside the dataset's sessions directory, so nothing was uploaded."
			if err == nil || err.Error() != want {
				t.Errorf("uploading %q: err = %v, want %q", id, err, want)
			}
			if got := under(t, root); len(got) != 0 {
				t.Errorf("uploading %q wrote %v", id, got)
			}
		}
	}
}

// Verify that output "-" returns every format to the client as named files, writes nothing on the server's computer, and checks the
// returned bytes of a single Markdown session before deleting it.
func TestDashReturnsEveryFormatToTheClient(t *testing.T) {
	ids := []string{"20261208_120000_aaaaaa", "20261208_120001_bbbbbb"}
	for _, check := range []struct {
		format string
		names  []string
	}{
		{FormatMD, []string{ids[0] + "-plan.md", ids[1] + "-plan.md"}},
		{FormatQMD, []string{ids[0] + "-plan.qmd", ids[1] + "-plan.qmd"}},
		{FormatHTML, []string{"icebath_sessions.html"}},
		{FormatTrace, []string{ids[0] + ".trace.jsonl", ids[1] + ".trace.jsonl"}},
	} {
		root := t.TempDir()
		out := &heard{}
		err := Run(context.Background(), shelved(ids...), Request{Format: check.format, Filter: &sessionsv1.Filter{}, Output: "-",
			Folder: filepath.Join(root, "exports")}, out)
		if err != nil {
			t.Fatalf("%s to the client: %v", check.format, err)
		}
		if !slices.Equal(out.named, check.names) {
			t.Errorf("%s to the client named %v, want %v", check.format, out.named, check.names)
		}
		for _, name := range check.names {
			if !strings.Contains(string(out.files[name]), "hello") {
				t.Errorf("%s file %s holds %q, want the session's messages", check.format, name, out.files[name])
			}
		}
		if got := under(t, root); len(got) != 0 {
			t.Errorf("%s to the client wrote %v on the server", check.format, got)
		}
	}
	service, out := shelved(ids[0]), &heard{}
	if err := Run(context.Background(), service, Request{Format: FormatMD, ID: ids[0], Output: "-", DeleteAfter: true}, out); err != nil {
		t.Fatalf("md to the client with delete: %v", err)
	}
	if !slices.Equal(service.deleted, []string{ids[0]}) || len(out.named) != 1 {
		t.Errorf("md to the client with delete deleted %v after returning %v", service.deleted, out.named)
	}
}
