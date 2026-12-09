package authority

import (
	"strings"
	"testing"
)

// TestLocalID checks the id that upstream pins for one identity, and that every id is local- and the digest over the compact JSON
// array of the three texts with every character past ASCII escaped, so separators inside a text never run two identities together.
func TestLocalID(t *testing.T) {
	pinned := "local-0dc04c9dd69cda75e7756e7308553dde80bdd7e25350d0cd1161fbddd03257d4"
	if got := LocalID("default", "user-1", "req-1"); got != pinned {
		t.Errorf("LocalID(default, user-1, req-1) = %s, want %s", got, pinned)
	}
	cases := []struct {
		profile   string
		principal Principal
		request   string
		array     string
	}{
		{"default", "user-1", "req-1", `["default","user-1","req-1"]`},
		{"work", "telegram:42", "launch:2026-10-29T15:00:00", `["work","telegram:42","launch:2026-10-29T15:00:00"]`},
		{"default", `usér "quoted"`, "req,with:separators", `["default","us` + escaped("00e9") + `r \"quoted\"","req,with:separators"]`},
		{"", "", "", `["","",""]`},
		{"p", "\U0001F600", "r\x7f", `["p","` + escaped("d83d") + escaped("de00") + `","r` + escaped("007f") + `"]`},
		{"p", "tab\tline\n", `back\slash`, `["p","tab\tline\n","back\\slash"]`},
	}
	for _, c := range cases {
		if got, want := LocalID(c.profile, c.principal, c.request), "local-"+sha256Hex(c.array); got != want {
			t.Errorf("LocalID(%q, %q, %q) = %s, want %s", c.profile, c.principal, c.request, got, want)
		}
	}
	if LocalID("a,b", "c", "d") == LocalID("a", "b,c", "d") {
		t.Error("two identities that differ only in where a comma falls give one id")
	}
}

// TestCronRequestIDs checks the request id of a scheduled run and both readers of it: without a job id the text after cron: must split
// at exactly one colon, and with a job id the execution id is the text after that job's prefix, colons included.
func TestCronRequestIDs(t *testing.T) {
	if got := CronRequest("job-1", "run-9"); got != "cron:job-1:run-9" {
		t.Errorf("CronRequest = %q, want cron:job-1:run-9", got)
	}
	runs := []struct {
		request, job, execution string
		ok                      bool
	}{
		{"cron:job-1:run-9", "job-1", "run-9", true},
		{"cron:job:with:colon", "", "", false},
		{"cron:job-1", "", "", false},
		{"cron::run", "", "", false},
		{"cron:job:", "", "", false},
		{"other:job:run", "", "", false},
		{"cron-owner:job:run", "", "", false},
		{"", "", "", false},
	}
	for _, c := range runs {
		job, execution, ok := CronRun(c.request)
		if job != c.job || execution != c.execution || ok != c.ok {
			t.Errorf("CronRun(%q) = %q, %q, %v, want %q, %q, %v", c.request, job, execution, ok, c.job, c.execution, c.ok)
		}
	}
	of := []struct {
		request, job, execution string
		ok                      bool
	}{
		{"cron:job:with:colon:run", "job:with:colon", "run", true},
		{"cron:job:with:colon:run", "job", "with:colon:run", true},
		{"cron:job-1:run:9", "job-1", "run:9", true},
		{"cron:job-1:", "job-1", "", false},
		{"cron:job-2:run", "job-1", "", false},
		{"cron::run", "", "", false},
		{"other:job-1:run", "job-1", "", false},
	}
	for _, c := range of {
		execution, ok := CronRunOf(c.request, c.job)
		if execution != c.execution || ok != c.ok {
			t.Errorf("CronRunOf(%q, %q) = %q, %v, want %q, %v", c.request, c.job, execution, ok, c.execution, c.ok)
		}
	}
	if execution, ok := CronRunOf(CronRequest("a:b", "c:d"), "a:b"); !ok || execution != "c:d" {
		t.Errorf("CronRunOf does not read back CronRequest(a:b, c:d): %q, %v", execution, ok)
	}
}

// TestCronSessionJob checks the job id read from the session id of a scheduled run: the job id runs to the last date and time, any
// Unicode decimal digit counts, one line feed may end the id, and a line feed inside the job id or a short stamp matches nothing.
func TestCronSessionJob(t *testing.T) {
	cases := []struct {
		session, job string
		ok           bool
	}{
		{"cron_job-1_20260101_120000", "job-1", true},
		{"cron_a_b_20260101_120000", "a_b", true},
		{"cron_job_20260101_120000_20260102_130000", "job_20260101_120000", true},
		{"cron_job_20260101_120000\n", "job", true},
		{"cron_job_２０２６０１０１_１２００００", "job", true},
		{"cron_job_20260101_120000\n\n", "", false},
		{"cron_job_20260101_12000", "", false},
		{"cron__20260101_120000", "", false},
		{"cron_jo\nb_20260101_120000", "", false},
		{"xcron_job_20260101_120000", "", false},
		{"20260101_120000_abcdef", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		job, ok := CronSessionJob(c.session)
		if job != c.job || ok != c.ok {
			t.Errorf("CronSessionJob(%q) = %q, %v, want %q, %v", c.session, job, ok, c.job, c.ok)
		}
	}
}

// TestGenerationIDs checks the derived ids of the API, room and local generation chains: generation 0 is the base itself, and every
// later generation folds its number into the digest or the request id.
func TestGenerationIDs(t *testing.T) {
	if got := APIGeneration("api-r", 0); got != "api-r" {
		t.Errorf("APIGeneration(api-r, 0) = %q, want the id itself", got)
	}
	first, twelfth := APIGeneration("api-r", 1), APIGeneration("api-r", 12)
	if want := "api-" + sha256Hex("api-r\x001")[:16]; first != want {
		t.Errorf("APIGeneration(api-r, 1) = %q, want %q", first, want)
	}
	if want := "api-" + sha256Hex("api-r\x0012")[:16]; twelfth != want || len(twelfth) != 20 {
		t.Errorf("APIGeneration(api-r, 12) = %q, want %q", twelfth, want)
	}
	if first == twelfth || APIGeneration("api-s", 1) == first {
		t.Error("two API generations share one id")
	}
	identity := [4]string{"home", "room", "member", "default"}
	base := RoomID(identity, 0)
	if want := "room_" + sha256Hex("home\x00room\x00member\x00default")[:32]; base != want || len(base) != 37 {
		t.Errorf("RoomID(identity, 0) = %q, want %q", base, want)
	}
	if got, want := RoomID(identity, 2), "room_"+sha256Hex("home\x00room\x00member\x00default\x002")[:32]; got != want {
		t.Errorf("RoomID(identity, 2) = %q, want %q", got, want)
	}
	if RoomID([4]string{"home", "room", "member", "other"}, 0) == base {
		t.Error("two room members share one id")
	}
	if !strings.HasPrefix(base, "room_") || strings.Trim(base[5:], "0123456789abcdef") != "" {
		t.Errorf("RoomID(identity, 0) = %q, want room_ and lowercase hex", base)
	}
	requests := []struct {
		base string
		n    int
		want string
	}{
		{"base", 0, "base"},
		{"base", 3, "base:3"},
		{"cron:job:run", 1, "cron:job:run:1"},
	}
	for _, c := range requests {
		if got := GenerationRequest(c.base, c.n); got != c.want {
			t.Errorf("GenerationRequest(%q, %d) = %q, want %q", c.base, c.n, got, c.want)
		}
	}
	base0, base1 := LocalID("p", "u", GenerationRequest("r", 0)), LocalID("p", "u", GenerationRequest("r", 1))
	if base0 != LocalID("p", "u", "r") || base1 == base0 {
		t.Error("the local chain does not start at the base request id or does not move with the generation")
	}
}
