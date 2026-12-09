package authority

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// The functions below derive the session ids and request ids that the gateway, the generation walks of the runtime and the export
// share. Each one is pure, so every process derives the same id from the same inputs.

// LocalID returns the session id that a bound local session carries: local- and the SHA-256 digest in lowercase hex over the compact
// JSON array [profile, principal, request], with every character past ASCII written as a \u escape the way Python's json.dumps writes
// it by default. The lineage check refuses a receipt whose session id is not this id for the profile, principal and request id it
// stores, so one sender's create with one request id always names the same session.
func LocalID(profile string, principal Principal, request string) string {
	// Three strings always encode, so Dumps has no error to return here
	identity, _ := jsonx.Dumps([]any{profile, string(principal), request}, jsonx.Style{Compact: true})
	return "local-" + idDigest(string(identity))
}

// CronRequest returns the admission request id for one scheduled run: CronRequestPrefix, the job id, a colon and the execution id.
func CronRequest(job, execution string) string {
	return CronRequestPrefix + job + ":" + execution
}

// CronRun returns the job id and the execution id that the request id of a scheduled run names. The text after CronRequestPrefix must
// hold exactly one colon, with a job id before it and an execution id after it, because a fresh run's execution id never holds a
// colon. Any other request id returns false, and one with more colons needs the job id its stored policy names, through CronRunOf.
func CronRun(request string) (job, execution string, ok bool) {
	rest, found := strings.CutPrefix(request, CronRequestPrefix)
	if !found || strings.Count(rest, ":") != 1 {
		return "", "", false
	}
	job, execution, _ = strings.Cut(rest, ":")
	if job == "" || execution == "" {
		return "", "", false
	}
	return job, execution, true
}

// CronRunOf returns the execution id that the request id of one scheduled run of job names: the text after CronRequest(job, ""), which
// may hold colons. A request id of another job, an empty execution id and an empty job id return false.
func CronRunOf(request, job string) (string, bool) {
	execution, found := strings.CutPrefix(request, CronRequest(job, ""))
	if !found || job == "" || execution == "" {
		return "", false
	}
	return execution, true
}

// cronSession matches the id of a scheduled run session that a scheduler named before request ids named runs: cron_, the job id, an
// underscore, eight digits for the date, an underscore and six digits for the time. A digit is any Unicode decimal digit, and the id
// may end with one line feed, the way Python's re module reads $
var cronSession = regexp.MustCompile(`^cron_(.+)_\p{Nd}{8}_\p{Nd}{6}\n?\z`)

// CronSessionJob returns the job id that the session id of a scheduled run names when the id has the form cron_<job>_<date>_<time>,
// which an import keeps from the store that made the run. The job id is everything between cron_ and the last date and time that end
// the id. Any other session id returns false.
func CronSessionJob(session string) (string, bool) {
	match := cronSession.FindStringSubmatch(session)
	if match == nil {
		return "", false
	}
	return match[1], true
}

// APIGeneration returns the session id of generation n in the chain of an API session: the id itself for generation 0, and otherwise
// api- and the first 16 lowercase hex digits of the SHA-256 digest over the id, a NUL byte and n in decimal.
func APIGeneration(session string, n int) string {
	if n == 0 {
		return session
	}
	return "api-" + idDigest(session + "\x00" + strconv.Itoa(n))[:16]
}

// RoomID returns the session id of a hosted room member: room_ and the first 32 lowercase hex digits of the SHA-256 digest over the
// four parts of identity joined by NUL bytes. The parts are the home install, the room, the member and the target profile, in that
// order. A generation other than 0 adds a NUL byte and the generation in decimal to the digested text.
func RoomID(identity [4]string, n int) string {
	seed := strings.Join(identity[:], "\x00")
	if n != 0 {
		seed += "\x00" + strconv.Itoa(n)
	}
	return "room_" + idDigest(seed)[:32]
}

// GenerationRequest returns the create request id of generation n of a derived local session: base for generation 0, and otherwise
// base, a colon and n in decimal.
func GenerationRequest(base string, n int) string {
	if n == 0 {
		return base
	}
	return base + ":" + strconv.Itoa(n)
}

// idDigest returns the SHA-256 digest over the bytes of text in lowercase hex
func idDigest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}
