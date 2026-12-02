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

// A write of a scheduled job, the agent's turn in a run nobody watches, to the skill: its whole text as the payload holds it
func job(target, content string) Record {
	return Record{Subsystem: Skills, Action: "edit", Summary: " rewrite skill '" + target + "' ", Origin: Foreground, Source: "cron",
		Session: "s1", Reason: "Nobody was there to approve it.", Target: target,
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

// A skill tree beside the queue, and the apply a skill write makes there: SKILL.md of the payload's name holding its content, refused
// when the payload says the skill must hold a text it does not
type tree struct{ dir string }

func (s tree) apply(r Record) error {
	var write struct{ Name, Content, Expect string }
	if err := json.Unmarshal(r.Payload, &write); err != nil {
		return err
	}
	file := filepath.Join(s.dir, write.Name, "SKILL.md")
	if write.Expect != "" {
		if now, _ := os.ReadFile(file); string(now) != write.Expect {
			return errors.New("the skill changed since.")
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
			t.Errorf("the record lacks alpha's %q: %s", key, data)
		}
	}
	if payload, _ := shape["payload"].(map[string]any); payload["content"] != "one" {
		t.Fatalf("the payload on disk is no object of the write: %s", data)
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
		t.Fatalf("a path that leaves the folder reads %v", err)
	}
	if _, err := q.Stage(context.Background(), Record{Payload: json.RawMessage("{not json")}); !errors.Is(err, ErrPayload) {
		t.Fatalf("a payload that is no JSON is held: %v", err)
	}
	if nobody := hold(t, q, Record{Subsystem: Memory, Action: "add"}); nobody.Origin != Foreground || string(nobody.Payload) != "{}" {
		t.Fatalf("a write naming nobody %+v", nobody)
	}
}

func TestAWriteApproved(t *testing.T) {
	q, skills := Of(t.TempDir(), Skills), tree{t.TempDir()}
	held := hold(t, q, job("alpha", "one"))
	failed := errors.New("The disk is full.")
	if err := q.Take(context.Background(), held.ID, func(Record) error { return failed }); !errors.Is(err, failed) {
		t.Fatalf("take %v", err)
	}
	if got, err := q.Get(held.ID); err != nil || !reflect.DeepEqual(got, held) {
		t.Fatalf("a write that could not be applied: %+v, %v", got, err)
	}
	if skills.read(t, "alpha") != "" {
		t.Fatal("a write that failed changed the skill")
	}
	if err := q.Take(context.Background(), held.ID, skills.apply); err != nil {
		t.Fatal(err)
	}
	if skills.read(t, "alpha") != "one" {
		t.Fatalf("the skill holds %q", skills.read(t, "alpha"))
	}
	if records, _, _ := q.List(); len(records) != 0 {
		t.Fatalf("an applied write waits: %v", ids(records))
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
		t.Fatalf("refused twice: %v", err)
	}
	if err := q.Take(context.Background(), held.ID, skills.apply); !errors.Is(err, ErrGone) || skills.read(t, "alpha") != "" {
		t.Fatalf("a refused write applied: %v", err)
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
		t.Fatalf("approving applied %q, %v: not what the person changed it to", skills.read(t, "alpha"), err)
	}
	if _, err := q.Revise(context.Background(), "abcdef12", change); !errors.Is(err, ErrGone) {
		t.Fatalf("changed one never held: %v", err)
	}
	other := hold(t, q, job("beta", "two"))
	if _, err := q.Revise(context.Background(), other.ID, Record{Payload: json.RawMessage("{")}); !errors.Is(err, ErrPayload) {
		t.Fatalf("a change that is no JSON: %v", err)
	}
	if got, _ := q.Get(other.ID); !reflect.DeepEqual(got, other) {
		t.Fatalf("a change refused altered the write: %+v", got)
	}
}

func TestWritesExpire(t *testing.T) {
	q, skills := Of(t.TempDir(), Skills), tree{t.TempDir()}
	held := hold(t, q, job("alpha", "one"))
	if gone, err := q.Expire(context.Background(), 0, time.Now().Add(24*time.Hour)); err != nil || len(gone) != 0 {
		t.Fatalf("no age expired %v, %v", ids(gone), err)
	}
	if gone, _ := q.Expire(context.Background(), 48*time.Hour, time.Now().Add(24*time.Hour)); len(gone) != 0 {
		t.Fatalf("a write younger than the age expired: %v", ids(gone))
	}
	gone, err := q.Expire(context.Background(), 48*time.Hour, time.Now().Add(72*time.Hour))
	if err != nil || !reflect.DeepEqual(gone, []Record{held}) {
		t.Fatalf("expired %v, %v", ids(gone), err)
	}
	if records, _, _ := q.List(); len(records) != 0 {
		t.Fatalf("an expired write waits: %v", ids(records))
	}
	if err := q.Take(context.Background(), held.ID, skills.apply); !errors.Is(err, ErrGone) || skills.read(t, "alpha") != "" {
		t.Fatalf("an expired write applied: %v", err)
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
	// Approving the second applies the first before it, in the order they were made
	for _, r := range upTo {
		if err := q.Take(context.Background(), r.ID, skills.apply); err != nil {
			t.Fatal(err)
		}
	}
	if skills.read(t, "alpha") != "two" {
		t.Fatalf("alpha holds %q", skills.read(t, "alpha"))
	}
	// The skill changes under the third, which then conflicts: it and the writes after it to the skill are refused together
	if err := os.WriteFile(filepath.Join(skills.dir, "alpha", "SKILL.md"), []byte("by hand"), 0o600); err != nil {
		t.Fatal(err)
	}
	records, _, _ = q.List()
	upTo, after = Chain(records, third.ID)
	if !reflect.DeepEqual(upTo, []Record{third}) || !reflect.DeepEqual(after, []Record{both}) {
		t.Fatalf("up to %v, after %v", ids(upTo), ids(after))
	}
	if err := q.Take(context.Background(), third.ID, skills.apply); err == nil || !strings.Contains(err.Error(), "changed since") {
		t.Fatalf("a conflicting write applied: %v", err)
	}
	for _, r := range append(upTo, after...) {
		if err := q.Discard(context.Background(), r.ID); err != nil {
			t.Fatal(err)
		}
	}
	if records, _, _ := q.List(); !reflect.DeepEqual(records, []Record{beta}) || skills.read(t, "alpha") != "by hand" {
		t.Fatalf("waiting %v, alpha holds %q", ids(records), skills.read(t, "alpha"))
	}
	lone := hold(t, q, Record{Subsystem: Skills, Action: "edit"})
	records, _, _ = q.List()
	if upTo, after := Chain(records, lone.ID); !reflect.DeepEqual(upTo, []Record{lone}) || len(after) != 0 {
		t.Fatalf("a write to nothing named chains %v and %v", ids(upTo), ids(after))
	}
	if upTo, after := Chain(records, "zz"); upTo != nil || after != nil {
		t.Fatal("a write not waiting chains")
	}
}

func TestWhenAPersonLastLooked(t *testing.T) {
	q := Of(t.TempDir(), Skills)
	if !q.Seen().IsZero() {
		t.Fatal("looked at before anyone did")
	}
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	if err := q.Look(now); err != nil {
		t.Fatal(err)
	}
	if !q.Seen().Equal(now) {
		t.Fatalf("seen %v", q.Seen())
	}
	if records, unreadable, _ := q.List(); len(records) != 0 || unreadable != 0 || !slices.Equal(ids(records), nil) {
		t.Fatal("the note of a look reads as a write")
	}
}
