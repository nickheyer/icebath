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

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// Version of the way two icebaths seat members in each other's rooms, which a grant, a catalog and a dispatch carry
const Version = 1

// How long a grant serves, and how long before its time the icebath that holds it has it renewed
const (
	// Starting replies, for at most a day
	DispatchTTL = 24 * time.Hour
	// Asking how a reply stands, stopping it, answering its approvals and pulling its files, for a month at most, so a reply started
	// late in the day of its grant can still be followed
	StatusTTL = 30 * 24 * time.Hour
	// A grant within this of its end is renewed before a reply is started with it
	RefreshLeeway = 5 * time.Minute
	// A grant issued this much after the clock of the icebath that checks it is still taken, as two clocks never agree
	clockSkew = 30 * time.Second
)

// Most bytes of a grant
const maxToken = 16 << 10

// What a grant allows: answering approvals, starting replies, reading how they stand and stopping them
const (
	MayApprove  = "approve"
	MayDispatch = "dispatch"
	MayStatus   = "status"
	MayStop     = "stop"
)

// Every permission, which a seat is granted
var permissions = []string{MayApprove, MayDispatch, MayStatus, MayStop}

// What a grant says: the seat of a member in a room of another icebath that a profile of this one holds, signed by this icebath
type Claims struct {
	Version int    `json:"version"`
	ID      string `json:"grant"`
	// The room, the icebath it was made on, and the one that hosts it at its epoch
	Room      string `json:"room"`
	Home      string `json:"home"`
	Authority string `json:"authority"`
	Epoch     int64  `json:"epoch"`
	// The member of the room, this icebath as a host of rooms, and the profile of it that answers
	Member       string `json:"member"`
	Installation string `json:"installation"`
	Profile      string `json:"profile"`
	// Digest of what the profile may do as it was seated: a reply is refused once it does something else
	Policy      string   `json:"policy"`
	Permissions []string `json:"permissions"`
	// When it was issued, when it stops starting replies, and when it stops serving at all, in milliseconds since 1970
	Issued  int64 `json:"issued"`
	Expires int64 `json:"expires"`
	Horizon int64 `json:"horizon"`
}

// The seat the grant is of, the same for every grant of it however often it is renewed: what the files and the runs of the seat are
// kept under, and what a revocation names
func (c Claims) Scope() string {
	encoded, _ := json.Marshal([]any{c.Room, c.Home, c.Authority, c.Epoch, c.Member, c.Installation, c.Profile})
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// The seat as the rooms keep the reservation of it
func (c Claims) Guest() room.Guest {
	return room.Guest{Room: c.Room, Member: c.Member, Profile: c.Profile, Home: c.Home, Authority: c.Authority, Epoch: c.Epoch,
		Expires: time.UnixMilli(c.Horizon)}
}

// Refusal of claims that are not well formed
func (c Claims) check() error {
	if c.Version != Version {
		return refused(room.ErrGrant, "The grant is of another version of the way icebaths seat members, so it is not taken.")
	}
	for _, field := range []string{c.ID, c.Room, c.Home, c.Authority, c.Member, c.Installation, c.Profile} {
		if !identifier(field) {
			return refused(room.ErrGrant, "The grant names its seat with something that is no id.")
		}
	}
	if c.Epoch < 1 || !digest(c.Policy) {
		return refused(room.ErrGrant, "The grant names no epoch of its room or no digest of what its profile may do.")
	}
	if !(c.Issued < c.Expires && c.Expires <= c.Horizon) || c.Expires-c.Issued > DispatchTTL.Milliseconds() ||
		c.Horizon-c.Issued > StatusTTL.Milliseconds()+DispatchTTL.Milliseconds() {
		return refused(room.ErrGrant, "The times of the grant do not follow one another.")
	}
	if len(c.Permissions) == 0 {
		return refused(room.ErrGrant, "The grant allows nothing.")
	}
	for _, permission := range c.Permissions {
		if !slices.Contains(permissions, permission) {
			return refused(room.ErrGrant, "The grant allows something no seat is granted.")
		}
	}
	return nil
}

// Signs the claims with the secret of this icebath: the grant the icebath that hosts the room carries to every request of the seat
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
		return "", refused(room.ErrGrant, "The grant would be longer than a grant may be.")
	}
	return token, nil
}

// The claims of a grant this icebath signed, once its signature checks out, it is in its time for what is asked, and it allows that;
// room.ErrGrant otherwise
func Verify(secret []byte, token, permission string, now time.Time) (Claims, error) {
	claims, err := read(token)
	if err != nil {
		return Claims{}, err
	}
	encoded, signature, _ := strings.Cut(token, ".")
	payload, _ := base64.RawURLEncoding.DecodeString(encoded)
	given, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil {
		return Claims{}, refused(room.ErrGrant, "The grant is not one this icebath signed.")
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(payload)
	if !hmac.Equal(mac.Sum(nil), given) {
		return Claims{}, refused(room.ErrGrant, "The grant is not one this icebath signed.")
	}
	if err := claims.check(); err != nil {
		return Claims{}, err
	}
	ends := claims.Horizon
	if permission == MayDispatch {
		ends = claims.Expires
	}
	if now.UnixMilli() < claims.Issued-clockSkew.Milliseconds() || now.UnixMilli() >= ends {
		return Claims{}, refused(room.ErrGrant, "The grant is past its time, or not in it yet.")
	}
	if !slices.Contains(claims.Permissions, permission) {
		return Claims{}, refused(room.ErrGrant, "The grant does not allow that.")
	}
	return claims, nil
}

// The claims a grant carries, its signature not looked at: what the icebath that holds a grant reads of it, as it does not have the key
// of the icebath that signed it
func read(token string) (Claims, error) {
	if len(token) > maxToken {
		return Claims{}, refused(room.ErrGrant, "The grant is longer than a grant may be.")
	}
	encoded, _, ok := strings.Cut(token, ".")
	if !ok {
		return Claims{}, refused(room.ErrGrant, "The grant is not one this icebath signed.")
	}
	payload, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return Claims{}, refused(room.ErrGrant, "The grant is not one this icebath signed.")
	}
	var claims Claims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return Claims{}, refused(room.ErrGrant, "The grant does not read as one.")
	}
	return claims, nil
}

// Whether the grant is to be renewed before it starts a reply: one that can't be read, or that stops starting replies within the leeway
func Due(token string, now time.Time) bool {
	claims, err := read(token)
	return err != nil || now.Add(RefreshLeeway).UnixMilli() >= claims.Expires
}

// Whether the grant stopped serving altogether, so nothing more of its seat is reached with it
func Spent(token string, now time.Time) bool {
	claims, err := read(token)
	return err != nil || now.UnixMilli() >= claims.Horizon
}
