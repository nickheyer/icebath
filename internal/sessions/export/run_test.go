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

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// shelf is a session service that keeps one transcript for each id, lists them in the order given, and notes each delete it was asked for
type shelf struct {
	transcripts map[string]*sessionsv1.Transcript
	order       []string
	deleted     []string
}

// shelved returns a service that keeps a session titled Plan for each id, with a message from the user and a reply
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

// listed returns a copy of every session the shelf keeps, in its order
func (s *shelf) listed() []*sessionsv1.Session {
	var list []*sessionsv1.Session
	for _, id := range s.order {
		list = append(list, proto.Clone(s.transcripts[id].GetSession()).(*sessionsv1.Session))
	}
	return list
}

func (s *shelf) Prune(_ context.Context, request *sessionsv1.PruneRequest) (*sessionsv1.PruneResponse, error) {
	if !request.GetDryRun() {
		return nil, errors.New("An export asked for a prune that deletes.")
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

// heard keeps the lines that an export reports
type heard struct{ lines []string }

func (h *heard) Line(text string, _ sessions.Tone) { h.lines = append(h.lines, text) }

func (h *heard) Print([]byte) error { return nil }

func (h *heard) Preview(*sessionsv1.Filter, []*sessionsv1.Session) {}

// offline fails the test for every request, so an export that sends one is caught
type offline struct{ t *testing.T }

func (o offline) RoundTrip(request *http.Request) (*http.Response, error) {
	o.t.Errorf("the export sent a request to %s", request.URL)
	return nil, errors.New("The test refuses every request.")
}

// under returns every file below root, relative to root with forward slashes, sorted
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

// hostileIDs are stored session ids that a file name built from them would carry out of the exports folder
func hostileIDs() []string {
	separator := string(filepath.Separator)
	return []string{"../x", "../../x", "a/b", "/x", ".." + separator + "x", "a" + separator + "b"}
}

// Exporting one named session refuses an id that would put the file outside the exports folder, before it makes the folder, writes a
// file or deletes the session
func TestOneSessionRefusesIDsOutsideFolder(t *testing.T) {
	for _, id := range hostileIDs() {
		for _, format := range []string{FormatTrace, FormatMD, FormatQMD} {
			root := t.TempDir()
			exports := filepath.Join(root, "profile", "exports")
			service, out := shelved(id), &heard{}
			err := Run(context.Background(), service, Request{Format: format, ID: id, Folder: exports, DeleteAfter: format != FormatTrace}, out)
			if err == nil || !strings.Contains(err.Error(), "would put the file outside "+exports+", so nothing was written.") {
				t.Errorf("exporting %q as %s gives %v, want the refusal", id, format, err)
			}
			if got := under(t, root); len(got) != 0 {
				t.Errorf("exporting %q as %s wrote %v", id, format, got)
			}
			if _, err := os.Stat(exports); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("exporting %q as %s made the exports folder: %v", id, format, err)
			}
			if len(service.deleted) != 0 {
				t.Errorf("exporting %q as %s deleted %v", id, format, service.deleted)
			}
		}
	}
}

// A folder the user gives refuses the same ids, and a file the user names takes the export whatever the session id is, because the id
// does not build that name
func TestOneSessionOutputs(t *testing.T) {
	root := t.TempDir()
	chosen := filepath.Join(root, "chosen")
	if err := os.MkdirAll(chosen, 0o755); err != nil {
		t.Fatal(err)
	}
	err := Run(context.Background(), shelved("../x"), Request{Format: FormatTrace, ID: "../x", Output: chosen}, &heard{})
	if err == nil || !strings.Contains(err.Error(), "outside "+chosen+",") {
		t.Fatalf("a trace into the folder %s gives %v, want the refusal", chosen, err)
	}
	named := filepath.Join(chosen, "named.jsonl")
	out := &heard{}
	if err := Run(context.Background(), shelved("../x"), Request{Format: FormatTrace, ID: "../x", Output: named}, out); err != nil {
		t.Fatal(err)
	}
	if got := under(t, root); !slices.Equal(got, []string{"chosen/named.jsonl"}) {
		t.Fatalf("a trace into the file %s wrote %v", named, got)
	}
	if want := "Saved the trace of the session to " + named + "."; !slices.Contains(out.lines, want) {
		t.Fatalf("the trace reported %q, want %q", out.lines, want)
	}
	exports := filepath.Join(root, "exports")
	if err := Run(context.Background(), shelved("20261208_120000_abcdef"), Request{Format: FormatTrace, ID: "20261208_120000_abcdef",
		Folder: exports}, &heard{}); err != nil {
		t.Fatal(err)
	}
	if got := under(t, exports); !slices.Equal(got, []string{"20261208_120000_abcdef.trace.jsonl"}) {
		t.Fatalf("a trace of a minted id wrote %v", got)
	}
}

// Exporting several sessions skips each session with an id that would put its file outside the exports folder, reports each skip in a
// line, and writes the other sessions
func TestSeveralSessionsSkipIDsOutsideFolder(t *testing.T) {
	good := []string{"20261208_120000_aaaaaa", "20261208_120001_bbbbbb"}
	ids := append(slices.Clone(good), hostileIDs()...)
	for _, format := range []string{FormatTrace, FormatMD, FormatQMD} {
		root := t.TempDir()
		exports := filepath.Join(root, "profile", "exports")
		out := &heard{}
		if err := Run(context.Background(), shelved(ids...), Request{Format: format, Filter: &sessionsv1.Filter{}, Folder: exports}, out); err != nil {
			t.Fatalf("the %s export gives %v", format, err)
		}
		found := under(t, root)
		for _, path := range found {
			if !strings.HasPrefix(path, "profile/exports/") {
				t.Errorf("the %s export wrote %s, outside the exports folder", format, path)
			}
		}
		for _, id := range good {
			name := id + ".trace.jsonl"
			if format != FormatTrace {
				name = id + "-plan." + format
			}
			if !slices.Contains(found, "profile/exports/"+name) {
				t.Errorf("the %s export wrote %v, without %s", format, found, name)
			}
		}
		said := "file"
		if format == FormatTrace {
			said = "trace file"
		}
		for _, id := range hostileIDs() {
			want := "Skipped the session " + id + ", because its id would put its " + said + " outside the folder."
			if !slices.Contains(out.lines, want) {
				t.Errorf("the %s export reported %q, without %q", format, out.lines, want)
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
		t.Fatalf("tracing only hostile ids wrote %v", got)
	}
	if last := out.lines[len(out.lines)-1]; last != "No trace was written." {
		t.Fatalf("tracing only hostile ids ends with %q", last)
	}
}

// An upload refuses an id that would put its file outside the sessions folder in the dataset, before it sends a request or writes a
// file, and a dry run refuses it the same way
func TestUploadRefusesIDsOutsideFolder(t *testing.T) {
	for _, id := range hostileIDs() {
		for _, dry := range []bool{false, true} {
			root := t.TempDir()
			request := Request{Format: FormatTrace, ID: id, Upload: true, Token: "token", Client: &http.Client{Transport: offline{t}},
				Folder: filepath.Join(root, "exports"), DryRun: dry}
			err := Run(context.Background(), shelved(id), request, &heard{})
			want := "The session id " + id + " would put its file outside the sessions folder in the dataset, so nothing was uploaded."
			if err == nil || err.Error() != want {
				t.Errorf("uploading %q gives %v, want %q", id, err, want)
			}
			if got := under(t, root); len(got) != 0 {
				t.Errorf("uploading %q wrote %v", id, got)
			}
		}
	}
}
