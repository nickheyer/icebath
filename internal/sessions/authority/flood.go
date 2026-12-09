package authority

import (
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// The delivery obligations below are the final replies owed to chats: the gateway records each one before it sends it, marks it while it
// sends, and a sweep sends again a reply that a crash, a reconnect or a refused send left owed. This file holds their vocabulary and the
// flood rules a sweep reads, and the host's Deliveries repository keeps the rows.

// The limits of the delivery obligations
const (
	// ObligationMaxAttempts is how many sends an obligation may spend before a sweep abandons it
	ObligationMaxAttempts = 3
	// ObligationStaleAfter is the age past which a sweep abandons an obligation that is still owed
	ObligationStaleAfter = 24 * time.Hour
	// ObligationRetention is how long a delivered or abandoned obligation stays after its last update before the prune deletes it
	ObligationRetention = 7 * 24 * time.Hour
	// ObligationMaxRows caps the obligations the prune keeps: past it, delivered ones go first, then abandoned ones, then the rest, the
	// oldest updated first in each
	ObligationMaxRows = 500
)

// ObligationState is the stored state of a delivery obligation.
type ObligationState string

const (
	// ObligationPending is a reply recorded before its first send
	ObligationPending ObligationState = "pending"
	// ObligationAttempting is a reply whose send runs, or whose sender stopped while it ran
	ObligationAttempting ObligationState = "attempting"
	// ObligationDelivered is a reply the chat app accepted
	ObligationDelivered ObligationState = "delivered"
	// ObligationFailed is a reply whose last send failed, with its error kept
	ObligationFailed ObligationState = "failed"
	// ObligationAbandoned is a reply that spent its attempts or grew too old, which no sweep sends again
	ObligationAbandoned ObligationState = "abandoned"
)

// ObligationStates returns every obligation state, in the order the schema lists them.
func ObligationStates() []ObligationState {
	return []ObligationState{ObligationPending, ObligationAttempting, ObligationDelivered, ObligationFailed, ObligationAbandoned}
}

// Valid reports whether s is one of ObligationStates.
func (s ObligationState) Valid() bool { return slices.Contains(ObligationStates(), s) }

// Owed reports whether an obligation in state s is still owed to its chat: pending, attempting or failed. The sweeps and the list of
// owners read only these.
func (s ObligationState) Owed() bool {
	return s == ObligationPending || s == ObligationAttempting || s == ObligationFailed
}

// ObligationErrorMax caps the characters that an obligation keeps from the error of its last send.
const ObligationErrorMax = 500

// ObligationError returns failure the way an obligation stores it: valid UTF-8, the way StoredText makes it, and at most
// ObligationErrorMax characters. An empty result stores no error.
func ObligationError(failure string) string {
	return coordChars(StoredText(failure), ObligationErrorMax)
}

// ObligationDefaultProfile is the profile of an obligation recorded without the profile of its app connection.
const ObligationDefaultProfile = "default"

// ObligationProfile returns profile the way an obligation stores it and the reads compare it: without the spaces at its ends, and
// ObligationDefaultProfile when nothing else is left.
func ObligationProfile(profile string) string {
	if profile = jsonx.PyStrip(profile); profile == "" {
		return ObligationDefaultProfile
	}
	return profile
}

// The markers that start a reply sent again, because the chat may have it already. A sweep that claims a row says which marker the send
// carries, and the restart marker is the one for a row that the boot sweep took up after a process stopped
const (
	// ObligationRestartMarker starts a reply that a process sends again after the process that sent it first stopped during the send
	ObligationRestartMarker = "Recovered reply: icebath restarted while it sent this reply, so it may arrive twice.\n\n"
	// ObligationReconnectedMarker starts a reply sent again after the chat app reconnected, because its first send failed
	ObligationReconnectedMarker = "Recovered reply: the chat app reconnected after this reply failed to send, so it may arrive twice.\n\n"
	// ObligationFloodMarker starts a reply sent again after the rate limit of the chat app refused it. A long reply goes out in parts,
	// and the app may have taken the first parts before it refused the rest
	ObligationFloodMarker = "Recovered reply: the rate limit of the chat app refused this reply, so part of it may already be above.\n\n"
)

// Obligation is a final reply owed to a chat, as the gateway records it before the send: its id, the chat key of the session, the chat
// app, the chat and the thread in it, the reply text, and the profile of the app connection. Thread is empty for a chat without
// threads, and Profile is stored the way ObligationProfile returns it.
type Obligation struct {
	ID         string
	SessionKey string
	Platform   string
	Chat       string
	Thread     string
	Content    string
	Profile    string
}

// ClaimedObligation is an obligation that a sweep claimed for another send, or adopted while the flood wait of the chat app runs.
type ClaimedObligation struct {
	Obligation
	// Attempts counts the sends after the claim, one more than before it, and stays as it was on an adoption
	Attempts int
	// NeedsMarker reports whether the send starts with a marker, because the chat may have the reply already: the row was not pending or
	// had spent an attempt. An adopted row needs none until its claim
	NeedsMarker bool
	// Marker is the marker for the cause, ObligationFloodMarker or the ObligationReconnectedMarker of a claim after a reconnect, when the
	// send needs a marker. It is empty when the send needs none, and when ObligationRestartMarker applies
	Marker string
	// Runtime reports a claim of a failed row of this process after its chat app reconnected, and not a claim of the boot sweep
	Runtime bool
	// LastError is the error the row had before the claim
	LastError string
	// Adopted reports a flood row taken over by this process without a claim, which waits until NotBefore
	Adopted   bool
	NotBefore time.Time
}

// FailedObligation is a failed obligation of this process, as the retry timers read it.
type FailedObligation struct {
	Platform  string
	Profile   string
	Updated   time.Time
	LastError string
	Attempts  int
	Created   time.Time
}

// RetryCandidate is a failed obligation of this process on one chat app and profile, as the runtime sweep reads it before it decides
// when each may be sent again.
type RetryCandidate struct {
	ID        string
	Updated   time.Time
	LastError string
	Attempts  int
}

// RetryDue is a retry candidate with the earliest time it may be sent again. The runtime sweep claims it only while the row still has
// the updated time, error and attempts of the candidate.
type RetryDue struct {
	RetryCandidate
	NotBefore time.Time
}

// FloodWaitDefault is the flood wait for a refusal that names no usable wait.
const FloodWaitDefault = time.Minute

// floodPrefix starts the failure a chat app send returns when the rate limit of the app refused it: flood_control: and the seconds to
// wait
const floodPrefix = "flood_control:"

// floodRaw finds the flood wording of a chat app, which names its wait in seconds. The class of spaces and digits is the one Python's
// str patterns use, so a wait written with other digits reads the same
var floodRaw = regexp.MustCompile(`(?i)flood control exceeded.*?retry in[\t\n\v\f\r\x1c-\x1f\x85\p{Z}]+(\p{Nd}+(?:\.\p{Nd}+)?)`)

// FloodFailure returns the failure a send returns when the rate limit of the chat app refused it and asked to wait: flood_control: and
// the wait in seconds.
func FloodFailure(wait time.Duration) string {
	return floodPrefix + strconv.FormatFloat(wait.Seconds(), 'f', -1, 64)
}

// IsFlood reports whether failure is a refusal by the rate limit of a chat app: the failure FloodFailure makes, or the own flood wording
// of the app with its wait, in any letter case and with spaces at its ends.
func IsFlood(failure string) bool {
	text := strings.ToLower(jsonx.PyStrip(failure))
	if strings.HasPrefix(text, floodPrefix) {
		return true
	}
	_, found := floodSeconds(text)
	return found
}

// FloodWait returns how long the chat app asked to wait in a flood refusal: the seconds after flood_control:, or the seconds the own
// flood wording of the app names. It returns FloodWaitDefault when failure names no wait, names one that is not a number, or names
// zero or less, and the longest duration for a wait past that.
func FloodWait(failure string) time.Duration {
	text := strings.ToLower(jsonx.PyStrip(failure))
	wait := FloodWaitDefault.Seconds()
	if rest, ok := strings.CutPrefix(text, floodPrefix); ok {
		if seconds, err := jsonx.PyFloat(jsonx.PyStrip(rest)); err == nil {
			wait = seconds
		}
	} else if seconds, found := floodSeconds(text); found {
		wait = seconds
	}
	switch {
	case !(wait > 0):
		return FloodWaitDefault
	case wait >= float64(math.MaxInt64/int64(time.Second)):
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(wait * float64(time.Second))
}

// FloodNotBefore returns the earliest time a reply that a flood refused may be sent again: the time of the refusal, which is the updated
// time of its row, plus the wait the chat app asked for. A zero updated time counts from the Unix epoch, so such a row is due already.
func FloodNotBefore(updated time.Time, failure string) time.Time {
	if updated.IsZero() {
		updated = time.Unix(0, 0)
	}
	return updated.Add(FloodWait(failure))
}

// floodSeconds returns the wait that the own flood wording of a chat app names in text, and false when text has no such wording or its
// number does not read
func floodSeconds(text string) (float64, bool) {
	match := floodRaw.FindStringSubmatch(text)
	if match == nil {
		return 0, false
	}
	seconds, err := jsonx.PyFloat(match[1])
	if err != nil {
		return 0, false
	}
	return seconds, true
}
