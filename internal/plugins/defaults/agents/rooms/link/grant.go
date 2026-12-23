package link

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// Version is the protocol version for remote room member seating.
const Version = 1

// Grant lifetimes and renewal windows.
const (
	// DispatchTTL is the maximum lifetime for starting new dispatches.
	DispatchTTL = 24 * time.Hour
	// StatusTTL is the maximum lifetime for polling status, stopping runs, approving requests, and pulling files.
	StatusTTL = 30 * 24 * time.Hour
	// RefreshLeeway is the renewal threshold before a grant expires.
	RefreshLeeway = 5 * time.Minute
	// clockSkew is the clock skew tolerance for grant validation.
	clockSkew = 30 * time.Second
)

// Maximum serialized byte length of a grant token.
const maxToken = 16 << 10

// Permissions granted to a seat.
const (
	MayApprove  = "approve"
	MayDispatch = "dispatch"
	MayStatus   = "status"
	MayStop     = "stop"
)

// All permissions granted to a seat.
var permissions = []string{MayApprove, MayDispatch, MayStatus, MayStop}

// Claims represents the signed authorization for a local profile seated in a remote room.
type Claims struct {
	Version int    `json:"version"`
	ID      string `json:"grant"`
	// Room identity, origin installation, and current host authority at Epoch.
	Room      string `json:"room"`
	Home      string `json:"home"`
	Authority string `json:"authority"`
	Epoch     int64  `json:"epoch"`
	// Room member ID, hosting installation, and local profile name.
	Member       string `json:"member"`
	Installation string `json:"installation"`
	Profile      string `json:"profile"`
	// Policy digest recorded at seating. Replies are rejected if local policy changes.
	Policy      string   `json:"policy"`
	Permissions []string `json:"permissions"`
	// Timestamps in Unix milliseconds: issued, dispatch expiry, and status horizon.
	Issued  int64 `json:"issued"`
	Expires int64 `json:"expires"`
	Horizon int64 `json:"horizon"`
}

// Scope returns a stable identifier for the seat across grant renewals, used to key files, runs, and revocations.
func (c Claims) Scope() string {
	encoded, _ := json.Marshal([]any{c.Room, c.Home, c.Authority, c.Epoch, c.Member, c.Installation, c.Profile})
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// Guest converts the claims into a room.Guest record.
func (c Claims) Guest() room.Guest {
	return room.Guest{Room: c.Room, Member: c.Member, Profile: c.Profile, Home: c.Home, Authority: c.Authority, Epoch: c.Epoch,
		Expires: time.UnixMilli(c.Horizon)}
}

// check validates claim structure and invariants.
func (c Claims) check() error {
	if c.Version != Version {
		return refused(room.ErrGrant, "Grant uses an unsupported seating protocol version.")
	}
	for _, field := range []string{c.ID, c.Room, c.Home, c.Authority, c.Member, c.Installation, c.Profile} {
		if !identifier(field) {
			return refused(room.ErrGrant, "Grant contains an invalid seat identifier.")
		}
	}
	if c.Epoch < 1 || !digest(c.Policy) {
		return refused(room.ErrGrant, "Grant is missing a valid room epoch or policy digest.")
	}
	if !(c.Issued < c.Expires && c.Expires <= c.Horizon) || c.Expires-c.Issued > DispatchTTL.Milliseconds() ||
		c.Horizon-c.Issued > StatusTTL.Milliseconds()+DispatchTTL.Milliseconds() {
		return refused(room.ErrGrant, "Grant timestamps are invalid or out of range.")
	}
	if len(c.Permissions) == 0 {
		return refused(room.ErrGrant, "Grant does not allow any permissions.")
	}
	for _, permission := range c.Permissions {
		if !slices.Contains(permissions, permission) {
			return refused(room.ErrGrant, "Grant contains an unrecognized permission.")
		}
	}
	return nil
}

// Issue encodes and HMAC-signs claims into a grant token.
func Issue(secret []byte, claims Claims) (string, error) {
	claims.Version = Version
	if claims.Permissions == nil {
		claims.Permissions = slices.Clone(permissions)
	}
	slices.Sort(claims.Permissions)
	claims.Permissions = slices.Compact(claims.Permissions)
	if err := claims.check(); err != nil {
		return "", err
	}
	encoded, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(encoded)
	token := base64.RawURLEncoding.EncodeToString(encoded) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if len(token) > maxToken {
		return "", refused(room.ErrGrant, "Grant exceeds the maximum token size.")
	}
	return token, nil
}

// Verify checks token signature, timestamps, and required permission against secret and now, returning room.ErrGrant on failure.
func Verify(secret []byte, token, permission string, now time.Time) (Claims, error) {
	claims, err := read(token)
	if err != nil {
		return Claims{}, err
	}
	encoded, signature, _ := strings.Cut(token, ".")
	payload, _ := base64.RawURLEncoding.DecodeString(encoded)
	given, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil {
		return Claims{}, refused(room.ErrGrant, "Grant signature is invalid.")
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(payload)
	if !hmac.Equal(mac.Sum(nil), given) {
		return Claims{}, refused(room.ErrGrant, "Grant signature is invalid.")
	}
	if err := claims.check(); err != nil {
		return Claims{}, err
	}
	ends := claims.Horizon
	if permission == MayDispatch {
		ends = claims.Expires
	}
	if now.UnixMilli() < claims.Issued-clockSkew.Milliseconds() || now.UnixMilli() >= ends {
		return Claims{}, refused(room.ErrGrant, "Grant is expired or not yet valid.")
	}
	if !slices.Contains(claims.Permissions, permission) {
		return Claims{}, refused(room.ErrGrant, "Grant is missing the required permission.")
	}
	return claims, nil
}

// read decodes claims from token without verifying its signature.
func read(token string) (Claims, error) {
	if len(token) > maxToken {
		return Claims{}, refused(room.ErrGrant, "Grant exceeds the maximum token size.")
	}
	encoded, _, ok := strings.Cut(token, ".")
	if !ok {
		return Claims{}, refused(room.ErrGrant, "Grant token format is invalid.")
	}
	payload, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return Claims{}, refused(room.ErrGrant, "Grant token format is invalid.")
	}
	var claims Claims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return Claims{}, refused(room.ErrGrant, "Grant payload is invalid JSON.")
	}
	return claims, nil
}

// Due reports whether token should be renewed before dispatching a new reply.
func Due(token string, now time.Time) bool {
	claims, err := read(token)
	return err != nil || now.Add(RefreshLeeway).UnixMilli() >= claims.Expires
}

// Spent reports whether token has passed its status horizon and can no longer be used.
func Spent(token string, now time.Time) bool {
	claims, err := read(token)
	return err != nil || now.UnixMilli() >= claims.Horizon
}
