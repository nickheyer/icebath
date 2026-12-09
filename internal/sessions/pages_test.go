package sessions

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// invalidParams fails the test unless err is an invalid_params refusal for the field
func invalidParams(t *testing.T, err error, field, label string) {
	t.Helper()
	refusal, ok := fault.Refused(err)
	if !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != field {
		t.Errorf("%s: got %v, want an invalid_params refusal for %s", label, err, field)
	}
}

// A cursor token is the base64url text without padding of ["m1",position,durable,view,tag], and its tag is the first 32 hex characters
// of the SHA-256 hash of the lineage root
func TestCursorToken(t *testing.T) {
	root := "session-root"
	sum := sha256.Sum256([]byte(root))
	tag := hex.EncodeToString(sum[:])[:32]
	if got := LineageTag(root); got != tag {
		t.Fatalf("LineageTag(%q) = %q, want %q", root, got, tag)
	}
	cursor := CursorFor(7, 3, Display, root)
	want := base64.RawURLEncoding.EncodeToString([]byte(`["m1",7,3,"display","` + tag + `"]`))
	if got := cursor.Encode(); got != want {
		t.Fatalf("Encode() = %q, want %q", got, want)
	}
	decoded, err := DecodeCursor(want)
	if err != nil || decoded != cursor {
		t.Fatalf("DecodeCursor gave %+v, %v; want %+v", decoded, err, cursor)
	}
	padded := base64.URLEncoding.EncodeToString([]byte(`["m1",7,3,"display","` + tag + `"]`))
	if decoded, err := DecodeCursor(padded); err != nil || decoded != cursor {
		t.Errorf("a padded token gave %+v, %v; want %+v", decoded, err, cursor)
	}
}

// A cursor of a very long session id stays short and still names its lineage, and a cursor of another lineage does not
func TestCursorLineage(t *testing.T) {
	root := strings.Repeat("a-long-session-id-", 200)
	cursor := CursorFor(1<<62, 1<<62, All, root)
	token := cursor.Encode()
	if len(token) > 512 {
		t.Fatalf("the token has %d characters, more than the 512 a read accepts", len(token))
	}
	decoded, err := DecodeCursor(token)
	if err != nil || decoded != cursor {
		t.Fatalf("DecodeCursor gave %+v, %v; want %+v", decoded, err, cursor)
	}
	if !decoded.Of([]string{"other", root}) {
		t.Error("the cursor does not name the lineage of its root")
	}
	if decoded.Of([]string{"other", root + "x"}) || decoded.Of(nil) {
		t.Error("the cursor names a lineage it was not made for")
	}
}

// Every token the store did not give out fails with the same invalid_params refusal
func TestDecodeCursorRefuses(t *testing.T) {
	tag := LineageTag("s")
	encoded := func(json string) string { return base64.RawURLEncoding.EncodeToString([]byte(json)) }
	for label, token := range map[string]string{
		"empty":              "",
		"not base64":         "!!!",
		"an object":          "e30",
		"too long":           strings.Repeat("A", 600),
		"another version":    encoded(`["m2",1,1,"display","` + tag + `"]`),
		"a null tag":         encoded(`["m1",1,1,"display",null]`),
		"four values":        encoded(`["m1",1,1,"display"]`),
		"six values":         encoded(`["m1",1,1,"display","` + tag + `",1]`),
		"a zero position":    encoded(`["m1",0,1,"display","` + tag + `"]`),
		"a negative durable": encoded(`["m1",1,-1,"display","` + tag + `"]`),
		"a fraction":         encoded(`["m1",1.0,1,"display","` + tag + `"]`),
		"a quoted number":    encoded(`["m1","1",1,"display","` + tag + `"]`),
		"a true position":    encoded(`["m1",true,1,"display","` + tag + `"]`),
		"past int64":         encoded(`["m1",9223372036854775808,1,"display","` + tag + `"]`),
		"an unknown view":    encoded(`["m1",1,1,"shown","` + tag + `"]`),
		"a number view":      encoded(`["m1",1,1,2,"` + tag + `"]`),
		"an uppercase tag":   encoded(`["m1",1,1,"display","` + strings.ToUpper(tag) + `"]`),
		"a short tag":        encoded(`["m1",1,1,"display","` + tag[:31] + `"]`),
		"not utf-8":          base64.RawURLEncoding.EncodeToString([]byte("[\"m1\xff\",1,1,\"display\",\"" + tag + "\"]")),
	} {
		_, err := DecodeCursor(token)
		invalidParams(t, err, "cursor", label)
	}
	spaced := encoded(`[ "m1" , 1 , 2 , "active" , "` + tag + `" ]`)
	if cursor, err := DecodeCursor(spaced); err != nil || cursor != (Cursor{Position: 1, Durable: 2, View: Model, Tag: tag}) {
		t.Errorf("a token with JSON spaces gave %+v, %v", cursor, err)
	}
}

// The parts of a read that do not go together are refused with the part named, and the reads that do go together pass
func TestReadCheck(t *testing.T) {
	limit := 10
	cursor := CursorFor(5, 5, Display, "s")
	active := CursorFor(5, 5, Model, "s")
	bad := Cursor{Position: 5, Durable: 5, View: Display, Tag: "s"}
	for label, refused := range map[string]struct {
		read  Read
		field string
	}{
		"after with latest":         {Read{After: 3, Latest: true}, "after"},
		"after with offset":         {Read{After: 3, Offset: 2}, "after"},
		"after on the display view": {Read{After: 3, View: Display}, "after"},
		"after across the lineage":  {Read{After: 3, Lineage: true}, "after"},
		"a cursor with an offset":   {Read{View: Display, Latest: true, Before: &cursor, Offset: 1}, "before"},
		"a cursor without latest":   {Read{View: Display, Before: &cursor}, "before"},
		"a cursor of another view":  {Read{View: All, Latest: true, Before: &cursor}, "before"},
		"a cursor after a message":  {Read{After: 3, Before: &active}, "before"},
		"a cursor that is not one":  {Read{View: Display, Latest: true, Before: &bad}, "before"},
		"a zero preview length":     {Read{Previews: &Previews{}}, "tool_preview_chars"},
		"a negative preview length": {Read{Previews: &Previews{Chars: -1}}, "tool_preview_chars"},
	} {
		invalidParams(t, refused.read.Check(), refused.field, label)
	}
	for label, read := range map[string]Read{
		"the default read":       {},
		"a forward page":         {After: 3, Limit: &limit},
		"a page before a cursor": {View: Display, Latest: true, Limit: &limit, Before: &cursor, Lineage: true},
		"a page with previews":   {View: Display, Offset: 4, Previews: &Previews{Chars: 1}},
	} {
		if err := read.Check(); err != nil {
			t.Errorf("%s: %v", label, err)
		}
	}
}

// The view words are the ones clients send, and a word that names no view is not one
func TestViewWords(t *testing.T) {
	for view, word := range map[View]string{Model: "active", Display: "display", All: "all"} {
		if got := view.Word(); got != word {
			t.Errorf("View(%d).Word() = %q, want %q", view, got, word)
		}
		if got, ok := ViewOf(word); !ok || got != view {
			t.Errorf("ViewOf(%q) = %d, %v", word, got, ok)
		}
	}
	if _, ok := ViewOf("shown"); ok {
		t.Error("ViewOf found a view for a word that names none")
	}
	if word := View(9).Word(); word != "" {
		t.Errorf("a value that is not a view has the word %q", word)
	}
}
