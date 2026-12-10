package sessions

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// admMediaRef returns the media reference of the file with the name in the folder named by the digest under the root, with size 1
func admMediaRef(root, digest, name string) *jsonx.Object {
	return jsonx.NewObject("path", filepath.Join(root, digest, name), "sha256", digest, "size", int64(1))
}

// admMediaPath returns the path the media reference names
func admMediaPath(ref *jsonx.Object) string {
	path, _ := ref.Value("path").(string)
	return path
}

// admMediaPaths returns the paths of the references, sorted and joined by commas
func admMediaPaths(refs ...*jsonx.Object) string {
	var paths []string
	for _, ref := range refs {
		paths = append(paths, admMediaPath(ref))
	}
	slices.Sort(paths)
	return strings.Join(paths, ",")
}

// admMediaHeld returns the paths of the set, sorted and joined by commas
func admMediaHeld(held map[string]bool) string {
	return strings.Join(slices.Sorted(maps.Keys(held)), ",")
}

// admMediaPayload returns a payload in which each holder carries the value under media, as {"<holder>": {"media": <value>}}
func admMediaPayload(media map[string]any) map[string]any {
	payload := map[string]any{}
	for holder, value := range media {
		payload[holder] = map[string]any{"media": value}
	}
	return payload
}

// admMediaUnheld asks the ledger which of the references nothing holds and fails the test when the read fails. It returns the paths of
// the candidates in their order and the held paths sorted, each joined by commas
func admMediaUnheld(t *testing.T, l authority.Admissions, refs []*jsonx.Object, after int64, retain bool, root string) (string, string) {
	t.Helper()
	answer, err := l.UnheldMedia(t.Context(), refs, after, retain, root)
	if err != nil {
		t.Fatalf("UnheldMedia: %v", err)
	}
	var candidates []string
	for _, ref := range answer.Candidates {
		candidates = append(candidates, admMediaPath(ref))
	}
	return strings.Join(candidates, ","), admMediaHeld(answer.Held)
}

// An input holds its attachment and native media while it is not terminal and its API media in every status, and the answer names every
// held path beside the references nothing holds (upstream test_admission_media_contract.py test_held_paths_follow_status)
func TestLedgerMediaHeldFollowsTheStatusOfTheInput(t *testing.T) {
	t.Parallel()
	_, l, epoch, session := admOpen(t)
	root := t.TempDir()
	digest := strings.Repeat("a", 64)
	attachment, native := admMediaRef(root, digest, "a.png"), admMediaRef(root, digest, "n.png")
	api, free := admMediaRef(root, digest, "api.png"), admMediaRef(root, digest, "free.png")
	first := admInput(epoch, session, "r1", "")
	first.Payload = admMediaPayload(map[string]any{"attachments_v1": []any{attachment}, "api_turn_v1": []any{api}})
	second := admInput(epoch, session, "r2", "")
	second.Payload = admMediaPayload(map[string]any{"native_text_v1": []any{native}})
	row := admAdmit(t, l, first, true)
	admAdmit(t, l, second, true)
	candidates, held := admMediaUnheld(t, l, []*jsonx.Object{attachment, native, api, free}, 0, false, root)
	if candidates != admMediaPath(free) || held != admMediaPaths(attachment, native, api) {
		t.Fatalf("with both inputs queued the candidates are %q and the held paths %q", candidates, held)
	}
	admSettle(t, l, admClaim(t, l, epoch, session, row.ID))
	candidates, held = admMediaUnheld(t, l, []*jsonx.Object{attachment, native, api}, 0, false, root)
	if candidates != admMediaPath(attachment) || held != admMediaPaths(native, api) {
		t.Fatalf("after the first input settled the candidates are %q and the held paths %q", candidates, held)
	}
}

// A live hosted prompt holds the documents it names under the media root the caller passes and nothing outside it, the same text under
// another request id holds nothing, and a settled hosted prompt holds nothing (upstream test_admission_media_contract.py
// test_live_hosted_prompts_hold_their_documents_under_the_media_root)
func TestLedgerMediaHostedPromptsHoldTheirDocumentsUnderTheRoot(t *testing.T) {
	t.Parallel()
	_, l, epoch, session := admOpen(t)
	root, elsewhere := t.TempDir(), t.TempDir()
	document := admMediaRef(root, strings.Repeat("b", 64), "report.pdf")
	outside := admMediaRef(elsewhere, strings.Repeat("c", 64), "x.pdf")
	text := "see" + ledgerHostedLine + admMediaPath(document) + "\n" + ledgerHostedLine + admMediaPath(outside) + "\n"
	hosted := admAdmit(t, l, admInput(epoch, session, "hosted:room:1", text), true)
	refs := []*jsonx.Object{document, outside}
	if _, held := admMediaUnheld(t, l, refs, 0, false, root); held != admMediaPath(document) {
		t.Fatalf("the live hosted prompt holds %q under its root", held)
	}
	if _, held := admMediaUnheld(t, l, refs, 0, false, elsewhere); held != admMediaPath(outside) {
		t.Fatalf("the live hosted prompt holds %q under the other root", held)
	}
	admAdmit(t, l, admInput(epoch, session, "plain", text), true)
	admSettle(t, l, admClaim(t, l, epoch, session, hosted.ID))
	if candidates, held := admMediaUnheld(t, l, refs, 0, false, root); held != "" || candidates != admMediaPath(document)+","+admMediaPath(outside) {
		t.Fatalf("after the hosted prompt settled the candidates are %q and the held paths %q", candidates, held)
	}
}

// A hosted prompt names a document only by an absolute path whose folder is named by a digest and sits in the root, as pathlib compares
// them: "." and doubled separators drop out, ".." stays a name in the path and in the root, and an API image name, a line without its
// end, another request id and an empty root name nothing
func TestLedgerMediaHostedDocumentsStayInTheRoot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sep := string(filepath.Separator)
	digest := strings.Repeat("b", 64)
	inside := filepath.Join(root, digest, "report.pdf")
	dotted := root + sep + "." + sep + digest + sep + sep + "report.pdf"
	climbing := root + sep + "x" + sep + ".." + sep + digest + sep + "report.pdf"
	line := func(path string) string { return "see" + ledgerHostedLine + path + "\n" }
	for _, c := range []struct {
		request, text, root, want string
	}{
		{"hosted:room:1", line(inside), root, inside},
		{"hosted:room:1", line(dotted), root, dotted},
		{"hosted:room:1", line(climbing), root, ""},
		{"hosted:room:1", line(inside), root + sep + "x" + sep + "..", ""},
		{"hosted:room:1", line(filepath.Join(digest, "report.pdf")), root, ""},
		{"hosted:room:1", line(filepath.Join(root, "notes", "report.pdf")), root, ""},
		{"hosted:room:1", line(filepath.Join(root, digest, "api_"+strings.Repeat("0", 32)+".png")), root, ""},
		{"hosted:room:1", "see" + ledgerHostedLine + inside, root, ""},
		{"plain", line(inside), root, ""},
		{"hosted:room:1", line(inside), "", ""},
	} {
		var got []string
		for _, ref := range hostedDocuments(c.request, c.text, c.root) {
			if ref.Value("sha256") != digest {
				t.Fatalf("hostedDocuments(%q, %q, %q) gives the digest %v", c.request, c.text, c.root, ref.Value("sha256"))
			}
			got = append(got, admMediaPath(ref))
		}
		if strings.Join(got, ",") != c.want {
			t.Fatalf("hostedDocuments(%q, %q, %q) = %v, want %q", c.request, c.text, c.root, got, c.want)
		}
	}
}

// A hosted prompt whose stored text keeps a lone surrogate as an escape still holds the document it names: the prompt is read as bytes
// (upstream test_runtime_admission.py test_a_stored_surrogate_payload_is_read_and_rewritten_by_every_later_step, the media half)
func TestLedgerMediaStoredSurrogatePromptHoldsItsDocument(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	root := t.TempDir()
	document := admMediaRef(root, strings.Repeat("b", 64), "report.pdf")
	text := "truncated byte \xed\xb3\x83; explicit pair \xed\xa0\xbc\xed\xbe\xae" + ledgerHostedLine + admMediaPath(document) + "\n"
	row := admAdmit(t, l, admInput(epoch, session, "hosted:room:1", text), true)
	raw := fencedText(t, st, `SELECT payload_json FROM admissions WHERE admission_id = ?`, row.ID)
	if !utf8.ValidString(raw) || !strings.Contains(raw, "\\"+"udcc3") {
		t.Fatalf("the stored payload is %q, want valid UTF-8 with the surrogate escaped", raw)
	}
	if candidates, held := admMediaUnheld(t, l, []*jsonx.Object{document}, 0, false, root); candidates != "" || held != admMediaPath(document) {
		t.Fatalf("the surrogate prompt leaves the candidates %q and holds %q", candidates, held)
	}
}

// HistoryMentions answers the highest message id with the paths a message mentions by the tail under their digest folder, and the
// unheld check with retain reads only the messages above the mark it is given (upstream test_admission_media_contract.py
// test_history_mentions_and_the_watermark)
func TestLedgerMediaHistoryMentionsAndTheWatermark(t *testing.T) {
	t.Parallel()
	st, l, _, session := admOpen(t)
	ctx := t.Context()
	root := t.TempDir()
	digest := strings.Repeat("a", 64)
	image, other := admMediaRef(root, digest, "pic.png"), admMediaRef(root, digest, "other.png")
	before := admNumber(t, st, `SELECT COALESCE(MAX(id), 0) FROM messages`)
	if mark, mentioned, err := l.HistoryMentions(ctx, []*jsonx.Object{image}); err != nil || mark != before || len(mentioned) != 0 {
		t.Fatalf("HistoryMentions() before any mention = %d, %v, %v, want %d and nothing", mark, mentioned, err, before)
	}
	admWritten(t, st, session, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "look at " + digest + "/pic.png"})
	first := admNumber(t, st, `SELECT MAX(id) FROM messages`)
	admWritten(t, st, session, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: `[{"type": "text", "text": "x"}]`})
	second := admNumber(t, st, `SELECT MAX(id) FROM messages`)
	mark, mentioned, err := l.HistoryMentions(ctx, []*jsonx.Object{image, other})
	if err != nil || mark != second || admMediaHeld(mentioned) != admMediaPath(image) {
		t.Fatalf("HistoryMentions() = %d, %v, %v, want %d and %s", mark, mentioned, err, second, admMediaPath(image))
	}
	if _, held := admMediaUnheld(t, l, []*jsonx.Object{image}, first, true, root); held != "" {
		t.Fatalf("past the mark of the mention the held paths are %q", held)
	}
	if _, held := admMediaUnheld(t, l, []*jsonx.Object{image}, 0, true, root); held != admMediaPath(image) {
		t.Fatalf("from the start the held paths are %q", held)
	}
}

// The scan of the transcript binds every digest as one JSON list, so a thousand and ten references read in one statement of the same size
// and only the reference a message mentions is held (upstream test_api_image_delete_scale.py
// test_delete_session_with_many_api_images_succeeds, the store half)
func TestLedgerMediaScanKeepsOneStatementForAThousandReferences(t *testing.T) {
	t.Parallel()
	st, l, _, session := admOpen(t)
	ctx := t.Context()
	root := t.TempDir()
	refs := make([]*jsonx.Object, 0, 1010)
	for i := range 1010 {
		digest := fmt.Sprintf("%064x", i)
		refs = append(refs, admMediaRef(root, digest, "api_"+digest[:32]+".png"))
	}
	kept := refs[len(refs)-1]
	digest, _ := kept.Value("sha256").(string)
	admWritten(t, st, session, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "notes " + digest + "/" + filepath.Base(admMediaPath(kept))})
	if _, mentioned, err := l.HistoryMentions(ctx, refs); err != nil || admMediaHeld(mentioned) != admMediaPath(kept) {
		t.Fatalf("HistoryMentions() of %d references = %v, %v", len(refs), mentioned, err)
	}
	answer, err := l.UnheldMedia(ctx, refs, 0, true, root)
	if err != nil || len(answer.Candidates) != len(refs)-1 || admMediaHeld(answer.Held) != admMediaPath(kept) ||
		slices.Contains(answer.Candidates, kept) {
		t.Fatalf("UnheldMedia() of %d references = %d candidates, held %v, %v", len(refs), len(answer.Candidates), answer.Held, err)
	}
}

// SettledMedia lists, in sequence order, the attachment and then the native media of each terminal input that has either, and leaves out
// inputs that are not terminal and inputs without media (upstream test_admission_media_contract.py
// test_settled_media_lists_terminal_rows_with_media)
func TestLedgerMediaSettledListsTerminalRowsWithMedia(t *testing.T) {
	t.Parallel()
	_, l, epoch, session := admOpen(t)
	ctx := t.Context()
	root := t.TempDir()
	digest := strings.Repeat("a", 64)
	attachment, native := admMediaRef(root, digest, "a.png"), admMediaRef(root, digest, "n.png")
	both := admInput(epoch, session, "r1", "")
	both.Payload = admMediaPayload(map[string]any{"attachments_v1": []any{attachment}, "native_text_v1": []any{native}})
	first := admAdmit(t, l, both, true)
	second := admAdmit(t, l, admInput(epoch, session, "r2", "no media"), true)
	if media, err := l.SettledMedia(ctx); err != nil || len(media) != 0 {
		t.Fatalf("SettledMedia() before a settlement = %v, %v", media, err)
	}
	admSettle(t, l, admClaim(t, l, epoch, session, first.ID))
	admSettle(t, l, admClaim(t, l, epoch, session, second.ID))
	media, err := l.SettledMedia(ctx)
	if err != nil || len(media) != 1 || len(media[0]) != 2 || !jsonx.Equal(media[0][0], attachment) || !jsonx.Equal(media[0][1], native) {
		t.Fatalf("SettledMedia() = %v, %v, want one list of the attachment and the native reference", media, err)
	}
}

// A media value Python reads as false (an empty object, empty text, false) holds nothing and lists nothing, as `value or ()` reads it. A
// stored reference without a path, or a media value that is neither a list nor false, is a permanent store error for the held check,
// and SettledMedia hands a reference without a path back as it is stored (upstream test_admission_media_contract.py
// test_corrupt_media_reference_is_a_permanent_store_error)
func TestLedgerMediaFalseListsHoldNothingAndDamageIsPermanent(t *testing.T) {
	t.Parallel()
	_, l, epoch, session := admOpen(t)
	ctx := t.Context()
	root := t.TempDir()
	digest := strings.Repeat("a", 64)
	ref := admMediaRef(root, digest, "x.png")
	empty := admInput(epoch, session, "empty", "")
	empty.Payload = admMediaPayload(map[string]any{"attachments_v1": map[string]any{}, "native_text_v1": "", "api_turn_v1": false})
	row := admAdmit(t, l, empty, true)
	if candidates, held := admMediaUnheld(t, l, []*jsonx.Object{ref}, 0, false, root); candidates != admMediaPath(ref) || held != "" {
		t.Fatalf("the empty media lists leave the candidates %q and hold %q", candidates, held)
	}
	admSettle(t, l, admClaim(t, l, epoch, session, row.ID))
	if media, err := l.SettledMedia(ctx); err != nil || len(media) != 1 || len(media[0]) != 0 {
		t.Fatalf("SettledMedia() of the empty media lists = %v, %v, want one empty list", media, err)
	}
	damaged := admInput(epoch, session, "damaged", "")
	damaged.Payload = admMediaPayload(map[string]any{"attachments_v1": []any{map[string]any{"sha256": digest}}})
	broken := admAdmit(t, l, damaged, true)
	if _, err := l.UnheldMedia(ctx, []*jsonx.Object{ref}, 0, false, root); !errors.Is(err, fault.ErrPermanent) {
		t.Fatalf("a stored reference without a path answered %v", err)
	}
	if _, err := l.Cancel(ctx, epoch, broken.ID); err != nil {
		t.Fatal(err)
	}
	media, err := l.SettledMedia(ctx)
	if err != nil || len(media) != 2 || len(media[1]) != 1 || !jsonx.Equal(media[1][0], jsonx.NewObject("sha256", digest)) {
		t.Fatalf("SettledMedia() with the cancelled damaged input = %v, %v", media, err)
	}
	listed := admInput(epoch, session, "listed", "")
	listed.Payload = admMediaPayload(map[string]any{"native_text_v1": map[string]any{"path": admMediaPath(ref)}})
	admAdmit(t, l, listed, true)
	if _, err := l.UnheldMedia(ctx, []*jsonx.Object{ref}, 0, false, root); !errors.Is(err, fault.ErrPermanent) {
		t.Fatalf("a stored media value that is an object answered %v", err)
	}
}

// The first record of a path wins and keeps the reference as json.dumps writes it; a drop takes the keys it names and ignores a key no
// candidate has. A lone surrogate in a path keys the candidate by its three-byte form and reads back as it was given, a number JSON has
// no form for is written as Python writes it, and every kind but media reads the spill candidates (upstream
// test_admission_media_contract.py test_retired_candidates_record_first_write_and_drop, test_runtime_admission.py
// test_a_stored_surrogate_document_path_does_not_abort_the_prune_sweep, the candidate half)
func TestLedgerMediaRetiredCandidatesKeepTheFirstRecord(t *testing.T) {
	t.Parallel()
	st, l, _, _ := admOpen(t)
	ctx := t.Context()
	digest := strings.Repeat("a", 64)
	path := "/media/native-inputs/" + digest + "/pic.png"
	image := jsonx.NewObject("path", path, "sha256", digest, "size", int64(1))
	bigger := image.Clone()
	bigger.Set("size", int64(2))
	if err := l.RecordRetiredMedia(ctx, []*jsonx.Object{image, bigger}); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(path))
	key := hex.EncodeToString(sum[:])
	candidates, err := l.RetiredCandidates(ctx, authority.CandidateMedia)
	if err != nil || len(candidates) != 1 || candidates[0].Key != key || !jsonx.Equal(candidates[0].Value, image) {
		t.Fatalf("RetiredCandidates() = %+v, %v, want the first record under %s", candidates, err, key)
	}
	if got, want := fencedText(t, st, `SELECT value_json FROM retired_media WHERE key = ?`, key),
		`{"path": "`+path+`", "sha256": "`+digest+`", "size": 1}`; got != want {
		t.Fatalf("the candidate is stored as %s, want %s", got, want)
	}
	if spill, err := l.RetiredCandidates(ctx, authority.CandidateSpillover); err != nil || len(spill) != 0 {
		t.Fatalf("RetiredCandidates() of spill files = %+v, %v", spill, err)
	}
	if err := l.DropRetiredCandidates(ctx, []string{key, "absent"}); err != nil {
		t.Fatal(err)
	}
	if left, err := l.RetiredCandidates(ctx, authority.CandidateMedia); err != nil || len(left) != 0 {
		t.Fatalf("RetiredCandidates() after the drop = %+v, %v", left, err)
	}

	lone := "/media/native-inputs/" + strings.Repeat("c", 64) + "/report \xed\xb3\x83.pdf"
	odd := jsonx.NewObject("path", lone, "sha256", strings.Repeat("c", 64), "size", math.NaN())
	if err := l.RecordRetiredMedia(ctx, []*jsonx.Object{odd}); err != nil {
		t.Fatal(err)
	}
	sum = sha256.Sum256([]byte(lone))
	key = hex.EncodeToString(sum[:])
	raw := fencedText(t, st, `SELECT value_json FROM retired_media WHERE key = ?`, key)
	if !utf8.ValidString(raw) || !strings.Contains(raw, "report \\"+"udcc3.pdf") || !strings.HasSuffix(raw, `"size": NaN}`) {
		t.Fatalf("the candidate with a lone surrogate is stored as %q", raw)
	}
	candidates, err = l.RetiredCandidates(ctx, authority.CandidateMedia)
	if err != nil || len(candidates) != 1 || candidates[0].Key != key {
		t.Fatalf("RetiredCandidates() with the lone surrogate = %+v, %v", candidates, err)
	}
	value, _ := candidates[0].Value.(*jsonx.Object)
	size, _ := value.Value("size").(float64)
	if value.Value("path") != lone || !math.IsNaN(size) {
		t.Fatalf("the candidate with a lone surrogate reads back as %v", candidates[0].Value)
	}
	fencedExec(t, st, `INSERT INTO retired_media (key, kind, value_json) VALUES ('spill-1.txt', 'spillover', '"spill-1.txt"')`)
	for _, kind := range []authority.CandidateKind{authority.CandidateSpillover, "", "other"} {
		spill, err := l.RetiredCandidates(ctx, kind)
		if err != nil || len(spill) != 1 || spill[0].Key != "spill-1.txt" || spill[0].Value != "spill-1.txt" {
			t.Fatalf("RetiredCandidates(%q) = %+v, %v, want the spill candidate", kind, spill, err)
		}
	}
	if media, err := l.RetiredCandidates(ctx, authority.CandidateMedia); err != nil || len(media) != 1 || media[0].Key != key {
		t.Fatalf("RetiredCandidates() of media beside a spill candidate = %+v, %v", media, err)
	}
}

// The transcript scan reads text that is not UTF-8 the way Python decodes it with errors="replace": one replacement character for each
// longest start of a character that no valid character continues
func TestLedgerMediaReadsBadBytesTheWayPythonDoes(t *testing.T) {
	t.Parallel()
	bad := string(utf8.RuneError)
	for _, c := range []struct{ in, want string }{
		{"plain", "plain"},
		{"a\xe2\x82b", "a" + bad + "b"},
		{"\xf0\x9f\x8e", bad},
		{"a\xed\xa0\x80b", "a" + bad + bad + bad + "b"},
		{"\xf4\x90\x80\x80", bad + bad + bad + bad},
		{"\xc0\x80", bad + bad},
		{"\xff\xfe", bad + bad},
		{"\xe0\x80\x80", bad + bad + bad},
		{"ok \xef\xbf\xbd\xe2\x82", "ok " + bad + bad},
	} {
		if got := ledgerLossy([]byte(c.in)); got != c.want {
			t.Fatalf("ledgerLossy(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
