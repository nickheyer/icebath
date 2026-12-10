package authority

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// These helpers derive deterministic session and request IDs shared by the gateway, runtime generation chains, and export.

// LocalID returns the bound local session ID: "local-" followed by the lowercase hex SHA-256 digest of the compact JSON array
// [profile, principal, request] with non-ASCII characters \u-escaped (matching Python json.dumps).
func LocalID(profile string, principal Principal, request string) string {
	// Three strings always encode cleanly.
	identity, _ := jsonx.Dumps([]any{profile, string(principal), request}, jsonx.Style{Compact: true})
	return "local-" + idDigest(string(identity))
}

// CronRequest returns the admission request ID for a scheduled run: CronRequestPrefix + job + ":" + execution.
func CronRequest(job, execution string) string {
	return CronRequestPrefix + job + ":" + execution
}

// CronRun parses a scheduled-run request ID into its job ID and execution ID. It returns false if the suffix after CronRequestPrefix
// does not contain exactly one colon with non-empty parts; IDs containing colons in the execution part must use CronRunOf.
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

// CronRunOf extracts the execution ID from a scheduled-run request ID for job, allowing colons inside the execution ID.
func CronRunOf(request, job string) (string, bool) {
	execution, found := strings.CutPrefix(request, CronRequest(job, ""))
	if !found || job == "" || execution == "" {
		return "", false
	}
	return execution, true
}

// cronSession matches legacy scheduled-run session IDs: cron_<job>_<YYYYMMDD>_<HHMMSS>, optionally ending in one newline (Python $).
var cronSession = regexp.MustCompile(`^cron_(.+)_\p{Nd}{8}_\p{Nd}{6}\n?\z`)

// CronSessionJob extracts the job ID from a legacy scheduled-run session ID formatted as cron_<job>_<date>_<time>.
func CronSessionJob(session string) (string, bool) {
	match := cronSession.FindStringSubmatch(session)
	if match == nil {
		return "", false
	}
	return match[1], true
}

// APIGeneration returns the session ID for generation n in an API session chain: session itself for n == 0, or "api-" followed by the
// first 16 lowercase hex digits of SHA-256(session + "\x00" + n).
func APIGeneration(session string, n int) string {
	if n == 0 {
		return session
	}
	return "api-" + idDigest(session + "\x00" + strconv.Itoa(n))[:16]
}

// RoomID returns the session ID for a hosted room member: "room_" followed by the first 32 lowercase hex digits of SHA-256 over the
// NUL-joined identity tuple [homeInstall, room, member, targetProfile], appending "\x00" + n when n != 0.
func RoomID(identity [4]string, n int) string {
	seed := strings.Join(identity[:], "\x00")
	if n != 0 {
		seed += "\x00" + strconv.Itoa(n)
	}
	return "room_" + idDigest(seed)[:32]
}

// GenerationRequest returns the create request ID for generation n of a derived local session: base for n == 0, or base + ":" + n.
func GenerationRequest(base string, n int) string {
	if n == 0 {
		return base
	}
	return base + ":" + strconv.Itoa(n)
}

// idDigest returns the lowercase hex SHA-256 digest of text.
func idDigest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}
