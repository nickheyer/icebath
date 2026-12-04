package gateway

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"time"
)

// The curve Nostr's keys are on: the size of its field, how many points it has, and the point every key starts from
var (
	fieldSize     = new(big.Int).Sub(new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), new(big.Int).Lsh(big.NewInt(1), 32)), big.NewInt(977))
	curveOrder, _ = new(big.Int).SetString("FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEBAAEDCE6AF48A03BBFD25E8CD0364141", 16)
	baseX, _      = new(big.Int).SetString("79BE667EF9DCBBAC55A06295CE870B07029BFCDB2DCE28D959F2815B16F81798", 16)
	baseY, _      = new(big.Int).SetString("483ADA7726A3C4655DA4FBFC0E1108A8FD17B448A68554199C47D08FFB10D4B8", 16)
)

// The letters Nostr writes keys in, five bits to a letter
const bech32 = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"

// A point of the curve, nil for the point at infinity
type point struct{ x, y *big.Int }

// The check a key written in letters ends with
func polymod(values []int) uint32 {
	generators := [5]uint32{0x3B6A57B2, 0x26508E6D, 0x1EA119FA, 0x3D4233DD, 0x2A1462B3}
	check := uint32(1)
	for _, value := range values {
		top := check >> 25
		check = (check&0x1FFFFFF)<<5 ^ uint32(value)
		for i, generator := range generators {
			if top>>uint(i)&1 == 1 {
				check ^= generator
			}
		}
	}
	return check
}

// What kind of key the letters hold, spread out the way the check reads it
func expanded(kind string) []int {
	out := make([]int, 0, len(kind)*2+1)
	for _, c := range kind {
		out = append(out, int(c)>>5)
	}
	out = append(out, 0)
	for _, c := range kind {
		out = append(out, int(c)&31)
	}
	return out
}

// Regroups bits from one size of group to another, false when what is left over is no padding
func regroup(data []int, from, to uint, pad bool) ([]int, bool) {
	held, bits := 0, uint(0)
	most := 1<<to - 1
	var out []int
	for _, value := range data {
		if value>>from != 0 {
			return nil, false
		}
		held = held<<from | value
		bits += from
		for bits >= to {
			bits -= to
			out = append(out, held>>bits&most)
		}
	}
	if pad {
		if bits > 0 {
			out = append(out, held<<(to-bits)&most)
		}
	} else if bits >= from || held<<(to-bits)&most != 0 {
		return nil, false
	}
	return out, true
}

// The 32 bytes a key written in letters holds, of the kind named, such as npub or nsec
func decoded(kind, written string) ([]byte, bool) {
	if strings.ToLower(written) != written && strings.ToUpper(written) != written {
		return nil, false
	}
	written = strings.ToLower(strings.TrimSpace(written))
	at := strings.LastIndex(written, "1")
	if at < 1 || written[:at] != kind || at+7 > len(written) {
		return nil, false
	}
	data := make([]int, 0, len(written)-at-1)
	for _, c := range written[at+1:] {
		index := strings.IndexRune(bech32, c)
		if index < 0 {
			return nil, false
		}
		data = append(data, index)
	}
	if polymod(append(expanded(kind), data...)) != 1 {
		return nil, false
	}
	bytes, ok := regroup(data[:len(data)-6], 5, 8, false)
	if !ok || len(bytes) != 32 {
		return nil, false
	}
	out := make([]byte, 32)
	for i, value := range bytes {
		out[i] = byte(value)
	}
	return out, true
}

// A public key of 64 hex digits written in letters as an npub, empty for what is no key
func npub(key string) string {
	raw, err := hex.DecodeString(key)
	if err != nil || len(raw) != 32 {
		return ""
	}
	bytes := make([]int, 32)
	for i, value := range raw {
		bytes[i] = int(value)
	}
	data, _ := regroup(bytes, 8, 5, true)
	check := polymod(append(append(expanded("npub"), data...), 0, 0, 0, 0, 0, 0)) ^ 1
	var out strings.Builder
	out.WriteString("npub1")
	for _, value := range data {
		out.WriteByte(bech32[value])
	}
	for i := range 6 {
		out.WriteByte(bech32[check>>(5*(5-uint(i)))&31])
	}
	return out.String()
}

// A user as their public key of 64 hex digits, whether they were named by it or by an npub. Empty for what names nobody
func person(named string) string {
	named = strings.ToLower(strings.TrimSpace(named))
	if strings.HasPrefix(named, "npub1") {
		if raw, ok := decoded("npub", named); ok {
			return hex.EncodeToString(raw)
		}
		return ""
	}
	if raw, err := hex.DecodeString(named); err == nil && len(raw) == 32 {
		return named
	}
	return ""
}

// The private key a user wrote, as an nsec or as 64 hex digits, as the number it is
func secret(written string) (*big.Int, error) {
	written = strings.TrimSpace(written)
	var raw []byte
	if strings.HasPrefix(strings.ToLower(written), "nsec1") {
		held, ok := decoded("nsec", written)
		if !ok {
			return nil, errors.New("The private key is not an nsec. Copy it again in /settings buzz.")
		}
		raw = held
	} else {
		held, err := hex.DecodeString(strings.Join(strings.Fields(written), ""))
		if err != nil || len(held) != 32 {
			return nil, errors.New("The private key has to be an nsec or 64 hex digits. Copy it again in /settings buzz.")
		}
		raw = held
	}
	key := new(big.Int).SetBytes(raw)
	if key.Sign() < 1 || key.Cmp(curveOrder) >= 0 {
		return nil, errors.New("The private key is not a Nostr account key. Copy it again in /settings buzz.")
	}
	return key, nil
}

// The sum of two points of the curve
func add(left, right *point) *point {
	if left == nil {
		return right
	}
	if right == nil {
		return left
	}
	inverse := new(big.Int).Sub(fieldSize, big.NewInt(2))
	var slope *big.Int
	if left.x.Cmp(right.x) == 0 {
		if new(big.Int).Mod(new(big.Int).Add(left.y, right.y), fieldSize).Sign() == 0 {
			return nil
		}
		slope = new(big.Int).Mul(big.NewInt(3), new(big.Int).Mul(left.x, left.x))
		slope.Mul(slope, new(big.Int).Exp(new(big.Int).Mod(new(big.Int).Mul(big.NewInt(2), left.y), fieldSize), inverse, fieldSize))
	} else {
		slope = new(big.Int).Sub(right.y, left.y)
		slope.Mul(slope, new(big.Int).Exp(new(big.Int).Mod(new(big.Int).Sub(right.x, left.x), fieldSize), inverse, fieldSize))
	}
	slope.Mod(slope, fieldSize)
	x := new(big.Int).Mul(slope, slope)
	x.Sub(x, left.x).Sub(x, right.x).Mod(x, fieldSize)
	y := new(big.Int).Sub(left.x, x)
	y.Mul(y, slope).Sub(y, left.y).Mod(y, fieldSize)
	return &point{x, y}
}

// A point of the curve added to itself as many times as the number says
func multiply(scalar *big.Int, p *point) *point {
	var out *point
	left := new(big.Int).Set(scalar)
	for left.Sign() > 0 {
		if left.Bit(0) == 1 {
			out = add(out, p)
		}
		p = add(p, p)
		left.Rsh(left, 1)
	}
	return out
}

// The hash of the parts under the name given, as BIP-340 hashes what it signs
func tagged(tag string, parts ...[]byte) []byte {
	name := sha256.Sum256([]byte(tag))
	hash := sha256.New()
	hash.Write(name[:])
	hash.Write(name[:])
	for _, part := range parts {
		hash.Write(part)
	}
	return hash.Sum(nil)
}

// The number as 32 bytes, the first the highest
func wide(n *big.Int) []byte { return n.FillBytes(make([]byte, 32)) }

// The public key that goes with a private key, as 64 hex digits
func publicKey(private string) (string, error) {
	key, err := secret(private)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(wide(multiply(key, &point{baseX, baseY}).x)), nil
}

// Signs 32 bytes with the private key the way Nostr's events are signed, a Schnorr signature of 64 bytes. Aux is what makes two
// signatures of one message differ, random when nil
func sign(message []byte, private string, aux []byte) ([]byte, error) {
	if len(message) != 32 {
		return nil, errors.New("the signed message must be 32 bytes")
	}
	key, err := secret(private)
	if err != nil {
		return nil, err
	}
	public := multiply(key, &point{baseX, baseY})
	if public.y.Bit(0) == 1 {
		key.Sub(curveOrder, key)
	}
	if aux == nil {
		aux = make([]byte, 32)
		if _, err := rand.Read(aux); err != nil {
			return nil, err
		}
	}
	if len(aux) != 32 {
		return nil, errors.New("the signature's auxiliary data must be 32 bytes")
	}
	masked := wide(new(big.Int).Xor(key, new(big.Int).SetBytes(tagged("BIP0340/aux", aux))))
	nonce := new(big.Int).SetBytes(tagged("BIP0340/nonce", masked, wide(public.x), message))
	if nonce.Mod(nonce, curveOrder); nonce.Sign() == 0 {
		return nil, errors.New("the signature could not be made")
	}
	at := multiply(nonce, &point{baseX, baseY})
	if at.y.Bit(0) == 1 {
		nonce.Sub(curveOrder, nonce)
	}
	challenge := new(big.Int).SetBytes(tagged("BIP0340/challenge", wide(at.x), wide(public.x), message))
	challenge.Mod(challenge, curveOrder)
	s := new(big.Int).Mul(challenge, key)
	s.Add(s, nonce).Mod(s, curveOrder)
	return append(wide(at.x), wide(s)...), nil
}

// The proof that the account's owner lets it sign in: four words that start with auth, written as a list in JSON
func authTag(written string) ([]string, error) {
	var tag []string
	if json.Unmarshal([]byte(written), &tag) != nil || len(tag) != 4 || tag[0] != "auth" {
		return nil, errors.New("The owner's approval has to be four quoted words in square brackets, the first of them auth. Copy it again in " +
			"/settings buzz.")
	}
	return tag, nil
}

// An event that signs the account in to a relay
type authEvent struct {
	ID      string     `json:"id"`
	Pubkey  string     `json:"pubkey"`
	Created int64      `json:"created_at"`
	Kind    int        `json:"kind"`
	Tags    [][]string `json:"tags"`
	Content string     `json:"content"`
	Sig     string     `json:"sig"`
}

// Answers a relay's challenge: an event that names the relay and the challenge, signed with the account's key
func answerChallenge(private, challenge, relay, approval string, at time.Time, aux []byte) (authEvent, error) {
	tags := [][]string{{"relay", relay}, {"challenge", challenge}}
	if strings.TrimSpace(approval) != "" {
		tag, err := authTag(approval)
		if err != nil {
			return authEvent{}, err
		}
		tags = append(tags, tag)
	}
	public, err := publicKey(private)
	if err != nil {
		return authEvent{}, err
	}
	var written strings.Builder
	encoder := json.NewEncoder(&written)
	encoder.SetEscapeHTML(false)
	encoder.Encode([]any{0, public, at.Unix(), 22242, tags, ""})
	id := sha256.Sum256([]byte(strings.TrimRight(written.String(), "\n")))
	signature, err := sign(id[:], private, aux)
	if err != nil {
		return authEvent{}, err
	}
	return authEvent{ID: hex.EncodeToString(id[:]), Pubkey: public, Created: at.Unix(), Kind: 22242, Tags: tags, Sig: hex.EncodeToString(signature)}, nil
}
