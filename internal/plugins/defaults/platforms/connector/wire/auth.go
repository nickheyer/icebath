package wire

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"time"
)

// upgradeLife is how long an upgrade token stays valid, matching the connector's own default.
const upgradeLife = 5 * time.Minute

// Sign returns the hex HMAC-SHA256 of payload under secret, the signature the connector verifies.
func Sign(payload, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil))
}

// Token returns base64url("payload:exp:sig"), unpadded, where exp is the Unix second the token expires (0 when life is not positive)
// and sig signs "payload:exp". The bytes match the connector's token maker exactly.
func Token(payload, secret string, life time.Duration, now time.Time) string {
	expires := int64(0)
	if life > 0 {
		expires = now.Add(life).Unix()
	}
	signed := payload + ":" + strconv.FormatInt(expires, 10)
	return base64.RawURLEncoding.EncodeToString([]byte(signed + ":" + Sign(signed, secret)))
}

// UpgradeToken returns the bearer token that authenticates the link's WebSocket upgrade and its HTTP calls to the connector. The
// payload is the gateway ID, which the connector reads to pick the secrets it verifies against.
func UpgradeToken(gatewayID, secret string) string {
	return Token(gatewayID, secret, upgradeLife, time.Now())
}

// Credentials are the per-gateway identity and secret the connector issued to this link.
type Credentials struct {
	ID, Secret string
}

// Ready reports whether both halves are present.
func (c Credentials) Ready() bool {
	return c.ID != "" && c.Secret != ""
}

// Bearer returns a freshly minted upgrade token for c.
func (c Credentials) Bearer() string {
	return UpgradeToken(c.ID, c.Secret)
}
