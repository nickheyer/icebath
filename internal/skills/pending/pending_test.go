package pending

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// Scheduled-job write targeting skill with content in payload.
func job(target, content string) Record {
	return Record{Subsystem: Skills, Action: "edit", Summary: " rewrite skill '" + target + "' ", Origin: Foreground, Source: "cron",
		Session: "s1", Reason: "No user was available to approve it.", Target: target,
		Payload: json.RawMessage(`{"action": "edit", "name": "` + target + `", "content": "` + content + `"}`)}
}

func hold(t *testing.T, q Queue, r Record) Record {
	t.Helper()
	held, err := q.Stage(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	return held
}

func ids(records []Record) []string {
	var out []string
	for _, r := range records {
		out = append(out, r.ID)
	}
	return out
}

// Skill directory and apply helper that writes SKILL.md and enforces an expected prior value when set.
type tree struct{ dir string }

func (s tree) apply(r Record) error {
	var write struct{ Name, Content, Expect string }
	if err := json.Unmarshal(r.Payload, &write); err != nil {
		return err
	}
	file := filepath.Join(s.dir, write.Name, "SKILL.md")
	if write.Expect != "" {
		if now, _ := os.ReadFile(file); string(now) != write.Expect {
			return errors.New("skill changed since")
		}
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	return os.WriteFile(file, []byte(write.Content), 0o600)
}

func (s tree) read(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.dir, name, "SKILL.md"))
	if err != nil {
		return ""
	}
	return string(data)
}

func TestAWriteThatWaits(t *testing.T) {
	q := Of(t.TempDir(), Skills)
	before := time.Now()
	held := hold(t, q, job("alpha", "one"))
	want := job("alpha", "one")
	want.ID, want.CreatedAt, want.Summary = held.ID, held.CreatedAt, "rewrite skill 'alpha'"
	want.Payload = json.RawMessage(`{"action":"edit","name":"alpha","content":"one"}`)
	if !reflect.DeepEqual(held, want) || len(held.ID) != 8 || !valid(held.ID) || held.Created().Before(before.Add(-time.Second)) {
		t.Fatalf("held %+v\nwant %+v", held, want)
	}
	data, err := os.ReadFile(filepath.Join(q.Dir, held.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var shape map[string]any
	if err := json.Unmarshal(data, &shape); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"id", "subsystem", "action", "summary", "origin", "created_at", "payload"} {
		if _, ok := shape[key]; !ok {
			t.Errorf("record missing expected key %q: %s", key, data)
		}
	}
	if payload, _ := shape["payload"].(map[string]any); payload["content"] != "one" {
		t.Fatalf("unexpected payload on disk: %s", data)
	}
	if got, err := q.Get(held.ID); err != nil || !reflect.DeepEqual(got, held) {
		t.Fatalf("read back %+v, %v\nheld      %+v", got, err, held)
	}
	time.Sleep(2 * time.Millisecond)
	second := hold(t, q, job("beta", "two"))
	if err := os.WriteFile(filepath.Join(q.Dir, "broken.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	records, unreadable, err := q.List()
	if err != nil || unreadable != 1 || !reflect.DeepEqual(records, []Record{held, second}) {
		t.Fatalf("waiting %v, %d unreadable, %v", ids(records), unreadable, err)
	}
	if _, err := q.Get("../" + second.ID); !errors.Is(err, ErrGone) {
		t.Fatalf("traversal ID returned %v, want ErrGone", err)
	}
	if _, err := q.Stage(context.Background(), Record{Payload: json.RawMessage("{not json")}); !errors.Is(err, ErrPayload) {
		t.Fatalf("invalid JSON payload returned %v, want ErrPayload", err)
	}
	if nobody := hold(t, q, Record{Subsystem: Memory, Action: "add"}); nobody.Origin != Foreground || string(nobody.Payload) != "{}" {
		t.Fatalf("defaulted record = %+v", nobody)
	}
}

func TestAWriteApproved(t *testing.T) {
	q, skills := Of(t.TempDir(), Skills), tree{t.TempDir()}
	held := hold(t, q, job("alpha", "one"))
	failed := errors.New("disk full")
	if err := q.Take(context.Background(), held.ID, func(Record) error { return failed }); !errors.Is(err, failed) {
		t.Fatalf("take %v", err)
	}
	if got, err := q.Get(held.ID); err != nil || !reflect.DeepEqual(got, held) {
		t.Fatalf("failed apply mutated queue item: %+v, %v", got, err)
	}
	if skills.read(t, "alpha") != "" {
		t.Fatal("failed write modified skill")
	}
	if err := q.Take(context.Background(), held.ID, skills.apply); err != nil {
		t.Fatal(err)
	}
	if skills.read(t, "alpha") != "one" {
		t.Fatalf("skill content = %q, want %q", skills.read(t, "alpha"), "one")
	}
	if records, _, _ := q.List(); len(records) != 0 {
		t.Fatalf("applied write still pending: %v", ids(records))
	}
	if err := q.Take(context.Background(), held.ID, skills.apply); !errors.Is(err, ErrGone) {
		t.Fatalf("applied twice: %v", err)
	}
}

func TestAWriteRefused(t *testing.T) {
	q, skills := Of(t.TempDir(), Skills), tree{t.TempDir()}
	held := hold(t, q, job("alpha", "one"))
	kept := hold(t, q, job("beta", "two"))
	if err := q.Discard(context.Background(), held.ID); err != nil {
		t.Fatal(err)
	}
	if err := q.Discard(context.Background(), held.ID); !errors.Is(err, ErrGone) {
		t.Fatalf("discarded twice: %v", err)
	}
	if err := q.Take(context.Background(), held.ID, skills.apply); !errors.Is(err, ErrGone) || skills.read(t, "alpha") != "" {
		t.Fatalf("discarded write applied: %v", err)
	}
	if records, _, _ := q.List(); !reflect.DeepEqual(records, []Record{kept}) {
		t.Fatalf("waiting %v", ids(records))
	}
}

func TestAWriteChangedBeforeItIsApproved(t *testing.T) {
	q, skills := Of(t.TempDir(), Skills), tree{t.TempDir()}
	held := hold(t, q, job("alpha", "one"))
	change := Record{Action: "create", Target: "alpha", Summary: "create skill 'alpha'",
		Payload: json.RawMessage(`{"action": "create",` + "\n" + ` "name": "alpha", "content": "as you changed it"}`)}
	changed, err := q.Revise(context.Background(), held.ID, change)
	if err != nil {
		t.Fatal(err)
	}
	want := held
	want.Action, want.Summary, want.RevisedAt = "create", "create skill 'alpha'", changed.RevisedAt
	want.Payload = json.RawMessage(`{"action":"create","name":"alpha","content":"as you changed it"}`)
	if !reflect.DeepEqual(changed, want) || changed.RevisedAt < held.CreatedAt {
		t.Fatalf("changed %+v\nwant    %+v", changed, want)
	}
	if got, _ := q.Get(held.ID); !reflect.DeepEqual(got, want) {
		t.Fatalf("read back %+v\nwant      %+v", got, want)
	}
	if err := q.Take(context.Background(), held.ID, skills.apply); err != nil || skills.read(t, "alpha") != "as you changed it" {
		t.Fatalf("approved write applied %q (%v); expected revised content", skills.read(t, "alpha"), err)
	}
	if _, err := q.Revise(context.Background(), "abcdef12", change); !errors.Is(err, ErrGone) {
		t.Fatalf("revising missing record returned %v, want ErrGone", err)
	}
	other := hold(t, q, job("beta", "two"))
	if _, err := q.Revise(context.Background(), other.ID, Record{Payload: json.RawMessage("{")}); !errors.Is(err, ErrPayload) {
		t.Fatalf("invalid JSON revision returned %v, want ErrPayload", err)
	}
	if got, _ := q.Get(other.ID); !reflect.DeepEqual(got, other) {
		t.Fatalf("rejected revision altered record: %+v", got)
	}
}

func TestWritesExpire(t *testing.T) {
	q, skills := Of(t.TempDir(), Skills), tree{t.TempDir()}
	held := hold(t, q, job("alpha", "one"))
	if gone, err := q.Expire(context.Background(), 0, time.Now().Add(24*time.Hour)); err != nil || len(gone) != 0 {
		t.Fatalf("zero age expired %v, %v", ids(gone), err)
	}
	if gone, _ := q.Expire(context.Background(), 48*time.Hour, time.Now().Add(24*time.Hour)); len(gone) != 0 {
		t.Fatalf("non-expired write removed: %v", ids(gone))
	}
	gone, err := q.Expire(context.Background(), 48*time.Hour, time.Now().Add(72*time.Hour))
	if err != nil || !reflect.DeepEqual(gone, []Record{held}) {
		t.Fatalf("expired %v, %v", ids(gone), err)
	}
	if records, _, _ := q.List(); len(records) != 0 {
		t.Fatalf("expired write still pending: %v", ids(records))
	}
	if err := q.Take(context.Background(), held.ID, skills.apply); !errors.Is(err, ErrGone) || skills.read(t, "alpha") != "" {
		t.Fatalf("expired write applied: %v", err)
	}
}

func TestTwoWritesToOneSkill(t *testing.T) {
	q, skills := Of(t.TempDir(), Skills), tree{t.TempDir()}
	write := func(target, content, expect string) Record {
		r := job(target, content)
		r.Payload = json.RawMessage(`{"name": "` + target + `", "content": "` + content + `", "expect": "` + expect + `"}`)
		time.Sleep(2 * time.Millisecond)
		return hold(t, q, r)
	}
	first := write("alpha", "one", "")
	beta := write("beta", "b", "")
	second := write("alpha", "two", "one")
	third := write("alpha", "three", "two")
	both := write("alpha,gamma", "four", "three")
	records, _, _ := q.List()
	upTo, after := Chain(records, second.ID)
	if !reflect.DeepEqual(upTo, []Record{first, second}) || !reflect.DeepEqual(after, []Record{third, both}) {
		t.Fatalf("up to %v, after %v", ids(upTo), ids(after))
	}
	if upTo, after := Chain(records, beta.ID); !reflect.DeepEqual(upTo, []Record{beta}) || len(after) != 0 {
		t.Fatalf("up to %v, after %v", ids(upTo), ids(after))
	}
	// Approving the second write applies the first prerequisite before it in order.
	for _, r := range upTo {
		if err := q.Take(context.Background(), r.ID, skills.apply); err != nil {
			t.Fatal(err)
		}
	}
	if skills.read(t, "alpha") != "two" {
		t.Fatalf("alpha content = %q, want %q", skills.read(t, "alpha"), "two")
	}
	// Editing the skill externally causes the third write and dependent writes to conflict.
	if err := os.WriteFile(filepath.Join(skills.dir, "alpha", "SKILL.md"), []byte("by hand"), 0o600); err != nil {
		t.Fatal(err)
	}
	records, _, _ = q.List()
	upTo, after = Chain(records, third.ID)
	if !reflect.DeepEqual(upTo, []Record{third}) || !reflect.DeepEqual(after, []Record{both}) {
		t.Fatalf("up to %v, after %v", ids(upTo), ids(after))
	}
	if err := q.Take(context.Background(), third.ID, skills.apply); err == nil || !strings.Contains(err.Error(), "changed since") {
		t.Fatalf("conflicting write applied unexpectedly: %v", err)
	}
	for _, r := range append(upTo, after...) {
		if err := q.Discard(context.Background(), r.ID); err != nil {
			t.Fatal(err)
		}
	}
	if records, _, _ := q.List(); !reflect.DeepEqual(records, []Record{beta}) || skills.read(t, "alpha") != "by hand" {
		t.Fatalf("waiting %v, alpha content %q", ids(records), skills.read(t, "alpha"))
	}
	lone := hold(t, q, Record{Subsystem: Skills, Action: "edit"})
	records, _, _ = q.List()
	if upTo, after := Chain(records, lone.ID); !reflect.DeepEqual(upTo, []Record{lone}) || len(after) != 0 {
		t.Fatalf("untargeted write chained unexpectedly: %v / %v", ids(upTo), ids(after))
	}
	if upTo, after := Chain(records, "zz"); upTo != nil || after != nil {
		t.Fatal("missing ID produced non-nil chain")
	}
}

func TestWhenAPersonLastLooked(t *testing.T) {
	q := Of(t.TempDir(), Skills)
	if !q.Seen().IsZero() {
		t.Fatal("Seen returned non-zero before Look was called")
	}
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	if err := q.Look(now); err != nil {
		t.Fatal(err)
	}
	if !q.Seen().Equal(now) {
		t.Fatalf("seen %v", q.Seen())
	}
	if records, unreadable, _ := q.List(); len(records) != 0 || unreadable != 0 || !slices.Equal(ids(records), nil) {
		t.Fatal("seen timestamp file appeared in pending writes")
	}
}
